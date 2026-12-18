// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/resources"
)

func proxyNetEye(credentials string) *neteye.NetEye {
	return &neteye.NetEye{
		ObjectMeta: metav1.ObjectMeta{Name: "neteye", Namespace: neteye.NetEyeNamespace, UID: "neteye-uid"},
		Spec: neteye.NetEyeSpec{
			Identity:     neteye.NetEyeIdentitySpec{Hostname: "identity.example.com"},
			ElasticStack: &neteye.NetEyeElasticStackSpec{ElasticsearchEndpoints: []string{"https://elastic.example.com:9200"}},
			Proxy: &neteye.NetEyeProxySpec{
				HTTPProxy:             "http://proxy.example.com:3128",
				HTTPSProxy:            "http://proxy.example.com:3128",
				NoProxy:               []string{".example.org"},
				Addresses:             []string{"192.0.2.10"},
				CredentialsSecretName: credentials,
			},
		},
	}
}

func credentialsSecret(data map[string]string) *corev1.Secret {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: neteye.NetEyeNamespace, Name: "proxy-credentials"}, Data: map[string][]byte{}}
	for key, value := range data {
		secret.Data[key] = []byte(value)
	}
	return secret
}

func TestProxySettingsFor(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name        string
		ne          *neteye.NetEye
		objects     []client.Object
		wantURL     string
		wantMessage bool
	}{
		{name: "no proxy", ne: &neteye.NetEye{}},
		{name: "without credentials", ne: proxyNetEye(""), wantURL: "http://proxy.example.com:3128"},
		{name: "with credentials", ne: proxyNetEye("proxy-credentials"), objects: []client.Object{credentialsSecret(map[string]string{"username": "user", "password": "p@ss:w/rd"})}, wantURL: (&url.URL{Scheme: "http", User: url.UserPassword("user", "p@ss:w/rd"), Host: "proxy.example.com:3128"}).String()},
		{name: "missing credentials Secret", ne: proxyNetEye("proxy-credentials"), wantMessage: true},
		{name: "credentials without username", ne: proxyNetEye("proxy-credentials"), objects: []client.Object{credentialsSecret(map[string]string{"password": "secret"})}, wantMessage: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(tenantScheme(t)).WithObjects(tt.objects...).Build()
			settings, message, err := proxySettingsFor(ctx, c, tt.ne)
			if err != nil {
				t.Fatal(err)
			}
			if (message != "") != tt.wantMessage {
				t.Fatalf("message = %q, want a message %t", message, tt.wantMessage)
			}
			if tt.wantURL == "" {
				if settings != nil {
					t.Fatalf("settings = %+v, want none", settings)
				}
				return
			}
			if settings == nil || settings.HTTPProxy != tt.wantURL || settings.HTTPSProxy != tt.wantURL {
				t.Fatalf("settings = %+v, want URLs %q", settings, tt.wantURL)
			}
			if !slices.Equal(settings.Ports, []int64{3128}) || !slices.Equal(settings.Addresses, []string{"192.0.2.10"}) {
				t.Errorf("settings = %+v, want port 3128 and address 192.0.2.10", settings)
			}
		})
	}
}

func TestEnsureNamespaceProxyWritesInternalExclusions(t *testing.T) {
	ctx := context.Background()
	ne := proxyNetEye("")
	c := fake.NewClientBuilder().WithScheme(tenantScheme(t)).Build()
	proxy, message, err := ensureNamespaceProxy(ctx, c, ne, neteye.NetEyeNamespace, sharedNoProxy(ne), ownerReferenceFor(ne))
	if err != nil || message != "" || !proxy.Enabled() {
		t.Fatalf("ensureNamespaceProxy = %+v, %q, %v", proxy, message, err)
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: neteye.NetEyeNamespace, Name: resources.ProxySecretName}, secret); err != nil {
		t.Fatal(err)
	}
	noProxy := string(secret.Data["NO_PROXY"])
	for _, want := range []string{"neteye-kc-service", "otel-edot-gateway", "elastic.example.com", ".example.org", ".svc"} {
		if !slices.Contains(strings.Split(noProxy, ","), want) {
			t.Errorf("NO_PROXY %q has no %q", noProxy, want)
		}
	}
	// The identity hostname is not excluded from the proxy unless the user adds it to spec.proxy.noProxy.
	if slices.Contains(strings.Split(noProxy, ","), "identity.example.com") {
		t.Errorf("NO_PROXY %q has the identity hostname", noProxy)
	}
}
