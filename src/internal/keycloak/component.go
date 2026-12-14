// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

// Package keycloak provides a component that manages the Keycloak Operator extension and its associated resources.
package keycloak

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/keycloakconfig"
	"github.com/neteye-platform/neteye-operator/internal/resources"
)

const (
	OperatorNamespace   = "keycloak-system"
	WorkloadNamespace   = "neteye-tenant-shared"
	HTTPRouteName       = "keycloak"
	RouteHostname       = "keycloak.neteyelocal"
	GatewayListenerName = "keycloak"
	TLSCertificateName  = "keycloak-tls"
	TLSSecretName       = "keycloak-tls-secret"
	InstanceName        = keycloakconfig.InstanceName
	ServiceName         = "neteye-kc-service"
	EgressPolicyName    = "neteye-kc-egress"
	IngressPolicyName   = "neteye-kc-ingress"
	HostPolicyName      = "neteye-kc-host-management"
	// InfinispanClusterName isolates this Keycloak instance's JGroups/Infinispan
	// cluster from any other Keycloak sharing the same database schema (e.g. a
	// bare-metal instance kept alive during a migration). Both instances write
	// JDBC_PING discovery rows keyed by cluster name; a shared default name
	// ("ISPN") makes each side's independently-formed view register its own
	// coordinator row, which the "cluster health check" reads as a split brain.
	InfinispanClusterName = keycloakconfig.InfinispanClusterName
	HTTPPort              = int64(8080)
	HTTPRelativePath      = keycloakconfig.HTTPRelativePath
	// OperatorSystemNamespace runs the NetEye operator itself, which reaches the
	// Keycloak Admin API in-cluster to reconcile KeycloakClient resources.
	OperatorSystemNamespace = "neteye-system"
	// UserCATruststorePath holds the optional user CA bundle inside the Keycloak
	// truststore folder, which the server scans recursively on startup.
	UserCATruststorePath = keycloakconfig.TruststoreFolder + "/neteye-user-ca"

	// AdminSecretName is the Secret the Keycloak Operator creates with the
	// bootstrap admin credentials of the Keycloak instance.
	AdminSecretName        = InstanceName + "-initial-admin"
	AdminSecretUsernameKey = "username"
	AdminSecretPasswordKey = "password"

	extensionName = "keycloak-operator"
	channel       = "fast"
	catalogName   = "operatorhubio"
	// operatorVersion must match the Keycloak release in the neteye-keycloak
	// image, which Keycloak requires for operator and server compatibility.
	operatorVersion = "26.8.2"
)

const (
	operatorReconcileInterval = 10 * time.Minute
	operatorRetryInterval     = 10 * time.Second
)

// Component ensures Keycloak-related cluster and namespaced resources exist.
type Component struct {
	client client.Client
	log    logr.Logger

	// AdminAPIFactory builds the Admin API client. Tests substitute it to point
	// at a stub server; when nil, NewAdminAPI is used.
	AdminAPIFactory AdminAPIFactory

	adminOnce     sync.Once
	adminProvider *AdminProvider
}

// admin returns the shared Admin API provider, built on first use so that
// AdminAPIFactory can still be set after construction.
func (c *Component) admin(namespace string) *AdminProvider {
	c.adminOnce.Do(func() {
		c.adminProvider = NewAdminProviderForNamespaces(c.client, namespace, namespace, false, c.AdminAPIFactory)
	})
	return c.adminProvider
}

func NewComponent(client client.Client, log logr.Logger) *Component {
	return &Component{client: client, log: log}
}

func (c *Component) NeedLeaderElection() bool {
	return true
}

func (c *Component) Start(ctx context.Context) error {
	log := c.log

	for attempt := 1; ; attempt++ {
		err := c.installOperator(ctx)
		if err == nil {
			log.Info("keycloak operator extension is installed", "extension", extensionName, "namespace", OperatorNamespace)
			break
		}
		log.Error(err, "keycloak operator extension installation failed; retrying", "attempt", attempt, "retryAfter", operatorRetryInterval)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(operatorRetryInterval):
		}
	}

	ticker := time.NewTicker(operatorReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := c.installOperator(ctx); err != nil {
				log.Error(err, "keycloak operator extension reconciliation failed")
			}
		}
	}
}

func (c *Component) installOperator(ctx context.Context) error {
	if err := c.EnsureOperatorExtension(ctx); err != nil {
		return fmt.Errorf("ensure keycloak extension: %w", err)
	}
	return nil
}

func (c *Component) EnsureOperatorExtension(ctx context.Context) error {
	outcome, err := resources.Apply(ctx, c.client, resources.ObjectDefinition{
		GVK:  clusterExtensionGVK(),
		Name: extensionName,
		Spec: clusterExtensionSpec(),
	})
	if err != nil {
		return err
	}
	switch outcome {
	case resources.Updated:
		c.log.Info("keycloak operator ClusterExtension reconciled", "extension", extensionName, "namespace", OperatorNamespace)
	case resources.Created:
		c.log.Info("keycloak operator ClusterExtension created", "extension", extensionName, "namespace", OperatorNamespace)
	}
	return nil
}

func clusterExtensionSpec() map[string]any {
	return map[string]any{
		"namespace": OperatorNamespace,
		"source": map[string]any{
			"sourceType": "Catalog",
			"catalog": map[string]any{
				"packageName": extensionName,
				"channels":    []any{channel},
				"version":     operatorVersion,
				// The API server default, set so the spec comparison matches.
				"upgradeConstraintPolicy": "CatalogProvided",
				"selector": map[string]any{
					"matchLabels": map[string]any{
						"olm.operatorframework.io/metadata.name": catalogName,
					},
				},
			},
		},
	}
}

// EnsureResources reconciles the identity component resources owned by the Keycloak
// integration: its TLS Certificate, Keycloak instance, and HTTPRoute. A nil
// gateway means the Gateway is managed outside the operator, so the
// Certificate and HTTPRoute are deleted instead.
func (c *Component) EnsureResources(ctx context.Context, namespace string, image string, caBundle resources.CABundleRef, identity neteye.NetEyeIdentitySpec, gateway *resources.GatewayRef, issuerRef resources.CertificateIssuerRef, proxy resources.Proxy, owner metav1.OwnerReference) (bool, string, error) {
	ctx = logf.IntoContext(ctx, c.log)
	if gateway != nil {
		if err := resources.EnsureCertificate(ctx, c.client, namespace, TLSCertificateName, TLSSecretName, RouteHostname, []string{RouteHostname}, issuerRef, &owner); err != nil {
			return false, "", fmt.Errorf("ensure tls certificate: %w", err)
		}
	} else if err := c.deleteGatewayResources(ctx, namespace, owner); err != nil {
		return false, "", err
	}
	if err := c.EnsureWorkloadNetworkPolicy(ctx, namespace, owner); err != nil {
		return false, "", fmt.Errorf("ensure keycloak workload network policy: %w", err)
	}
	if err := c.EnsureIngressNetworkPolicy(ctx, namespace, owner); err != nil {
		return false, "", fmt.Errorf("ensure keycloak ingress network policy: %w", err)
	}
	if err := c.EnsureHostManagementPolicy(ctx, namespace, owner); err != nil {
		return false, "", fmt.Errorf("ensure keycloak host management policy: %w", err)
	}
	if gateway != nil {
		certificateReady, certificateMessage, err := resources.IsCertificateReady(ctx, c.client, namespace, TLSCertificateName)
		if err != nil {
			return false, "", fmt.Errorf("check tls certificate readiness: %w", err)
		}
		if !certificateReady {
			return false, certificateMessage, nil
		}
	}
	if err := c.EnsureInstance(ctx, namespace, image, caBundle, identity, proxy, &owner); err != nil {
		return false, "", fmt.Errorf("ensure keycloak instance: %w", err)
	}
	if err := c.EnsurePodDisruptionBudget(ctx, namespace, owner); err != nil {
		return false, "", fmt.Errorf("ensure keycloak pod disruption budget: %w", err)
	}
	if gateway == nil {
		return true, "Keycloak is Ready", nil
	}

	// HACK: We must check for keycloak Ready before creating the HTTPRoute, because the Keycloak Operator will not
	// create the Service right away. If we create the HTTPRoute first, it will fail to find the Service and will not be
	// created, this is the Cilium's bug https://github.com/cilium/cilium/issues/47819.
	// This can be removed once updated to Cilium 1.20.0 or later, which fixes the issue.

	ready, message, err := c.IsReady(ctx, namespace)
	if err != nil {
		return false, "", fmt.Errorf("check keycloak readiness: %w", err)
	}
	if !ready {
		return false, message, nil
	}
	// END HACK

	if err := resources.EnsureHTTPRoute(ctx, c.client, namespace, HTTPRouteName, gateway.Namespace, gateway.Name, GatewayListenerName, []string{RouteHostname}, ServiceName, HTTPPort, &owner); err != nil {
		return false, "", fmt.Errorf("ensure http route: %w", err)
	}
	return true, "Keycloak is Ready", nil
}

func (c *Component) deleteGatewayResources(ctx context.Context, namespace string, owner metav1.OwnerReference) error {
	if err := resources.DeleteHTTPRoute(ctx, c.client, namespace, HTTPRouteName, owner); err != nil {
		return fmt.Errorf("delete http route: %w", err)
	}
	if err := resources.DeleteCertificate(ctx, c.client, namespace, TLSCertificateName, owner); err != nil {
		return fmt.Errorf("delete tls certificate: %w", err)
	}
	return nil
}

// IsReady reports whether the Keycloak Operator marked the Keycloak instance
// Ready. It does not wait; callers should requeue and check again later.
func (c *Component) IsReady(ctx context.Context, namespace string) (bool, string, error) {
	kc := &unstructured.Unstructured{}
	kc.SetGroupVersionKind(keycloakGVK())
	key := types.NamespacedName{Name: InstanceName, Namespace: namespace}
	if err := c.client.Get(ctx, key, kc); err != nil {
		if apierrors.IsNotFound(err) {
			return false, "waiting for Keycloak CR to be created", nil
		}
		return false, "", err
	}
	observedGeneration, found, err := unstructured.NestedInt64(kc.Object, "status", "observedGeneration")
	if err != nil {
		return false, "", err
	}
	if !found || observedGeneration < kc.GetGeneration() {
		return false, "waiting for Keycloak status to observe the latest generation", nil
	}

	return resources.ReadyConditionMessage(kc, "Keycloak")
}

// IsRealmReady reports whether the named KeycloakRealm has reached the Ready
// state, meaning its configuration — the password policy included — is live in
// Keycloak. It does not wait; callers should requeue and check again later.
func (c *Component) IsRealmReady(ctx context.Context, namespace, name string) (bool, string, error) {
	realm := &neteye.KeycloakRealm{}
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if err := c.client.Get(ctx, key, realm); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fmt.Sprintf("waiting for KeycloakRealm %q to be created", name), nil
		}
		return false, "", fmt.Errorf("get keycloak realm %q: %w", name, err)
	}
	if realm.Status.Status != neteye.ServiceStateReady {
		message := realm.Status.Message
		if message == "" {
			message = fmt.Sprintf("waiting for KeycloakRealm %q to be ready", name)
		}
		return false, message, nil
	}
	return true, "", nil
}

// IsUserReady reports whether the named KeycloakUser has reached the Ready
// state. It does not wait; callers should requeue and check again later.
func (c *Component) IsUserReady(ctx context.Context, namespace, name string) (bool, string, error) {
	user := &neteye.KeycloakUser{}
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if err := c.client.Get(ctx, key, user); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fmt.Sprintf("waiting for KeycloakUser %q to be created", name), nil
		}
		return false, "", fmt.Errorf("get keycloak user %q: %w", name, err)
	}
	if user.Status.Status != neteye.ServiceStateReady {
		message := user.Status.Message
		if message == "" {
			message = fmt.Sprintf("waiting for KeycloakUser %q to be ready", name)
		}
		return false, message, nil
	}
	return true, "", nil
}

func (c *Component) EnsureInstance(ctx context.Context, namespace, image string, caBundle resources.CABundleRef, identity neteye.NetEyeIdentitySpec, proxy resources.Proxy, owner *metav1.OwnerReference) error {
	userCAVersion, err := resources.UserCABundleVersion(ctx, c.client, namespace, caBundle)
	if err != nil {
		return fmt.Errorf("read user CA bundle: %w", err)
	}
	outcome, err := resources.Apply(ctx, c.client, resources.ObjectDefinition{
		GVK:       keycloakGVK(),
		Name:      InstanceName,
		Namespace: namespace,
		Spec:      withKeycloakProxy(keycloakInstanceSpec(image, caBundle, userCAVersion, identity), proxy),
		Owner:     owner,
	})
	if err != nil {
		return err
	}
	switch outcome {
	case resources.Updated:
		c.log.Info("keycloak instance reconciled", "namespace", namespace, "instance", InstanceName, "image", image)
	case resources.Created:
		c.log.Info("keycloak instance created", "namespace", namespace, "instance", InstanceName, "image", image)
	}
	return nil
}

func keycloakInstanceSpec(image string, caBundle resources.CABundleRef, userCAVersion string, identity neteye.NetEyeIdentitySpec) map[string]any {
	database := identity.DBConnection
	usernameSecret := database.EffectiveUsernameSecret()
	passwordSecret := database.EffectivePasswordSecret()
	spec := map[string]any{
		"instances":  int64(identityReplicas(identity)),
		"image":      image,
		"scheduling": keycloakScheduling(),
		"db": map[string]any{
			"vendor":   string(database.EffectiveVendor()),
			"host":     database.Host,
			"port":     int64(database.EffectivePort()),
			"database": database.EffectiveDBName(),
			"usernameSecret": map[string]any{
				"name": usernameSecret.Name,
				"key":  usernameSecret.Key,
			},
			"passwordSecret": map[string]any{
				"name": passwordSecret.Name,
				"key":  passwordSecret.Key,
			},
		},
		"http": map[string]any{
			"httpEnabled": true,
		},
		"ingress": map[string]any{
			"enabled": false,
		},
		"networkPolicy":  map[string]any{"enabled": false},
		"startOptimized": false,
		"update":         map[string]any{"strategy": "Auto"},
		"hostname": map[string]any{
			"hostname":           resourceURI(identity.Hostname),
			"strict":             true,
			"backchannelDynamic": true,
		},
		"proxy": map[string]any{
			"headers": "xforwarded",
		},
		"additionalOptions": keycloakAdditionalOptions(identity.AdditionalOptions, identity.Telemetry),
		"unsupported":       map[string]any{"podTemplate": keycloakPodTemplate(caBundle, userCAVersion)},
	}
	if features := keycloakFeatures(identity); len(features) > 0 {
		spec["features"] = map[string]any{"enabled": features}
	}
	if identityTelemetryEnabled(identity) {
		spec["telemetry"] = map[string]any{
			"endpoint":           "http://otel-edot-gateway:4317",
			"protocol":           "grpc",
			"serviceName":        "neteye-keycloak",
			"resourceAttributes": keycloakTelemetryResourceAttributes(identity.Telemetry.ResourceAttributes),
		}
	}
	if env := keycloakEnv(identity.PodExtraEnvVars); len(env) > 0 {
		spec["env"] = env
	}
	return spec
}

// withKeycloakProxy adds the proxy variables to the env of a Keycloak spec,
// after the extra variables of the identity, and rolls the Keycloak pods when
// the proxy changes. Without a proxy it leaves the spec as it is.
func withKeycloakProxy(spec map[string]any, proxy resources.Proxy) map[string]any {
	if !proxy.Enabled() {
		return spec
	}
	env, _ := spec["env"].([]any)
	spec["env"] = append(slices.Clone(env), proxy.KeycloakEnv()...)
	unsupported, _ := spec["unsupported"].(map[string]any)
	if unsupported == nil {
		return spec
	}
	template, _ := unsupported["podTemplate"].(map[string]any)
	if template == nil {
		return spec
	}
	metadata, _ := template["metadata"].(map[string]any)
	if metadata == nil {
		metadata = map[string]any{}
		template["metadata"] = metadata
	}
	annotations, _ := metadata["annotations"].(map[string]any)
	if annotations == nil {
		annotations = map[string]any{}
		metadata["annotations"] = annotations
	}
	annotations[resources.ProxyVersionAnnotation] = proxy.Version
	return spec
}

// keycloakPodTemplate overlays the pod template the Keycloak Operator generates
// so that Keycloak also trusts the optional user CA bundle. The Keycloak
// Operator builds its pod from this template and then prepends its own volumes
// and mounts, editing the first container by position: that entry therefore
// carries no name and declares only the mount Keycloak needs.
func keycloakPodTemplate(caBundle resources.CABundleRef, userCAVersion string) map[string]any {
	template := map[string]any{
		"spec": map[string]any{
			"containers": []any{map[string]any{
				"volumeMounts": []any{
					map[string]any{"name": resources.UserCABundleVolumeName, "mountPath": UserCATruststorePath, "readOnly": true},
				},
			}},
			"volumes": []any{
				map[string]any{"name": resources.UserCABundleVolumeName, "configMap": map[string]any{
					"name":     caBundle.Name,
					"optional": true,
					"items":    []any{map[string]any{"key": caBundle.Key, "path": resources.UserCABundleFile}},
				}},
			},
		},
	}
	if userCAVersion != "" {
		template["metadata"] = map[string]any{"annotations": map[string]any{resources.UserCABundleVersionAnnotation: userCAVersion}}
	}
	return template
}

func (c *Component) EnsureIngressNetworkPolicy(ctx context.Context, namespace string, owner metav1.OwnerReference) error {
	return resources.EnsureNetworkPolicy(ctx, c.client, namespace, IngressPolicyName, keycloakIngressNetworkPolicySpec(), owner)
}

func keycloakIngressNetworkPolicySpec() map[string]any {
	return map[string]any{
		"podSelector": keycloakPodSelector(),
		"policyTypes": []any{"Ingress"},
		"ingress": []any{
			// Infinispan cluster transport, scoped to Keycloak peers: a bare-metal
			// instance kept alive during a migration must not share session state.
			map[string]any{
				"from":  []any{map[string]any{"podSelector": keycloakPodSelector()}},
				"ports": resources.NetworkPolicyPorts("TCP", 7800, 57800),
			},
			// The operator calls the Keycloak Admin API to reconcile KeycloakClient
			// resources, so it needs its own way in through the default deny.
			map[string]any{
				"from":  []any{namespacePeer(OperatorSystemNamespace)},
				"ports": resources.NetworkPolicyPorts("TCP", HTTPPort),
			},
		},
	}
}

// namespacePeer matches every pod in a namespace.
func namespacePeer(namespace string) map[string]any {
	return map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": namespace}}}
}

// EnsurePodDisruptionBudget covers the Keycloak pods. The Keycloak Operator
// creates none, and already spreads the pods across nodes.
func (c *Component) EnsurePodDisruptionBudget(ctx context.Context, namespace string, owner metav1.OwnerReference) error {
	return resources.EnsurePodDisruptionBudget(ctx, c.client, namespace, InstanceName, keycloakPodLabels(), owner)
}

func (c *Component) EnsureHostManagementPolicy(ctx context.Context, namespace string, owner metav1.OwnerReference) error {
	return resources.EnsureNetworkPolicy(ctx, c.client, namespace, HostPolicyName, keycloakHostManagementPolicySpec(), owner)
}

// keycloakHostManagementPolicySpec admits the Gateway on the HTTP port. A
// NetworkPolicy can't select the Gateway's proxy, so the port is open to every
// source. Kubelet probes on the management port need no rule.
func keycloakHostManagementPolicySpec() map[string]any {
	return map[string]any{
		"podSelector": keycloakPodSelector(),
		"policyTypes": []any{"Ingress"},
		"ingress":     []any{map[string]any{"ports": resources.NetworkPolicyPorts("TCP", HTTPPort)}},
	}
}

// EnsureWorkloadNetworkPolicy reconciles the Keycloak egress policy.
func (c *Component) EnsureWorkloadNetworkPolicy(ctx context.Context, namespace string, owner metav1.OwnerReference) error {
	return resources.EnsureNetworkPolicy(ctx, c.client, namespace, EgressPolicyName, keycloakEgressNetworkPolicySpec(), owner)
}

// keycloakEgressNetworkPolicySpec allows every egress destination. Upstream
// identity providers (OIDC, SAML, LDAP federation) are configured in the Keycloak
// admin console, so the operator never learns their endpoints, and a provider may
// sit outside the cluster, on the node subnet, or in the cluster itself.
func keycloakEgressNetworkPolicySpec() map[string]any {
	return map[string]any{
		"podSelector": keycloakPodSelector(),
		"policyTypes": []any{"Egress"},
		"egress":      []any{map[string]any{}},
	}
}

func identityTelemetryEnabled(identity neteye.NetEyeIdentitySpec) bool {
	return identity.Telemetry != nil && (identity.Telemetry.LogsEnabled || identity.Telemetry.MetricsEnabled)
}

// keycloakFeatures lists the Keycloak features to enable: the ones the operator
// derives from the telemetry opt-in first, then the ones requested in the NetEye
// spec. Operator-managed features are never taken from the spec; the validating
// webhook rejects them, and skipping them keeps a stale resource consistent.
func keycloakFeatures(identity neteye.NetEyeIdentitySpec) []any {
	names := make([]string, 0, len(identity.EnabledFeatures)+2)
	if identityTelemetryEnabled(identity) {
		names = append(names, keycloakTelemetryFeatures(identity.Telemetry)...)
	}
	for _, feature := range identity.EnabledFeatures {
		if keycloakconfig.IsManagedFeature(feature) {
			continue
		}
		names = append(names, feature)
	}
	features := make([]any, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, duplicate := seen[name]; duplicate {
			continue
		}
		seen[name] = struct{}{}
		features = append(features, name)
	}
	return features
}

func keycloakTelemetryFeatures(telemetry *neteye.NetEyeIdentityTelemetrySpec) []string {
	features := make([]string, 0, 2)
	if telemetry.LogsEnabled {
		features = append(features, keycloakconfig.FeatureOpenTelemetryLogs)
	}
	if telemetry.MetricsEnabled {
		features = append(features, keycloakconfig.FeatureOpenTelemetryMetrics)
	}
	return features
}

func keycloakTelemetryResourceAttributes(attributes map[string]string) map[string]any {
	merged := make(map[string]any, len(attributes)+1)
	merged["data_stream.namespace"] = "neteye_system_internal"
	for key, value := range attributes {
		merged[key] = value
	}
	return merged
}

// keycloakScheduling prefers one Keycloak pod per node. The Keycloak Operator's
// default topology spread also keys on zones, so on nodes without a zone label
// the scheduler ignores it. Setting only the affinity keeps that default.
func keycloakScheduling() map[string]any {
	return map[string]any{"affinity": map[string]any{"podAntiAffinity": map[string]any{
		"preferredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
			"weight":          int64(100),
			"podAffinityTerm": map[string]any{"labelSelector": keycloakPodSelector(), "topologyKey": "kubernetes.io/hostname"},
		}},
	}}}
}

// keycloakPodLabels match the pods the Keycloak Operator runs for the instance.
func keycloakPodLabels() map[string]string {
	return map[string]string{
		"app":                          "keycloak",
		"app.kubernetes.io/instance":   InstanceName,
		"app.kubernetes.io/managed-by": "keycloak-operator",
	}
}

func keycloakPodSelector() map[string]any {
	labels := map[string]any{}
	for key, value := range keycloakPodLabels() {
		labels[key] = value
	}
	return map[string]any{"matchLabels": labels}
}

func identityReplicas(identity neteye.NetEyeIdentitySpec) int32 {
	if identity.Replicas == 0 {
		return 1
	}
	return identity.Replicas
}

func resourceURI(hostname string) string {
	return "https://" + hostname + HTTPRelativePath
}

func keycloakEnv(values []neteye.NetEyeEnvVar) []any {
	env := make([]any, 0, len(values))
	for _, value := range values {
		env = append(env, nameValue(value.Name, value.Value))
	}
	return env
}

func keycloakAdditionalOptions(values []neteye.NetEyeKeycloakOption, telemetry *neteye.NetEyeIdentityTelemetrySpec) []any {
	managedOptions := keycloakconfig.ManagedOptions()
	options := make([]any, 0, len(managedOptions)+len(values)+3)
	for _, option := range managedOptions {
		if option.EmitAsServerOption {
			options = append(options, nameValue(option.Name, option.Value))
		}
	}
	for _, option := range values {
		if keycloakconfig.IsManagedOption(option.Name) {
			continue
		}
		options = append(options, nameValue(option.Name, option.Value))
	}
	if telemetry != nil && telemetry.LogsEnabled {
		options = append(options, nameValue("telemetry-logs-enabled", "true"))
	}
	if telemetry != nil && telemetry.MetricsEnabled {
		options = append(options, nameValue("telemetry-metrics-enabled", "true"), nameValue("metrics-enabled", "true"))
	}
	return options
}

func nameValue(name, value string) map[string]any {
	return map[string]any{"name": name, "value": value}
}

func keycloakGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   "k8s.keycloak.org",
		Version: "v2beta1",
		Kind:    "Keycloak",
	}
}

func clusterExtensionGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   "olm.operatorframework.io",
		Version: "v1",
		Kind:    "ClusterExtension",
	}
}
