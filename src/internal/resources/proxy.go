// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package resources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// ProxySecretName is the Secret, one in every namespace with workloads,
	// that holds the proxy environment variables. It holds the proxy URLs
	// with their credentials, which therefore never appear in a pod spec.
	ProxySecretName = "neteye-proxy"
	// ProxyVersionAnnotation rolls the pods when the proxy Secret changes.
	ProxyVersionAnnotation = "neteye.cloud/proxy-version"
)

// proxyDefaultNoProxy are the destinations that no workload reaches through
// the proxy: loopback and the Services of the cluster.
var proxyDefaultNoProxy = []string{"localhost", "127.0.0.1", "::1", ".svc", ".cluster.local"}

// ProxySettings is the proxy of a namespace, with the credentials already in
// its URLs.
type ProxySettings struct {
	HTTPProxy  string
	HTTPSProxy string
	NoProxy    []string
	// Addresses are the IP addresses or CIDRs of the proxy.
	Addresses []string
	// Ports are the TCP ports of the proxy URLs.
	Ports []int64
}

// Proxy is what the workloads of a namespace need to use the proxy. The zero
// value is no proxy.
type Proxy struct {
	// Version changes whenever the proxy Secret changes, and is empty without
	// a proxy.
	Version   string
	Addresses []string
	Ports     []int64
	envNames  []string
}

// Enabled reports whether the workloads use a proxy.
func (p Proxy) Enabled() bool {
	return p.Version != ""
}

// EnvVars reads the proxy variables from the proxy Secret of the namespace.
func (p Proxy) EnvVars() []corev1.EnvVar {
	env := make([]corev1.EnvVar, 0, len(p.envNames))
	for _, name := range p.envNames {
		env = append(env, corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: ProxySecretName},
			Key:                  name,
		}}})
	}
	return env
}

// KeycloakEnv is EnvVars in the shape of the env of a Keycloak resource.
func (p Proxy) KeycloakEnv() []any {
	env := make([]any, 0, len(p.envNames))
	for _, name := range p.envNames {
		env = append(env, map[string]any{"name": name, "secret": map[string]any{"name": ProxySecretName, "key": name}})
	}
	return env
}

// EgressRule allows the proxy addresses on the proxy ports, and is nil
// without a proxy.
func (p Proxy) EgressRule() map[string]any {
	if !p.Enabled() {
		return nil
	}
	to := make([]any, 0, len(p.Addresses))
	for _, address := range p.Addresses {
		to = append(to, map[string]any{"ipBlock": map[string]any{"cidr": proxyCIDR(address)}})
	}
	return map[string]any{"to": to, "ports": NetworkPolicyPorts("TCP", p.Ports...)}
}

// WithEgressRule appends the proxy rule to the egress rules of a
// NetworkPolicy spec, which it leaves as it is without a proxy.
func (p Proxy) WithEgressRule(spec map[string]any) map[string]any {
	rule := p.EgressRule()
	if rule == nil {
		return spec
	}
	egress, _ := spec["egress"].([]any)
	spec["egress"] = append(slices.Clone(egress), rule)
	return spec
}

// Annotate sets the proxy version on pod template annotations, so that the
// pods roll when the proxy changes. Without a proxy it leaves them as they are.
func (p Proxy) Annotate(annotations map[string]string) map[string]string {
	if !p.Enabled() {
		return annotations
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[ProxyVersionAnnotation] = p.Version
	return annotations
}

// ApplyToDeployment adds the proxy variables to every container of the
// Deployment and rolls its pods when the proxy changes. Without a proxy it
// leaves the Deployment as it is.
func (p Proxy) ApplyToDeployment(deployment *appsv1.Deployment) *appsv1.Deployment {
	if !p.Enabled() || deployment == nil {
		return deployment
	}
	template := &deployment.Spec.Template
	for i := range template.Spec.InitContainers {
		template.Spec.InitContainers[i].Env = append(template.Spec.InitContainers[i].Env, p.EnvVars()...)
	}
	for i := range template.Spec.Containers {
		template.Spec.Containers[i].Env = append(template.Spec.Containers[i].Env, p.EnvVars()...)
	}
	template.Annotations = p.Annotate(template.Annotations)
	return deployment
}

// EnsureProxySecret writes the proxy Secret of a namespace, which owner
// controls, and returns what the workloads of the namespace need. extraNoProxy
// are the destinations of the namespace that its workloads reach directly. A
// nil settings deletes the Secret and returns no proxy.
func EnsureProxySecret(ctx context.Context, c client.Client, namespace string, settings *ProxySettings, extraNoProxy []string, owner metav1.OwnerReference) (Proxy, error) {
	key := client.ObjectKey{Namespace: namespace, Name: ProxySecretName}
	live := &corev1.Secret{}
	err := c.Get(ctx, key, live)
	if err != nil && !apierrors.IsNotFound(err) {
		return Proxy{}, err
	}
	found := err == nil
	if settings == nil {
		if found && controlledBy(live, owner) {
			if err := c.Delete(ctx, live); err != nil && !apierrors.IsNotFound(err) {
				return Proxy{}, err
			}
		}
		return Proxy{}, nil
	}

	data := proxySecretData(settings, extraNoProxy)
	proxy := Proxy{Version: proxyDataVersion(data), Addresses: slices.Clone(settings.Addresses), Ports: slices.Clone(settings.Ports), envNames: sortedKeys(data)}
	if !found {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       namespace,
				Name:            ProxySecretName,
				Labels:          map[string]string{managedByLabel: managedByValue},
				OwnerReferences: []metav1.OwnerReference{owner},
			},
			Type: corev1.SecretTypeOpaque,
			Data: data,
		}
		return proxy, c.Create(ctx, secret)
	}
	ownerChanged, err := setControllerOwnerReference(live, owner)
	if err != nil {
		return Proxy{}, err
	}
	if secretDataEqual(live.Data, data) && !ownerChanged {
		return proxy, nil
	}
	live.Data = data
	return proxy, c.Update(ctx, live)
}

// proxySecretData sets every variable in upper and in lower case, since the
// programs in the workloads disagree on the one they read.
func proxySecretData(settings *ProxySettings, extraNoProxy []string) map[string][]byte {
	noProxy := mergeNoProxy(proxyDefaultNoProxy, extraNoProxy, settings.NoProxy)
	values := map[string]string{"NO_PROXY": strings.Join(noProxy, ",")}
	if settings.HTTPProxy != "" {
		values["HTTP_PROXY"] = settings.HTTPProxy
	}
	if settings.HTTPSProxy != "" {
		values["HTTPS_PROXY"] = settings.HTTPSProxy
	}
	data := make(map[string][]byte, 2*len(values))
	for name, value := range values {
		data[name] = []byte(value)
		data[strings.ToLower(name)] = []byte(value)
	}
	return data
}

func mergeNoProxy(lists ...[]string) []string {
	seen := map[string]struct{}{}
	merged := []string{}
	for _, list := range lists {
		for _, entry := range list {
			entry = strings.TrimSpace(entry)
			if _, ok := seen[entry]; ok || entry == "" {
				continue
			}
			seen[entry] = struct{}{}
			merged = append(merged, entry)
		}
	}
	return merged
}

func proxyDataVersion(data map[string][]byte) string {
	hash := sha256.New()
	for _, name := range sortedKeys(data) {
		hash.Write([]byte(name))
		hash.Write([]byte{0})
		hash.Write(data[name])
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))[:16]
}

func sortedKeys(data map[string][]byte) []string {
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// proxyCIDR turns a proxy address into the CIDR of an ipBlock.
func proxyCIDR(address string) string {
	if ip := net.ParseIP(address); ip != nil {
		if ip.To4() != nil {
			return address + "/32"
		}
		return address + "/128"
	}
	return address
}
