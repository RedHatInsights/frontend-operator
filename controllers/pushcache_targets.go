package controllers

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"strings"

	crd "github.com/RedHatInsights/frontend-operator/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const pushCacheTargetsAnnotation = "pushcache-targets"

type pushCacheTarget struct {
	SecretNamespace string `json:"secretNamespace"`
	SecretName      string `json:"secretName"`
	Bucket          string `json:"bucket"`
	Hostname        string `json:"hostname"`
	Port            string `json:"port"`
	LocalSecret     string `json:"localSecret"`
	KeyPrefix       string `json:"-"`
	Checksum        string `json:"-"`
}

func (t pushCacheTarget) valpopArgs() []string {
	return []string{"--bucket", t.Bucket, "--hostname", t.Hostname, "--port", t.Port, "--secure=true", "--username", "$(PUSHCACHE_AWS_ACCESS_KEY_ID)", "--password", "$(PUSHCACHE_AWS_SECRET_ACCESS_KEY)"}
}

func parseTargetEndpoint(endpoint string) (host, port string, err error) {
	host, port = endpoint, "443"
	if h, p, splitErr := net.SplitHostPort(endpoint); splitErr == nil {
		host, port = h, p
	}
	if n, convErr := strconv.Atoi(port); convErr != nil || n < 1 || n > 65535 {
		return "", "", fmt.Errorf("invalid port %q", port)
	}
	if net.ParseIP(host) == nil && len(validation.IsDNS1123Subdomain(host)) != 0 {
		return "", "", fmt.Errorf("invalid host %q", host)
	}
	return host, port, nil
}

func pushCacheMirrorName(environment string) string {
	name := "pushcache-targets-" + environment
	if len(name) > 253 || len(validation.IsDNS1123Subdomain(name)) != 0 {
		digest := sha256.Sum256([]byte(name))
		prefix := strings.TrimRight(name[:min(len(name), 35)], "-.")
		name = fmt.Sprintf("%s-%x", prefix, digest[:12])
	}
	return name
}

func pushCacheTargetID(ref types.NamespacedName) string {
	digest := sha256.Sum256([]byte(ref.Namespace + "/" + ref.Name))
	return fmt.Sprintf("%x", digest[:12])
}

func (r *FrontendReconciliation) deletePushCacheMirror() error {
	secret := &v1.Secret{}
	nn := types.NamespacedName{Name: pushCacheMirrorName(r.FrontendEnvironment.Name), Namespace: r.Frontend.Namespace}
	if err := r.Client.Get(r.Ctx, nn, secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if r.ownsConfigAsset(secret) {
		return client.IgnoreNotFound(r.Client.Delete(r.Ctx, secret, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &secret.UID}}))
	}
	return nil
}

// pruneStalePushCacheMirrors removes old environment mirrors after reassignment.
func (r *FrontendReconciliation) pruneStalePushCacheMirrors() error {
	secrets := &v1.SecretList{}
	if err := r.Client.List(r.Ctx, secrets, client.InNamespace(r.Frontend.Namespace)); err != nil {
		return err
	}
	var candidates []*v1.Secret
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		if !strings.HasPrefix(secret.Name, "pushcache-targets-") {
			continue
		}
		for _, owner := range secret.OwnerReferences {
			if owner.Kind == "FrontendEnvironment" && owner.Name != r.FrontendEnvironment.Name {
				candidates = append(candidates, secret)
				break
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	frontends := &crd.FrontendList{}
	if err := r.configAssetsReader().List(r.Ctx, frontends, client.InNamespace(r.Frontend.Namespace)); err != nil {
		return err
	}
	active := map[string]bool{r.FrontendEnvironment.Name: true}
	for _, frontend := range frontends.Items {
		if frontend.DeletionTimestamp.IsZero() {
			active[frontend.Spec.EnvName] = true
		}
	}
	for _, secret := range candidates {
		keep := false
		for _, owner := range secret.OwnerReferences {
			if owner.Kind == "FrontendEnvironment" && active[owner.Name] {
				keep = true
			}
		}
		if !keep {
			if err := client.IgnoreNotFound(r.Client.Delete(r.Ctx, secret, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &secret.UID}})); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolvePushCacheTargets validates all sources before converging the single mirror.
func (r *FrontendReconciliation) resolvePushCacheTargets() ([]pushCacheTarget, error) {
	if !r.FrontendEnvironment.Spec.EnablePushCache || len(r.FrontendEnvironment.Spec.PushCacheTargets) == 0 {
		return nil, r.deletePushCacheMirror()
	}
	name := pushCacheMirrorName(r.FrontendEnvironment.Name)
	targets := make([]pushCacheTarget, 0, len(r.FrontendEnvironment.Spec.PushCacheTargets))
	data := map[string][]byte{}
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
		host, port, err := parseTargetEndpoint(string(secret.Data["endpoint"]))
		if err != nil {
			return nil, fmt.Errorf("push cache target Secret %s has invalid endpoint: %w", ref, err)
		}
		id := pushCacheTargetID(ref)
		access, secretKey := secret.Data["aws_access_key_id"], secret.Data["aws_secret_access_key"]
		data[id+".aws_access_key_id"], data[id+".aws_secret_access_key"] = access, secretKey
		checksum := sha256.Sum256(append(append(append([]byte{}, access...), 0), secretKey...))
		targets = append(targets, pushCacheTarget{SecretNamespace: ref.Namespace, SecretName: ref.Name, Bucket: string(secret.Data["bucket"]), Hostname: host, Port: port, LocalSecret: name, KeyPrefix: id, Checksum: fmt.Sprintf("%x", checksum)})
	}
	nn := types.NamespacedName{Name: name, Namespace: r.Frontend.Namespace}
	owners := []metav1.OwnerReference{r.FrontendEnvironment.MakeOwnerReference()}
	local := &v1.Secret{}
	err := r.Client.Get(r.Ctx, nn, local)
	if k8serr.IsNotFound(err) {
		local = &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace, OwnerReferences: owners}, Type: v1.SecretTypeOpaque, Data: data}
		err = r.Client.Create(r.Ctx, local)
		if k8serr.IsAlreadyExists(err) {
			local = &v1.Secret{}
			err = r.configAssetsReader().Get(r.Ctx, nn, local)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("mirror push cache targets %s: %w", nn, err)
	}
	if !r.ownsConfigAsset(local) {
		return nil, fmt.Errorf("push cache mirror %s is not owned by this environment", nn)
	}
	if !reflect.DeepEqual(local.Data, data) || !reflect.DeepEqual(local.OwnerReferences, owners) {
		local.Data, local.OwnerReferences = data, owners
		if err := r.Client.Update(r.Ctx, local); err != nil {
			return nil, fmt.Errorf("update push cache mirror %s: %w", nn, err)
		}
	}
	return targets, nil
}

func pushCacheTargetsValue(targets []pushCacheTarget) string {
	if len(targets) == 0 {
		return ""
	}
	value, _ := json.Marshal(targets)
	return string(value)
}

func targetCredentialEnvVars(name, prefix string) []v1.EnvVar {
	return []v1.EnvVar{
		{Name: "PUSHCACHE_AWS_ACCESS_KEY_ID", ValueFrom: &v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: name}, Key: prefix + ".aws_access_key_id"}}},
		{Name: "PUSHCACHE_AWS_SECRET_ACCESS_KEY", ValueFrom: &v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: name}, Key: prefix + ".aws_secret_access_key"}}},
	}
}
