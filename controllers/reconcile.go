package controllers

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	crd "github.com/RedHatInsights/frontend-operator/api/v1alpha1"
	localUtil "github.com/RedHatInsights/frontend-operator/controllers/utils"
	resCache "github.com/RedHatInsights/rhc-osdk-utils/resourceCache"
	"github.com/RedHatInsights/rhc-osdk-utils/utils"
	"github.com/go-logr/logr"

	prom "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"

	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	RoutePrefixDefault                     = "apps"
	AkamaiSecretNameDefault                = "akamai"
	PushCacheCredentialsSecretName         = "pushcache-s3-credentials"       //nolint:gosec // G101: not a credential, just the Secret resource name
	PushCacheCredentialsChecksumAnnotation = "pushcache-credentials-checksum" //nolint:gosec // G101: annotation key, not a credential
)

type FrontendReconciliation struct {
	Log                 logr.Logger
	Recorder            record.EventRecorder
	Cache               resCache.ObjectCache
	FRE                 *FrontendReconciler
	FrontendEnvironment *crd.FrontendEnvironment
	Frontend            *crd.Frontend
	Ctx                 context.Context
	Client              client.Client
	APIReader           client.Reader
	// locales.json entries, set before the base ConfigMaps are populated
	localesJSON []localeEntry
	// Generated base and locale configuration; publication selects its own files.
	configAssets       map[string]string
	pushCacheTargets   []pushCacheTarget
	pushCacheTargetErr error
}

// setupConfigMapWithLabels creates a ConfigMap with the specified name and namespace,
// applies labels, and optionally sets the recycle annotation for pod restart
func (r *FrontendReconciliation) setupConfigMapWithLabels(nn types.NamespacedName, markForRestart bool) *v1.ConfigMap {
	cfgMap := &v1.ConfigMap{}
	if markForRestart {
		if cfgMap.Annotations == nil {
			cfgMap.Annotations = map[string]string{}
		}
		// Flag to trigger pod restart if config map changes
		cfgMap.Annotations["qontract.recycle"] = "true"
	}

	labels := r.FrontendEnvironment.GetLabels()
	labler := utils.GetCustomLabeler(labels, nn, r.FrontendEnvironment)
	labler(cfgMap)

	return cfgMap
}

//go:embed templates/Caddyfile
var caddyFileTemplate string

func (r *FrontendReconciliation) run() error {
	// Retire plaintext credentials even when cache busting is disabled or no
	// configured Frontend has valid cache-bust paths.
	if err := r.retireLegacyAkamaiEdgercConfigMap(); err != nil {
		return err
	}

	configMaps, localeMessages, err := r.setupConfigMaps()
	if err != nil {
		return err
	}
	if r.FrontendEnvironment.Spec.EnablePushCache {
		base := configMaps[0].Data
		r.configAssets = make(map[string]string, len(base)+len(localeMessages))
		for locale, messages := range localeMessages {
			r.configAssets[messagesFileName(locale)] = messages
		}
		maps.Copy(r.configAssets, base)
	}

	var configHashBase []map[string]string
	var configHash string

	for _, cm := range configMaps {
		configHashBase = append(configHashBase, cm.Data)
	}

	configHash, err = createConfigmapHash(configHashBase)
	if err != nil {
		return err
	}

	var annotationHashes []map[string]string
	annotationHashes = append(annotationHashes, map[string]string{"configHash": configHash})

	if r.FrontendEnvironment.Spec.DisableContainerDeployments {
		r.Log.Info("Container deployments disabled by FrontendEnvironment",
			"frontend", r.Frontend.Name,
			"environment", r.FrontendEnvironment.Name)
	} else if r.Frontend.Spec.Image != "" {
		if err := r.createFrontendDeployment(annotationHashes); err != nil {
			return err
		}
		if err := r.createFrontendService(); err != nil {
			return err
		}
		// If cache busting is enabled for the environment, add the akamai cache bust container.
		// Skip the job entirely when there are no valid paths to purge, otherwise akamai-purge
		// would run with zero arguments (a no-op or CrashLoop) on every reconcile.
		if r.FrontendEnvironment.Spec.EnableAkamaiCacheBust && r.FrontendEnvironment.Spec.AkamaiCacheBustImage != "" && !r.Frontend.Spec.AkamaiCacheBustDisable {
			if len(createCachePurgePathList(r.Frontend, r.FrontendEnvironment, r.Log)) > 0 {
				if err := r.ensureAkamaiEdgercSecret(); err != nil {
					return err
				}
				if err := r.createOrUpdateJob(CacheBustJob, r.generateCacheBustJobName, r.populateCacheBustContainer, ""); err != nil {
					return err
				}
			}
		}
		// If push cache is enabled for the environment, add the push cache container
		if r.FrontendEnvironment.Spec.EnablePushCache && r.Frontend.Spec.Image != "" {
			credentialChecksum, err := r.ensurePushCacheCredentials()
			if err != nil {
				return err
			}
			r.pushCacheTargets, r.pushCacheTargetErr = r.resolvePushCacheTargets()
			if r.pushCacheTargetErr == nil {
				for _, target := range r.pushCacheTargets {
					credentialChecksum += ":" + target.Checksum
				}
				if err := r.createOrUpdateJob(PushCacheJob, r.generatePushCacheJobName, r.populatePushCacheContainer, credentialChecksum); err != nil {
					return err
				}
			}
		}
	}

	if err := r.createFrontendIngress(); err != nil {
		return err
	}

	if r.FrontendEnvironment.Spec.Monitoring != nil && !r.Frontend.Spec.ServiceMonitor.Disabled && !r.FrontendEnvironment.Spec.Monitoring.Disabled && !r.FrontendEnvironment.Spec.DisableContainerDeployments {
		if err := r.createServiceMonitor(); err != nil {
			return err
		}
	}
	return nil
}

func populateContainerVolumeMounts(frontendEnvironment *crd.FrontendEnvironment, frontend *crd.Frontend) []v1.VolumeMount {

	volumeMounts := []v1.VolumeMount{}

	if frontendEnvironment.Spec.GenerateNavJSON {
		// If we are generating all of the JSON config (nav and fed-modules)
		// then we just need to mount the while configmap over the whole chrome directory
		volumeMounts = append(volumeMounts, v1.VolumeMount{
			Name:      "config",
			MountPath: "/opt/app-root/src/build/chrome",
		})
	}

	// We always want to mount the config map under the operator-generated directory
	// This will allow chrome to incorperate the generated nav and fed-modules.json
	// at run time. This means chrome can merge the config in mixed environments

	volumeMounts = append(volumeMounts, v1.VolumeMount{
		Name:      "config",
		MountPath: "/opt/app-root/src/build/stable/operator-generated",
	})

	if frontendEnvironment.Spec.OverwriteCaddyConfig && frontend.Name != "chrome" {
		volumeMounts = append(volumeMounts, v1.VolumeMount{
			Name:      "caddy",
			MountPath: "/opt/app-root/src/Caddyfile",
			SubPath:   "Caddyfile",
		})
	}

	// We generate SSL cert mounts conditionally
	if frontendEnvironment.Spec.SSL {
		volumeMounts = append(volumeMounts, v1.VolumeMount{
			Name:      "certs",
			MountPath: "/opt/certs",
		})
	}

	volumeMounts = append(volumeMounts, v1.VolumeMount{
		Name:      "config-chrome",
		MountPath: "/srv/dist/operator-generated/fed-modules.json",
		SubPath:   "fed-modules.json",
	})

	return volumeMounts
}

// GetResourceRequirements handles defaults and conditional overrides
func GetResourceRequirements(frontendEnvironment *crd.FrontendEnvironment) (resource.Quantity, resource.Quantity, resource.Quantity, resource.Quantity) {
	// Default values
	cpuRequests := resource.MustParse("30m")
	memoryRequests := resource.MustParse("50Mi")
	cpuLimit := resource.MustParse("40m")
	memoryLimit := resource.MustParse("100Mi")

	// Handle Requests
	if frontendEnvironment.Spec.Requests != nil {
		if cpu, ok := frontendEnvironment.Spec.Requests[v1.ResourceCPU]; ok {
			cpuRequests = cpu
		}
		if memory, ok := frontendEnvironment.Spec.Requests[v1.ResourceMemory]; ok {
			memoryRequests = memory
		}
	}

	// Handle Limits
	if frontendEnvironment.Spec.Limits != nil {
		if cpu, ok := frontendEnvironment.Spec.Limits[v1.ResourceCPU]; ok {
			cpuLimit = cpu
		}
		if memory, ok := frontendEnvironment.Spec.Limits[v1.ResourceMemory]; ok {
			memoryLimit = memory
		}
	}

	return cpuRequests, memoryRequests, cpuLimit, memoryLimit
}

func populateContainer(d *apps.Deployment, frontend *crd.Frontend, frontendEnvironment *crd.FrontendEnvironment) {
	// Get the resource requirements
	cpuRequests, memoryRequests, cpuLimit, memoryLimit := GetResourceRequirements(frontendEnvironment)

	// set the URI Scheme for the probe
	probeScheme := v1.URISchemeHTTP
	if frontendEnvironment.Spec.SSL {
		probeScheme = v1.URISchemeHTTPS
	}

	d.SetOwnerReferences([]metav1.OwnerReference{frontend.MakeOwnerReference()})

	// Modify the object to set the things we care about
	d.Spec.Template.Spec.Containers = []v1.Container{{
		Name:  "fe-image",
		Image: frontend.Spec.Image,
		Ports: []v1.ContainerPort{
			{
				Name:          "web",
				ContainerPort: 80,
				Protocol:      "TCP",
			},
			{
				Name:          "metrics",
				ContainerPort: 9000,
				Protocol:      "TCP",
			},
		},
		VolumeMounts: populateContainerVolumeMounts(frontendEnvironment, frontend),
		Resources: v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceCPU:    cpuRequests,
				v1.ResourceMemory: memoryRequests,
			},
			Limits: v1.ResourceList{
				v1.ResourceCPU:    cpuLimit,
				v1.ResourceMemory: memoryLimit,
			},
		},
		LivenessProbe: &v1.Probe{
			ProbeHandler: v1.ProbeHandler{
				HTTPGet: &v1.HTTPGetAction{
					Path:   "/",
					Port:   intstr.FromInt(8000),
					Scheme: probeScheme,
				},
			},
			InitialDelaySeconds: 10,
			PeriodSeconds:       60,
			FailureThreshold:    3,
		},
		ReadinessProbe: &v1.Probe{
			ProbeHandler: v1.ProbeHandler{
				HTTPGet: &v1.HTTPGetAction{
					Path:   "/",
					Port:   intstr.FromInt(8000),
					Scheme: probeScheme,
				},
			},
			InitialDelaySeconds: 10,
		},
	}}
}

func getAkamaiSecretName(frontendEnvironment *crd.FrontendEnvironment) string {
	if frontendEnvironment.Spec.AkamaiSecretName == "" {
		return AkamaiSecretNameDefault
	}
	return frontendEnvironment.Spec.AkamaiSecretName
}

// getAkamaiSecret gets the akamai secret from the cluster
func getAkamaiSecret(ctx context.Context, client client.Client, frontend *crd.Frontend, secretName string) (*v1.Secret, error) {
	secret := &v1.Secret{}
	if err := client.Get(ctx, types.NamespacedName{Name: secretName, Namespace: frontend.Namespace}, secret); err != nil {
		return nil, err
	}
	return secret, nil
}

// constructAkamaiEdgercFileFromSecret constructs the akamai edgerc file from the secret
func makeAkamaiEdgercFileFromSecret(secret *v1.Secret) string {
	edgercFile := "[default]\n"
	edgercFile += fmt.Sprintf("host = %s\n", secret.Data["host"])
	edgercFile += fmt.Sprintf("access_token = %s\n", secret.Data["access_token"])
	edgercFile += fmt.Sprintf("client_token = %s\n", secret.Data["client_token"])
	edgercFile += fmt.Sprintf("client_secret = %s\n", secret.Data["client_secret"])
	edgercFile += "[ccu]\n"
	edgercFile += fmt.Sprintf("host = %s\n", secret.Data["host"])
	edgercFile += fmt.Sprintf("access_token = %s\n", secret.Data["access_token"])
	edgercFile += fmt.Sprintf("client_token = %s\n", secret.Data["client_token"])
	edgercFile += fmt.Sprintf("client_secret = %s\n", secret.Data["client_secret"])
	return edgercFile
}

// cacheBustPurgeScript runs akamai-purge with paths supplied via bash "$@" (Container.Args).
const cacheBustPurgeScript = `sleep 120; exec /cli/.akamai-cli/src/cli-purge/bin/akamai-purge --edgerc /opt/app-root/edgerc delete "$@"`

// cacheBustContainerCommandArgs returns the container Command and Args used for Akamai cache bust.
// Paths are never interpolated into the shell script; they are passed as separate argv entries.
func cacheBustContainerCommandArgs(paths []string) (command []string, args []string) {
	return []string{"/bin/bash", "-c", cacheBustPurgeScript, "--"}, paths
}

func createCachePurgePathList(frontend *crd.Frontend, frontendEnvironment *crd.FrontendEnvironment, log logr.Logger) []string {
	var purgePaths []string
	loggedInvalid := map[string]struct{}{}

	// Helper function to check if a path is already in the list
	contains := func(slice []string, item string) bool {
		for _, existing := range slice {
			if existing == item {
				return true
			}
		}
		return false
	}

	// Copy into a fresh slice so appending the deprecated single URL below can
	// never mutate the FrontendEnvironment spec's backing array via aliasing.
	cacheBustUrls := append([]string(nil), frontendEnvironment.Spec.AkamaiCacheBustURLs...)

	if frontendEnvironment.Spec.AkamaiCacheBustURL != "" {
		cacheBustUrls = append(cacheBustUrls, frontendEnvironment.Spec.AkamaiCacheBustURL)
	}

	// Return early if we have no cache bust URLs of any kind to process
	if len(cacheBustUrls) == 0 {
		return purgePaths
	}

	for _, cacheBustURL := range cacheBustUrls {
		// Ensure the URL begins with https:// and has no trailing /
		purgeHost := strings.TrimSuffix(fmt.Sprintf("https://%s", strings.TrimPrefix(cacheBustURL, "https://")), "/")

		// Add default path if AkamaiCacheBustPaths is nil
		if frontend.Spec.AkamaiCacheBustPaths == nil {
			defaultPath := fmt.Sprintf("%s/apps/%s/fed-mods.json", purgeHost, frontend.Name)
			if !contains(purgePaths, defaultPath) {
				purgePaths = append(purgePaths, defaultPath)
			}
			continue
		}

		// Append paths based on AkamaiCacheBustPaths
		for _, path := range frontend.Spec.AkamaiCacheBustPaths {
			if !localUtil.IsValidCacheBustPath(path) {
				if _, seen := loggedInvalid[path]; !seen {
					log.Info("skipping invalid akamaiCacheBustPath", "path", path, "frontend", frontend.Name)
					loggedInvalid[path] = struct{}{}
				}
				continue
			}

			var fullPath string

			if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
				// Add full URL path directly
				fullPath = path
			} else {
				// Ensure each path has a leading slash but no double slashes
				if !strings.HasPrefix(path, "/") {
					path = "/" + path
				}
				fullPath = purgeHost + path
			}

			// Append the fullPath only if it doesn't already exist in purgePaths
			if !contains(purgePaths, fullPath) {
				purgePaths = append(purgePaths, fullPath)
			}
		}
	}

	return purgePaths
}

// ensureAkamaiEdgercSecret makes cache-bust credentials available in a Secret.
// The Secret belongs to the FrontendEnvironment because it is shared by every
// Frontend in that environment's namespace.
func (r *FrontendReconciliation) ensureAkamaiEdgercSecret() error {
	// Get the akamai secret
	akamaiSecretName := getAkamaiSecretName(r.FrontendEnvironment)
	secret, err := getAkamaiSecret(r.Ctx, r.Client, r.Frontend, akamaiSecretName)
	if err != nil {
		return err
	}
	// Make the akamai file from the secret
	edgercFile := makeAkamaiEdgercFileFromSecret(secret)

	edgercSecret := &v1.Secret{}
	edgercSecret.SetName("akamai-edgerc")
	edgercSecret.SetNamespace(r.Frontend.Namespace)

	nn := types.NamespacedName{
		Name:      "akamai-edgerc",
		Namespace: r.Frontend.Namespace,
	}
	labels := r.FrontendEnvironment.GetLabels()
	labler := utils.GetCustomLabeler(labels, nn, r.FrontendEnvironment)
	labler(edgercSecret)

	edgercSecret.SetOwnerReferences([]metav1.OwnerReference{r.FrontendEnvironment.MakeOwnerReference()})

	// Add the akamai edgerc file to the secret
	edgercSecret.StringData = map[string]string{
		"edgerc": edgercFile,
	}

	// Create the secret with the Client if it doesn't already exist or update the existing one
	if err := r.Client.Create(r.Ctx, edgercSecret); err != nil {
		if !k8serr.IsAlreadyExists(err) {
			return err
		}
		existing := &v1.Secret{}
		if err := r.Client.Get(r.Ctx, nn, existing); err != nil {
			return err
		}
		existing.StringData = edgercSecret.StringData
		existing.SetLabels(edgercSecret.GetLabels())
		existing.SetOwnerReferences(edgercSecret.GetOwnerReferences())
		if err := r.Client.Update(r.Ctx, existing); err != nil {
			return err
		}
	}
	return nil
}

// retireLegacyAkamaiEdgercConfigMap removes the plaintext credentials and any
// legacy Jobs that still mount them. It is independent of current cache-bust
// configuration, so disabled Frontends can complete credential retirement
// without source credentials or a replacement Secret.
func (r *FrontendReconciliation) retireLegacyAkamaiEdgercConfigMap() error {
	// The old cache-bust Job mounted this ConfigMap. Delete those Jobs with
	// foreground propagation and wait for them to disappear before removing the
	// ConfigMap, so no legacy Pod can retain a dependency on it.
	nn := types.NamespacedName{
		Name:      "akamai-edgerc",
		Namespace: r.Frontend.Namespace,
	}
	legacyCM := &v1.ConfigMap{}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if err := reader.Get(r.Ctx, nn, legacyCM); err != nil {
		if k8serr.IsNotFound(err) {
			return nil
		}
		return err
	}

	jobs := &batchv1.JobList{}
	if err := reader.List(r.Ctx, jobs, client.InNamespace(r.Frontend.Namespace)); err != nil {
		return err
	}
	legacyJobsFound := false
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if !jobReferencesConfigMap(job, legacyCM.Name) {
			continue
		}
		legacyJobsFound = true
		propagation := metav1.DeletePropagationForeground
		if err := r.Client.Delete(r.Ctx, job, &client.DeleteOptions{PropagationPolicy: &propagation}); err != nil && !k8serr.IsNotFound(err) {
			return err
		}
	}
	if legacyJobsFound {
		return fmt.Errorf("waiting for legacy cache-bust Jobs mounting ConfigMap %s to be deleted", legacyCM.Name)
	}

	// No Job can still be using the plaintext credentials. Ignore only a
	// concurrent NotFound; other API errors must retry reconciliation.
	if err := r.Client.Delete(r.Ctx, legacyCM); err != nil && !k8serr.IsNotFound(err) {
		return err
	}
	return nil
}

func jobReferencesConfigMap(job *batchv1.Job, configMapName string) bool {
	for _, volume := range job.Spec.Template.Spec.Volumes {
		if volume.ConfigMap != nil && volume.ConfigMap.Name == configMapName {
			return true
		}
	}
	return false
}

// populateCacheBustContainer adds the akamai cache bust container to the deployment.
// Credential migration is performed separately so it also runs when an existing
// Job is otherwise up to date and createOrUpdateJob skips population.
func (r *FrontendReconciliation) populateCacheBustContainer(j *batchv1.Job) error {

	akamaiVolume := v1.Volume{
		Name: "akamai-edgerc",
		VolumeSource: v1.VolumeSource{
			Secret: &v1.SecretVolumeSource{ //nolint:gosec
				SecretName: "akamai-edgerc",
			},
		},
	}

	j.Spec.Template.Spec.Volumes = []v1.Volume{akamaiVolume}

	// Get the paths to cache bust
	pathsToCacheBust := createCachePurgePathList(r.Frontend, r.FrontendEnvironment, r.Log)
	command, args := cacheBustContainerCommandArgs(pathsToCacheBust)

	// Modify the obejct to set the things we care about
	cacheBustContainer := v1.Container{
		Name:  "akamai-cache-bust",
		Image: r.FrontendEnvironment.Spec.AkamaiCacheBustImage,
		// Mount the akamai edgerc file from the secret
		VolumeMounts: []v1.VolumeMount{
			{
				Name:      "akamai-edgerc",
				MountPath: "/opt/app-root/edgerc",
				SubPath:   "edgerc",
			},
		},
		// Paths are passed as positional args via "$@" to prevent shell injection.
		Command: command,
		Args:    args,
		Resources: v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("50m"),
				v1.ResourceMemory: resource.MustParse("64Mi"),
			},
			Limits: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("100m"),
				v1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
	}
	// add the container to the spec containers
	j.Spec.Template.Spec.Containers = []v1.Container{cacheBustContainer}

	// Add the restart policy
	j.Spec.Template.Spec.RestartPolicy = v1.RestartPolicyNever

	annotations := j.Spec.Template.ObjectMeta.Annotations
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations["kube-linter.io/ignore-all"] = "we don't need no any checking"

	j.Spec.Template.ObjectMeta.SetAnnotations(annotations)

	// Add the akamai edgerc secret to the deployment

	return nil
}

// populatePushCacheContainer adds the push cache container to the deployment
func (r *FrontendReconciliation) populatePushCacheContainer(j *batchv1.Job) error {
	configMap := &v1.ConfigMap{}
	configMap.SetName("pushcache")
	configMap.SetNamespace(r.Frontend.Namespace)

	nn := types.NamespacedName{
		Name:      "pushcache",
		Namespace: r.Frontend.Namespace,
	}
	labels := r.FrontendEnvironment.GetLabels()
	labler := utils.GetCustomLabeler(labels, nn, r.FrontendEnvironment)
	labler(configMap)

	configMap.SetOwnerReferences([]metav1.OwnerReference{r.Frontend.MakeOwnerReference()})

	// Create the configmap with the Client if it doesn't already exist
	if err := r.Client.Create(r.Ctx, configMap); err != nil {
		if !k8serr.IsAlreadyExists(err) {
			return err
		}
	}

	pushCacheVolume := v1.Volume{
		Name: "pushcache-volume",
		VolumeSource: v1.VolumeSource{
			ConfigMap: &v1.ConfigMapVolumeSource{
				LocalObjectReference: v1.LocalObjectReference{
					Name: r.Frontend.Spec.EnvName,
				},
			},
		},
	}

	assetsVolume := v1.Volume{
		Name: "frontend-assets",
		VolumeSource: v1.VolumeSource{
			EmptyDir: &v1.EmptyDirVolumeSource{},
		},
	}

	j.Spec.Template.Spec.Volumes = []v1.Volume{pushCacheVolume, assetsVolume}

	secrets := v1.SecretList{}
	err := r.Client.List(r.Ctx, &secrets, client.InNamespace(r.Frontend.Namespace))
	if err != nil {
		return err
	}

	objectStoreInfo, err := getObjectStoreConfig(r.Ctx, r.Client, r.Frontend.Namespace)
	if err != nil {
		return err
	}

	bucketName := objectStoreInfo.Name
	hostname := objectStoreInfo.Endpoint
	port := objectStoreInfo.Port

	// Determine which image to use for the valpop container
	// Use ValpopImage if specified, otherwise fall back to frontend image
	assetsPath := "/assets"
	valpopImage := r.FrontendEnvironment.Spec.ValpopImage
	if valpopImage == "" {
		// error
		return fmt.Errorf("ValpopImage must be specified in the FrontendEnvironment when PushCache is enabled")
	}

	// Determine minimum asset records to keep (default: 3)
	minAssetRecords := 3
	if r.FrontendEnvironment.Spec.MinAssetRecords != nil {
		minAssetRecords = *r.FrontendEnvironment.Spec.MinAssetRecords
	}

	// Setup volume mounts - always include both volumes
	volumeMounts := []v1.VolumeMount{
		{
			Name:      "pushcache-volume",
			MountPath: "/opt/pushcache-volume",
		},
		{
			Name:      "frontend-assets",
			MountPath: assetsPath,
		},
	}

	// Init container to copy assets from frontend image to shared volume
	initContainer := v1.Container{
		Name:    "copy-frontend-assets",
		Image:   r.Frontend.Spec.Image,
		Command: []string{"/bin/sh", "-c", "cp -r /srv/dist/* /assets/"},
		VolumeMounts: []v1.VolumeMount{
			{
				Name:      "frontend-assets",
				MountPath: assetsPath,
			},
		},
		Resources: v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("50m"),
				v1.ResourceMemory: resource.MustParse("64Mi"),
			},
			Limits: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("100m"),
				v1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
	}
	j.Spec.Template.Spec.InitContainers = []v1.Container{initContainer}

	// Construct the pushcache startup command; credentials are injected via env vars
	// sourced from the pushcache-s3-credentials Secret (not literal values)
	command := fmt.Sprintf("valpop populate -r %s -s %s -i %s --valpop-image %s --timeout 172800 --min-asset-records %d --bucket %s --hostname %s --port %s --username \"$PUSHCACHE_AWS_ACCESS_KEY_ID\" --password \"$PUSHCACHE_AWS_SECRET_ACCESS_KEY\"", r.Frontend.Name, assetsPath, r.Frontend.Spec.Image, valpopImage, minAssetRecords, *bucketName, *hostname, *port)

	// Modify the object to set the things we care about
	pushCacheContainer := v1.Container{
		Name:         "valpop-pushcache",
		Image:        valpopImage,
		VolumeMounts: volumeMounts,
		// Credentials sourced from Secret via env vars, not embedded in the command
		Env: pushCacheCredentialEnvVars(),
		// Run the pushcache startup command
		Command: []string{"/bin/bash", "-c", command},
		Resources: v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("100m"),
				v1.ResourceMemory: resource.MustParse("128Mi"),
			},
			Limits: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse("200m"),
				v1.ResourceMemory: resource.MustParse("256Mi"),
			},
		},
	}
	// add the container to the spec containers
	j.Spec.Template.Spec.Containers = []v1.Container{pushCacheContainer}
	for i, target := range r.pushCacheTargets {
		container := pushCacheContainer.DeepCopy()
		container.Name = fmt.Sprintf("valpop-pushcache-%d", i+1)
		container.Command = []string{"valpop"}
		container.Args = []string{"populate", "-r", r.Frontend.Name, "-s", assetsPath, "-i", r.Frontend.Spec.Image,
			"--valpop-image", valpopImage, "--timeout", "172800", "--min-asset-records", strconv.Itoa(minAssetRecords),
			"--bucket", target.Bucket, "--hostname", target.Hostname, "--port", target.Port, "--secure=" + strconv.FormatBool(target.Secure),
			"--username", "$(PUSHCACHE_AWS_ACCESS_KEY_ID)", "--password", "$(PUSHCACHE_AWS_SECRET_ACCESS_KEY)"}
		container.Env = targetCredentialEnvVars(target.LocalSecret)
		j.Spec.Template.Spec.Containers = append(j.Spec.Template.Spec.Containers, *container)
	}

	// Add the restart policy
	j.Spec.Template.Spec.RestartPolicy = v1.RestartPolicyNever

	annotations := j.Spec.Template.ObjectMeta.Annotations
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations["kube-linter.io/ignore-all"] = "we don't need no any checking"

	j.Spec.Template.ObjectMeta.SetAnnotations(annotations)

	return nil
}

func populateVolumes(d *apps.Deployment, frontend *crd.Frontend, frontendEnvironment *crd.FrontendEnvironment) {
	// By default we just want the config and caddy volume
	volumes := []v1.Volume{}
	volumes = append(volumes, v1.Volume{
		Name: "config",
		VolumeSource: v1.VolumeSource{
			ConfigMap: &v1.ConfigMapVolumeSource{
				LocalObjectReference: v1.LocalObjectReference{
					Name: frontend.Spec.EnvName,
				},
			},
		},
	}, v1.Volume{
		Name: "caddy",
		VolumeSource: v1.VolumeSource{
			ConfigMap: &v1.ConfigMapVolumeSource{
				LocalObjectReference: v1.LocalObjectReference{
					Name: frontend.Spec.EnvName,
				},
				Items: []v1.KeyToPath{{
					Key:  "Caddyfile",
					Path: "Caddyfile",
				}},
			},
		},
	}, v1.Volume{
		Name: "config-chrome",
		VolumeSource: v1.VolumeSource{
			ConfigMap: &v1.ConfigMapVolumeSource{
				LocalObjectReference: v1.LocalObjectReference{
					Name: frontend.Spec.EnvName,
				},
				Items: []v1.KeyToPath{{
					Key:  "fed-modules.json",
					Path: "fed-modules.json",
				}},
			},
		},
	})

	if frontendEnvironment.Spec.SSL {
		volumes = append(volumes, v1.Volume{
			Name: "certs",
			VolumeSource: v1.VolumeSource{
				Secret: &v1.SecretVolumeSource{
					SecretName: fmt.Sprintf("%s-cert", frontend.Name),
				},
			},
		})
	}

	// Set the volumes on the deployment
	d.Spec.Template.Spec.Volumes = volumes
}

// ObjectStoreBucket represents the configuration for an object storage bucket.
type ObjectStoreBucket struct {
	AccessKey *string
	SecretKey *string
	Name      *string
	Region    *string
	Endpoint  *string
	Port      *string
	TLS       *bool
}

// ExtractBucketConfigFromEnv extracts ObjectStoreBucket configuration from environment variables
func ExtractBucketConfigFromEnv() (*ObjectStoreBucket, error) {
	// Required environment variables
	accessKeyID := os.Getenv("PUSHCACHE_AWS_ACCESS_KEY_ID")
	if accessKeyID == "" {
		return nil, fmt.Errorf("required environment variable PUSHCACHE_AWS_ACCESS_KEY_ID is not set")
	}

	secretAccessKey := os.Getenv("PUSHCACHE_AWS_SECRET_ACCESS_KEY")
	if secretAccessKey == "" {
		return nil, fmt.Errorf("required environment variable PUSHCACHE_AWS_SECRET_ACCESS_KEY is not set")
	}

	bucketName := os.Getenv("PUSHCACHE_AWS_BUCKET_NAME")
	if bucketName == "" {
		return nil, fmt.Errorf("required environment variable PUSHCACHE_AWS_BUCKET_NAME is not set")
	}

	region := os.Getenv("PUSHCACHE_AWS_REGION")
	if region == "" {
		return nil, fmt.Errorf("required environment variable PUSHCACHE_AWS_REGION is not set")
	}

	endpoint := os.Getenv("PUSHCACHE_AWS_ENDPOINT")
	if endpoint == "" {
		return nil, fmt.Errorf("required environment variable PUSHCACHE_AWS_ENDPOINT is not set")
	}

	port := os.Getenv("PUSHCACHE_AWS_PORT")
	// Default Objectstore Port to "443" if not provided
	if port == "" {
		port = "443"
	}

	// Initialize the bucket configuration with required fields
	bucketConfig := &ObjectStoreBucket{
		Name:      &bucketName,
		AccessKey: &accessKeyID,
		SecretKey: &secretAccessKey,
		Region:    &region,
		Endpoint:  &endpoint,
		Port:      utils.StringPtr(port),
		TLS:       utils.TruePtr(), // TLS is assumed to be true by default
	}

	return bucketConfig, nil
}

func extractBucketConfigFromSecret(ctx context.Context, c client.Client, namespace string) (*ObjectStoreBucket, error) {
	// Clowder creates the MinIO Secret with name "<clowdenv>-minio" in the target namespace.
	// The ClowdEnvironment name follows the convention "env-<namespace>".
	clowdEnvName := "env-" + namespace
	secretName := clowdEnvName + "-minio"
	secret := &v1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: secretName, Namespace: namespace}, secret); err != nil {
		return nil, fmt.Errorf("failed to get MinIO secret %q in namespace %q: %w", secretName, namespace, err)
	}

	accessKey := string(secret.Data["accessKey"])
	secretKey := string(secret.Data["secretKey"])
	hostname := string(secret.Data["hostname"])
	port := string(secret.Data["port"])

	if accessKey == "" || secretKey == "" || hostname == "" {
		return nil, fmt.Errorf("MinIO secret %q is missing required keys (accessKey, secretKey, hostname)", secretName)
	}

	if port == "" {
		port = "9000"
	}

	bucketName := "frontend-pushcache"
	region := "us-east-1"

	return &ObjectStoreBucket{
		AccessKey: &accessKey,
		SecretKey: &secretKey,
		Name:      &bucketName,
		Region:    &region,
		Endpoint:  &hostname,
		Port:      &port,
		TLS:       utils.FalsePtr(),
	}, nil
}

func getObjectStoreConfig(ctx context.Context, c client.Client, namespace string) (*ObjectStoreBucket, error) {
	config, err := ExtractBucketConfigFromEnv()
	if err == nil {
		// The manager's environment variables are snapshots taken when its Pod
		// starts. Read the referenced Secret through the API so reconciliations
		// observe rotations without waiting for an operator restart.
		if secretName := os.Getenv("PUSHCACHE_AWS_SECRET_NAME"); secretName != "" {
			secretNamespace := os.Getenv("POD_NAMESPACE")
			if secretNamespace == "" {
				secretNamespace = namespace
			}
			accessKey, secretKey, err := readObjectStoreCredentials(ctx, c, secretNamespace, secretName, "aws-access-key-id", "aws-secret-access-key")
			if err != nil {
				return nil, err
			}
			config.AccessKey = &accessKey
			config.SecretKey = &secretKey
		}
		return config, nil
	}
	return extractBucketConfigFromSecret(ctx, c, namespace)
}

func readObjectStoreCredentials(ctx context.Context, c client.Client, namespace, secretName, accessKeyName, secretKeyName string) (string, string, error) {
	secret := &v1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: secretName, Namespace: namespace}, secret); err != nil {
		return "", "", fmt.Errorf("failed to get object store credentials Secret %q in namespace %q: %w", secretName, namespace, err)
	}

	accessKey := string(secret.Data[accessKeyName])
	secretKey := string(secret.Data[secretKeyName])
	if accessKey == "" || secretKey == "" {
		return "", "", fmt.Errorf("object store credentials Secret %q is missing required keys (%s, %s)", secretName, accessKeyName, secretKeyName)
	}
	return accessKey, secretKey, nil
}

func isObjectStoreCredentialSecret(secret *v1.Secret) bool {
	if secret == nil {
		return false
	}

	if os.Getenv("PUSHCACHE_AWS_SECRET_NAME") != "" {
		return secret.Name == os.Getenv("PUSHCACHE_AWS_SECRET_NAME") && secret.Namespace == os.Getenv("POD_NAMESPACE")
	}
	return secret.Name == "env-"+secret.Namespace+"-minio"
}

// ensurePushCacheCredentialsSecret creates or updates an opaque Secret containing
// S3 access credentials so that generated Deployments and Jobs can reference them
// via valueFrom.secretKeyRef instead of embedding literal values.
func ensurePushCacheCredentialsSecret(ctx context.Context, c client.Client, namespace, accessKey, secretKey string) error {
	nn := types.NamespacedName{Name: PushCacheCredentialsSecretName, Namespace: namespace}

	secret := &v1.Secret{}
	secret.SetName(PushCacheCredentialsSecretName)
	secret.SetNamespace(namespace)
	secret.Type = v1.SecretTypeOpaque
	secret.StringData = map[string]string{
		"aws-access-key-id":     accessKey,
		"aws-secret-access-key": secretKey,
	}

	if err := c.Create(ctx, secret); err != nil {
		if !k8serr.IsAlreadyExists(err) {
			return err
		}
		existing := &v1.Secret{}
		if err := c.Get(ctx, nn, existing); err != nil {
			return err
		}
		existing.Data = map[string][]byte{
			"aws-access-key-id":     []byte(accessKey),
			"aws-secret-access-key": []byte(secretKey),
		}
		existing.StringData = nil
		if err := c.Update(ctx, existing); err != nil {
			return err
		}
	}

	return nil
}

// ensurePushCacheCredentials reconciles the managed credential Secret separately
// from Job population, which may be skipped when an existing Job is unchanged.
func (r *FrontendReconciliation) ensurePushCacheCredentials() (string, error) {
	objectStoreInfo, err := getObjectStoreConfig(r.Ctx, r.Client, r.Frontend.Namespace)
	if err != nil {
		return "", err
	}
	if err := ensurePushCacheCredentialsSecret(r.Ctx, r.Client, r.Frontend.Namespace, *objectStoreInfo.AccessKey, *objectStoreInfo.SecretKey); err != nil {
		return "", err
	}
	return objectStoreCredentialChecksum(objectStoreInfo), nil
}

func objectStoreCredentialChecksum(info *ObjectStoreBucket) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(*info.AccessKey+"\x00"+*info.SecretKey)))
}

// pushCacheCredentialEnvVars returns env vars that reference the S3 credentials
// Secret via valueFrom.secretKeyRef instead of literal values.
func pushCacheCredentialEnvVars() []v1.EnvVar {
	return []v1.EnvVar{
		{
			Name: "PUSHCACHE_AWS_ACCESS_KEY_ID",
			ValueFrom: &v1.EnvVarSource{
				SecretKeyRef: &v1.SecretKeySelector{
					LocalObjectReference: v1.LocalObjectReference{Name: PushCacheCredentialsSecretName},
					Key:                  "aws-access-key-id",
				},
			},
		},
		{
			Name: "PUSHCACHE_AWS_SECRET_ACCESS_KEY",
			ValueFrom: &v1.EnvVarSource{
				SecretKeyRef: &v1.SecretKeySelector{
					LocalObjectReference: v1.LocalObjectReference{Name: PushCacheCredentialsSecretName},
					Key:                  "aws-secret-access-key",
				},
			},
		},
	}
}

// Add the env vars if eny are set
func (r *FrontendReconciliation) populateEnvVars(d *apps.Deployment, frontendEnvironment *crd.FrontendEnvironment) {
	envVars := []v1.EnvVar{}

	if frontendEnvironment.Spec.SSL {
		envVars = append(envVars, v1.EnvVar{
			Name:  "CADDY_TLS_MODE",
			Value: "https_port 8000",
		})
		envVars = append(envVars, v1.EnvVar{
			Name:  "CADDY_TLS_CERT",
			Value: "tls /opt/certs/tls.crt /opt/certs/tls.key",
		})
	}

	// Add the HTTP Headers to the env vars if the frontend environment has them
	if frontendEnvironment.Spec.HTTPHeaders != nil {
		envVars = append(envVars, v1.EnvVar{
			Name:  "CADDY_HTTP_HEADERS",
			Value: createCaddyfileHeaderBlock(frontendEnvironment.Spec.HTTPHeaders),
		})
	}

	envVars = append(envVars, v1.EnvVar{
		Name:  "APP_NAME",
		Value: r.Frontend.Name,
	})

	envVars = append(envVars, v1.EnvVar{
		Name:  "ROUTE_PATH",
		Value: "/apps/$(APP_NAME)",
	})

	envVars = append(envVars, v1.EnvVar{
		Name:  "BETA_ROUTE_PATH",
		Value: "/beta$(ROUTE_PATH)",
	})

	envVars = append(envVars, v1.EnvVar{
		Name:  "PREVIEW_ROUTE_PATH",
		Value: "/preview$(ROUTE_PATH)",
	})

	d.Spec.Template.Spec.Containers[0].Env = envVars
}

// Create a Caddyfile header block from the FrontenbdEnvironment httpHeaders
func createCaddyfileHeaderBlock(httpHeaders map[string]string) string {
	if len(httpHeaders) == 0 {
		return ""
	}
	var keys []string
	for key := range httpHeaders {
		keys = append(keys, key)
	}
	// Sort keys alphabetically
	// We do this to ensure the order of the headers is consistent
	// without this tests will be flaky
	sort.Strings(keys)

	headerBlock := "header {\n"
	for _, key := range keys {
		headerBlock += fmt.Sprintf("%s %s\n", key, httpHeaders[key])
	}
	headerBlock += "}"
	return headerBlock
}

func (r *FrontendReconciliation) createFrontendDeployment(annotationHashes []map[string]string) error {

	// Create new empty struct
	d := &apps.Deployment{}

	deploymentName := r.Frontend.Name + "-frontend"

	// Define name of resource
	nn := types.NamespacedName{
		Name:      deploymentName,
		Namespace: r.Frontend.Namespace,
	}

	// Create object in cache (will populate cache if exists)
	if err := r.Cache.Create(CoreDeployment, nn, d); err != nil {
		return err
	}

	// Label with the right labels
	labels := r.Frontend.GetLabels()

	labeler := utils.GetCustomLabeler(labels, nn, r.Frontend)
	labeler(d)

	// Set the replicas if specified, otherwise default to 1
	if r.Frontend.Spec.Replicas != nil {
		d.Spec.Replicas = r.Frontend.Spec.Replicas
	} else {
		if r.FrontendEnvironment.Spec.DefaultReplicas != nil {
			d.Spec.Replicas = r.FrontendEnvironment.Spec.DefaultReplicas
		} else {
			d.Spec.Replicas = utils.Int32Ptr(1)
		}
	}

	populateVolumes(d, r.Frontend, r.FrontendEnvironment)
	populateContainer(d, r.Frontend, r.FrontendEnvironment)
	r.populateEnvVars(d, r.FrontendEnvironment)

	d.Spec.Template.ObjectMeta.Labels = labels

	d.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}

	utils.UpdateAnnotations(&d.Spec.Template, annotationHashes...)

	// This is a temporary measure to silence DVO from opening 600 million tickets for each frontend - Issue fix ETA is TBD
	deploymentAnnotation := d.ObjectMeta.GetAnnotations()
	if deploymentAnnotation == nil {
		deploymentAnnotation = make(map[string]string)
	}

	// Gabor wrote the string "we don't need no any checking" and we will never change it
	deploymentAnnotation["kube-linter.io/ignore-all"] = "we don't need no any checking"
	d.ObjectMeta.SetAnnotations(deploymentAnnotation)

	// Inform the cache that our updates are complete
	err := r.Cache.Update(CoreDeployment, d)
	return err
}

func createPorts() []v1.ServicePort {
	appProtocol := "http"
	return []v1.ServicePort{
		{
			Name:        "public",
			Port:        8000,
			TargetPort:  intstr.FromInt(8000),
			Protocol:    "TCP",
			AppProtocol: &appProtocol,
		},
		{
			Name:        "metrics",
			Port:        9000,
			TargetPort:  intstr.FromInt(9000),
			Protocol:    "TCP",
			AppProtocol: &appProtocol,
		},
	}
}

func (r *FrontendReconciliation) generateCacheBustJobName() string {
	return r.Frontend.Name + "-frontend-cachebust"
}

func (r *FrontendReconciliation) generatePushCacheJobName() string {
	return r.Frontend.Name + "-frontend-pushcache"
}

// getExistingJob returns the existing job if it exists
// and a bool indicating if it exists or not
func (r *FrontendReconciliation) getExistingJob(jobName string) (*batchv1.Job, bool, error) {
	// Job we'll fill up
	j := &batchv1.Job{}

	// Define name of resource
	nn := types.NamespacedName{
		Name:      jobName,
		Namespace: r.Frontend.Namespace,
	}

	// Try and get the job
	err := r.Client.Get(r.Ctx, nn, j)
	if err != nil {
		if k8serr.IsNotFound(err) {
			// It doesn't exist so we can return false and no error
			return j, false, nil
		}
		// Something is wrong so we return the error
		return j, false, err
	}

	// It exists so we return true and no error
	return j, true, nil

}

func (r *FrontendReconciliation) isJobFromCurrentFrontendImage(j *batchv1.Job) bool {
	return j.Spec.Template.ObjectMeta.Annotations["frontend-image"] == r.Frontend.Spec.Image
}

func (r *FrontendReconciliation) isJobFromCurrentValpopImage(j *batchv1.Job) bool {
	valpopImage, exists := j.Spec.Template.ObjectMeta.Annotations["valpop-image"]
	if !exists {
		// Old jobs without the annotation were created before valpop image tracking;
		// treat as stale so they get recreated with the current valpop image.
		return false
	}
	return valpopImage == r.FrontendEnvironment.Spec.ValpopImage
}

// isJobUsingSecretKeyRef returns true if the Job's pushcache container sources
// its S3 credential environment variables from a Secret via valueFrom.secretKeyRef.
// Legacy Jobs created before the secretKeyRef migration use literal values and
// must be deleted/recreated to stop exposing plaintext credentials.
func isJobUsingSecretKeyRef(j *batchv1.Job) bool {
	for _, container := range j.Spec.Template.Spec.Containers {
		if container.Name != "valpop-pushcache" {
			continue
		}
		credentialRefs := map[string]string{ //nolint:gosec // G101: entries identify Secret refs, not credentials.
			"PUSHCACHE_AWS_ACCESS_KEY_ID":     "aws-access-key-id",
			"PUSHCACHE_AWS_SECRET_ACCESS_KEY": "aws-secret-access-key",
		}
		for _, env := range container.Env {
			key, expected := credentialRefs[env.Name]
			if !expected {
				continue
			}
			if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil ||
				env.ValueFrom.SecretKeyRef.Name != PushCacheCredentialsSecretName || env.ValueFrom.SecretKeyRef.Key != key {
				return false
			}
			delete(credentialRefs, env.Name)
		}
		return len(credentialRefs) == 0
	}
	// No valpop-pushcache container found — not a pushcache Job, treat as OK.
	return true
}

func (r *FrontendReconciliation) isJobBehindCutoffTimestamp(j *batchv1.Job, jobName, deployCutoffTimestamp string) bool {
	if deployCutoffTimestamp == "" || !strings.Contains(jobName, "pushcache") {
		return false
	}

	// Only redeploy if job was created before the deployCutoffTimestamp date
	jobTimestamp := j.CreationTimestamp.Format("2006-01-02T15:04:05Z")
	return jobTimestamp < deployCutoffTimestamp
}

// manageExistingJob will delete the existing job if it exists and is not from the current frontend/valpop image
// It will return true if the job exists and is from the current images
func (r *FrontendReconciliation) manageExistingJob(jobName string, credentialChecksum string) (bool, error) {
	j, exists, err := r.getExistingJob(jobName)
	if err != nil {
		return false, err
	}

	// If it doesn't exist we can return false and no error
	if !exists {
		return false, nil
	}

	// A terminating Job cannot be updated or recreated under the same name.
	// Return an error so the controller requeues until deletion completes.
	if !j.GetDeletionTimestamp().IsZero() {
		return false, fmt.Errorf("job %s is terminating, will retry", jobName)
	}

	// If the Job still uses plaintext credential values (legacy, pre-secretKeyRef
	// migration), it must be deleted and recreated to remove exposed credentials.
	// If it exists but is not from the current frontend image, valpop image, or is behind the cutoff timestamp, we delete it
	credentialRotationRequired := credentialChecksum != "" &&
		j.Spec.Template.Annotations[PushCacheCredentialsChecksumAnnotation] != credentialChecksum && !isJobComplete(j)
	targetsChanged := credentialChecksum != "" && j.Annotations[pushCacheTargetsAnnotation] != pushCacheTargetsValue(r.pushCacheTargets)
	if targetsChanged {
		foregroundDeletion := metav1.DeletePropagationForeground
		if err := r.Client.Delete(r.Ctx, j, &client.DeleteOptions{PropagationPolicy: &foregroundDeletion}); client.IgnoreNotFound(err) != nil {
			return false, err
		}
		return false, fmt.Errorf("job %s has changed push cache targets and is being replaced", jobName)
	}
	if !isJobUsingSecretKeyRef(j) || !r.isJobFromCurrentFrontendImage(j) || !r.isJobFromCurrentValpopImage(j) || r.isJobBehindCutoffTimestamp(j, jobName, r.FrontendEnvironment.Spec.DeployCutoffTimestampPushCache) || credentialRotationRequired {
		backgroundDeletion := metav1.DeletePropagationBackground
		return false, r.Client.Delete(r.Ctx, j, &client.DeleteOptions{
			PropagationPolicy: &backgroundDeletion,
		})
	}

	// If it exists and is from the current images we return true and no error
	return true, nil
}

func isJobFinished(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Status == v1.ConditionTrue && (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed) {
			return true
		}
	}
	return false
}

func isJobComplete(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Status == v1.ConditionTrue && condition.Type == batchv1.JobComplete {
			return true
		}
	}
	return false
}

// createOrUpdateJob will create a new job if it doesn't exist
// If it does exist and is from the current frontend image it will return
// If it does exist and is not from the current frontend image it will delete it and create a new one
func (r *FrontendReconciliation) createOrUpdateJob(ident resCache.ResourceIdentSingle, generateJobName func() string, populateContainer func(*batchv1.Job) error, credentialChecksum string) error {
	jobName := generateJobName()

	// If the job exists and is from the current frontend image we can return
	// If the job exists and is not from the current frontend image we delete it
	// If the job doesn't exist we create it
	skipUpdate, err := r.manageExistingJob(jobName, credentialChecksum)
	if err != nil {
		return err
	}

	nn := types.NamespacedName{
		Name:      jobName,
		Namespace: r.Frontend.Namespace,
	}

	j := &batchv1.Job{}

	if err := r.Cache.Create(ident, nn, j); err != nil {
		return err
	}

	if skipUpdate {
		return r.Cache.Update(ident, j)
	}

	labels := r.Frontend.GetLabels()

	labeler := utils.GetCustomLabeler(labels, nn, r.Frontend)
	labeler(j)

	j.SetOwnerReferences([]metav1.OwnerReference{r.Frontend.MakeOwnerReference()})
	if credentialChecksum != "" && len(r.pushCacheTargets) != 0 {
		if j.Annotations == nil {
			j.Annotations = map[string]string{}
		}
		j.Annotations[pushCacheTargetsAnnotation] = pushCacheTargetsValue(r.pushCacheTargets)
	}

	j.Spec.Template.Spec.RestartPolicy = v1.RestartPolicyNever

	j.Spec.Completions = utils.Int32Ptr(1)

	annotations := j.Spec.Template.ObjectMeta.Annotations
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations["frontend-image"] = r.Frontend.Spec.Image
	// Track the valpop image on every job (cachebust and pushcache alike) so both
	// are recreated in lockstep when the environment's valpop image changes. Set
	// unconditionally — including the empty string when no valpop image is
	// configured — so the job is never treated as stale by isJobFromCurrentValpopImage.
	annotations["valpop-image"] = r.FrontendEnvironment.Spec.ValpopImage
	if credentialChecksum != "" {
		annotations[PushCacheCredentialsChecksumAnnotation] = credentialChecksum
	}
	annotations["kube-linter.io/ignore-all"] = "we don't need no any checking"

	j.Spec.Template.ObjectMeta.SetAnnotations(annotations)

	if err := populateContainer(j); err != nil {
		return err
	}

	return r.Cache.Update(ident, j)
}

// Will need to create a service resource ident in provider like CoreDeployment
func (r *FrontendReconciliation) createFrontendService() error {
	// Create empty service
	s := &v1.Service{}

	// Define name of resource
	nn := types.NamespacedName{
		Name:      r.Frontend.Name,
		Namespace: r.Frontend.Namespace,
	}

	// Create object in cache (will populate cache if exists)
	if err := r.Cache.Create(CoreService, nn, s); err != nil {
		return err
	}

	if r.FrontendEnvironment.Spec.SSL {
		annotations := s.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		annotations["service.beta.openshift.io/serving-cert-secret-name"] = fmt.Sprintf("%s-%s", r.Frontend.Name, "cert")
		s.SetAnnotations(annotations)
	}

	labels := make(map[string]string)
	labels["frontend"] = r.Frontend.Name
	labeler := utils.GetCustomLabeler(labels, nn, r.Frontend)
	labeler(s)
	// We should also set owner reference to the pod
	s.SetOwnerReferences([]metav1.OwnerReference{r.Frontend.MakeOwnerReference()})

	ports := createPorts()

	s.Spec.Selector = labels
	utils.MakeService(s, nn, labels, ports, r.Frontend, false)

	// Inform the cache that our updates are complete
	err := r.Cache.Update(CoreService, s)
	return err

}

func (r *FrontendReconciliation) createFrontendIngress() error {
	// When container deployments are disabled (or the Frontend has no image),
	// the operator does not create a per-frontend Service. If no external
	// Spec.Service is provided, skip the Ingress rather than emitting one with
	// a dangling backend that would 502.
	if r.FrontendEnvironment.Spec.DisableContainerDeployments || r.Frontend.Spec.Image == "" {
		if r.Frontend.Spec.Service == "" {
			r.Log.Info("Skipping per-frontend Ingress: no backing Service",
				"frontend", r.Frontend.Name,
				"environment", r.FrontendEnvironment.Name)
			return nil
		}
	}

	netobj := &networking.Ingress{}

	nn := types.NamespacedName{
		Name:      r.Frontend.Name,
		Namespace: r.Frontend.Namespace,
	}

	if err := r.Cache.Create(WebIngress, nn, netobj); err != nil {
		return err
	}

	labels := r.Frontend.GetLabels()
	labler := utils.GetCustomLabeler(labels, nn, r.Frontend)
	labler(netobj)

	netobj.SetOwnerReferences([]metav1.OwnerReference{r.Frontend.MakeOwnerReference()})

	r.createAnnotationsAndPopulate(nn, netobj)

	err := r.Cache.Update(WebIngress, netobj)
	return err
}

func (r *FrontendReconciliation) createAnnotationsAndPopulate(nn types.NamespacedName, netobj *networking.Ingress) {
	ingressClass := r.FrontendEnvironment.Spec.IngressClass
	if ingressClass == "" {
		ingressClass = "nginx"
	}

	if r.FrontendEnvironment.Spec.IngressAnnotations != nil {
		annotations := netobj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		for k, v := range r.FrontendEnvironment.Spec.IngressAnnotations {
			annotations[k] = v
		}
		netobj.SetAnnotations(annotations)
	}

	if len(r.FrontendEnvironment.Spec.Whitelist) != 0 {
		annotations := netobj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations["haproxy.router.openshift.io/ip_whitelist"] = strings.Join(r.FrontendEnvironment.Spec.Whitelist, " ")
		annotations["nginx.ingress.kubernetes.io/whitelist-source-range"] = strings.Join(r.FrontendEnvironment.Spec.Whitelist, ",")
		netobj.SetAnnotations(annotations)
	}

	if r.FrontendEnvironment.Spec.SSL {
		annotations := netobj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}

		annotations["route.openshift.io/termination"] = "reencrypt"
		netobj.SetAnnotations(annotations)
	}

	// Default to the Frontend name (operator-managed Service). When container
	// deployments are disabled or no image is set, the operator does not create
	// that Service, so point at the external Spec.Service instead.
	// createFrontendIngress guarantees Spec.Service is non-empty in that case
	// (otherwise no Ingress is created).
	serviceName := nn.Name
	if r.FrontendEnvironment.Spec.DisableContainerDeployments || r.Frontend.Spec.Image == "" {
		serviceName = r.Frontend.Spec.Service
	}
	r.populateConsoleDotIngress(netobj, ingressClass, serviceName)
}

func (r *FrontendReconciliation) getFrontendPaths() []string {
	frontendPaths := r.Frontend.Spec.Frontend.Paths
	defaultPath := fmt.Sprintf("/apps/%s", r.Frontend.Name)

	if r.Frontend.Spec.AssetsPrefix != "" {
		defaultPath = fmt.Sprintf("/%s/%s", r.Frontend.Spec.AssetsPrefix, r.Frontend.Name)
	}

	if !r.Frontend.Spec.Frontend.HasPath(defaultPath) {
		frontendPaths = append(frontendPaths, defaultPath)
	}

	return frontendPaths
}

func (r *FrontendReconciliation) populateConsoleDotIngress(netobj *networking.Ingress, ingressClass, serviceName string) {
	frontendPaths := r.getFrontendPaths()

	var ingressPaths []networking.HTTPIngressPath
	for _, a := range frontendPaths {
		newPath := createNewIngressPath(a, serviceName)
		ingressPaths = append(ingressPaths, newPath)
	}

	host := r.FrontendEnvironment.Spec.Hostname
	if host == "" {
		host = r.Frontend.Spec.EnvName
	}

	// we need to add /api fallback here as well
	netobj.Spec = defaultNetSpec(ingressClass, host, ingressPaths)
}

func createNewIngressPath(a, serviceName string) networking.HTTPIngressPath {
	prefixType := "Prefix"
	return networking.HTTPIngressPath{
		Path:     a,
		PathType: (*networking.PathType)(&prefixType),
		Backend: networking.IngressBackend{
			Service: &networking.IngressServiceBackend{
				Name: serviceName,
				Port: networking.ServiceBackendPort{
					Number: 8000,
				},
			},
		},
	}
}

func defaultNetSpec(ingressClass, host string, ingressPaths []networking.HTTPIngressPath) networking.IngressSpec {
	return networking.IngressSpec{
		TLS: []networking.IngressTLS{{
			Hosts: []string{},
		}},
		IngressClassName: &ingressClass,
		Rules: []networking.IngressRule{
			{
				Host: host,
				IngressRuleValue: networking.IngressRuleValue{
					HTTP: &networking.HTTPIngressRuleValue{
						Paths: ingressPaths,
					},
				},
			},
		},
	}
}

func setupFedModules(feEnv *crd.FrontendEnvironment, frontendList *crd.FrontendList, fedModules map[string]crd.FedModule) error {
	for _, frontend := range frontendList.Items {
		if (frontend.Name == "chrome" || frontend.Spec.FeoConfigEnabled) && frontend.Spec.Module != nil {
			// module names in fed-modules.json must be camelCase
			// K8s does not allow camelCase names, only
			// whatever-this-case-is, so we convert.
			modName := localUtil.ToCamelCase(frontend.GetName())
			if frontend.Spec.Module.ModuleID != "" {
				modName = frontend.Spec.Module.ModuleID
			}
			fedModules[modName] = *frontend.Spec.Module

			module := fedModules[modName]

			if frontend.Spec.Module.FullProfile == nil || !*frontend.Spec.Module.FullProfile {
				module.FullProfile = crd.FalsePtr()
			} else {
				module.FullProfile = crd.TruePtr()
			}

			if len(frontend.Spec.Frontend.Paths) > 0 {
				module.CDNPath = frontend.Spec.Frontend.Paths[0]
				// make sure the path start and ends with "/"
				if !strings.HasPrefix(module.CDNPath, "/") {
					module.CDNPath = "/" + module.CDNPath
				}
				if !strings.HasSuffix(module.CDNPath, "/") {
					module.CDNPath += "/"
				}
			}

			if frontend.Name == "chrome" {

				var configSource apiextensions.JSON
				err := configSource.UnmarshalJSON([]byte(`{}`))
				if err != nil {
					return fmt.Errorf("error unmarshaling base config: %w", err)
				}

				if module.Config == nil {
					module.Config = &configSource
				} else {
					configSource = *module.Config
				}

				innerConfig := make(map[string]interface{})
				if err := json.Unmarshal(configSource.Raw, &innerConfig); err != nil {
					fmt.Printf("error unpacking custom config")
				}
				innerConfig["ssoUrl"] = feEnv.Spec.SSO

				bytes, err := json.Marshal(innerConfig)
				if err != nil {
					fmt.Print(err)
				}

				err = module.Config.UnmarshalJSON(bytes)
				if err != nil {
					return fmt.Errorf("error unmarshaling config: %w", err)
				}

			}

			fedModules[modName] = module
		}
	}
	return nil
}

func setupSSOConfig(feEnv *crd.FrontendEnvironment) map[string]interface{} {
	ssoConfig := make(map[string]interface{})

	// Set the primary SSO URL
	ssoConfig["ssoUrl"] = feEnv.Spec.SSO

	// Add mapping for special cases (like console.dev) - sort keys for predictable output
	if len(feEnv.Spec.SSOMapping) > 0 {
		// Get sorted keys and create sorted mapping
		hostnames := slices.Sorted(maps.Keys(feEnv.Spec.SSOMapping))
		sortedMapping := make(map[string]string)
		for _, hostname := range hostnames {
			sortedMapping[hostname] = feEnv.Spec.SSOMapping[hostname]
		}
		ssoConfig["ssoMapping"] = sortedMapping
	}
	ssoConfig["environment"] = feEnv.Name

	return ssoConfig
}

func adjustSearchEntry(searchEntry *crd.SearchEntry, frontend crd.Frontend) crd.SearchEntry {
	altTitleCopy := make([]string, len(searchEntry.AltTitle))
	copy(altTitleCopy, searchEntry.AltTitle)
	newSearchEntry := crd.SearchEntry{
		// make the id environment and frontend specific to reduce duplicate ids across Frontend resources
		ID:          fmt.Sprintf("%s-%s-%s", frontend.Name, frontend.Spec.EnvName, searchEntry.ID),
		Title:       searchEntry.Title,
		Description: searchEntry.Description,
		Href:        searchEntry.Href,
		AltTitle:    altTitleCopy,
		IsExternal:  searchEntry.IsExternal,
		FrontendRef: frontend.Name,
	}
	return newSearchEntry
}

func setupSearchIndex(feList *crd.FrontendList) []crd.SearchEntry {
	searchIndex := []crd.SearchEntry{}

	for _, frontend := range feList.Items {
		if frontend.Spec.FeoConfigEnabled && frontend.Spec.SearchEntries != nil {
			for _, searchEntry := range frontend.Spec.SearchEntries {
				if searchEntry != nil {
					searchIndex = append(searchIndex, adjustSearchEntry(searchEntry, frontend))
				}
			}
		}
	}

	// Sort searchIndex alphabetically
	sort.Slice(searchIndex, func(i, j int) bool {
		searchA := searchIndex[i]
		searchB := searchIndex[j]

		// Sort by all string attributes in order: ID, Title, Description, Href, FrontendRef
		if pos := strings.Compare(searchA.ID, searchB.ID); pos != 0 {
			return pos == -1
		}
		if pos := strings.Compare(searchA.Title, searchB.Title); pos != 0 {
			return pos == -1
		}
		if pos := strings.Compare(searchA.Description, searchB.Description); pos != 0 {
			return pos == -1
		}
		if pos := strings.Compare(searchA.Href, searchB.Href); pos != 0 {
			return pos == -1
		}
		return strings.Compare(searchA.FrontendRef, searchB.FrontendRef) == -1
	})

	return searchIndex
}

// setupWidgetRegistry collects the widgets of FEO-enabled Frontends. With
// localized set, each widget carries its runtime translation key prefix in
// i18nKey; otherwise i18nKey is cleared.
func setupWidgetRegistry(feList *crd.FrontendList, localized bool) []crd.WidgetModuleFederationMetadata {
	widgetRegistry := []crd.WidgetModuleFederationMetadata{}

	for _, frontend := range feList.Items {
		if frontend.Spec.FeoConfigEnabled {
			for _, widget := range frontend.Spec.WidgetRegistry {
				generated := *widget
				generated.FrontendRef = frontend.Name
				generated.I18nKey = ""
				if localized {
					if _, runtime, ok := widgetKeys(frontend.Name, widget); ok {
						generated.I18nKey = runtime
					}
				}
				widgetRegistry = append(widgetRegistry, generated)
			}
		}
	}

	// Sort widgetRegistry alphabetically
	sort.Slice(widgetRegistry, func(i, j int) bool {
		return widgetRegistry[i].FrontendRef+widgetRegistry[i].Scope+widgetRegistry[i].Module+widgetRegistry[i].ImportName < widgetRegistry[j].FrontendRef+widgetRegistry[j].Scope+widgetRegistry[j].Module+widgetRegistry[j].ImportName
	})

	return widgetRegistry
}

// setupBaseWidgetDashboardTemplates collects the layouts of FEO-enabled
// Frontends. With localized set, each layout carries its runtime translation
// key prefix in i18nKey, built from the name in the spec before it is made
// unique; otherwise i18nKey is cleared.
func setupBaseWidgetDashboardTemplates(feList *crd.FrontendList, localized bool) []crd.BaseWidgetDashboardTemplate {
	baseWidgetDashboardTemplates := []crd.BaseWidgetDashboardTemplate{}

	for _, frontend := range feList.Items {
		if frontend.Spec.FeoConfigEnabled && frontend.Spec.BaseWidgetLayouts != nil {
			for _, template := range frontend.Spec.BaseWidgetLayouts {
				generated := *template
				generated.FrontendRef = frontend.Name
				generated.I18nKey = ""
				if localized && template.Name != "" {
					generated.I18nKey = widgetLayoutKeyPrefix(frontend.Name, template.Name)
				}
				// ensure bases are unique
				generated.Name = frontend.Name + "-" + template.Name
				baseWidgetDashboardTemplates = append(baseWidgetDashboardTemplates, generated)
			}
		}
	}

	// Sort baseWidgetDashboardTemplates alphabetically
	sort.Slice(baseWidgetDashboardTemplates, func(i, j int) bool {
		return baseWidgetDashboardTemplates[i].FrontendRef+baseWidgetDashboardTemplates[i].Name+baseWidgetDashboardTemplates[i].DisplayName < baseWidgetDashboardTemplates[j].FrontendRef+baseWidgetDashboardTemplates[j].Name+baseWidgetDashboardTemplates[j].DisplayName
	})

	return baseWidgetDashboardTemplates
}

func getServiceTilePath(section string, group string) string {
	return fmt.Sprintf("%s-%s", section, group)
}

func setupServiceTilesData(feList *crd.FrontendList, feEnvironment crd.FrontendEnvironment) ([]crd.FrontendServiceCategoryGenerated, []string) {
	categories := []crd.FrontendServiceCategoryGenerated{}
	if feEnvironment.Spec.ServiceCategories == nil {
		// skip if we do not have service categories
		return categories, []string{}
	}

	// just a quick cache to make it easier and faster to assign tiles to their destination
	tileGroupAccessMap := make(map[string]*[]crd.ServiceTile)

	for _, category := range *feEnvironment.Spec.ServiceCategories {
		groups := []crd.FrontendServiceCategoryGroupGenerated{}
		for _, gr := range category.Groups {
			tiles := []crd.ServiceTile{}
			group := crd.FrontendServiceCategoryGroupGenerated{
				ID:    gr.ID,
				Title: gr.Title,
				Tiles: &tiles,
			}
			groups = append(groups, group)
			groupKey := getServiceTilePath(category.ID, gr.ID)
			tileGroupAccessMap[groupKey] = &tiles
		}
		newCategory := crd.FrontendServiceCategoryGenerated{
			ID:     category.ID,
			Title:  category.Title,
			Icon:   category.Icon,
			Groups: groups,
		}

		categories = append(categories, newCategory)
	}

	skippedTiles := []string{}
	for _, frontend := range feList.Items {
		if frontend.Spec.FeoConfigEnabled && frontend.Spec.ServiceTiles != nil {
			for _, tile := range frontend.Spec.ServiceTiles {
				groupKey := getServiceTilePath(tile.Section, tile.Group)
				if groupTiles, ok := tileGroupAccessMap[groupKey]; ok {
					// assign the tile to the service category and group
					tile.FrontendRef = frontend.Name
					*groupTiles = append(*groupTiles, *tile)
				} else {
					// ignore the tile if destination does not exist
					skippedTiles = append(skippedTiles, tile.ID)
				}
			}
		}
	}

	for _, category := range categories {
		for _, group := range category.Groups {
			sort.Slice(*group.Tiles, func(i, j int) bool {
				tileA := (*group.Tiles)[i]
				tileB := (*group.Tiles)[j]

				// Sort by all string attributes in order: Section, Group, ID, Href, Title, Description, Icon, FrontendRef
				if pos := strings.Compare(tileA.Section, tileB.Section); pos != 0 {
					return pos == -1
				}
				if pos := strings.Compare(tileA.Group, tileB.Group); pos != 0 {
					return pos == -1
				}
				if pos := strings.Compare(tileA.ID, tileB.ID); pos != 0 {
					return pos == -1
				}
				if pos := strings.Compare(tileA.Href, tileB.Href); pos != 0 {
					return pos == -1
				}
				if pos := strings.Compare(tileA.Title, tileB.Title); pos != 0 {
					return pos == -1
				}
				if pos := strings.Compare(tileA.Description, tileB.Description); pos != 0 {
					return pos == -1
				}
				if pos := strings.Compare(tileA.Icon, tileB.Icon); pos != 0 {
					return pos == -1
				}
				return strings.Compare(tileA.FrontendRef, tileB.FrontendRef) == -1
			})
		}
	}

	return categories, skippedTiles
}

func getNavItemPath(feName string, bundleID string, segmentID string) string {
	return fmt.Sprintf("%s-%s-%s", feName, bundleID, segmentID)
}

type NavSegmentCacheEntry struct {
	NavItems []crd.ChromeNavItem
	IsFilled bool
}

func fillNavRefsTree(navItems []crd.ChromeNavItem, navSegmentsCache map[string]map[string]*NavSegmentCacheEntry, depth uint) ([]crd.ChromeNavItem, error) {
	parsedNavItems := []crd.ChromeNavItem{}
	// prevent infinite recursion and navigation nesting
	// currently max known depth is 2, so 10 should be more than enough for ever
	// event the depth 2 is challenging when it comes to UX, this should prevent infinite reference loops
	if depth > 10 {
		return parsedNavItems, fmt.Errorf("maximum navigation depth reached")
	}
	parsedNavItems = navItems
	var err error
	for index := 0; index < len(parsedNavItems); index++ {
		navItem := parsedNavItems[index]
		// if navItem is a segment ref, replace it with the actual segment
		if navItem.HasSegmentRef() && navItem.Href == "" && navItem.Title == "" {
			segmentRef := navItem.SegmentRef
			segmentRefCacheEntry, ok := navSegmentsCache[segmentRef.FrontendName][segmentRef.SegmentID]
			if !ok {
				// skip if segment ref does not exist
				continue
			}
			segmentRefItems := segmentRefCacheEntry.NavItems
			// pre-fill the cache for the segment to make the next pass quicker
			if !segmentRefCacheEntry.IsFilled {
				segmentRefItems, err = fillNavRefsTree(segmentRefItems, navSegmentsCache, depth+1)
				if err != nil {
					return parsedNavItems, err
				}
				// add attributes required for the frontend local dev environment

				// don't forget to mark the segment as filled and fill it
				navSegmentsCache[segmentRef.FrontendName][segmentRef.SegmentID].IsFilled = true
				navSegmentsCache[segmentRef.FrontendName][segmentRef.SegmentID].NavItems = segmentRefItems
			}

			// copy segmentRefItems and add segment ref for Frontend local dev environment
			frontendSegmentRefItems := []crd.ChromeNavItem{}
			for _, item := range segmentRefItems {
				newItem := item.DeepCopy()
				newItem.BundleSegmentRef = navItem.BundleSegmentRef
				newItem.FrontendRef = segmentRef.FrontendName
				newItem.SegmentRef = segmentRef
				frontendSegmentRefItems = append(frontendSegmentRefItems, *newItem)
			}

			// delete the original ref and replace it with the filled segments
			parsedNavItems = append(parsedNavItems[:index], parsedNavItems[index+1:]...)
			parsedNavItems = slices.Insert(parsedNavItems, index, frontendSegmentRefItems...)
		}

		// Make sure nested nav items have their refs filled as well
		if navItem.IsExpandable() {
			parsedRoutes, err := fillNavRefsTree(navItem.Routes, navSegmentsCache, depth+1)
			if err != nil {
				return parsedNavItems, err
			}
			parsedNavItems[index].Routes = parsedRoutes
		}

		if navItem.IsGroup() {
			parsedGroupItems, err := fillNavRefsTree(navItem.NavItems, navSegmentsCache, depth+1)
			if err != nil {
				return parsedNavItems, err
			}
			parsedNavItems[index].NavItems = parsedGroupItems
		}
	}

	return parsedNavItems, nil
}

// Remove segment refs from nav items before they are emitted to bundles
func filterUnknownNavRefs(navItems []crd.ChromeNavItem) []crd.ChromeNavItem {
	res := []crd.ChromeNavItem{}
	for _, navItem := range navItems {
		if navItem.HasSegmentRef() && navItem.Href == "" && navItem.Title == "" {
			// skip if segment is a ref
			continue
		}

		if navItem.IsExpandable() {
			navItem.Routes = filterUnknownNavRefs(navItem.Routes)
		}

		if navItem.IsGroup() {
			navItem.NavItems = filterUnknownNavRefs(navItem.NavItems)
		}

		res = append(res, navItem)
	}
	return res
}

func addRefsToNavItems(navItems []crd.ChromeNavItem, bundleID string, frontendID string, parentBundleSegmentRef string) []crd.ChromeNavItem {
	res := []crd.ChromeNavItem{}
	for _, navItem := range navItems {
		newNavItem := navItem
		newNavItem.BundleSegmentRef = parentBundleSegmentRef
		newNavItem.FrontendRef = frontendID

		if newNavItem.IsExpandable() {
			newNavItem.Routes = addRefsToNavItems(newNavItem.Routes, bundleID, frontendID, parentBundleSegmentRef)
		}

		if newNavItem.IsGroup() {
			newNavItem.NavItems = addRefsToNavItems(newNavItem.NavItems, bundleID, frontendID, parentBundleSegmentRef)
		}

		res = append(res, newNavItem)
	}
	return res
}

func setupBundlesData(feList *crd.FrontendList, feEnvironment crd.FrontendEnvironment) ([]crd.FrontendBundlesGenerated, []string, error) {
	bundles := []crd.FrontendBundlesGenerated{}
	if feEnvironment.Spec.Bundles == nil {
		// skip if we do not have bundles in fe environment
		return bundles, []string{}, nil
	}

	// fill the nav segment cache
	navSegmentsCache := make(map[string]map[string]*NavSegmentCacheEntry)
	for _, frontend := range feList.Items {
		if frontend.Spec.NavigationSegments != nil {
			// Create empty map for a frontend if not yet in cache
			if _, ok := navSegmentsCache[frontend.Name]; !ok {
				navSegmentsCache[frontend.Name] = make(map[string]*NavSegmentCacheEntry)
			}
			for _, navSegment := range frontend.Spec.NavigationSegments {
				navItems := clearNavI18nKeys(*navSegment.NavItems)
				if len(feEnvironment.Spec.EnabledLocales) > 0 {
					// keyed by the owning Frontend, so a segment keeps its keys in every bundle that references it
					navItems = stampNavI18nKeys(navItems, navSegmentKeyPrefix(frontend.Name, navSegment.SegmentID))
				}
				navSegmentsCache[frontend.Name][navSegment.SegmentID] = &NavSegmentCacheEntry{
					IsFilled: false,
					NavItems: navItems,
				}
			}
		}
	}

	skippedNavItemsMap := make(map[string][]string)
	bundleNavSegmentMap := make(map[string][]crd.BundleSegment)
	for _, frontend := range feList.Items {
		if frontend.Spec.FeoConfigEnabled && frontend.Spec.BundleSegments != nil {
			for _, bundleNavSegment := range frontend.Spec.BundleSegments {
				navItemsWithRefs := addRefsToNavItems(clearNavI18nKeys(*bundleNavSegment.NavItems), bundleNavSegment.BundleID, frontend.Name, bundleNavSegment.SegmentID)
				if len(feEnvironment.Spec.EnabledLocales) > 0 {
					navItemsWithRefs = stampNavI18nKeys(navItemsWithRefs, navKeyPrefix(frontend.Name, bundleNavSegment.BundleID, bundleNavSegment.SegmentID))
				}
				bundleNavSegment.NavItems = &navItemsWithRefs
				bundleNavSegmentMap[bundleNavSegment.BundleID] = append(bundleNavSegmentMap[bundleNavSegment.BundleID], *bundleNavSegment)
				skippedNavItemsMap[bundleNavSegment.BundleID] = append(skippedNavItemsMap[bundleNavSegment.BundleID], getNavItemPath(frontend.Name, bundleNavSegment.BundleID, bundleNavSegment.SegmentID))
			}
		}
	}

	for _, bundle := range *feEnvironment.Spec.Bundles {
		delete(skippedNavItemsMap, bundle.ID)
		sort.Slice(bundleNavSegmentMap[bundle.ID], func(i, j int) bool {
			if (bundleNavSegmentMap[bundle.ID])[i].Position == (bundleNavSegmentMap[bundle.ID])[j].Position {
				return (bundleNavSegmentMap[bundle.ID])[i].SegmentID < (bundleNavSegmentMap[bundle.ID])[j].SegmentID
			}
			return (bundleNavSegmentMap[bundle.ID])[i].Position < (bundleNavSegmentMap[bundle.ID])[j].Position
		})
		navItems := []crd.ChromeNavItem{}
		for _, navSegment := range bundleNavSegmentMap[bundle.ID] {
			for _, navItem := range *navSegment.NavItems {
				// duplicate position for further consumption on the frontend
				// need a new variable for position to avoid pointer reference issues
				pos := navSegment.Position
				navItem.Position = &pos
				navItems = append(navItems, navItem)
			}
		}
		// fill the nav refs before adding the bundle
		navItems, err := fillNavRefsTree(navItems, navSegmentsCache, 0)
		if err != nil {
			return bundles, []string{}, err
		}

		navItems = filterUnknownNavRefs(navItems)
		newBundle := crd.FrontendBundlesGenerated{
			ID:          bundle.ID,
			Title:       bundle.Title,
			Description: bundle.Description,
			NavItems:    navItems,
			NavStyle:    bundle.NavStyle,
		}
		bundles = append(bundles, newBundle)
	}

	skippedNavItems := []string{}
	for _, skipped := range skippedNavItemsMap {
		skippedNavItems = append(skippedNavItems, skipped...)
	}

	return bundles, skippedNavItems, nil
}

func (r *FrontendReconciliation) setupBundleData(_ *v1.ConfigMap, _ map[string]crd.Frontend) error {
	bundleList := &crd.BundleList{}

	if err := r.FRE.Client.List(r.Ctx, bundleList, client.MatchingFields{"spec.envName": r.Frontend.Spec.EnvName}); err != nil {
		return err
	}

	keys := []string{}
	nBundleMap := map[string]crd.Bundle{}
	for _, bundle := range bundleList.Items {
		keys = append(keys, bundle.Name)
		nBundleMap[bundle.Name] = bundle
	}

	sort.Strings(keys)

	// TODO: Update reconcile to use the position based navigation for bundles
	return nil
}

func createConfigmapHash(hashBase []map[string]string) (string, error) {
	hashData, err := json.Marshal(hashBase)
	if err != nil {
		return "", err
	}

	h := sha256.New()
	h.Write([]byte(hashData))
	hash := fmt.Sprintf("%x", h.Sum(nil))
	return hash, nil
}

func setupAPISpecs(feList *crd.FrontendList) []crd.APISpecInfo {
	var allSpecs []crd.APISpecInfo

	for _, frontend := range feList.Items {
		if frontend.Spec.API != nil && len(frontend.Spec.API.Specs) > 0 {
			// Override FrontendName in each spec
			for i := range frontend.Spec.API.Specs {
				frontend.Spec.API.Specs[i].FrontendName = frontend.Name
			}
			allSpecs = append(allSpecs, frontend.Spec.API.Specs...)
		}
	}

	// Sort deterministically by FrontendName then URL
	sort.Slice(allSpecs, func(i, j int) bool {
		frontendNameI := allSpecs[i].FrontendName
		frontendNameJ := allSpecs[j].FrontendName

		// If both are empty, sort by URL
		if frontendNameI == "" && frontendNameJ == "" {
			return allSpecs[i].URL < allSpecs[j].URL
		}
		// If only i is empty, j comes first
		if frontendNameI == "" {
			return false
		}
		// If only j is empty, i comes first
		if frontendNameJ == "" {
			return true
		}
		// If both have values, sort by FrontendName then URL
		if frontendNameI == frontendNameJ {
			return allSpecs[i].URL < allSpecs[j].URL
		}
		return frontendNameI < frontendNameJ
	})

	return allSpecs
}

// setupConfigMaps will create configmaps for the various config json
// files, including fed-modules.json and the various bundle json files
func (r *FrontendReconciliation) setupConfigMaps() ([]*v1.ConfigMap, map[string]string, error) {
	// Will need to interact directly with the client here, and not the cache because
	// we need to read ALL the Frontend CRDs in the Env that we care about

	// Create a frontend list
	frontendList := &crd.FrontendList{}

	// Populate the frontendlist by looking for all frontends in our env
	if err := r.FRE.Client.List(r.Ctx, frontendList, client.MatchingFields{"spec.envName": r.Frontend.Spec.EnvName}); err != nil {
		return nil, nil, err
	}

	configMaps := []*v1.ConfigMap{}

	// default config map, should be always created
	defaultNN := types.NamespacedName{
		Name:      r.Frontend.Spec.EnvName,
		Namespace: r.Frontend.Namespace,
	}

	defaultWidgetNN := types.NamespacedName{
		Name:      r.Frontend.Spec.EnvName + "-widget-registry",
		Namespace: r.Frontend.Namespace,
	}

	defaultBaseLayoutNN := types.NamespacedName{
		Name:      r.Frontend.Spec.EnvName + "-base-widget-dashboard-templates",
		Namespace: r.Frontend.Namespace,
	}

	// TODO: The conntext map should be configured via env variable from app interface
	frontendCFGContextName := "feo-context-cfg"
	widgetsCFGContextName := "widget-registry-cfg"
	baseLayoutsCFGContextName := "base-widget-dashboard-templates-cfg"
	if strings.Contains(r.Frontend.Namespace, "beta") {
		// separate stable and beta config map names
		// quick patch to see if we can separate the configurations
		frontendCFGContextName += "-beta"
	}
	additionalNN := []types.NamespacedName{}
	for _, n := range r.FrontendEnvironment.Spec.TargetNamespaces {
		additionalNN = append(additionalNN, types.NamespacedName{
			Name:      frontendCFGContextName,
			Namespace: n,
		})
	}

	// Return locale messages separately so translation changes stay out of the
	// deployment config hash and publication can reuse the exact generated bytes.
	localeMessages, err := r.setupLocaleMessages(frontendList)
	if err != nil {
		return nil, nil, err
	}
	r.localesJSON = r.advertisedLocales(localeMessages)
	localeBases := append([]types.NamespacedName{defaultNN}, additionalNN...)
	for _, locale := range slices.Sorted(maps.Keys(localeMessages)) {
		for _, baseNN := range localeBases {
			if err := r.createLocaleMessagesConfigMap(baseNN, locale, localeMessages[locale]); err != nil {
				return nil, nil, err
			}
		}
	}
	if err := r.pruneLocaleConfigMaps(localeBases, localeMessages); err != nil {
		return nil, nil, err
	}

	defaultCfgMap, err := r.createConfigMap(defaultNN, frontendList, true, nil)
	if err != nil {
		return nil, nil, err
	}
	configMaps = append(configMaps, defaultCfgMap)
	widgetCfgMap, err := r.createWidgetRegistryConfigMap(defaultWidgetNN, frontendList, true, nil)
	if err != nil {
		return nil, nil, err
	}
	configMaps = append(configMaps, widgetCfgMap)

	baseWidgetDashboardTemplatesConfigMap, err := r.createBaseWidgetDashboardTemplatesConfigMap(defaultBaseLayoutNN, frontendList, true, nil)
	if err != nil {
		return nil, nil, err
	}
	configMaps = append(configMaps, baseWidgetDashboardTemplatesConfigMap)

	for _, nn := range additionalNN {
		widgetsNN := types.NamespacedName{
			Name:      widgetsCFGContextName,
			Namespace: nn.Namespace,
		}
		baseLayoutsNN := types.NamespacedName{
			Name:      baseLayoutsCFGContextName,
			Namespace: nn.Namespace,
		}
		_, err = r.createConfigMap(nn, frontendList, true, defaultCfgMap)
		if err != nil {
			return nil, nil, err
		}
		_, err = r.createWidgetRegistryConfigMap(widgetsNN, frontendList, true, widgetCfgMap)
		if err != nil {
			return nil, nil, err
		}

		_, err = r.createBaseWidgetDashboardTemplatesConfigMap(baseLayoutsNN, frontendList, true, baseWidgetDashboardTemplatesConfigMap)
		if err != nil {
			return nil, nil, err
		}
	}

	return configMaps, localeMessages, nil
}

func (r *FrontendReconciliation) createBaseWidgetDashboardTemplatesConfigMap(nn types.NamespacedName, frontendList *crd.FrontendList, markForRestart bool, sourceConfigMap *v1.ConfigMap) (*v1.ConfigMap, error) {
	cfgMap := &v1.ConfigMap{}
	if err := r.Cache.Create(CoreConfig, nn, cfgMap); err != nil {
		return cfgMap, err
	}

	cacheMap := make(map[string]crd.Frontend)
	for _, frontend := range frontendList.Items {
		cacheMap[frontend.Name] = frontend
	}

	cfgMap = r.setupConfigMapWithLabels(nn, markForRestart)

	if sourceConfigMap != nil {
		r.Log.Info("Using data from existing config map", "targetConfigMapName", cfgMap.Name, "targetConfigMapNamespace", cfgMap.Namespace, "sourceConfigMapName", sourceConfigMap.Name, "sourceConfigMapNamespace", sourceConfigMap.Namespace)
		cfgMap.Data = sourceConfigMap.Data
	} else {
		baseWidgetDashboardTemplates := setupBaseWidgetDashboardTemplates(frontendList, len(r.FrontendEnvironment.Spec.EnabledLocales) > 0)

		baseWidgetDashboardTemplatesJSONData, err := json.Marshal(baseWidgetDashboardTemplates)
		if err != nil {
			return cfgMap, err
		}

		cfgMap.Data = map[string]string{}
		if len(baseWidgetDashboardTemplates) > 0 {
			cfgMap.Data["base-widget-dashboard-templates.json"] = string(baseWidgetDashboardTemplatesJSONData)
		}
	}

	if err := r.Cache.Update(CoreConfig, cfgMap); err != nil {
		return cfgMap, err
	}

	return cfgMap, nil
}

func (r *FrontendReconciliation) createWidgetRegistryConfigMap(nn types.NamespacedName, frontendList *crd.FrontendList, markForRestart bool, sourceConfigMap *v1.ConfigMap) (*v1.ConfigMap, error) {
	cfgMap := &v1.ConfigMap{}
	if err := r.Cache.Create(CoreConfig, nn, cfgMap); err != nil {
		return cfgMap, err
	}

	// Apply the common setup (annotations and labels)
	cfgMap = r.setupConfigMapWithLabels(nn, markForRestart)

	cacheMap := make(map[string]crd.Frontend)
	for _, frontend := range frontendList.Items {
		cacheMap[frontend.Name] = frontend
	}

	if sourceConfigMap != nil {
		r.Log.Info("Using data from existing config map", "targetConfigMapName", cfgMap.Name, "targetConfigMapNamespace", cfgMap.Namespace, "sourceConfigMapName", sourceConfigMap.Name, "sourceConfigMapNamespace", sourceConfigMap.Namespace)
		cfgMap.Data = sourceConfigMap.Data
	} else {
		widgetRegistry := setupWidgetRegistry(frontendList, len(r.FrontendEnvironment.Spec.EnabledLocales) > 0)

		widgetRegistryJSONData, err := json.Marshal(widgetRegistry)
		if err != nil {
			return cfgMap, err
		}

		cfgMap.Data = map[string]string{}
		if len(widgetRegistry) > 0 {
			cfgMap.Data["widget-registry.json"] = string(widgetRegistryJSONData)
		}
	}

	if err := r.Cache.Update(CoreConfig, cfgMap); err != nil {
		return cfgMap, err
	}

	return cfgMap, nil
}

func (r *FrontendReconciliation) createConfigMap(nn types.NamespacedName, frontendList *crd.FrontendList, markForRestart bool, sourceConfigMap *v1.ConfigMap) (*v1.ConfigMap, error) {
	cfgMap := &v1.ConfigMap{}
	if err := r.Cache.Create(CoreConfig, nn, cfgMap); err != nil {
		return cfgMap, err
	}

	// Apply the common setup (annotations and labels)
	cfgMap = r.setupConfigMapWithLabels(nn, markForRestart)

	// Create a map of frontend names to frontend objects
	cacheMap := make(map[string]crd.Frontend)
	for _, frontend := range frontendList.Items {
		cacheMap[frontend.Name] = frontend
	}

	if err := r.populateConfigMap(cfgMap, cacheMap, frontendList, sourceConfigMap); err != nil {
		return cfgMap, err
	}

	if err := r.Cache.Update(CoreConfig, cfgMap); err != nil {
		return cfgMap, err
	}
	return cfgMap, nil
}

func (r *FrontendReconciliation) populateConfigMap(cfgMap *v1.ConfigMap, cacheMap map[string]crd.Frontend, feList *crd.FrontendList, sourceConfigMap *v1.ConfigMap) error {
	cfgMap.SetOwnerReferences([]metav1.OwnerReference{r.FrontendEnvironment.MakeOwnerReference()})
	cfgMap.Data = map[string]string{}

	if sourceConfigMap != nil {
		r.Log.Info("Using data from existing config map", "targetConfigMapName", cfgMap.Name, "targetConfigMapNamespace", cfgMap.Namespace, "sourceConfigMapName", sourceConfigMap.Name, "sourceConfigMapNamespace", sourceConfigMap.Namespace)
		cfgMap.Data = sourceConfigMap.Data
		return nil
	}

	if r.FrontendEnvironment.Spec.GenerateNavJSON {
		if err := r.setupBundleData(cfgMap, cacheMap); err != nil {
			return err
		}
	}

	fedModules := make(map[string]crd.FedModule)
	if err := setupFedModules(r.FrontendEnvironment, feList, fedModules); err != nil {
		return fmt.Errorf("error setting up fedModules: %w", err)
	}

	searchIndex := setupSearchIndex(feList)

	serviceCategories, skippedTiles := setupServiceTilesData(feList, *r.FrontendEnvironment)

	bundles, skippedBundles, err := setupBundlesData(feList, *r.FrontendEnvironment)
	if err != nil {
		return err
	}

	// Collect API specs from all frontends
	apiSpecs := setupAPISpecs(feList)

	// Log information about collected API specs for debugging
	if len(apiSpecs) > 0 {
		r.Log.Info("Collected API specs for config map", "specCount", len(apiSpecs))
	}

	fedModulesJSONData, err := json.Marshal(fedModules)
	if err != nil {
		return err
	}

	searchIndexJSONData, err := json.Marshal(searchIndex)

	if err != nil {
		return err
	}

	serviceCategoriesJSONData, err := json.Marshal(serviceCategories)

	if err != nil {
		return err
	}

	bundlesJSONData, err := json.Marshal(bundles)
	if err != nil {
		return err
	}

	apiSpecsJSONData, err := json.Marshal(apiSpecs)
	if err != nil {
		return err
	}

	if len(skippedTiles) > 0 {
		r.Log.Info(fmt.Sprintf("Unable to find service categories for tiles: %s", strings.Join(skippedTiles, ",")))
	}

	if len(skippedBundles) > 0 {
		r.Log.Info(fmt.Sprintf("Unable to find bundle for nav items: %s", strings.Join(skippedBundles, ",")))
	}

	cfgMap.Data["fed-modules.json"] = string(fedModulesJSONData)
	cfgMap.Data["Caddyfile"] = caddyFileTemplate
	if len(searchIndex) > 0 {
		cfgMap.Data["search-index.json"] = string(searchIndexJSONData)
	}

	if len(serviceCategories) > 0 {
		cfgMap.Data["service-tiles.json"] = string(serviceCategoriesJSONData)
	}

	if len(bundles) > 0 {
		cfgMap.Data["bundles.json"] = string(bundlesJSONData)
	}

	if len(apiSpecs) > 0 {
		cfgMap.Data["api-specs.json"] = string(apiSpecsJSONData)
	}

	if r.FrontendEnvironment.Spec.Exports != nil && len(*r.FrontendEnvironment.Spec.Exports) > 0 {
		exportsJSONData, err := json.Marshal(*r.FrontendEnvironment.Spec.Exports)
		if err != nil {
			return err
		}
		cfgMap.Data["exports.json"] = string(exportsJSONData)
	}

	if len(r.localesJSON) > 0 {
		localesJSONData, err := json.Marshal(r.localesJSON)
		if err != nil {
			return err
		}
		cfgMap.Data["locales.json"] = string(localesJSONData)
	}

	// Generate SSO configuration
	ssoConfig := setupSSOConfig(r.FrontendEnvironment)
	ssoConfigJSONData, err := json.Marshal(ssoConfig)
	if err != nil {
		return err
	}
	cfgMap.Data["sso-config.json"] = string(ssoConfigJSONData)

	return nil
}

func (r *FrontendReconciliation) createServiceMonitor() error {

	// the monitor mode will default to "app-interface"
	ns := "openshift-customer-monitoring"

	if r.FrontendEnvironment.Spec.Monitoring.Mode == "local" {
		ns = r.Frontend.Namespace
	}

	nn := types.NamespacedName{
		Name:      r.Frontend.Name,
		Namespace: ns,
	}

	svcMonitor := &prom.ServiceMonitor{}
	if err := r.Cache.Create(MetricsServiceMonitor, nn, svcMonitor); err != nil {
		return err
	}

	labler := utils.GetCustomLabeler(map[string]string{"prometheus": r.FrontendEnvironment.Name}, nn, r.Frontend)
	labler(svcMonitor)
	svcMonitor.SetOwnerReferences([]metav1.OwnerReference{r.Frontend.MakeOwnerReference()})

	svcMonitor.Spec.Endpoints = []prom.Endpoint{{
		Path:     "/metrics",
		Port:     "metrics",
		Interval: prom.Duration("15s"),
	}}
	svcMonitor.Spec.NamespaceSelector = prom.NamespaceSelector{
		MatchNames: []string{r.Frontend.Namespace},
	}
	svcMonitor.Spec.Selector = metav1.LabelSelector{
		MatchLabels: map[string]string{
			"frontend": r.Frontend.Name,
		},
	}

	err := r.Cache.Update(MetricsServiceMonitor, svcMonitor)
	return err
}
