package controllers

import (
	"context"
	"strings"
	"testing"

	crd "github.com/RedHatInsights/frontend-operator/api/v1alpha1"
	"github.com/go-logr/logr"
	apps "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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
	environment := &crd.FrontendEnvironment{ObjectMeta: metav1.ObjectMeta{Name: "stage"}, Spec: crd.FrontendEnvironmentSpec{ValpopImage: "valpop:v1", PushCacheTargets: []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: source.Name, Namespace: source.Namespace}}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(source, frontend, environment).Build()
	r := &FrontendReconciliation{Client: c, Ctx: context.Background(), Frontend: frontend, FrontendEnvironment: environment}
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Bucket != "secondary" || targets[0].Hostname != "s3.example.test" || targets[0].Port != "9443" || !targets[0].Secure {
		t.Fatalf("unexpected targets: %+v", targets)
	}
	local := &v1.Secret{}
	if err := c.Get(r.Ctx, types.NamespacedName{Name: targets[0].LocalSecret, Namespace: "apps"}, local); err != nil {
		t.Fatal(err)
	}
	if string(local.Data["aws_secret_access_key"]) != "target-secret" || len(local.Data) != 2 {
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
	if len(container.Command) != 1 || container.Command[0] != "valpop" || !strings.Contains(args, "--bucket secondary") || !strings.Contains(args, "--hostname s3.example.test") || !strings.Contains(args, "--port 9443") || !strings.Contains(args, "--secure=true") || strings.Contains(args, "target-secret") || container.Env[1].ValueFrom.SecretKeyRef.Name != local.Name {
		t.Fatal("incorrect target Job configuration")
	}
	store, err := getObjectStoreConfig(r.Ctx, c, "apps")
	if err != nil {
		t.Fatal(err)
	}
	configJob := r.buildConfigAssetsJob(types.NamespacedName{Name: "config", Namespace: "apps"}, []string{"snapshot"}, "hash", "publication", store)
	if len(configJob.Spec.Template.Spec.Containers) != 1 || !strings.Contains(strings.Join(configJob.Spec.Template.Spec.Containers[0].Args, " "), "--bucket secondary") {
		t.Fatal("config assets must upload to the additional target")
	}
	secondaryConfig := configJob.Spec.Template.Spec.Containers[0]
	if len(secondaryConfig.Command) != 1 || secondaryConfig.Command[0] != "valpop" {
		t.Fatal("additional config uploader must invoke valpop directly")
	}
	r.pushCacheTargets = nil
	primaryConfigJob := r.buildConfigAssetsJob(types.NamespacedName{Name: "config", Namespace: "apps"}, []string{"snapshot"}, "hash", "publication", store)
	if len(primaryConfigJob.Spec.Template.Spec.Containers) != 1 || !configAssetsJobIsStale(configJob, primaryConfigJob) {
		t.Fatal("unconfigured environments must retain a single unchanged uploader")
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
	if err := c.Get(r.Ctx, types.NamespacedName{Name: local.Name, Namespace: "apps"}, local); err != nil || string(local.Data["aws_secret_access_key"]) != "rotated" {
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
			r := &FrontendReconciliation{Client: c, Ctx: context.Background(), Frontend: &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Namespace: "apps"}}, FrontendEnvironment: &crd.FrontendEnvironment{Spec: crd.FrontendEnvironmentSpec{PushCacheTargets: []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: "source", Namespace: "operator"}}}}}}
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
	r := &FrontendReconciliation{Client: c, APIReader: c, Ctx: context.Background(), Frontend: &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Namespace: "apps"}}, FrontendEnvironment: &crd.FrontendEnvironment{Spec: crd.FrontendEnvironmentSpec{PushCacheTargets: []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: "source", Namespace: "operator"}}}}}}
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	local := &v1.Secret{}
	key := types.NamespacedName{Name: targets[0].LocalSecret, Namespace: "apps"}
	if err := c.Get(r.Ctx, key, local); err != nil {
		t.Fatal(err)
	}
	local.Data["aws_access_key_id"] = []byte("old")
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
	if err := c.Get(r.Ctx, key, local); err != nil || string(local.Data["aws_access_key_id"]) != "new" {
		t.Fatalf("mirror not refreshed: %v", err)
	}
}

func TestMissingTargetDoesNotBlockDeploymentUpdate(t *testing.T) {
	setObjectStoreTestEnv(t, map[string]string{
		"PUSHCACHE_AWS_ACCESS_KEY_ID": "access", "PUSHCACHE_AWS_SECRET_ACCESS_KEY": "secret",
		"PUSHCACHE_AWS_BUCKET_NAME": "primary", "PUSHCACHE_AWS_REGION": "us-east-1",
		"PUSHCACHE_AWS_ENDPOINT": "s3.example.test", "PUSHCACHE_AWS_PORT": "443", "PUSHCACHE_AWS_SECRET_NAME": "",
	})
	frontend := &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Name: "inventory", Namespace: "apps", UID: "frontend-uid"}, Spec: crd.FrontendSpec{EnvName: "stage", Image: "image:v1", Frontend: crd.FrontendInfo{Paths: []string{"/inventory"}}}}
	environment := &crd.FrontendEnvironment{ObjectMeta: metav1.ObjectMeta{Name: "stage", UID: "env-uid"}, Spec: crd.FrontendEnvironmentSpec{SSO: "https://sso.example.test", EnablePushCache: true, ValpopImage: "valpop:v1", PushCacheTargets: []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: "missing", Namespace: "operator"}}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&crd.Frontend{}).WithObjects(frontend, environment).
		WithIndex(&crd.Frontend{}, "spec.envName", func(o client.Object) []string { return []string{o.(*crd.Frontend).Spec.EnvName} }).
		WithIndex(&crd.Bundle{}, "spec.envName", func(o client.Object) []string { return []string{o.(*crd.Bundle).Spec.EnvName} }).Build()
	r := &FrontendReconciler{Client: c, APIReader: c, Scheme: scheme}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(frontend)}
	if _, err := r.Reconcile(context.Background(), request); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected target error, got %v", err)
	}
	deployment := &apps.Deployment{}
	key := types.NamespacedName{Name: "inventory-frontend", Namespace: "apps"}
	if err := c.Get(context.Background(), key, deployment); err != nil {
		t.Fatalf("deployment not applied: %v", err)
	}
	previousJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "inventory-frontend-pushcache", Namespace: "apps", Labels: map[string]string{"frontend": frontend.Name}, OwnerReferences: []metav1.OwnerReference{{APIVersion: crd.GroupVersion.String(), Kind: "Frontend", Name: frontend.Name, UID: frontend.UID}}}}
	if err := c.Create(context.Background(), previousJob); err != nil {
		t.Fatal(err)
	}
	frontend = &crd.Frontend{}
	if err := c.Get(context.Background(), request.NamespacedName, frontend); err != nil {
		t.Fatal(err)
	}
	frontend.Spec.Image = "image:v2"
	if err := c.Update(context.Background(), frontend); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), request); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected target error, got %v", err)
	}
	if err := c.Get(context.Background(), key, deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Template.Spec.Containers[0].Image != "image:v2" {
		t.Fatalf("deployment not updated: %s", deployment.Spec.Template.Spec.Containers[0].Image)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(previousJob), &batchv1.Job{}); err != nil {
		t.Fatalf("existing upload job must not be pruned: %v", err)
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
	if _, err := r.manageExistingJob(job.Name, "checksum"); err == nil {
		t.Fatal("replacement must requeue until foreground deletion completes")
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
	if _, err := r.manageExistingJob(job.Name, "checksum"); err == nil {
		t.Fatal("target removal must replace the Job")
	}
}

func TestPushCacheJobReplacementPropagation(t *testing.T) {
	for _, tc := range []struct {
		name          string
		targetChanged bool
		policy        metav1.DeletionPropagation
	}{
		{"target change", true, metav1.DeletePropagationForeground},
		{"stale image", false, metav1.DeletePropagationBackground},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "apps"}}
			base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(job).Build()
			deletes := 0
			c := interceptor.NewClient(base, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deletes++
				policy := (&client.DeleteOptions{}).ApplyOptions(opts).PropagationPolicy
				if policy == nil || *policy != tc.policy {
					t.Fatalf("unexpected propagation: %v", policy)
				}
				return c.Delete(ctx, obj, opts...)
			}})
			r := &FrontendReconciliation{Client: c, Ctx: context.Background(), Frontend: &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Namespace: "apps"}, Spec: crd.FrontendSpec{Image: "current"}}, FrontendEnvironment: &crd.FrontendEnvironment{}}
			if tc.targetChanged {
				r.pushCacheTargets = []pushCacheTarget{{Bucket: "new"}}
			}
			skip, err := r.manageExistingJob(job.Name, "checksum")
			if skip || (err != nil) != tc.targetChanged || deletes != 1 {
				t.Fatalf("skip=%v err=%v deletes=%d", skip, err, deletes)
			}
		})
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
	if _, err := r.reconcileConfigAssetsJob(); err != nil {
		t.Fatal(err)
	}
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	secondary := *r
	secondary.pushCacheTargets = targets
	additional := &batchv1.Job{}
	secondaryKey := types.NamespacedName{Name: secondary.configAssetsDestinationJobName(), Namespace: primary.Namespace}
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
	result, err := r.reconcileConfigAssetsJob()
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("completed upload should survive credential rotation: %v %v", result, err)
	}
	r.FrontendEnvironment.Spec.PushCacheTargets = nil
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
	if _, err := r.reconcileConfigAssetsJob(); err == nil {
		t.Fatal("missing target must be reported")
	}
	primary := &batchv1.Job{}
	key := types.NamespacedName{Name: r.generateConfigAssetsJobName(), Namespace: r.Frontend.Namespace}
	if err := r.Client.Get(r.Ctx, key, primary); err != nil {
		t.Fatalf("primary was not published: %v", err)
	}
	setConfigAssetsJobStatus(t, r, primary, batchv1.JobComplete)
	r.configAssets["fed-modules.json"] = `{"changed":{}}`
	if _, err := r.reconcileConfigAssetsJob(); err == nil {
		t.Fatal("missing target must still be reported")
	}
	if err := r.Client.Get(r.Ctx, key, &batchv1.Job{}); !k8serr.IsNotFound(err) {
		t.Fatalf("stale primary must be replaced: %v", err)
	}
	replacement := &batchv1.Job{}
	for range 4 {
		if _, err := r.reconcileConfigAssetsJob(); err == nil {
			t.Fatal("missing target must still be reported")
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
	if _, err := r.reconcileConfigAssetsJob(); err != nil {
		t.Fatal(err)
	}
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	secondary := *r
	secondary.pushCacheTargets = targets
	secondaryJob := &batchv1.Job{}
	secondaryKey := types.NamespacedName{Name: secondary.configAssetsDestinationJobName(), Namespace: key.Namespace}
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

func TestPushCacheMirrorLifecycleSharedAndInUse(t *testing.T) {
	r := configAssetsReconciliation(t)
	ref := crd.PushCacheSecretRef{Name: "shared", Namespace: "operator"}
	r.FrontendEnvironment.Spec.PushCacheTargets = []crd.PushCacheTarget{{SecretRef: ref}}
	other := r.FrontendEnvironment.DeepCopy()
	other.Name, other.UID = "other", "other-uid"
	for _, env := range []*crd.FrontendEnvironment{r.FrontendEnvironment, other} {
		if err := r.Client.Create(r.Ctx, env.DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
	peer := &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Name: "peer", Namespace: r.Frontend.Namespace}, Spec: crd.FrontendSpec{EnvName: other.Name}}
	if err := r.Client.Create(r.Ctx, peer); err != nil {
		t.Fatal(err)
	}
	source := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: ref.Namespace}, Data: map[string][]byte{
		"aws_access_key_id": []byte("access"), "aws_secret_access_key": []byte("secret"), "aws_region": []byte("region"), "bucket": []byte("bucket"), "endpoint": []byte("s3.example.test"),
	}}
	if err := r.Client.Create(r.Ctx, source); err != nil {
		t.Fatal(err)
	}
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Name: targets[0].LocalSecret, Namespace: r.Frontend.Namespace}
	mirror := &v1.Secret{}
	if err := r.Client.Get(r.Ctx, key, mirror); err != nil {
		t.Fatal(err)
	}
	if mirror.Labels[pushCacheMirrorLabel] != "true" || len(mirror.OwnerReferences) != 2 || mirror.OwnerReferences[0].Controller != nil {
		t.Fatalf("shared mirror ownership incorrect: %+v", mirror.OwnerReferences)
	}
	r.FrontendEnvironment.Spec.PushCacheTargets = nil
	if _, err := r.cleanupPushCacheMirrors(); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, key, mirror); err != nil || len(mirror.OwnerReferences) != 1 || mirror.OwnerReferences[0].Name != other.Name {
		t.Fatalf("remaining environment must retain mirror: %v", err)
	}
	if err := r.Client.Get(r.Ctx, client.ObjectKeyFromObject(other), other); err != nil {
		t.Fatal(err)
	}
	other.Spec.PushCacheTargets = nil
	if err := r.Client.Update(r.Ctx, other); err != nil {
		t.Fatal(err)
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "old-upload", Namespace: key.Namespace}, Spec: batchv1.JobSpec{Template: v1.PodTemplateSpec{Spec: v1.PodSpec{Containers: []v1.Container{{Name: "upload", Env: targetCredentialEnvVars(key.Name)}}}}}}
	if err := r.Client.Create(r.Ctx, job); err != nil {
		t.Fatal(err)
	}
	if pending, err := r.cleanupPushCacheMirrors(); err != nil || !pending {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, key, mirror); err != nil {
		t.Fatalf("active job lost credentials: %v", err)
	}
	if err := r.Client.Delete(r.Ctx, job); err != nil {
		t.Fatal(err)
	}
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old-upload-pod", Namespace: key.Namespace}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "upload", Env: targetCredentialEnvVars(key.Name)}}}}
	if err := r.Client.Create(r.Ctx, pod); err != nil {
		t.Fatal(err)
	}
	if pending, err := r.cleanupPushCacheMirrors(); err != nil || !pending {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, key, mirror); err != nil {
		t.Fatalf("active pod lost credentials: %v", err)
	}
	if err := r.Client.Delete(r.Ctx, pod); err != nil {
		t.Fatal(err)
	}
	if pending, err := r.cleanupPushCacheMirrors(); err != nil || pending {
		t.Fatal(err)
	}
	if err := r.Client.Get(r.Ctx, key, mirror); !k8serr.IsNotFound(err) {
		t.Fatalf("orphan mirror not removed: %v", err)
	}
}
