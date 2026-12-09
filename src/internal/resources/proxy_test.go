// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package resources

import (
	"context"
	"net/url"
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func testProxyURL(password string) string {
	return (&url.URL{Scheme: "http", User: url.UserPassword("user", password), Host: "proxy.example.com:3128"}).String()
}

func testProxySettings() *ProxySettings {
	return &ProxySettings{
		HTTPProxy:  testProxyURL("secret"),
		HTTPSProxy: testProxyURL("secret"),
		NoProxy:    []string{"10.0.0.0/8", ".svc"},
		Addresses:  []string{"192.0.2.10", "2001:db8::1"},
		Ports:      []int64{3128},
	}
}

func TestEnsureProxySecretLifecycle(t *testing.T) {
	ctx := context.Background()
	c := secretClient(t)
	key := client.ObjectKey{Namespace: "tenant", Name: ProxySecretName}

	proxy, err := EnsureProxySecret(ctx, c, "tenant", testProxySettings(), []string{"guacamole"}, tenantOwner())
	if err != nil {
		t.Fatal(err)
	}
	if !proxy.Enabled() {
		t.Fatal("proxy is not enabled")
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, key, secret); err != nil {
		t.Fatal(err)
	}
	if got, want := string(secret.Data["NO_PROXY"]), "localhost,127.0.0.1,::1,.svc,.cluster.local,guacamole,10.0.0.0/8"; got != want {
		t.Errorf("NO_PROXY = %q, want %q", got, want)
	}
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "no_proxy"} {
		if len(secret.Data[name]) == 0 {
			t.Errorf("the proxy Secret has no %s", name)
		}
	}
	if !controlledBy(secret, tenantOwner()) {
		t.Error("the proxy Secret is not controlled by the owner")
	}

	same, err := EnsureProxySecret(ctx, c, "tenant", testProxySettings(), []string{"guacamole"}, tenantOwner())
	if err != nil || same.Version != proxy.Version {
		t.Fatalf("second Ensure = %q, %v; want version %q", same.Version, err, proxy.Version)
	}
	changed := testProxySettings()
	changed.HTTPSProxy = testProxyURL("other")
	updated, err := EnsureProxySecret(ctx, c, "tenant", changed, []string{"guacamole"}, tenantOwner())
	if err != nil || updated.Version == proxy.Version {
		t.Fatalf("Ensure after a change = %q, %v; want a new version", updated.Version, err)
	}
	if err := c.Get(ctx, key, secret); err != nil || string(secret.Data["HTTPS_PROXY"]) != changed.HTTPSProxy {
		t.Fatalf("HTTPS_PROXY = %q, %v; want %q", secret.Data["HTTPS_PROXY"], err, changed.HTTPSProxy)
	}

	none, err := EnsureProxySecret(ctx, c, "tenant", nil, nil, tenantOwner())
	if err != nil || none.Enabled() {
		t.Fatalf("Ensure without a proxy = %+v, %v", none, err)
	}
	if err := c.Get(ctx, key, secret); !apierrors.IsNotFound(err) {
		t.Fatalf("the proxy Secret is still there: %v", err)
	}
}

func TestEnsureProxySecretKeepsForeignSecret(t *testing.T) {
	ctx := context.Background()
	foreign := &corev1.Secret{}
	foreign.Namespace, foreign.Name = "tenant", ProxySecretName
	c := secretClient(t, foreign)
	if _, err := EnsureProxySecret(ctx, c, "tenant", nil, nil, tenantOwner()); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(foreign), &corev1.Secret{}); err != nil {
		t.Fatalf("a Secret the owner does not control was deleted: %v", err)
	}
}

func TestProxyApplyToDeployment(t *testing.T) {
	proxy, err := EnsureProxySecret(context.Background(), secretClient(t), "tenant", testProxySettings(), nil, tenantOwner())
	if err != nil {
		t.Fatal(err)
	}
	deployment := &appsv1.Deployment{}
	deployment.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init"}}
	deployment.Spec.Template.Spec.Containers = []corev1.Container{{Name: "main", Env: []corev1.EnvVar{{Name: "KEEP", Value: "1"}}}}
	proxy.ApplyToDeployment(deployment)

	main := deployment.Spec.Template.Spec.Containers[0].Env
	if main[0].Name != "KEEP" || len(main) != 7 {
		t.Fatalf("container env = %+v, want KEEP and the six proxy variables", main)
	}
	for _, env := range main[1:] {
		if env.Value != "" || env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil || env.ValueFrom.SecretKeyRef.Name != ProxySecretName || env.ValueFrom.SecretKeyRef.Key != env.Name {
			t.Errorf("env %s does not read the proxy Secret: %+v", env.Name, env)
		}
	}
	if got := len(deployment.Spec.Template.Spec.InitContainers[0].Env); got != 6 {
		t.Errorf("init container has %d proxy variables, want 6", got)
	}
	if got := deployment.Spec.Template.Annotations[ProxyVersionAnnotation]; got != proxy.Version {
		t.Errorf("proxy annotation = %q, want %q", got, proxy.Version)
	}

	untouched := &appsv1.Deployment{}
	untouched.Spec.Template.Spec.Containers = []corev1.Container{{Name: "main"}}
	Proxy{}.ApplyToDeployment(untouched)
	if len(untouched.Spec.Template.Spec.Containers[0].Env) != 0 || untouched.Spec.Template.Annotations != nil {
		t.Errorf("no proxy changed the Deployment: %+v", untouched.Spec.Template)
	}
}

func TestProxyWithEgressRule(t *testing.T) {
	proxy := Proxy{Version: "v", Addresses: []string{"192.0.2.10", "2001:db8::1", "198.51.100.0/28"}, Ports: []int64{3128}}
	base := []any{map[string]any{"to": []any{}}}
	spec := proxy.WithEgressRule(map[string]any{"egress": base})
	egress := spec["egress"].([]any)
	if len(egress) != 2 || len(base) != 1 {
		t.Fatalf("egress = %#v, want the base rule and the proxy rule", egress)
	}
	rule := egress[1].(map[string]any)
	var cidrs []string
	for _, peer := range rule["to"].([]any) {
		cidrs = append(cidrs, peer.(map[string]any)["ipBlock"].(map[string]any)["cidr"].(string))
	}
	if want := []string{"192.0.2.10/32", "2001:db8::1/128", "198.51.100.0/28"}; !reflect.DeepEqual(cidrs, want) {
		t.Errorf("proxy cidrs = %v, want %v", cidrs, want)
	}
	if ports, want := rule["ports"], NetworkPolicyPorts("TCP", 3128); !reflect.DeepEqual(ports, want) {
		t.Errorf("proxy ports = %#v, want %#v", ports, want)
	}
	if got := (Proxy{}).WithEgressRule(map[string]any{"egress": base}); len(got["egress"].([]any)) != 1 {
		t.Errorf("no proxy added an egress rule: %#v", got)
	}
}
