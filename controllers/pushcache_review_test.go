package controllers

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	crd "github.com/RedHatInsights/frontend-operator/api/v1alpha1"
	resCache "github.com/RedHatInsights/rhc-osdk-utils/resourceCache"
	"github.com/go-logr/logr"
	apps "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func reviewSource(name string) *v1.Secret {
	return &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "operator"}, Data: map[string][]byte{
		"aws_access_key_id": []byte("access"), "aws_secret_access_key": []byte("secret"), "aws_region": []byte("region"), "bucket": []byte("bucket"), "endpoint": []byte("s3.example.test"),
	}}
}

func reviewFixture(t *testing.T) (*FrontendReconciliation, *v1.Secret) {
	t.Helper()
	r := configAssetsReconciliation(t)
	r.Frontend = &crd.Frontend{TypeMeta: metav1.TypeMeta{APIVersion: crd.GroupVersion.String(), Kind: "Frontend"}, ObjectMeta: metav1.ObjectMeta{Name: "inventory", Namespace: "apps", UID: "frontend-uid"}, Spec: crd.FrontendSpec{EnvName: "stage", Image: "image:v1", Frontend: crd.FrontendInfo{Paths: []string{"/inventory"}}}}
	r.FrontendEnvironment = &crd.FrontendEnvironment{TypeMeta: metav1.TypeMeta{APIVersion: crd.GroupVersion.String(), Kind: "FrontendEnvironment"}, ObjectMeta: metav1.ObjectMeta{Name: "stage", UID: "env-uid"}, Spec: crd.FrontendEnvironmentSpec{SSO: "https://sso.example.test", EnablePushCache: true, ValpopImage: "valpop:v1", PushCacheTargets: []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: "source", Namespace: "operator"}}}}}
	source := reviewSource("source")
	base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&crd.Frontend{}, &batchv1.Job{}).WithObjects(r.Frontend, r.FrontendEnvironment, source).
		WithIndex(&crd.Frontend{}, "spec.envName", func(o client.Object) []string { return []string{o.(*crd.Frontend).Spec.EnvName} }).
		WithIndex(&crd.Bundle{}, "spec.envName", func(o client.Object) []string { return []string{o.(*crd.Bundle).Spec.EnvName} }).Build()
	r.Client = interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if err := c.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		switch v := obj.(type) {
		case *crd.Frontend:
			v.TypeMeta = metav1.TypeMeta{APIVersion: crd.GroupVersion.String(), Kind: "Frontend"}
		case *crd.FrontendEnvironment:
			v.TypeMeta = metav1.TypeMeta{APIVersion: crd.GroupVersion.String(), Kind: "FrontendEnvironment"}
		}
		return nil
	}})
	r.APIReader = r.Client
	r.FRE = &FrontendReconciler{Client: r.Client, APIReader: r.Client, Scheme: scheme, Log: logr.Discard()}
	return r, source
}

func reviewRun(t *testing.T, r *FrontendReconciliation) {
	t.Helper()
	log := logr.Discard()
	r.Cache = resCache.NewObjectCache(r.Ctx, r.Client, &log, resCache.NewCacheConfig(scheme, nil, nil, resCache.Options{}))
	if err := r.run(); err != nil {
		t.Fatal(err)
	}
	if err := r.Cache.ApplyAll(); err != nil {
		t.Fatal(err)
	}
}

func TestPushCacheMirrorLifecycle(t *testing.T) {
	r, first := reviewFixture(t)
	second := reviewSource("second")
	if err := r.Client.Create(r.Ctx, second); err != nil {
		t.Fatal(err)
	}
	r.FrontendEnvironment.Spec.PushCacheTargets = append(r.FrontendEnvironment.Spec.PushCacheTargets, crd.PushCacheTarget{SecretRef: crd.PushCacheSecretRef{Name: second.Name, Namespace: second.Namespace}})
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Name: targets[0].LocalSecret, Namespace: r.Frontend.Namespace}
	mirror := &v1.Secret{}
	if err := r.Client.Get(r.Ctx, key, mirror); err != nil {
		t.Fatal(err)
	}
	if len(mirror.Data) != 4 || len(mirror.OwnerReferences) != 1 || !reflect.DeepEqual(mirror.OwnerReferences[0], r.FrontendEnvironment.MakeOwnerReference()) {
		t.Fatal("incorrect mirror data or owner")
	}
	original := mirror.DeepCopy()
	delete(second.Data, "bucket")
	if err := r.Client.Update(r.Ctx, second); err != nil {
		t.Fatal(err)
	}
	if _, err := r.resolvePushCacheTargets(); err == nil {
		t.Fatal("invalid second target accepted")
	}
	if err := r.Client.Get(r.Ctx, key, mirror); err != nil || !reflect.DeepEqual(mirror.Data, original.Data) || mirror.ResourceVersion != original.ResourceVersion {
		t.Fatalf("invalid target modified mirror: %v", err)
	}
	r.FrontendEnvironment.Spec.PushCacheTargets = r.FrontendEnvironment.Spec.PushCacheTargets[:1]
	if _, err := r.resolvePushCacheTargets(); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, key, mirror); err != nil || len(mirror.Data) != 2 || string(mirror.Data[targets[0].KeyPrefix+".aws_access_key_id"]) != string(first.Data["aws_access_key_id"]) {
		t.Fatalf("removal did not retain only first target: %v", err)
	}
	other := *r
	other.FrontendEnvironment = r.FrontendEnvironment.DeepCopy()
	other.FrontendEnvironment.Name, other.FrontendEnvironment.UID = "other", "other-uid"
	otherTargets, err := other.resolvePushCacheTargets()
	if err != nil || otherTargets[0].LocalSecret == key.Name {
		t.Fatalf("environments must have independent mirrors: %v", err)
	}
	r.FrontendEnvironment.Spec.PushCacheTargets = nil
	if _, err := r.resolvePushCacheTargets(); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, key, mirror); !k8serr.IsNotFound(err) {
		t.Fatalf("mirror remains: %v", err)
	}
	if err := r.Client.Get(r.Ctx, types.NamespacedName{Name: otherTargets[0].LocalSecret, Namespace: key.Namespace}, mirror); err != nil {
		t.Fatalf("other environment mirror deleted: %v", err)
	}
	foreign := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}, Data: map[string][]byte{"foreign": []byte("unchanged")}}
	if err := r.Client.Create(r.Ctx, foreign); err != nil {
		t.Fatal(err)
	}
	r.FrontendEnvironment.Spec.PushCacheTargets = []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: first.Name, Namespace: first.Namespace}}}
	if _, err := r.resolvePushCacheTargets(); err == nil {
		t.Fatal("foreign mirror accepted")
	}
	r.FrontendEnvironment.Spec.PushCacheTargets = nil
	if _, err := r.resolvePushCacheTargets(); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, key, mirror); err != nil || !reflect.DeepEqual(mirror.Data, foreign.Data) {
		t.Fatalf("foreign mirror modified: %v", err)
	}
}

func TestPushCacheLastFrontendFinalizesDespiteJob(t *testing.T) {
	r, _ := reviewFixture(t)
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	frontend := &crd.Frontend{}
	key := client.ObjectKeyFromObject(r.Frontend)
	if err := r.Client.Get(r.Ctx, key, frontend); err != nil {
		t.Fatal(err)
	}
	frontend.Finalizers = []string{frontendFinalizer}
	if err := r.Client.Update(r.Ctx, frontend); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Delete(r.Ctx, frontend); err != nil {
		t.Fatal(err)
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "inventory-frontend-pushcache", Namespace: key.Namespace, OwnerReferences: []metav1.OwnerReference{r.Frontend.MakeOwnerReference()}}, Spec: batchv1.JobSpec{Template: v1.PodTemplateSpec{Spec: v1.PodSpec{Containers: []v1.Container{{Name: "upload", Env: targetCredentialEnvVars(targets[0].LocalSecret, targets[0].KeyPrefix)}}}}}}
	if err := r.Client.Create(r.Ctx, job); err != nil {
		t.Fatal(err)
	}
	result, err := r.FRE.Reconcile(r.Ctx, ctrl.Request{NamespacedName: key})
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("finalization=%+v err=%v", result, err)
	}
	if err := r.Client.Get(r.Ctx, key, frontend); err == nil && len(frontend.Finalizers) != 0 {
		t.Fatal("finalizer remains")
	} else if err != nil && !k8serr.IsNotFound(err) {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, types.NamespacedName{Name: targets[0].LocalSecret, Namespace: key.Namespace}, &v1.Secret{}); !k8serr.IsNotFound(err) {
		t.Fatalf("mirror remains: %v", err)
	}
	if err := r.Client.Get(r.Ctx, client.ObjectKeyFromObject(job), &batchv1.Job{}); err != nil {
		t.Fatalf("pushcache job should not delay finalization: %v", err)
	}
}

func TestPushCacheTargetChangeDoesNotBlockRollout(t *testing.T) {
	r, _ := reviewFixture(t)
	key := client.ObjectKeyFromObject(r.Frontend)
	if _, err := r.FRE.Reconcile(r.Ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	jobKey := types.NamespacedName{Name: "inventory-frontend-pushcache", Namespace: key.Namespace}
	job := &batchv1.Job{}
	if err := r.Client.Get(r.Ctx, jobKey, job); err != nil {
		t.Fatal(err)
	}
	if job.Annotations[pushCacheTargetsAnnotation] == "" {
		t.Fatal("original target annotation missing")
	}
	setConfigAssetsJobStatus(t, r, job, batchv1.JobComplete)
	second := reviewSource("second")
	if err := r.Client.Create(r.Ctx, second); err != nil {
		t.Fatal(err)
	}
	environment := &crd.FrontendEnvironment{}
	if err := r.Client.Get(r.Ctx, client.ObjectKey{Name: "stage"}, environment); err != nil {
		t.Fatal(err)
	}
	environment.Spec.PushCacheTargets = append(environment.Spec.PushCacheTargets, crd.PushCacheTarget{SecretRef: crd.PushCacheSecretRef{Name: second.Name, Namespace: second.Namespace}})
	if err := r.Client.Update(r.Ctx, environment); err != nil {
		t.Fatal(err)
	}
	frontend := &crd.Frontend{}
	if err := r.Client.Get(r.Ctx, key, frontend); err != nil {
		t.Fatal(err)
	}
	frontend.Spec.Image = "image:v2"
	if err := r.Client.Update(r.Ctx, frontend); err != nil {
		t.Fatal(err)
	}
	deleted := false
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if _, ok := obj.(*batchv1.Job); ok && client.ObjectKeyFromObject(obj) == jobKey {
			policy := (&client.DeleteOptions{}).ApplyOptions(opts).PropagationPolicy
			if policy == nil || *policy != metav1.DeletePropagationBackground {
				t.Fatal("target replacement must use background deletion")
			}
			deleted = true
		}
		return c.Delete(ctx, obj, opts...)
	}})
	r.FRE.Client, r.FRE.APIReader = r.Client, r.Client
	if _, err := r.FRE.Reconcile(r.Ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	deployment := &apps.Deployment{}
	if err := r.Client.Get(r.Ctx, types.NamespacedName{Name: "inventory-frontend", Namespace: key.Namespace}, deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Template.Spec.Containers[0].Image != "image:v2" {
		t.Fatal("deployment image not updated")
	}
	if !deleted {
		t.Fatal("old job was not deleted")
	}
}

func TestPushCacheSteadyStateAndRotationThroughRun(t *testing.T) {
	r, source := reviewFixture(t)
	reviewRun(t, r)
	key := types.NamespacedName{Name: r.generatePushCacheJobName(), Namespace: r.Frontend.Namespace}
	job := &batchv1.Job{}
	if err := r.Client.Get(r.Ctx, key, job); err != nil {
		t.Fatal(err)
	}
	checksum := job.Spec.Template.Annotations[PushCacheCredentialsChecksumAnnotation]
	if !strings.Contains(checksum, ":"+r.pushCacheTargets[0].Checksum) {
		t.Fatal("target checksum missing from job")
	}
	setConfigAssetsJobStatus(t, r, job, batchv1.JobComplete)
	if err := r.Client.Get(r.Ctx, key, job); err != nil {
		t.Fatal(err)
	}
	version := job.ResourceVersion
	skip, err := r.manageExistingJob(job.Name, checksum)
	if err != nil || !skip {
		t.Fatalf("unchanged completed job: skip=%v err=%v", skip, err)
	}
	if err := r.Client.Get(r.Ctx, key, job); err != nil || job.ResourceVersion != version {
		t.Fatalf("unchanged job modified: %v", err)
	}
	job.Status.Conditions = nil
	if err := r.Client.Status().Update(r.Ctx, job); err != nil {
		t.Fatal(err)
	}
	source.Data["aws_secret_access_key"] = []byte("rotated")
	if err := r.Client.Update(r.Ctx, source); err != nil {
		t.Fatal(err)
	}
	log := logr.Discard()
	r.Cache = resCache.NewObjectCache(r.Ctx, r.Client, &log, resCache.NewCacheConfig(scheme, nil, nil, resCache.Options{}))
	if err := r.run(); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, key, &batchv1.Job{}); !k8serr.IsNotFound(err) {
		t.Fatalf("running job not deleted: %v", err)
	}
	if err := r.Cache.ApplyAll(); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, key, job); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(job.Spec.Template.Annotations[PushCacheCredentialsChecksumAnnotation], ":"+r.pushCacheTargets[0].Checksum) {
		t.Fatal("replacement missing rotated target checksum")
	}
}

func TestPushCacheMirrorNameValidForLongEnvironments(t *testing.T) {
	for _, env := range []string{strings.Repeat("a", 63), strings.Repeat("a.", 100) + "b", "stage"} {
		name := pushCacheMirrorName(env)
		if len(name) > 253 || len(validation.IsDNS1123Subdomain(name)) != 0 {
			t.Fatalf("invalid mirror name %q for %q", name, env)
		}
	}
}

func TestPrimarySecretEventSurvivesEnvironmentListError(t *testing.T) {
	r, _ := reviewFixture(t)
	t.Setenv("PUSHCACHE_AWS_SECRET_NAME", "primary")
	t.Setenv("POD_NAMESPACE", "operator")
	c := interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*crd.FrontendEnvironmentList); ok {
			return errors.New("list failed")
		}
		return c.List(ctx, list, opts...)
	}})
	reconciler := &FrontendReconciler{Client: c, Log: logr.Discard()}
	requests := reconciler.frontendsToEnqueueUponObjectStoreSecretUpdate()(r.Ctx, &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "primary", Namespace: "operator"}})
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(r.Frontend) {
		t.Fatalf("primary event lost: %v", requests)
	}
}

func TestConfigDestinationPruningReadsLiveOnlyWhenNeeded(t *testing.T) {
	r := configAssetsReconciliation(t)
	liveLists := 0
	r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		liveLists++
		return c.List(ctx, list, opts...)
	}})
	allowed := map[string]bool{"current": true}
	if _, err := r.pruneConfigAssetsDestinations(r.Client, allowed, true); err != nil || liveLists != 0 {
		t.Fatalf("empty prune: live lists=%d err=%v", liveLists, err)
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "stale", Namespace: r.Frontend.Namespace, Labels: r.configAssetsLabels("stale"), OwnerReferences: []metav1.OwnerReference{r.FrontendEnvironment.MakeOwnerReference()}}}
	if err := r.Client.Create(r.Ctx, job); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pruneConfigAssetsDestinations(r.Client, allowed, true); err != nil || liveLists != 2 {
		t.Fatalf("stale prune: live lists=%d err=%v", liveLists, err)
	}
	if err := r.Client.Get(r.Ctx, client.ObjectKeyFromObject(job), &batchv1.Job{}); !k8serr.IsNotFound(err) {
		t.Fatalf("stale job remains: %v", err)
	}
}
