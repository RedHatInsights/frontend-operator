package controllers

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strings"

	v1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const pushCacheTargetsAnnotation = "pushcache-targets"

type pushCacheTarget struct {
	SecretNamespace string `json:"secretNamespace"`
	SecretName      string `json:"secretName"`
	Bucket          string `json:"bucket"`
	Region          string `json:"region"`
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
		if !strings.Contains(endpoint, "://") {
			endpoint = "https://" + endpoint
		}
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("push cache target Secret %s has invalid endpoint", ref)
		}
		port := u.Port()
		if port == "" {
			port = "443"
			if u.Scheme == "http" {
				port = "80"
			}
		}
		digest := sha256.Sum256([]byte(ref.Namespace + "/" + ref.Name))
		localName := fmt.Sprintf("pushcache-target-%x", digest[:12])
		data := map[string][]byte{"aws_access_key_id": secret.Data["aws_access_key_id"], "aws_secret_access_key": secret.Data["aws_secret_access_key"]}
		local := &v1.Secret{}
		nn := types.NamespacedName{Name: localName, Namespace: r.Frontend.Namespace}
		err = r.Client.Get(r.Ctx, nn, local)
		if k8serr.IsNotFound(err) {
			local = &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace}, Type: v1.SecretTypeOpaque, Data: data}
			err = r.Client.Create(r.Ctx, local)
		} else if err == nil && !reflect.DeepEqual(local.Data, data) {
			local.Data = data
			err = r.Client.Update(r.Ctx, local)
		}
		if err != nil {
			return nil, fmt.Errorf("mirror push cache target Secret %s: %w", ref, err)
		}
		checksum := sha256.Sum256(append(append([]byte{}, data["aws_access_key_id"]...), append([]byte{0}, data["aws_secret_access_key"]...)...))
		targets = append(targets, pushCacheTarget{SecretNamespace: ref.Namespace, SecretName: ref.Name, Bucket: string(secret.Data["bucket"]), Region: string(secret.Data["aws_region"]), Hostname: u.Hostname(), Port: port, Secure: u.Scheme == "https", LocalSecret: localName, Checksum: fmt.Sprintf("%x", checksum)})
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

func targetCredentialEnvVars(name string) []v1.EnvVar {
	return []v1.EnvVar{
		{Name: "PUSHCACHE_AWS_ACCESS_KEY_ID", ValueFrom: &v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: name}, Key: "aws_access_key_id"}}},
		{Name: "PUSHCACHE_AWS_SECRET_ACCESS_KEY", ValueFrom: &v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: name}, Key: "aws_secret_access_key"}}},
	}
}
