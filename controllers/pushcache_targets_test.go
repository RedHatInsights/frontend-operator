package controllers

import (
	"context"
	"strings"
	"testing"

	crd "github.com/RedHatInsights/frontend-operator/api/v1alpha1"
	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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
		"aws_region": []byte("eu-west-1"), "bucket": []byte("secondary"), "endpoint": []byte("https://s3.example.test:9443"),
	}}
	frontend := &crd.Frontend{ObjectMeta: metav1.ObjectMeta{Name: "inventory", Namespace: "apps"}, Spec: crd.FrontendSpec{EnvName: "stage", Image: "frontend:v1"}}
	environment := &crd.FrontendEnvironment{ObjectMeta: metav1.ObjectMeta{Name: "stage"}, Spec: crd.FrontendEnvironmentSpec{ValpopImage: "valpop:v1", PushCacheTargets: []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: source.Name, Namespace: source.Namespace}}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(source, frontend, environment).Build()
	r := &FrontendReconciliation{Client: c, Ctx: context.Background(), Frontend: frontend, FrontendEnvironment: environment}
	targets, err := r.resolvePushCacheTargets()
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Bucket != "secondary" || targets[0].Region != "eu-west-1" || targets[0].Hostname != "s3.example.test" || targets[0].Port != "9443" || !targets[0].Secure {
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
	if !strings.Contains(args, "--bucket secondary") || !strings.Contains(args, "--hostname s3.example.test") || strings.Contains(args, "target-secret") || container.Env[1].ValueFrom.SecretKeyRef.Name != local.Name {
		t.Fatal("incorrect target Job configuration")
	}
	store, err := getObjectStoreConfig(r.Ctx, c, "apps")
	if err != nil {
		t.Fatal(err)
	}
	configJob := r.buildConfigAssetsJob(types.NamespacedName{Name: "config", Namespace: "apps"}, []string{"snapshot"}, "hash", "publication", store)
	if len(configJob.Spec.Template.Spec.Containers) != 2 || !strings.Contains(strings.Join(configJob.Spec.Template.Spec.Containers[1].Args, " "), "--bucket secondary") {
		t.Fatal("config assets must upload to the additional target")
	}
	secondaryConfig := configJob.Spec.Template.Spec.Containers[1]
	if len(secondaryConfig.Command) != 1 || secondaryConfig.Command[0] != "valpop" {
		t.Fatal("additional config uploader must invoke valpop directly")
	}
	r.pushCacheTargets = nil
	primaryConfigJob := r.buildConfigAssetsJob(types.NamespacedName{Name: "config", Namespace: "apps"}, []string{"snapshot"}, "hash", "publication", store)
	if len(primaryConfigJob.Spec.Template.Spec.Containers) != 1 || configAssetsJobIsStale(primaryConfigJob, primaryConfigJob.DeepCopy()) {
		t.Fatal("unconfigured environments must retain a single unchanged uploader")
	}
	r.pushCacheTargets = targets
	oldValue := pushCacheTargetsValue(targets)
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
		"bucket": []byte("extra-bucket"), "endpoint": []byte("https://s3.example.test"),
	}}
	if err := r.Client.Create(r.Ctx, secret); err != nil {
		t.Fatal(err)
	}
	r.FrontendEnvironment.Spec.PushCacheTargets = []crd.PushCacheTarget{{SecretRef: crd.PushCacheSecretRef{Name: secret.Name, Namespace: secret.Namespace}}}
	additional := configAssetsJob(t, r)
	if len(additional.Spec.Template.Spec.Containers) != 2 || primary.Spec.Template.Annotations[configAssetsPublicationAnnotation] == additional.Spec.Template.Annotations[configAssetsPublicationAnnotation] {
		t.Fatal("adding a target must replace the completed config upload")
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
	removed := configAssetsJob(t, r)
	if len(removed.Spec.Template.Spec.Containers) != 1 || removed.Spec.Template.Annotations[configAssetsPublicationAnnotation] != primary.Spec.Template.Annotations[configAssetsPublicationAnnotation] {
		t.Fatal("target removal must return to primary-only publication")
	}
}
