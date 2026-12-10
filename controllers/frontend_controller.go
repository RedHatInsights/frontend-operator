/*
Copyright 2021 RedHatInsights.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"errors"
	"fmt"
	"time"

	apps "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	crd "github.com/RedHatInsights/frontend-operator/api/v1alpha1"
	resCache "github.com/RedHatInsights/rhc-osdk-utils/resourceCache"
	prom "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	"github.com/RedHatInsights/rhc-osdk-utils/utils"
	"github.com/go-logr/logr"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	"github.com/prometheus/client_golang/prometheus"
)

const frontendFinalizer = "finalizer.frontend.cloud.redhat.com"

type FEKey string

func createNewScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(prom.AddToScheme(scheme))
	utilruntime.Must(crd.AddToScheme(scheme))

	return scheme
}

var scheme = createNewScheme()

var CoreDeployment = resCache.NewSingleResourceIdent("main", "deployment", &apps.Deployment{})
var CacheBustJob = resCache.NewSingleResourceIdent("main", "cachebust_job", &batchv1.Job{})
var PushCacheJob = resCache.NewSingleResourceIdent("main", "pushcache_job", &batchv1.Job{})
var CoreService = resCache.NewSingleResourceIdent("main", "service", &v1.Service{})
var CoreConfig = resCache.NewSingleResourceIdent("main", "config", &v1.ConfigMap{})
var SSOConfig = resCache.NewSingleResourceIdent("main", "sso_config", &v1.ConfigMap{})
var WebIngress = resCache.NewMultiResourceIdent("ingress", "web_ingress", &networking.Ingress{})
var MetricsServiceMonitor = resCache.NewMultiResourceIdent("main", "metrics-service-monitor", &prom.ServiceMonitor{})

type ReconciliationMetrics struct {
	appName            string
	reconcileStartTime time.Time
}

func (rm *ReconciliationMetrics) init(appName string) {
	rm.appName = appName
}

func (rm *ReconciliationMetrics) start() {
	rm.reconcileStartTime = time.Now()
}

func (rm *ReconciliationMetrics) stop() {
	elapsedTime := time.Since(rm.reconcileStartTime).Seconds()
	reconciliationTimeMetrics.With(prometheus.Labels{"app": rm.appName}).Observe(elapsedTime)
}

// FrontendReconciler reconciles a Frontend object
type FrontendReconciler struct {
	client.Client
	Log                   logr.Logger
	APIReader             client.Reader
	Scheme                *runtime.Scheme
	Recorder              record.EventRecorder
	reconciliationMetrics ReconciliationMetrics
}

//+kubebuilder:rbac:groups=cloud.redhat.com,resources=frontends,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=cloud.redhat.com,resources=frontends/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=cloud.redhat.com,resources=frontends/finalizers,verbs=update

//+kubebuilder:rbac:groups=cloud.redhat.com,resources=frontendenvironments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=cloud.redhat.com,resources=frontendenvironments/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=cloud.redhat.com,resources=frontendenvironments/finalizers,verbs=update

//+kubebuilder:rbac:groups=cloud.redhat.com,resources=bundles,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=cloud.redhat.com,resources=bundles/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=cloud.redhat.com,resources=bundles/finalizers,verbs=update

// +kubebuilder:rbac:groups="",resources=serviceaccounts;configmaps;services;secrets;persistentvolumeclaims;events;namespaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=cronjobs;jobs,verbs=get;list;create;update;watch;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=prometheuses;servicemonitors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=endpoints;pods,verbs=get;list;watch

// Reconcile manages the lifecycle of Frontend resources.
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.8.3/pkg/reconcile
func (r *FrontendReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.Log = log.FromContext(ctx)
	qualifiedName := fmt.Sprintf("%s:%s", req.Namespace, req.Name)
	log := r.Log.WithValues("frontend", qualifiedName).WithValues("id", utils.RandString(5))
	ctx = context.WithValue(ctx, FEKey("log"), &log)
	ctx = context.WithValue(ctx, FEKey("recorder"), &r.Recorder)
	frontend := crd.Frontend{}
	err := r.Client.Get(ctx, req.NamespacedName, &frontend)

	if err != nil {
		if k8serr.IsNotFound(err) {
			// Must have been deleted
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if frontend.Spec.Disabled {
		return ctrl.Result{}, fmt.Errorf("frontend is disabled")
	}

	r.reconciliationMetrics = ReconciliationMetrics{}
	r.reconciliationMetrics.init(req.Name)
	r.reconciliationMetrics.start()

	reconciliationRequestMetric.With(prometheus.Labels{"app": req.Name}).Inc()

	isAppMarkedForDeletion := frontend.GetDeletionTimestamp() != nil
	if isAppMarkedForDeletion {
		if utils.Contains(frontend.GetFinalizers(), frontendFinalizer) {
			if result, err := r.cleanupConfigAssetsForDeletedFrontend(ctx, &frontend); err != nil || result.RequeueAfter > 0 {
				return result, err
			}
			if err := r.finalizeApp(log, &frontend); err != nil {
				return ctrl.Result{}, err
			}

			controllerutil.RemoveFinalizer(&frontend, frontendFinalizer)
			err := r.Update(ctx, &frontend)
			if err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// Add finalizer for this CR
	if !utils.Contains(frontend.GetFinalizers(), frontendFinalizer) {
		if err := r.addFinalizer(log, &frontend); err != nil {
			return ctrl.Result{}, err
		}
	}

	log.Info("Reconciliation started", "app", fmt.Sprintf("%s:%s", frontend.Namespace, frontend.Name))

	fe := &crd.FrontendEnvironment{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: frontend.Spec.EnvName}, fe); err != nil {
		return ctrl.Result{Requeue: false}, err
	}

	ctx = context.WithValue(ctx, FEKey("obj"), &frontend)

	// RetryOnConflict handles 409 conflicts caused by the reconciler racing
	// against itself (Owns watch triggers, FrontendEnvironment/Bundle fan-out).
	// Each retry re-fetches resources to get the latest resourceVersion.
	var cache resCache.ObjectCache
	var configAssetsReconciliation *FrontendReconciliation
	retryErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Re-fetch Frontend and FrontendEnvironment on each retry to get the
		// latest resourceVersion, preventing stale-object 409 loops.
		if err := r.Client.Get(ctx, req.NamespacedName, &frontend); err != nil {
			return err
		}
		if err := r.Client.Get(ctx, types.NamespacedName{Name: frontend.Spec.EnvName}, fe); err != nil {
			return err
		}

		cacheConfig := resCache.NewCacheConfig(scheme, nil, nil, resCache.Options{})
		cache = resCache.NewObjectCache(ctx, r.Client, &log, cacheConfig)
		cache.AddPossibleGVKFromIdent(
			CoreDeployment,
			CoreService,
			CoreConfig,
			SSOConfig,
			WebIngress,
			MetricsServiceMonitor,
			CacheBustJob,
			PushCacheJob,
		)

		reconciliation := FrontendReconciliation{
			Log:                 log,
			Recorder:            r.Recorder,
			Cache:               cache,
			FRE:                 r,
			FrontendEnvironment: fe,
			Ctx:                 ctx,
			Frontend:            &frontend,
			Client:              r.Client,
			APIReader:           r.APIReader,
		}

		if err := reconciliation.run(); err != nil {
			return err
		}

		if err := cache.ApplyAll(); err != nil {
			return err
		}
		configAssetsReconciliation = &reconciliation
		return nil
	})

	if retryErr != nil {
		if sErr := SetFrontendConditions(ctx, r.Client, &frontend, crd.ReconciliationFailed, retryErr); sErr != nil {
			return ctrl.Result{Requeue: true}, fmt.Errorf("error setting status after reconciliation error: %w", sErr)
		}
		return ctrl.Result{Requeue: true}, retryErr
	}

	opts := []client.ListOption{
		client.MatchingLabels{"frontend": frontend.Name},
	}

	// A missing target leaves the existing upload Job out of this cache. Do not
	// prune it until target resolution succeeds, but apply unrelated resources.
	if configAssetsReconciliation.pushCacheTargetErr == nil {
		err = cache.Reconcile(frontend.GetUID(), opts...)
	}
	if err != nil {
		log.Info("Reconcile error", "error", err)
		if sErr := SetFrontendConditions(ctx, r.Client, &frontend, crd.ReconciliationFailed, err); sErr != nil {
			return ctrl.Result{Requeue: true}, fmt.Errorf("error setting status after reconcile delete error: %w", sErr)
		}
		return ctrl.Result{Requeue: true}, err
	}

	if _, ok := managedFrontends[frontend.GetIdent()]; !ok {
		managedFrontends[frontend.GetIdent()] = true
	}
	managedFrontendsMetric.Set(float64(len(managedFrontends)))

	// Publishing shared configuration must not prevent pruning resources that a
	// Frontend no longer needs, even when the upload is misconfigured or fails.
	configAssetsResult, configErr := configAssetsReconciliation.reconcileConfigAssetsJob()
	mirrorsPending, mirrorErr := configAssetsReconciliation.cleanupPushCacheMirrors()
	configErr = errors.Join(configErr, configAssetsReconciliation.pushCacheTargetErr, mirrorErr)
	if mirrorsPending && configAssetsResult.RequeueAfter == 0 {
		configAssetsResult.RequeueAfter = configAssetsPollInterval
	}
	if configErr != nil {
		if err := SetFrontendConditions(ctx, r.Client, &frontend, crd.ReconciliationFailed, configErr); err != nil {
			return ctrl.Result{}, fmt.Errorf("error setting status after config publication error: %w", err)
		}
		return ctrl.Result{}, configErr
	}
	log.Info("Reconciliation successful", "app", fmt.Sprintf("%s:%s", frontend.Namespace, frontend.Name))
	if err = SetFrontendConditions(ctx, r.Client, &frontend, crd.ReconciliationSuccessful, nil); err != nil {
		return ctrl.Result{Requeue: true}, nil
	}

	log.Info("Finished reconcile")
	r.reconciliationMetrics.stop()
	return configAssetsResult, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *FrontendReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.APIReader = mgr.GetAPIReader()

	cache := mgr.GetCache()

	if err := cache.IndexField(
		context.TODO(), &crd.Frontend{}, "spec.envName", func(o client.Object) []string {
			return []string{o.(*crd.Frontend).Spec.EnvName}
		}); err != nil {
		return err
	}

	if err := cache.IndexField(
		context.TODO(), &crd.Bundle{}, "spec.envName", func(o client.Object) []string {
			return []string{o.(*crd.Bundle).Spec.EnvName}
		}); err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&crd.Frontend{}, builder.WithPredicates(defaultPredicate(r.Log, "frontend"))).
		// Refresh shared configuration after the deleted Frontend leaves the cache.
		// Status updates must not fan out to peers and trigger a reconcile loop.
		Watches(
			&crd.Frontend{},
			handler.EnqueueRequestsFromMapFunc(r.frontendsToEnqueueUponFrontendDeletion()),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc:  func(event.CreateEvent) bool { return false },
				UpdateFunc:  func(event.UpdateEvent) bool { return false },
				DeleteFunc:  func(event.DeleteEvent) bool { return true },
				GenericFunc: func(event.GenericEvent) bool { return false },
			}),
		).
		Watches(
			&crd.Bundle{},
			handler.EnqueueRequestsFromMapFunc(r.appsToEnqueueUponBundleUpdate()),
		).
		Watches(
			&crd.FrontendEnvironment{},
			handler.EnqueueRequestsFromMapFunc(r.appsToEnqueueUponFrontendEnvironmentUpdate()),
		).
		Watches(
			&v1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.frontendsToEnqueueUponObjectStoreSecretUpdate()),
		).
		// GenerationChangedPredicate filters out status-only updates (e.g. pod
		// readiness) that don't change metadata.generation, preventing unnecessary
		// reconciliations and 409 conflicts (RHCLOUD-46492).
		Owns(&apps.Deployment{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&networking.Ingress{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&prom.ServiceMonitor{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// Watch Jobs (cachebust/pushcache) so a completed deletion re-enqueues the
		// Frontend and recreates them, e.g. after a disable->enable toggle. Delete
		// events pass GenerationChangedPredicate.
		Owns(&batchv1.Job{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

func logMessage(logr logr.Logger, msg string, keysAndValues ...interface{}) {
	logr.Info(msg, keysAndValues...)
}

func defaultPredicate(logr logr.Logger, ctrlName string) predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			gvk, _ := utils.GetKindFromObj(scheme, e.Object)
			logMessage(logr, "Reconciliation trigger", "ctrl", ctrlName, "type", "create", "resType", gvk.Kind, "name", e.Object.GetName(), "namespace", e.Object.GetNamespace())
			return true
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			gvk, _ := utils.GetKindFromObj(scheme, e.Object)
			logMessage(logr, "Reconciliation trigger", "ctrl", ctrlName, "type", "delete", "resType", gvk.Kind, "name", e.Object.GetName(), "namespace", e.Object.GetNamespace())
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			gvk, _ := utils.GetKindFromObj(scheme, e.ObjectOld)
			logMessage(logr, "Reconciliation trigger", "ctrl", ctrlName, "type", "update", "resType", gvk.Kind, "name", e.ObjectNew.GetName(), "namespace", e.ObjectNew.GetNamespace(), "old", e.ObjectOld, "new", e.ObjectNew)
			return true
		},
		GenericFunc: func(e event.GenericEvent) bool {
			gvk, _ := utils.GetKindFromObj(scheme, e.Object)
			logMessage(logr, "Reconciliation trigger", "ctrl", ctrlName, "type", "generic", "resType", gvk.Kind, "name", e.Object.GetName(), "namespace", e.Object.GetNamespace())
			return true
		},
	}
}

func (r *FrontendReconciler) appsToEnqueueUponBundleUpdate() handler.MapFunc {
	return func(ctx context.Context, clientObject client.Object) []reconcile.Request {
		reqs := []reconcile.Request{}
		obj := types.NamespacedName{
			Name:      clientObject.GetName(),
			Namespace: clientObject.GetNamespace(),
		}

		// Get the Bundle resource

		bundle := crd.Bundle{}
		err := r.Client.Get(ctx, obj, &bundle)

		if err != nil {
			if k8serr.IsNotFound(err) {
				// Must have been deleted
				return reqs
			}
			r.Log.Error(err, "Failed to fetch Bundle")
			return nil
		}

		// Get all the ClowdApp resources

		frontendList := crd.FrontendList{}
		err = r.Client.List(ctx, &frontendList, client.MatchingFields{"spec.envName": bundle.Spec.EnvName})
		if err != nil {
			r.Log.Error(err, "Failed to List Frontends")
			return nil
		}

		// Filter based on base attribute

		for _, frontend := range frontendList.Items {
			reqs = append(reqs, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      frontend.Name,
					Namespace: frontend.Namespace,
				},
			})
		}

		return reqs
	}
}

func (r *FrontendReconciler) appsToEnqueueUponFrontendEnvironmentUpdate() handler.MapFunc {
	return func(ctx context.Context, clientObject client.Object) []reconcile.Request {
		reqs := []reconcile.Request{}
		obj := types.NamespacedName{
			Name:      clientObject.GetName(),
			Namespace: clientObject.GetNamespace(),
		}

		// Get the Bundle resource

		fe := crd.FrontendEnvironment{}
		err := r.Client.Get(ctx, obj, &fe)

		if err != nil {
			if k8serr.IsNotFound(err) {
				// Must have been deleted
				return reqs
			}
			r.Log.Error(err, "Failed to fetch Bundle")
			return nil
		}

		// Get all the ClowdApp resources

		frontendList := crd.FrontendList{}
		if err := r.Client.List(ctx, &frontendList, client.MatchingFields{"spec.envName": fe.Name}); err != nil {
			r.Log.Error(err, "Failed to List Frontends")
			return nil
		}

		// Filter based on base attribute

		for _, frontend := range frontendList.Items {
			reqs = append(reqs, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      frontend.Name,
					Namespace: frontend.Namespace,
				},
			})
		}

		return reqs
	}
}

func (r *FrontendReconciler) frontendsToEnqueueUponFrontendDeletion() handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		frontend, ok := obj.(*crd.Frontend)
		if !ok {
			return nil
		}
		// The event retains the environment name even though the object is gone.
		// Generated configuration includes peers from every namespace in the environment.
		peers := &crd.FrontendList{}
		if err := r.Client.List(ctx, peers, client.MatchingFields{"spec.envName": frontend.Spec.EnvName}); err != nil {
			r.Log.Error(err, "Failed to list Frontends after Frontend deletion")
			return nil
		}
		requests := make([]reconcile.Request, 0, len(peers.Items))
		for i := range peers.Items {
			peer := &peers.Items[i]
			if !peer.DeletionTimestamp.IsZero() {
				continue
			}
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(peer)})
		}
		return requests
	}
}

func (r *FrontendReconciler) frontendsToEnqueueUponObjectStoreSecretUpdate() handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		secret, ok := obj.(*v1.Secret)
		if !ok {
			return nil
		}
		primary := isObjectStoreCredentialSecret(secret)
		affected := map[string]bool{}
		environments := &crd.FrontendEnvironmentList{}
		if err := r.Client.List(ctx, environments); err != nil {
			r.Log.Error(err, "Failed to list FrontendEnvironments for object store Secret update")
			return nil
		}
		for _, environment := range environments.Items {
			for _, target := range environment.Spec.PushCacheTargets {
				if target.SecretRef.Name == secret.Name && target.SecretRef.Namespace == secret.Namespace {
					affected[environment.Name] = true
				}
			}
		}
		if !primary && len(affected) == 0 {
			return nil
		}

		frontends := &crd.FrontendList{}
		if err := r.Client.List(ctx, frontends); err != nil {
			r.Log.Error(err, "Failed to list Frontends for object store Secret update")
			return nil
		}

		clowderSecret := secret.Name == "env-"+secret.Namespace+"-minio"
		requests := make([]reconcile.Request, 0, len(frontends.Items))
		for i := range frontends.Items {
			frontend := &frontends.Items[i]
			primaryApplies := primary && (!clowderSecret || frontend.Namespace == secret.Namespace || frontend.Spec.EnvName == secret.Namespace)
			if !primaryApplies && !affected[frontend.Spec.EnvName] {
				continue
			}
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
				Name: frontend.Name, Namespace: frontend.Namespace,
			}})
		}
		return requests
	}
}

func (r *FrontendReconciler) finalizeApp(reqLogger logr.Logger, a *crd.Frontend) error {

	delete(managedFrontends, a.GetIdent())

	managedFrontendsMetric.Set(float64(len(managedFrontends)))
	reqLogger.Info("Successfully finalized ClowdApp")
	return nil
}

func (r *FrontendReconciler) addFinalizer(reqLogger logr.Logger, a *crd.Frontend) error {
	reqLogger.Info("Adding Finalizer for the ClowdApp")
	controllerutil.AddFinalizer(a, frontendFinalizer)

	// Update CR
	err := r.Update(context.TODO(), a)
	if err != nil {
		reqLogger.Error(err, "Failed to update ClowdApp with finalizer")
		return err
	}
	return nil
}
