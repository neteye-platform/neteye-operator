// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"context"
	"fmt"
	"net/url"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/alyvix"
	"github.com/neteye-platform/neteye-operator/internal/elasticstack"
	"github.com/neteye-platform/neteye-operator/internal/keycloak"
	"github.com/neteye-platform/neteye-operator/internal/resources"
)

// proxySettingsFor resolves the proxy of the NetEye resource, with the
// credentials of its Secret in the URLs. It returns nil settings without a
// proxy, and a message instead of settings while the credentials Secret is
// missing or incomplete.
func proxySettingsFor(ctx context.Context, reader client.Reader, ne *neteye.NetEye) (*resources.ProxySettings, string, error) {
	spec := ne.Spec.Proxy
	if spec == nil {
		return nil, "", nil
	}
	var user *url.Userinfo
	if name := spec.CredentialsSecretName; name != "" {
		secret := &corev1.Secret{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: ne.Namespace, Name: name}, secret); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, fmt.Sprintf("waiting for the proxy credentials Secret %s/%s", ne.Namespace, name), nil
			}
			return nil, "", fmt.Errorf("read the proxy credentials Secret %s/%s: %w", ne.Namespace, name, err)
		}
		username := string(secret.Data[neteye.ProxyCredentialsUsernameKey])
		if username == "" {
			return nil, fmt.Sprintf("the proxy credentials Secret %s/%s has no %q key", ne.Namespace, name, neteye.ProxyCredentialsUsernameKey), nil
		}
		user = url.UserPassword(username, string(secret.Data[neteye.ProxyCredentialsPasswordKey]))
	}
	settings := &resources.ProxySettings{
		NoProxy:   slices.Clone(spec.NoProxy),
		Addresses: slices.Clone(spec.Addresses),
		Ports:     spec.Ports(),
	}
	var err error
	if settings.HTTPProxy, err = proxyURLWithUser(spec.HTTPProxy, user); err != nil {
		return nil, "", err
	}
	if settings.HTTPSProxy, err = proxyURLWithUser(spec.HTTPSProxy, user); err != nil {
		return nil, "", err
	}
	return settings, "", nil
}

func proxyURLWithUser(raw string, user *url.Userinfo) (string, error) {
	if raw == "" || user == nil {
		return raw, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse the proxy URL: %w", err)
	}
	u.User = user
	return u.String(), nil
}

// ensureNamespaceProxy writes the proxy Secret of a namespace from the proxy
// of the NetEye resource. A message means the proxy cannot be resolved yet,
// and the workloads of the namespace must wait for it.
func ensureNamespaceProxy(ctx context.Context, c client.Client, ne *neteye.NetEye, namespace string, extraNoProxy []string, owner metav1.OwnerReference) (resources.Proxy, string, error) {
	settings, message, err := proxySettingsFor(ctx, c, ne)
	if err != nil || message != "" {
		return resources.Proxy{}, message, err
	}
	proxy, err := resources.EnsureProxySecret(ctx, c, namespace, settings, extraNoProxy, owner)
	if err != nil {
		return resources.Proxy{}, "", fmt.Errorf("ensure the proxy Secret %s/%s: %w", namespace, resources.ProxySecretName, err)
	}
	return proxy, "", nil
}

// sharedNoProxy are the destinations that the shared workloads reach
// directly: the shared Services, the shared hostnames and Elasticsearch.
func sharedNoProxy(ne *neteye.NetEye) []string {
	entries := []string{
		keycloak.ServiceName,
		elasticstack.ServiceName,
		elasticstack.EDOTGatewayServiceName,
		keycloak.RouteHostname,
		elasticstack.GRPCRouteHostname,
		elasticstack.CrossTenantRouteHostname,
	}
	if ne.Spec.Identity.Hostname != "" {
		entries = append(entries, ne.Spec.Identity.Hostname)
	}
	if ne.Spec.ElasticStack != nil {
		for _, endpoint := range ne.Spec.ElasticStack.ElasticsearchEndpoints {
			if u, err := url.Parse(endpoint); err == nil && u.Hostname() != "" {
				entries = append(entries, u.Hostname())
			}
		}
	}
	return entries
}

// tenantNoProxy are the destinations that the workloads of a tenant reach
// directly: the RDP Services, the RDP hostname and the identity provider.
func tenantNoProxy(ne *neteye.NetEye, namespace string) []string {
	entries := []string{alyvix.ServiceName, alyvix.GuacdName, alyvix.Hostname(namespace), keycloak.RouteHostname}
	if ne.Spec.Identity.Hostname != "" {
		entries = append(entries, ne.Spec.Identity.Hostname)
	}
	return entries
}
