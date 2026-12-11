package controllers

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	crd "github.com/RedHatInsights/frontend-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const pushCacheTargetsAnnotation = "pushcache-targets"
const pushCacheMirrorLabel = "frontend.cloud.redhat.com/pushcache-target-mirror"

type pushCacheTarget struct {
	SecretNamespace string `json:"secretNamespace"`
	SecretName      string `json:"secretName"`
	Bucket          string `json:"bucket"`
	Hostname        string `json:"hostname"`
	Port            string `json:"port"`
	Secure          bool   `json:"secure"`
	LocalSecret     string `json:"-"`
	Checksum        string `json:"-"`
}

// resolvePushCacheTargets mirrors only credentials to the upload namespace. The
// source Secret is never mounted directly across namespaces.
func (r *FrontendReconciliation) resolvePushCacheTargets() ([]pushCacheTarget, error) {
	targets := make([]pushCacheTarget, 0, len(r.FrontendEnvironment.Spec.PushCacheTargets))
	owners, err := r.pushCacheMirrorOwners()
	if err != nil {
		return nil, err
	}
	seen := map[types.NamespacedName]bool{}
	for _, target := range r.FrontendEnvironment.Spec.PushCacheTargets {
		ref := types.NamespacedName{Name: target.SecretRef.Name, Namespace: target.SecretRef.Namespace}
		if ref.Name == "" || ref.Namespace == "" || seen[ref] {
			return nil, fmt.Errorf("invalid or duplicate push cache target Secret reference %s", ref)
		}
		seen[ref] = true
		secret := &v1.Secret{}
		if err := r.Client.Get(r.Ctx, ref, secret); err != nil {
			return nil, fmt.Errorf("get push cache target Secret %s: %w", ref, err)
		}
		for _, key := range []string{"aws_access_key_id", "aws_secret_access_key", "aws_region", "bucket", "endpoint"} {
			if len(secret.Data[key]) == 0 {
				return nil, fmt.Errorf("push cache target Secret %s missing key %s", ref, key)
			}
		}
		endpoint := string(secret.Data["endpoint"])
		u, err := url.Parse("https://" + endpoint)
		if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(endpoint, "?#/@") || strings.HasSuffix(endpoint, ":") || (net.ParseIP(u.Hostname()) == nil && len(validation.IsDNS1123Subdomain(u.Hostname())) != 0) {
			return nil, fmt.Errorf("push cache target Secret %s has invalid endpoint", ref)
		}
		port := u.Port()
		if port == "" {
			port = "443"
		} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("push cache target Secret %s has invalid endpoint port", ref)
		}
		localName := pushCacheMirrorName(ref)
		data := map[string][]byte{"aws_access_key_id": secret.Data["aws_access_key_id"], "aws_secret_access_key": secret.Data["aws_secret_access_key"]}
		local := &v1.Secret{}
		nn := types.NamespacedName{Name: localName, Namespace: r.Frontend.Namespace}
		err = r.Client.Get(r.Ctx, nn, local)
		if k8serr.IsNotFound(err) {
			local = &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace, Labels: map[string]string{pushCacheMirrorLabel: "true"}, OwnerReferences: owners[localName]}, Type: v1.SecretTypeOpaque, Data: data}
			err = r.Client.Create(r.Ctx, local)
			if k8serr.IsAlreadyExists(err) {
				reader := r.APIReader
				if reader == nil {
					reader = r.Client
				}
				local = &v1.Secret{}
				err = reader.Get(r.Ctx, nn, local)
			}
		}
		if err == nil && (!reflect.DeepEqual(local.Data, data) || local.Labels[pushCacheMirrorLabel] != "true" || !reflect.DeepEqual(local.OwnerReferences, owners[localName])) {
			local.Data = data
			if local.Labels == nil {
				local.Labels = map[string]string{}
			}
			local.Labels[pushCacheMirrorLabel] = "true"
			local.OwnerReferences = owners[localName]
			err = r.Client.Update(r.Ctx, local)
		}
		if err != nil {
			return nil, fmt.Errorf("mirror push cache target Secret %s: %w", ref, err)
		}
		checksum := sha256.Sum256(append(append([]byte{}, data["aws_access_key_id"]...), append([]byte{0}, data["aws_secret_access_key"]...)...))
		targets = append(targets, pushCacheTarget{SecretNamespace: ref.Namespace, SecretName: ref.Name, Bucket: string(secret.Data["bucket"]), Hostname: u.Hostname(), Port: port, Secure: true, LocalSecret: localName, Checksum: fmt.Sprintf("%x", checksum)})
	}
	return targets, nil
}

func pushCacheMirrorName(ref types.NamespacedName) string {
	digest := sha256.Sum256([]byte(ref.Namespace + "/" + ref.Name))
	return fmt.Sprintf("pushcache-target-%x", digest[:12])
}

// Mirrors are shared between FrontendEnvironments in a namespace. Record all
// referring environments as owners, not merely the frontend that ran first.
func (r *FrontendReconciliation) pushCacheMirrorOwners() (map[string][]metav1.OwnerReference, error) {
	environments := &crd.FrontendEnvironmentList{}
	reader := r.configAssetsReader()
	if err := reader.List(r.Ctx, environments); err != nil {
		return nil, err
	}
	frontends := &crd.FrontendList{}
	if err := reader.List(r.Ctx, frontends, client.InNamespace(r.Frontend.Namespace)); err != nil {
		return nil, err
	}
	active := map[string]bool{}
	for _, frontend := range frontends.Items {
		if frontend.DeletionTimestamp.IsZero() {
			active[frontend.Spec.EnvName] = true
		}
	}
	if r.Frontend.DeletionTimestamp.IsZero() {
		active[r.Frontend.Spec.EnvName] = true
	}
	byName := map[string]crd.FrontendEnvironment{}
	for _, env := range environments.Items {
		byName[env.Name] = env
	}
	byName[r.FrontendEnvironment.Name] = *r.FrontendEnvironment
	owners := map[string][]metav1.OwnerReference{}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		if !active[name] {
			continue
		}
		env := byName[name]
		seen := map[string]bool{}
		for _, target := range env.Spec.PushCacheTargets {
			key := pushCacheMirrorName(types.NamespacedName{Name: target.SecretRef.Name, Namespace: target.SecretRef.Namespace})
			if seen[key] {
				continue
			}
			seen[key] = true
			if env.UID != "" {
				owners[key] = append(owners[key], metav1.OwnerReference{APIVersion: crd.GroupVersion.String(), Kind: "FrontendEnvironment", Name: env.Name, UID: env.UID})
			} else if _, ok := owners[key]; !ok {
				owners[key] = nil
			}
		}
	}
	return owners, nil
}

// Retain removed mirrors while any Job or Pod still references them. Foreground
// deletion of obsolete Jobs eventually makes them eligible for cleanup.
func (r *FrontendReconciliation) cleanupPushCacheMirrors() (bool, error) {
	owners, err := r.pushCacheMirrorOwners()
	if err != nil {
		return false, err
	}
	reader := r.configAssetsReader()
	secrets := &v1.SecretList{}
	if err := reader.List(r.Ctx, secrets, client.InNamespace(r.Frontend.Namespace), client.MatchingLabels{pushCacheMirrorLabel: "true"}); err != nil {
		return false, err
	}
	if len(secrets.Items) == 0 {
		return false, nil
	}
	jobs := &batchv1.JobList{}
	if err := reader.List(r.Ctx, jobs, client.InNamespace(r.Frontend.Namespace)); err != nil {
		return false, err
	}
	pods := &v1.PodList{}
	if err := reader.List(r.Ctx, pods, client.InNamespace(r.Frontend.Namespace)); err != nil {
		return false, err
	}
	used := map[string]bool{}
	collect := func(spec v1.PodSpec) {
		for _, c := range append(spec.InitContainers, spec.Containers...) {
			for _, env := range c.Env {
				if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
					used[env.ValueFrom.SecretKeyRef.Name] = true
				}
			}
		}
	}
	for _, job := range jobs.Items {
		collect(job.Spec.Template.Spec)
	}
	for _, pod := range pods.Items {
		collect(pod.Spec)
	}
	pending := false
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		refs, wanted := owners[secret.Name]
		switch {
		case !wanted && used[secret.Name]:
			pending = true
		case !wanted:
			if err := r.Client.Delete(r.Ctx, secret, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &secret.UID}}); client.IgnoreNotFound(err) != nil {
				return false, err
			}
		case !reflect.DeepEqual(refs, secret.OwnerReferences):
			secret.OwnerReferences = refs
			if err := r.Client.Update(r.Ctx, secret); err != nil {
				return false, err
			}
		}
	}
	return pending, nil
}

func pushCacheTargetsValue(targets []pushCacheTarget) string {
	if len(targets) == 0 {
		return ""
	}
	value, _ := json.Marshal(targets)
	return string(value)
}

func targetCredentialEnvVars(name string) []v1.EnvVar {
	return []v1.EnvVar{
		{Name: "PUSHCACHE_AWS_ACCESS_KEY_ID", ValueFrom: &v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: name}, Key: "aws_access_key_id"}}},
		{Name: "PUSHCACHE_AWS_SECRET_ACCESS_KEY", ValueFrom: &v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: name}, Key: "aws_secret_access_key"}}},
	}
}
