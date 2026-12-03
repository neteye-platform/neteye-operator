// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package resources

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	HTTPToHTTPSRedirectRouteName = "redirect-http-to-https"
	gatewayHTTPListenerName      = "http"
	RouteKindHTTP                = "HTTPRoute"
	RouteKindGRPC                = "GRPCRoute"
)

// GatewayRef names the operator-managed Gateway that routes attach to.
type GatewayRef struct {
	Namespace string
	Name      string
}

// GatewayListener describes one per-component HTTPS listener on the shared
// Gateway, matched by SNI hostname and terminating TLS with its own Secret.
type GatewayListener struct {
	// Name is the listener name; routes attach to it via parentRef sectionName.
	Name string
	// Hostname is the SNI hostname served by this listener.
	Hostname string
	// TLSSecretName is the TLS Secret, in the Gateway namespace, terminating TLS.
	TLSSecretName string
	// RouteKind is the single route kind allowed on this listener.
	RouteKind string
	// RouteNamespaceSelector selects the namespaces whose routes may attach to
	// this listener. When nil, only routes in the Gateway namespace attach.
	RouteNamespaceSelector map[string]any
}

// EnsureGateway ensures a Gateway API Gateway exists. It exposes the cleartext
// HTTP listener used for the HTTP->HTTPS redirect and one HTTPS listener per
// supplied GatewayListener. An existing Gateway must already be controlled by
// owner; otherwise it is rejected and left unchanged.
func EnsureGateway(ctx context.Context, client client.Client, namespace string, name string, gatewayClassName string, annotations map[string]string, listeners []GatewayListener, owner metav1.OwnerReference) error {
	httpListener := map[string]any{
		"name":     gatewayHTTPListenerName,
		"protocol": "HTTP",
		"port":     int64(80),
		"allowedRoutes": map[string]any{
			"namespaces": map[string]any{
				"from": "Same",
			},
			"kinds": routeKinds(RouteKindHTTP),
		},
	}
	return ensureGateway(ctx, client, namespace, name, gatewayClassName, annotations, []any{httpListener}, listeners, owner)
}

// EnsureHTTPSGateway ensures a Gateway API Gateway with only the supplied
// HTTPS listeners: no cleartext listener, so the Gateway does not open port 80.
// An existing Gateway must already be controlled by owner.
func EnsureHTTPSGateway(ctx context.Context, client client.Client, namespace string, name string, gatewayClassName string, annotations map[string]string, listeners []GatewayListener, owner metav1.OwnerReference) error {
	return ensureGateway(ctx, client, namespace, name, gatewayClassName, annotations, nil, listeners, owner)
}

func ensureGateway(ctx context.Context, client client.Client, namespace string, name string, gatewayClassName string, annotations map[string]string, desiredListeners []any, listeners []GatewayListener, owner metav1.OwnerReference) error {
	for _, listener := range listeners {
		namespaces := map[string]any{"from": "Same"}
		if listener.RouteNamespaceSelector != nil {
			namespaces = map[string]any{"from": "Selector", "selector": listener.RouteNamespaceSelector}
		}
		desiredListeners = append(desiredListeners, map[string]any{
			"name":     listener.Name,
			"protocol": "HTTPS",
			"port":     int64(443),
			"hostname": listener.Hostname,
			"allowedRoutes": map[string]any{
				"namespaces": namespaces,
				"kinds":      routeKinds(listener.RouteKind),
			},
			"tls": map[string]any{
				"mode": "Terminate",
				"certificateRefs": []any{
					map[string]any{
						"kind":  "Secret",
						"group": "",
						"name":  listener.TLSSecretName,
					},
				},
			},
		})
	}

	desiredSpec := map[string]any{
		"gatewayClassName": gatewayClassName,
		"listeners":        desiredListeners,
	}
	if len(annotations) > 0 {
		desiredSpec["infrastructure"] = map[string]any{
			"annotations": stringMapToInterfaces(annotations),
		}
	}

	outcome, err := Apply(ctx, client, ObjectDefinition{
		GVK:       gatewayGVK(),
		Name:      name,
		Namespace: namespace,
		Spec:      desiredSpec,
		Owner:     &owner,
	})
	if err != nil {
		return err
	}
	log := logf.FromContext(ctx)
	switch outcome {
	case Unchanged:
		log.V(1).Info("Gateway had no drift", "namespace", namespace, "gateway", name, "gatewayClassName", gatewayClassName, "listeners", len(desiredListeners))
	case Updated:
		log.V(1).Info("Gateway reconciled", "namespace", namespace, "gateway", name, "gatewayClassName", gatewayClassName, "listeners", len(desiredListeners))
	case Created:
		log.Info("Gateway created", "namespace", namespace, "gateway", name, "gatewayClassName", gatewayClassName, "listeners", len(desiredListeners))
	}
	return nil
}

// EnsureHTTPToHTTPSRedirectRoute ensures the default Gateway HTTP listener
// redirects cleartext traffic to HTTPS.
func EnsureHTTPToHTTPSRedirectRoute(ctx context.Context, client client.Client, namespace string, gatewayName string, owner metav1.OwnerReference) error {
	desiredSpec := map[string]any{
		"parentRefs": []any{
			map[string]any{
				"name":        gatewayName,
				"sectionName": gatewayHTTPListenerName,
			},
		},
		"rules": []any{
			map[string]any{
				"filters": []any{
					map[string]any{
						"type": "RequestRedirect",
						"requestRedirect": map[string]any{
							"scheme":     "https",
							"statusCode": int64(301),
						},
					},
				},
			},
		},
	}

	return ensureHTTPRouteSpec(ctx, client, namespace, HTTPToHTTPSRedirectRouteName, desiredSpec, &owner)
}

// GatewayAddress returns the first address in the status of the Gateway, or
// "" when the Gateway does not exist or has no address yet.
func GatewayAddress(ctx context.Context, c client.Client, gateway GatewayRef) (string, error) {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(gatewayGVK())
	if err := c.Get(ctx, types.NamespacedName{Namespace: gateway.Namespace, Name: gateway.Name}, object); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return "", nil
		}
		return "", err
	}
	addresses, _, err := unstructured.NestedSlice(object.Object, "status", "addresses")
	if err != nil {
		return "", err
	}
	for _, raw := range addresses {
		if address, ok := raw.(map[string]any); ok {
			if value, _ := address["value"].(string); value != "" {
				return value, nil
			}
		}
	}
	return "", nil
}

// GatewayControlledBy reports whether the Gateway exists and owner controls
// it. A cluster without the Gateway API has no Gateway.
func GatewayControlledBy(ctx context.Context, c client.Client, gateway GatewayRef, owner metav1.OwnerReference) (bool, error) {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(gatewayGVK())
	if err := c.Get(ctx, types.NamespacedName{Namespace: gateway.Namespace, Name: gateway.Name}, object); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	return controlledBy(object, owner), nil
}

// DeleteOwnedGateways deletes every Gateway in namespace that owner controls.
// A cluster without the Gateway API has nothing to delete.
func DeleteOwnedGateways(ctx context.Context, c client.Client, namespace string, owner metav1.OwnerReference) error {
	return DeleteOwnedGatewaysExcept(ctx, c, namespace, "", owner)
}

// DeleteOwnedGatewaysExcept deletes every Gateway in namespace that owner
// controls, except the Gateway keep, such as the Gateways that owner created
// before it got another name. An empty keep deletes them all.
func DeleteOwnedGatewaysExcept(ctx context.Context, c client.Client, namespace, keep string, owner metav1.OwnerReference) error {
	gateways := &unstructured.UnstructuredList{}
	gateways.SetGroupVersionKind(gatewayGVK().GroupVersion().WithKind("GatewayList"))
	if err := c.List(ctx, gateways, client.InNamespace(namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	for i := range gateways.Items {
		gateway := &gateways.Items[i]
		if !controlledBy(gateway, owner) || keep != "" && gateway.GetName() == keep {
			continue
		}
		if err := c.Delete(ctx, gateway); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		logf.FromContext(ctx).Info("Gateway deleted", "namespace", namespace, "gateway", gateway.GetName())
	}
	return nil
}

func gatewayGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   "gateway.networking.k8s.io",
		Version: "v1",
		Kind:    "Gateway",
	}
}

func routeKinds(kinds ...string) []any {
	items := make([]any, 0, len(kinds))
	for _, kind := range kinds {
		items = append(items, map[string]any{"group": "gateway.networking.k8s.io", "kind": kind})
	}
	return items
}

func stringMapToInterfaces(values map[string]string) map[string]any {
	items := make(map[string]any, len(values))
	for key, value := range values {
		items[key] = value
	}
	return items
}
