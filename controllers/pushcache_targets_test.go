package controllers

import (
	"context"
	"errors"
	"fmt"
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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestPushCacheTargets(t *testing.T) {
	setObjectStoreTestEnv(t, map[string]string{
		"PUSHCACHE_AWS_ACCESS_KEY_ID": "primary-access", "PUSHCACHE_AWS_SECRET_ACCESS_KEY": "primary-secret",
		"PUSHCACHE_AWS_BUCKET_NAME": "primary", "PUSHCACHE_AWS_REGION": "us-east-1", "PUSHCACHE_AWS_ENDPOINT": "primary.example.test",
		"PUSHCACHE_AWS_PORT": "443", "PUSHCACHE_AWS_SECRET_NAME": "",
	})
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1.AddToScheme, batchv1.AddToScheme, crd.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	source := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cloudfront", Namespace: "operator"}, Data: map[string][]byte{
		"aws_access_key_id": []byte("target-access"), "aws_secret_access_key": []byte("target-secret"),
		"aws_region": []byte("eu-west-1"), "bucket": []byte("secondary"), "endpoint": []byte("s3.example.test:9443"),
	}}
	frontend := &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Name: "inventory", Namespace: "apps"}, Spec: crd.FrontendSpec{EnvName: "stage", Image: "frontend:v1"}}
	environment := &crd.FrontendEnvironment{TypeMeta: metav1.TypeMeta{APIVersion: crd.GroupVersion.String(), Kind: "FrontendEnvironment"}, ObjectMeta: metav1.ObjectMeta{Name: "stage", UID: "stage-uid"}, Spec: crd.FrontendEnvironmentSpec{EnablePushCache: true, ValpopImage: "valpop:v1", PushCacheTargets: []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: source.Name, Namespace: source.Namespace}}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(source, frontend, environment).Build()
	r := &FrontendReconciliation{Client: c, Ctx: context.Background(), Frontend: frontend, FrontendEnvironment: environment}
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Bucket != "secondary" || targets[0].Hostname != "s3.example.test" || targets[0].Port != "9443" {
		t.Fatalf("unexpected targets: %+v", targets)
	}
	local := &v1.Secret{}
	if err := c.Get(r.Ctx, types.NamespacedName{Name: targets[0].LocalSecret, Namespace: "apps"}, local); err != nil {
		t.Fatal(err)
	}
	if string(local.Data[targets[0].KeyPrefix+".aws_secret_access_key"]) != "target-secret" || len(local.Data) != 2 {
		t.Fatal("mirror must contain only target credentials")
	}
	r.pushCacheTargets = targets
	job := &batchv1.Job{}
	if err := r.populatePushCacheContainer(job); err != nil {
		t.Fatal(err)
	}
	if len(job.Spec.Template.Spec.InitContainers) != 1 || len(job.Spec.Template.Spec.Containers) != 2 {
		t.Fatal("expected one copy and two parallel upload containers")
	}
	container := job.Spec.Template.Spec.Containers[1]
	args := strings.Join(container.Args, " ")
	if len(container.Command) != 1 || container.Command[0] != "valpop" || !strings.Contains(args, "-r inventory -s ") || !strings.Contains(args, "-i frontend:v1") || !strings.Contains(args, "--bucket secondary") || !strings.Contains(args, "--hostname s3.example.test") || !strings.Contains(args, "--port 9443") || !strings.Contains(args, "--secure=true") || strings.Contains(args, "target-secret") || container.Env[1].ValueFrom.SecretKeyRef.Name != local.Name {
		t.Fatal("incorrect target Job configuration")
	}
	store, err := getObjectStoreConfig(r.Ctx, c, "apps")
	if err != nil {
		t.Fatal(err)
	}
	configJob := r.buildConfigAssetsJob(types.NamespacedName{Name: "config", Namespace: "apps"}, []string{"snapshot"}, "hash", "publication", store, &targets[0])
	if len(configJob.Spec.Template.Spec.Containers) != 1 || !strings.Contains(strings.Join(configJob.Spec.Template.Spec.Containers[0].Args, " "), "--bucket secondary") {
		t.Fatal("config assets must upload to the additional target")
	}
	secondaryConfig := configJob.Spec.Template.Spec.Containers[0]
	if len(secondaryConfig.Command) != 1 || secondaryConfig.Command[0] != "valpop" {
		t.Fatal("additional config uploader must invoke valpop directly")
	}
	want := map[string]string{"PUSHCACHE_AWS_ACCESS_KEY_ID": "target-access", "PUSHCACHE_AWS_SECRET_ACCESS_KEY": "target-secret"}
	for _, c := range []v1.Container{container, secondaryConfig} {
		if len(c.Env) != len(want) {
			t.Fatalf("%s: env %v", c.Name, c.Env)
		}
		for _, env := range c.Env {
			if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
				t.Fatalf("%s: missing SecretKeyRef for %s", c.Name, env.Name)
			}
			ref := env.ValueFrom.SecretKeyRef
			value, ok := want[env.Name]
			if !ok || ref.Name != local.Name || string(local.Data[ref.Key]) != value {
				t.Fatalf("%s: %s resolves through %s/%s", c.Name, env.Name, ref.Name, ref.Key)
			}
		}
	}
	r.pushCacheTargets = targets
	oldValue := pushCacheTargetsValue(targets)
	source.Data["aws_region"] = []byte("another-region")
	if err := c.Update(r.Ctx, source); err != nil {
		t.Fatal(err)
	}
	regionChanged, err := r.resolvePushCacheTargets()
	if err != nil || pushCacheTargetsValue(regionChanged) != oldValue {
		t.Fatalf("validation-only region must not change destination identity: %v", err)
	}
	source.Data["bucket"] = []byte("new-bucket")
	source.Data["aws_secret_access_key"] = []byte("rotated")
	if err := c.Update(r.Ctx, source); err != nil {
		t.Fatal(err)
	}
	updated, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	if oldValue == pushCacheTargetsValue(updated) || targets[0].Checksum == updated[0].Checksum {
		t.Fatal("destination and credential changes must be detected independently")
	}
	if err := c.Get(r.Ctx, types.NamespacedName{Name: local.Name, Namespace: "apps"}, local); err != nil || string(local.Data[targets[0].KeyPrefix+".aws_secret_access_key"]) != "rotated" {
		t.Fatal("credentials not refreshed")
	}
	controller := &FrontendReconciler{Client: c, Log: logr.Discard()}
	requests := controller.frontendsToEnqueueUponObjectStoreSecretUpdate()(r.Ctx, source)
	if len(requests) != 1 || requests[0].Name != "inventory" {
		t.Fatalf("secret update did not enqueue frontend: %v", requests)
	}
	delete(source.Data, "bucket")
	if err := c.Update(r.Ctx, source); err != nil {
		t.Fatal(err)
	}
	if _, err := r.resolvePushCacheTargets(); err == nil {
		t.Fatal("missing bucket must fail")
	}
	environment.Spec.PushCacheTargets = append(environment.Spec.PushCacheTargets, environment.Spec.PushCacheTargets[0])
	source.Data["bucket"] = []byte("secondary")
	if err := c.Update(r.Ctx, source); err != nil {
		t.Fatal(err)
	}
	if _, err := r.resolvePushCacheTargets(); err == nil {
		t.Fatal("duplicate references must fail")
	}
}

func TestPushCacheTargetEndpointContract(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		valid    bool
	}{
		{"s3.example.test", true}, {"s3.example.test:9443", true},
		{"https://s3.example.test", false}, {"http://s3.example.test", false},
		{"s3.example.test/path", false}, {"s3.example.test/", false}, {"user@s3.example.test", false},
		{"s3.example.test?query=x", false}, {"s3.example.test:0", false}, {"s3.example.test:65536", false},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "operator"}, Data: map[string][]byte{
				"aws_access_key_id": []byte("access"), "aws_secret_access_key": []byte("secret"), "aws_region": []byte("region"), "bucket": []byte("bucket"), "endpoint": []byte(tc.endpoint),
			}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
			r := &FrontendReconciliation{Client: c, Ctx: context.Background(), Frontend: &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Namespace: "apps"}}, FrontendEnvironment: &crd.FrontendEnvironment{TypeMeta: metav1.TypeMeta{APIVersion: crd.GroupVersion.String(), Kind: "FrontendEnvironment"}, ObjectMeta: metav1.ObjectMeta{Name: "stage", UID: "env"}, Spec: crd.FrontendEnvironmentSpec{EnablePushCache: true, PushCacheTargets: []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: "source", Namespace: "operator"}}}}}}
			_, err := r.resolvePushCacheTargets()
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, error=%v", tc.valid, err)
			}
		})
	}
}

func TestPushCacheTargetMirrorCachedCreateRace(t *testing.T) {
	secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "operator"}, Data: map[string][]byte{
		"aws_access_key_id": []byte("new"), "aws_secret_access_key": []byte("new-secret"), "aws_region": []byte("region"), "bucket": []byte("bucket"), "endpoint": []byte("s3.example.test"),
	}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	r := &FrontendReconciliation{Client: c, APIReader: c, Ctx: context.Background(), Frontend: &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Namespace: "apps"}}, FrontendEnvironment: &crd.FrontendEnvironment{TypeMeta: metav1.TypeMeta{APIVersion: crd.GroupVersion.String(), Kind: "FrontendEnvironment"}, ObjectMeta: metav1.ObjectMeta{Name: "stage", UID: "env"}, Spec: crd.FrontendEnvironmentSpec{EnablePushCache: true, PushCacheTargets: []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: "source", Namespace: "operator"}}}}}}
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	local := &v1.Secret{}
	key := types.NamespacedName{Name: targets[0].LocalSecret, Namespace: "apps"}
	if err := c.Get(r.Ctx, key, local); err != nil {
		t.Fatal(err)
	}
	local.Data[targets[0].KeyPrefix+".aws_access_key_id"] = []byte("old")
	if err := c.Update(r.Ctx, local); err != nil {
		t.Fatal(err)
	}
	r.Client = interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, nn client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if nn == key {
			return k8serr.NewNotFound(v1.Resource("secrets"), nn.Name)
		}
		return cl.Get(ctx, nn, obj, opts...)
	}})
	if _, err := r.resolvePushCacheTargets(); err != nil {
		t.Fatalf("create race should recover: %v", err)
	}
	if err := c.Get(r.Ctx, key, local); err != nil || string(local.Data[targets[0].KeyPrefix+".aws_access_key_id"]) != "new" {
		t.Fatalf("mirror not refreshed: %v", err)
	}
}

func TestMissingTargetDoesNotBlockDeploymentUpdate(t *testing.T) {
	setObjectStoreTestEnv(t, map[string]string{
		"PUSHCACHE_AWS_ACCESS_KEY_ID": "access", "PUSHCACHE_AWS_SECRET_ACCESS_KEY": "secret",
		"PUSHCACHE_AWS_BUCKET_NAME": "primary", "PUSHCACHE_AWS_REGION": "us-east-1",
		"PUSHCACHE_AWS_ENDPOINT": "s3.example.test", "PUSHCACHE_AWS_PORT": "443", "PUSHCACHE_AWS_SECRET_NAME": "",
	})
	fixture, source := pushCacheTargetFixture(t)
	if err := fixture.Client.Delete(fixture.Ctx, source); err != nil {
		t.Fatal(err)
	}
	frontend := fixture.Frontend
	c := fixture.Client
	r := fixture.FRE
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(frontend)}
	if _, err := r.Reconcile(context.Background(), request); err == nil || !strings.Contains(err.Error(), "source") {
		t.Fatalf("expected target error, got %v", err)
	}
	deployment := &apps.Deployment{}
	key := types.NamespacedName{Name: "inventory-frontend", Namespace: "apps"}
	if err := c.Get(context.Background(), key, deployment); err != nil {
		t.Fatalf("deployment not applied: %v", err)
	}
	jobKey := types.NamespacedName{Name: "inventory-frontend-pushcache", Namespace: "apps"}
	frontend = &crd.Frontend{}
	if err := c.Get(context.Background(), request.NamespacedName, frontend); err != nil {
		t.Fatal(err)
	}
	frontend.Spec.Image = "image:v2"
	if err := c.Update(context.Background(), frontend); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), request); err == nil || !strings.Contains(err.Error(), "source") {
		t.Fatalf("expected target error, got %v", err)
	}
	if err := c.Get(context.Background(), key, deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Template.Spec.Containers[0].Image != "image:v2" {
		t.Fatalf("deployment not updated: %s", deployment.Spec.Template.Spec.Containers[0].Image)
	}
	job := &batchv1.Job{}
	if err := c.Get(context.Background(), jobKey, job); err != nil {
		t.Fatal(err)
	}
	if job.Spec.Template.Annotations["frontend-image"] != "image:v2" || len(job.Spec.Template.Spec.Containers) != 1 || job.Annotations[pushCacheTargetsAnnotation] != "" {
		t.Fatalf("expected primary-only v2 upload: %+v", job.Spec.Template)
	}
	source = pushCacheTargetSource("source")
	if err := c.Create(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), jobKey, job); err != nil || len(job.Spec.Template.Spec.Containers) != 2 || job.Annotations[pushCacheTargetsAnnotation] == "" {
		t.Fatalf("expected target backfill: job=%+v err=%v", job, err)
	}
}

func TestPushCacheCredentialRotationJobLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name             string
		condition        batchv1.JobConditionType
		rotated, deleted bool
	}{
		{"running unchanged", "", false, false}, {"running rotated", "", true, true},
		{"failed rotated", batchv1.JobFailed, true, true}, {"complete rotated", batchv1.JobComplete, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "apps"}, Spec: batchv1.JobSpec{Template: v1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"frontend-image": "image", "valpop-image": "valpop", PushCacheCredentialsChecksumAnnotation: "old"}}}}}
			if tc.condition != "" {
				job.Status.Conditions = []batchv1.JobCondition{{Type: tc.condition, Status: v1.ConditionTrue}}
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(job).Build()
			r := &FrontendReconciliation{Client: c, Ctx: context.Background(), Frontend: &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Namespace: "apps"}, Spec: crd.FrontendSpec{Image: "image"}}, FrontendEnvironment: &crd.FrontendEnvironment{Spec: crd.FrontendEnvironmentSpec{ValpopImage: "valpop"}}}
			checksum := "old"
			if tc.rotated {
				checksum = "new"
			}
			skip, err := r.manageExistingJob(job.Name, checksum)
			if err != nil || skip == tc.deleted {
				t.Fatalf("skip=%v err=%v", skip, err)
			}
			err = c.Get(r.Ctx, types.NamespacedName{Name: job.Name, Namespace: job.Namespace}, &batchv1.Job{})
			if tc.deleted != (err != nil) {
				t.Fatalf("deleted=%v get=%v", tc.deleted, err)
			}
		})
	}
}

func TestPushCacheTargetsBackfillCompletedJob(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "app-frontend-pushcache", Namespace: "apps"}, Spec: batchv1.JobSpec{Template: v1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"frontend-image": "same", "valpop-image": "valpop"}}}}, Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: v1.ConditionTrue}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(job).Build()
	r := &FrontendReconciliation{Client: c, Ctx: context.Background(), Frontend: &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "apps"}, Spec: crd.FrontendSpec{Image: "same"}}, FrontendEnvironment: &crd.FrontendEnvironment{Spec: crd.FrontendEnvironmentSpec{ValpopImage: "valpop"}}, pushCacheTargets: []pushCacheTarget{{Bucket: "new"}}}
	if _, err := r.manageExistingJob(job.Name, "checksum"); err != nil {
		t.Fatalf("replacement failed: %v", err)
	}
	if err := c.Get(r.Ctx, types.NamespacedName{Name: job.Name, Namespace: job.Namespace}, &batchv1.Job{}); err == nil {
		t.Fatal("completed Job was not deleted on target change")
	}
	job.ResourceVersion = ""
	job.Annotations = map[string]string{pushCacheTargetsAnnotation: pushCacheTargetsValue(r.pushCacheTargets)}
	if err := c.Create(r.Ctx, job); err != nil {
		t.Fatal(err)
	}
	r.pushCacheTargets = nil
	skip, err := r.manageExistingJob(job.Name, "checksum")
	if err != nil || skip {
		t.Fatalf("target removal: skip=%v err=%v", skip, err)
	}
	if err := c.Get(r.Ctx, types.NamespacedName{Name: job.Name, Namespace: job.Namespace}, &batchv1.Job{}); !k8serr.IsNotFound(err) {
		t.Fatalf("target removal left job: %v", err)
	}
}

func TestPushCacheTargetSecretWithClowderNameEnqueues(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := crd.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "env-operator-minio", Namespace: "operator"}}
	frontend := &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Name: "inventory", Namespace: "apps"}, Spec: crd.FrontendSpec{EnvName: "stage"}}
	environment := &crd.FrontendEnvironment{ObjectMeta: metav1.ObjectMeta{Name: "stage"}, Spec: crd.FrontendEnvironmentSpec{PushCacheTargets: []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: secret.Name, Namespace: secret.Namespace}}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(frontend, environment).Build()
	r := &FrontendReconciler{Client: c, Log: logr.Discard()}
	for _, primaryName := range []string{"primary-credentials", ""} {
		t.Setenv("PUSHCACHE_AWS_SECRET_NAME", primaryName)
		t.Setenv("POD_NAMESPACE", "operator")
		requests := r.frontendsToEnqueueUponObjectStoreSecretUpdate()(context.Background(), secret)
		if len(requests) != 1 || requests[0].Name != frontend.Name {
			t.Fatalf("target must enqueue across namespaces, primary name %q: %v", primaryName, requests)
		}
	}
}

func TestPushCacheTargetsConfigLifecycle(t *testing.T) {
	r := configAssetsReconciliation(t)
	primary := configAssetsJob(t, r)
	setConfigAssetsJobStatus(t, r, primary, batchv1.JobComplete)
	secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "extra", Namespace: "operator"}, Data: map[string][]byte{
		"aws_access_key_id": []byte("access"), "aws_secret_access_key": []byte("secret"), "aws_region": []byte("region"),
		"bucket": []byte("extra-bucket"), "endpoint": []byte("s3.example.test"),
	}}
	if err := r.Client.Create(r.Ctx, secret); err != nil {
		t.Fatal(err)
	}
	r.FrontendEnvironment.Spec.PushCacheTargets = []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: secret.Name, Namespace: secret.Namespace}}}
	r.pushCacheTargets, r.pushCacheTargetErr = r.resolvePushCacheTargets()
	if _, err := r.reconcileConfigAssetsJob(); err != nil {
		t.Fatal(err)
	}
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	additional := &batchv1.Job{}
	secondaryKey := types.NamespacedName{Name: r.configAssetsDestinationJobName(&targets[0]), Namespace: primary.Namespace}
	if err := r.Client.Get(r.Ctx, secondaryKey, additional); err != nil {
		t.Fatal(err)
	}
	unchanged := &batchv1.Job{}
	if err := r.Client.Get(r.Ctx, client.ObjectKeyFromObject(primary), unchanged); err != nil || unchanged.ResourceVersion != primary.ResourceVersion {
		t.Fatalf("adding target replaced primary: %v", err)
	}
	setConfigAssetsJobStatus(t, r, additional, batchv1.JobComplete)
	secret.Data["aws_secret_access_key"] = []byte("rotated")
	if err := r.Client.Update(r.Ctx, secret); err != nil {
		t.Fatal(err)
	}
	r.pushCacheTargets, r.pushCacheTargetErr = r.resolvePushCacheTargets()
	result, err := r.reconcileConfigAssetsJob()
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("completed upload should survive credential rotation: %v %v", result, err)
	}
	oldPublication := additional.Spec.Template.Annotations[configAssetsPublicationAnnotation]
	secret.Data["bucket"] = []byte("changed-bucket")
	if err := r.Client.Update(r.Ctx, secret); err != nil {
		t.Fatal(err)
	}
	r.pushCacheTargets, r.pushCacheTargetErr = r.resolvePushCacheTargets()
	if _, err := r.reconcileConfigAssetsJob(); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, secondaryKey, &batchv1.Job{}); !k8serr.IsNotFound(err) {
		t.Fatalf("stale secondary job remains: %v", err)
	}
	if _, err := r.reconcileConfigAssetsJob(); err != nil {
		t.Fatal(err)
	}
	changed := &batchv1.Job{}
	if err := r.Client.Get(r.Ctx, secondaryKey, changed); err != nil {
		t.Fatal(err)
	}
	if changed.Spec.Template.Annotations[configAssetsPublicationAnnotation] == oldPublication {
		t.Fatal("destination change did not change publication annotation")
	}
	r.FrontendEnvironment.Spec.PushCacheTargets = nil
	r.pushCacheTargets, r.pushCacheTargetErr = r.resolvePushCacheTargets()
	for range 2 {
		if _, err := r.reconcileConfigAssetsJob(); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Client.Get(r.Ctx, secondaryKey, &batchv1.Job{}); !k8serr.IsNotFound(err) {
		t.Fatalf("removed destination job remains: %v", err)
	}
	if err := r.Client.Get(r.Ctx, secondaryKey, &v1.ConfigMap{}); !k8serr.IsNotFound(err) {
		t.Fatalf("removed destination snapshot remains: %v", err)
	}
	removed := configAssetsJob(t, r)
	if removed.ResourceVersion != primary.ResourceVersion {
		t.Fatal("target removal must not replace primary publication")
	}
}

func TestConfigPrimaryProgressesDespiteTargetFailures(t *testing.T) {
	r := configAssetsReconciliation(t)
	r.FrontendEnvironment.Spec.PushCacheTargets = []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: "missing", Namespace: "operator"}}}
	r.pushCacheTargets, r.pushCacheTargetErr = r.resolvePushCacheTargets()
	if _, err := r.reconcileConfigAssetsJob(); err != nil || r.pushCacheTargetErr == nil {
		t.Fatalf("missing target stored once, primary error: %v", err)
	}
	primary := &batchv1.Job{}
	key := types.NamespacedName{Name: r.generateConfigAssetsJobName(), Namespace: r.Frontend.Namespace}
	if err := r.Client.Get(r.Ctx, key, primary); err != nil {
		t.Fatalf("primary was not published: %v", err)
	}
	setConfigAssetsJobStatus(t, r, primary, batchv1.JobComplete)
	r.configAssets["fed-modules.json"] = `{"changed":{}}`
	if _, err := r.reconcileConfigAssetsJob(); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, key, &batchv1.Job{}); !k8serr.IsNotFound(err) {
		t.Fatalf("stale primary must be replaced: %v", err)
	}
	replacement := &batchv1.Job{}
	for range 4 {
		if _, err := r.reconcileConfigAssetsJob(); err != nil {
			t.Fatal(err)
		}
		if err := r.Client.Get(r.Ctx, key, replacement); err == nil {
			break
		}
	}
	if replacement.Name == "" {
		t.Fatal("primary replacement was not created")
	}
	if primary.Spec.Template.Annotations[configAssetsHashAnnotation] == replacement.Spec.Template.Annotations[configAssetsHashAnnotation] {
		t.Fatal("primary content did not refresh")
	}

	secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "operator"}, Data: map[string][]byte{
		"aws_access_key_id": []byte("access"), "aws_secret_access_key": []byte("secret"), "aws_region": []byte("region"), "bucket": []byte("bucket"), "endpoint": []byte("s3.example.test"),
	}}
	if err := r.Client.Create(r.Ctx, secret); err != nil {
		t.Fatal(err)
	}
	r.pushCacheTargets, r.pushCacheTargetErr = r.resolvePushCacheTargets()
	if _, err := r.reconcileConfigAssetsJob(); err != nil {
		t.Fatal(err)
	}
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	secondaryJob := &batchv1.Job{}
	secondaryKey := types.NamespacedName{Name: r.configAssetsDestinationJobName(&targets[0]), Namespace: key.Namespace}
	if err := r.Client.Get(r.Ctx, secondaryKey, secondaryJob); err != nil {
		t.Fatal(err)
	}
	setConfigAssetsJobStatus(t, r, secondaryJob, batchv1.JobFailed)
	setConfigAssetsJobStatus(t, r, replacement, batchv1.JobComplete)
	if _, err := r.reconcileConfigAssetsJob(); err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("secondary failure must be reported: %v", err)
	}
	unchanged := &batchv1.Job{}
	if err := r.Client.Get(r.Ctx, key, unchanged); err != nil || unchanged.ResourceVersion != replacement.ResourceVersion {
		t.Fatalf("secondary failure disrupted primary: %v", err)
	}
}

func pushCacheTargetSource(name string) *v1.Secret {
	return &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "operator"}, Data: map[string][]byte{
		"aws_access_key_id": []byte("access"), "aws_secret_access_key": []byte("secret"), "aws_region": []byte("region"), "bucket": []byte("bucket"), "endpoint": []byte("s3.example.test"),
	}}
}

func pushCacheTargetFixture(t *testing.T) (*FrontendReconciliation, *v1.Secret) {
	t.Helper()
	r := configAssetsReconciliation(t)
	r.Frontend = &crd.Frontend{TypeMeta: metav1.TypeMeta{APIVersion: crd.GroupVersion.String(), Kind: "Frontend"}, ObjectMeta: metav1.ObjectMeta{Name: "inventory", Namespace: "apps", UID: "frontend-uid"}, Spec: crd.FrontendSpec{EnvName: "stage", Image: "image:v1", Frontend: crd.FrontendInfo{Paths: []string{"/inventory"}}}}
	r.FrontendEnvironment = &crd.FrontendEnvironment{TypeMeta: metav1.TypeMeta{APIVersion: crd.GroupVersion.String(), Kind: "FrontendEnvironment"}, ObjectMeta: metav1.ObjectMeta{Name: "stage", UID: "env-uid"}, Spec: crd.FrontendEnvironmentSpec{SSO: "https://sso.example.test", EnablePushCache: true, ValpopImage: "valpop:v1", PushCacheTargets: []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: "source", Namespace: "operator"}}}}}
	source := pushCacheTargetSource("source")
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

func runPushCacheReconciliation(t *testing.T, r *FrontendReconciliation) {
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
	r, first := pushCacheTargetFixture(t)
	second := pushCacheTargetSource("second")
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
	r, _ := pushCacheTargetFixture(t)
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
	r, _ := pushCacheTargetFixture(t)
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
	second := pushCacheTargetSource("second")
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
	r, source := pushCacheTargetFixture(t)
	runPushCacheReconciliation(t, r)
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
	r, _ := pushCacheTargetFixture(t)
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

func TestMissingTargetPrunesDisabledDeployments(t *testing.T) {
	r, source := pushCacheTargetFixture(t)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(r.Frontend)}
	if _, err := r.FRE.Reconcile(r.Ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Delete(r.Ctx, source); err != nil {
		t.Fatal(err)
	}
	env := &crd.FrontendEnvironment{}
	if err := r.Client.Get(r.Ctx, client.ObjectKey{Name: "stage"}, env); err != nil {
		t.Fatal(err)
	}
	env.Spec.DisableContainerDeployments = true
	if err := r.Client.Update(r.Ctx, env); err != nil {
		t.Fatal(err)
	}
	if _, err := r.FRE.Reconcile(r.Ctx, request); err == nil {
		t.Fatal("expected target error")
	}
	key := types.NamespacedName{Name: "inventory-frontend", Namespace: "apps"}
	if err := r.Client.Get(r.Ctx, key, &apps.Deployment{}); !k8serr.IsNotFound(err) {
		t.Fatalf("deployment not pruned: %v", err)
	}
	if err := r.Client.Get(r.Ctx, key, &v1.Service{}); !k8serr.IsNotFound(err) {
		t.Fatalf("service not pruned: %v", err)
	}
}

func TestMissingTargetKeepsCurrentCompletedJob(t *testing.T) {
	r, source := pushCacheTargetFixture(t)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(r.Frontend)}
	if _, err := r.FRE.Reconcile(r.Ctx, request); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Name: "inventory-frontend-pushcache", Namespace: "apps"}
	job := &batchv1.Job{}
	if err := r.Client.Get(r.Ctx, key, job); err != nil {
		t.Fatal(err)
	}
	setConfigAssetsJobStatus(t, r, job, batchv1.JobComplete)
	if err := r.Client.Get(r.Ctx, key, job); err != nil {
		t.Fatal(err)
	}
	version := job.ResourceVersion
	if err := r.Client.Delete(r.Ctx, source); err != nil {
		t.Fatal(err)
	}
	if _, err := r.FRE.Reconcile(r.Ctx, request); err == nil {
		t.Fatal("expected target error")
	}
	if err := r.Client.Get(r.Ctx, key, job); err != nil || job.ResourceVersion != version || len(job.Spec.Template.Spec.Containers) != 2 {
		t.Fatalf("current job changed: %v", err)
	}
}

func TestPushCacheMirrorEnvironmentReassignment(t *testing.T) {
	for _, peer := range []bool{false, true} {
		t.Run(fmt.Sprintf("peer=%v", peer), func(t *testing.T) {
			r, _ := pushCacheTargetFixture(t)
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(r.Frontend)}
			if _, err := r.FRE.Reconcile(r.Ctx, request); err != nil {
				t.Fatal(err)
			}
			oldKey := types.NamespacedName{Name: pushCacheMirrorName("stage"), Namespace: "apps"}
			if err := r.Client.Get(r.Ctx, oldKey, &v1.Secret{}); err != nil {
				t.Fatal(err)
			}
			jobKey := types.NamespacedName{Name: "inventory-frontend-pushcache", Namespace: "apps"}
			job := &batchv1.Job{}
			if err := r.Client.Get(r.Ctx, jobKey, job); err != nil {
				t.Fatal(err)
			}
			if len(job.Spec.Template.Spec.Containers) != 2 || len(job.Spec.Template.Spec.Containers[1].Env) != 2 {
				t.Fatal("initial job must have target container and credential references")
			}
			if got := job.Spec.Template.Spec.Containers[1].Env[0].ValueFrom.SecretKeyRef.Name; got != oldKey.Name {
				t.Fatalf("initial target mirror = %q, want %q", got, oldKey.Name)
			}
			setConfigAssetsJobStatus(t, r, job, batchv1.JobComplete)
			env := r.FrontendEnvironment.DeepCopy()
			env.Name = "other"
			env.UID = "other-uid"
			env.ResourceVersion = ""
			if err := r.Client.Create(r.Ctx, env); err != nil {
				t.Fatal(err)
			}
			if peer {
				f := r.Frontend.DeepCopy()
				f.Name = "peer"
				f.UID = "peer-uid"
				f.ResourceVersion = ""
				if err := r.Client.Create(r.Ctx, f); err != nil {
					t.Fatal(err)
				}
			}
			foreign := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pushcache-targets-x", Namespace: "apps"}}
			if err := r.Client.Create(r.Ctx, foreign); err != nil {
				t.Fatal(err)
			}
			frontend := &crd.Frontend{}
			if err := r.Client.Get(r.Ctx, request.NamespacedName, frontend); err != nil {
				t.Fatal(err)
			}
			frontend.Spec.EnvName = "other"
			if err := r.Client.Update(r.Ctx, frontend); err != nil {
				t.Fatal(err)
			}
			if _, err := r.FRE.Reconcile(r.Ctx, request); err != nil {
				t.Fatal(err)
			}
			if err := r.Client.Get(r.Ctx, types.NamespacedName{Name: pushCacheMirrorName("other"), Namespace: "apps"}, &v1.Secret{}); err != nil {
				t.Fatalf("new mirror missing: %v", err)
			}
			job = &batchv1.Job{}
			if err := r.Client.Get(r.Ctx, jobKey, job); err != nil {
				t.Fatalf("replacement job missing: %v", err)
			}
			if len(job.Spec.Template.Spec.Containers) != 2 || len(job.Spec.Template.Spec.Containers[1].Env) != 2 {
				t.Fatal("replacement job must have target container and credential references")
			}
			for _, env := range job.Spec.Template.Spec.Containers[1].Env {
				if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil || env.ValueFrom.SecretKeyRef.Name != pushCacheMirrorName("other") {
					t.Fatalf("replacement target credential %s uses wrong mirror: %+v", env.Name, env.ValueFrom)
				}
			}
			err := r.Client.Get(r.Ctx, oldKey, &v1.Secret{})
			if peer && err != nil || !peer && !k8serr.IsNotFound(err) {
				t.Fatalf("old mirror peer=%v: %v", peer, err)
			}
			if err := r.Client.Get(r.Ctx, client.ObjectKeyFromObject(foreign), &v1.Secret{}); err != nil {
				t.Fatalf("foreign mirror deleted: %v", err)
			}
		})
	}
}

func TestPushCacheMirrorDeleteUsesObservedUID(t *testing.T) {
	r, _ := pushCacheTargetFixture(t)
	if _, err := r.resolvePushCacheTargets(); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Name: pushCacheMirrorName(r.FrontendEnvironment.Name), Namespace: r.Frontend.Namespace}
	mirror := &v1.Secret{}
	if err := r.Client.Get(r.Ctx, key, mirror); err != nil {
		t.Fatal(err)
	}
	mirror.UID = "observed-uid"
	if err := r.Client.Update(r.Ctx, mirror); err != nil {
		t.Fatal(err)
	}
	observed := false
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if client.ObjectKeyFromObject(obj) == key {
			preconditions := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
			if preconditions == nil || preconditions.UID == nil || *preconditions.UID != mirror.UID {
				t.Fatal("missing observed UID precondition")
			}
			observed = true
		}
		return c.Delete(ctx, obj, opts...)
	}})
	if err := r.deletePushCacheMirror(); err != nil || !observed {
		t.Fatalf("delete: observed=%v err=%v", observed, err)
	}
}
