// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package elasticstack

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/keycloakconfig"
	"github.com/neteye-platform/neteye-operator/internal/resources"
)

func TestOTelCollectorBuildsIsolatedIngressResources(t *testing.T) {
	namespace := "telemetry"
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(collectorPrerequisites(namespace)...).Build()
	outcome := NewOTelCollectorComponent(c).Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{Replicas: 2}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "collector-image", testCABundle, issuerRef(), resources.Proxy{}, owner())
	if outcome.Phase != PhaseProgressing || outcome.Reason != ReasonCertificateNotReady || !strings.Contains(outcome.Message, "TLS Certificate") {
		t.Fatalf("outcome=%+v", outcome)
	}
	deployment := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: DeploymentName}, deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 2 || deployment.Spec.Selector == nil || deployment.Spec.Selector.MatchLabels["app"] != collectorAppLabel {
		t.Fatalf("deployment=%#v", deployment.Spec)
	}
	if got := deployment.Spec.Template.Spec.Containers[0].Image; got != "collector-image" {
		t.Fatalf("image=%q", got)
	}
	if apiKey := findEnv(deployment.Spec.Template.Spec.Containers[0].Env, "ELASTICSEARCH_API_KEY"); apiKey == nil || apiKey.Value != "" || apiKey.ValueFrom == nil || apiKey.ValueFrom.SecretKeyRef == nil {
		t.Fatalf("collector must mount Elasticsearch API key as a SecretKeyRef: %+v", apiKey)
	}
	if oidc := findEnv(deployment.Spec.Template.Spec.Containers[0].Env, "OIDC_ISSUER"); oidc == nil || oidc.Value != "https://identity.example.com/auth/realms/master" {
		t.Fatalf("OIDC_ISSUER env = %+v", oidc)
	}
	if endpoints := findEnv(deployment.Spec.Template.Spec.Containers[0].Env, "ELASTICSEARCH_ENDPOINTS"); endpoints == nil || endpoints.Value != `["https://192.0.2.10:9200"]` {
		t.Fatalf("collector Elasticsearch endpoints env = %+v", endpoints)
	}
	if len(deployment.Spec.Template.Spec.Containers[0].EnvFrom) != 0 {
		t.Fatalf("collector must not use envFrom: %#v", deployment.Spec.Template.Spec.Containers[0].EnvFrom)
	}
	assertMissing(t, c, namespace, VariablesConfigMapName, &corev1.ConfigMap{})
	if findVolume(deployment.Spec.Template.Spec.Volumes, "config").ConfigMap.Name != ConfigMapName {
		t.Fatal("collector config-file ConfigMap is not mounted")
	}
	assertPipelineReferences(t, configMap(t, c, namespace, ConfigMapName).Data["otel-collector-config.yaml"], true)
	assertCollectorBatching(t, configMap(t, c, namespace, ConfigMapName).Data["otel-collector-config.yaml"])
	service := &corev1.Service{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: ServiceName}, service); err != nil {
		t.Fatal(err)
	}
	if service.Spec.Selector["app"] != collectorAppLabel {
		t.Fatalf("service selector=%v", service.Spec.Selector)
	}
	assertPolicySelector(t, c, namespace, IngressPolicyName, collectorAppLabel)
	assertPolicySelector(t, c, namespace, EgressPolicyName, collectorAppLabel)
	assertPodPeer(t, c, namespace, EgressPolicyName, "egress", "to", edotGatewayAppLabel)
}

func TestOTelCollectorPrerequisitesAndInvalidSpecDoNotCreateWorkloads(t *testing.T) {
	namespace := "telemetry"
	for _, test := range []struct {
		name    string
		spec    *neteye.NetEyeOtelCollectorSpec
		objects []client.Object
	}{
		{"missing basic auth", &neteye.NetEyeOtelCollectorSpec{}, []client.Object{rootCA(namespace)}},
		{"empty htpasswd", &neteye.NetEyeOtelCollectorSpec{}, []client.Object{basicAuth(namespace, nil), rootCA(namespace)}},
		{"missing api key", &neteye.NetEyeOtelCollectorSpec{}, []client.Object{basicAuth(namespace, map[string][]byte{"htpasswd": []byte("hash")}), rootCA(namespace)}},
		{"negative replicas", &neteye.NetEyeOtelCollectorSpec{Replicas: -1}, collectorPrerequisites(namespace)},
		{"invalid identity hostname", &neteye.NetEyeOtelCollectorSpec{}, collectorPrerequisites(namespace)},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(test.objects...).Build()
			identity := "identity.example.com"
			if test.name == "invalid identity hostname" {
				identity = "https://identity.example.com"
			}
			outcome := NewOTelCollectorComponent(c).Ensure(context.Background(), namespace, test.spec, []string{"https://192.0.2.10:9200"}, identity, gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner())
			if outcome.Phase != PhaseDegraded || outcome.Reason == "" || outcome.Message == "" {
				t.Fatalf("outcome=%+v", outcome)
			}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: DeploymentName}, &appsv1.Deployment{}); err == nil {
				t.Fatal("workload created before valid prerequisites")
			}
		})
	}
}

// staleConfigMapCache hides ConfigMaps from reads, as an informer cache does
// right after the operator creates one.
func staleConfigMapCache() interceptor.Funcs {
	return interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.ConfigMap); ok {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, key.Name)
		}
		return c.Get(ctx, key, obj, opts...)
	}}
}

func TestTelemetryConfigMapCreationToleratesStaleCache(t *testing.T) {
	namespace := "telemetry"
	assertConfigVersion := func(t *testing.T, c client.Client, deploymentName, configMapName string) {
		t.Helper()
		deployment := &appsv1.Deployment{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: deploymentName}, deployment); err != nil {
			t.Fatal(err)
		}
		if got, want := deployment.Spec.Template.Annotations["neteye.cloud/config-resource-version"], configMap(t, c, namespace, configMapName).ResourceVersion; got != want {
			t.Fatalf("config-resource-version=%q, want %q", got, want)
		}
	}

	t.Run("collector", func(t *testing.T) {
		base := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(collectorPrerequisites(namespace)...).Build()
		outcome := NewOTelCollectorComponent(interceptor.NewClient(base, staleConfigMapCache())).Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner())
		if outcome.Phase != PhaseProgressing {
			t.Fatalf("outcome=%+v", outcome)
		}
		assertConfigVersion(t, base, DeploymentName, ConfigMapName)
	})
	t.Run("edot gateway", func(t *testing.T) {
		spec := &neteye.NetEyeEDOTGatewaySpec{APIKeySecret: &neteye.NetEyeSecretKeySelector{Name: "elastic-key", Key: "key"}, RootCASecretName: "elastic-ca"}
		base := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "elastic-key"}, Data: map[string][]byte{"key": []byte("value")}}, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "elastic-ca"}, Data: map[string][]byte{"tls.crt": []byte("ca")}}).Build()
		outcome := NewEDOTGatewayComponent(interceptor.NewClient(base, staleConfigMapCache())).Ensure(context.Background(), namespace, spec, []string{"https://198.51.100.23:9243"}, "image", false, resources.Proxy{}, owner())
		if outcome.Phase != PhaseProgressing || outcome.Reason != ReasonDeploymentNotAvailable {
			t.Fatalf("outcome=%+v", outcome)
		}
		assertConfigVersion(t, base, EDOTGatewayDeploymentName, EDOTGatewayConfigMapName)
	})
}

func TestStalledTelemetryRolloutIsDegraded(t *testing.T) {
	namespace := "telemetry"
	spec := &neteye.NetEyeEDOTGatewaySpec{APIKeySecret: &neteye.NetEyeSecretKeySelector{Name: "elastic-key", Key: "key"}, RootCASecretName: "elastic-ca"}
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithStatusSubresource(&appsv1.Deployment{}).WithObjects(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "elastic-key"}, Data: map[string][]byte{"key": []byte("value")}}, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "elastic-ca"}, Data: map[string][]byte{"tls.crt": []byte("ca")}}).Build()
	component := NewEDOTGatewayComponent(c)
	if outcome := component.Ensure(context.Background(), namespace, spec, []string{"https://198.51.100.23:9243"}, "image", false, resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("first pass outcome=%+v", outcome)
	}
	deployment := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: EDOTGatewayDeploymentName}, deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, UpdatedReplicas: 1, Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded", Message: "ReplicaSet has timed out progressing."}}}
	if err := c.Status().Update(context.Background(), deployment); err != nil {
		t.Fatal(err)
	}
	outcome := component.Ensure(context.Background(), namespace, spec, []string{"https://198.51.100.23:9243"}, "image", false, resources.Proxy{}, owner())
	if outcome.Phase != PhaseDegraded || outcome.Reason != ReasonDeploymentStalled || !strings.Contains(outcome.Message, "timed out progressing") {
		t.Fatalf("outcome=%+v", outcome)
	}
}

func TestEDOTGatewayBuildsElasticsearchBoundary(t *testing.T) {
	namespace := "telemetry"
	spec := &neteye.NetEyeEDOTGatewaySpec{Replicas: 2, APIKeySecret: &neteye.NetEyeSecretKeySelector{Name: "elastic-key", Key: "key"}, RootCASecretName: "elastic-ca"}
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "elastic-key"}, Data: map[string][]byte{"key": []byte("value")}}, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "elastic-ca"}, Data: map[string][]byte{"tls.crt": []byte("ca")}}).Build()
	outcome := NewEDOTGatewayComponent(c).Ensure(context.Background(), namespace, spec, []string{"https://198.51.100.23:9243"}, "gateway-image", false, resources.Proxy{}, owner())
	if outcome.Phase != PhaseProgressing || outcome.Reason != ReasonDeploymentNotAvailable {
		t.Fatalf("outcome=%+v", outcome)
	}
	deployment := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: EDOTGatewayDeploymentName}, deployment); err != nil {
		t.Fatal(err)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	if container.Image != "gateway-image" || deployment.Spec.Selector.MatchLabels["app"] != edotGatewayAppLabel || findEnv(container.Env, "ELASTICSEARCH_API_KEY") == nil {
		t.Fatalf("deployment=%#v", deployment.Spec)
	}
	if len(container.Ports) != 3 || container.Ports[0].ContainerPort != 13133 || container.StartupProbe == nil || container.ReadinessProbe == nil || container.LivenessProbe == nil {
		t.Fatalf("gateway ports/probes=%#v", container)
	}
	if findVolume(deployment.Spec.Template.Spec.Volumes, "root-ca").Secret.SecretName != "elastic-ca" {
		t.Fatal("gateway root CA was not mounted")
	}
	if endpoints := findEnv(container.Env, "ELASTICSEARCH_ENDPOINTS"); endpoints == nil || endpoints.Value != `["https://198.51.100.23:9243"]` {
		t.Fatalf("ELASTICSEARCH_ENDPOINTS env = %+v", endpoints)
	}
	if apiKey := findEnv(container.Env, "ELASTICSEARCH_API_KEY"); apiKey == nil || apiKey.Value != "" || apiKey.ValueFrom == nil || apiKey.ValueFrom.SecretKeyRef == nil {
		t.Fatalf("ELASTICSEARCH_API_KEY must be a SecretKeyRef with no inline value: %+v", apiKey)
	}
	if len(container.EnvFrom) != 0 {
		t.Fatalf("edot must not use envFrom: %#v", container.EnvFrom)
	}
	assertMissing(t, c, namespace, EDOTGatewayVariablesConfigMapName, &corev1.ConfigMap{})
	if findVolume(deployment.Spec.Template.Spec.Volumes, "config").ConfigMap.Name != EDOTGatewayConfigMapName {
		t.Fatal("edot config-file ConfigMap is not mounted")
	}
	assertPipelineReferences(t, configMap(t, c, namespace, EDOTGatewayConfigMapName).Data["edot-gateway-config.yaml"], true)
	assertNoExporterMapping(t, configMap(t, c, namespace, EDOTGatewayConfigMapName).Data["edot-gateway-config.yaml"])
	assertEDOTPipelineTopology(t, configMap(t, c, namespace, EDOTGatewayConfigMapName).Data["edot-gateway-config.yaml"])
	assertPolicySelector(t, c, namespace, EDOTGatewayIngressPolicyName, edotGatewayAppLabel)
	assertPolicySelector(t, c, namespace, EDOTGatewayEgressPolicyName, edotGatewayAppLabel)
	assertPodPeer(t, c, namespace, EDOTGatewayIngressPolicyName, "ingress", "from", collectorAppLabel)
}

func TestEDOTGatewayIngressPolicyAddsOnlyEnabledIdentityTelemetry(t *testing.T) {
	for _, test := range []struct {
		name              string
		identityTelemetry bool
		wantRules         int
	}{
		{name: "disabled", wantRules: 1},
		{name: "enabled", identityTelemetry: true, wantRules: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			ingress := edotGatewayIngressPolicy(test.identityTelemetry)["ingress"].([]any)
			if len(ingress) != test.wantRules {
				t.Fatalf("ingress = %#v, want %d rules", ingress, test.wantRules)
			}
			if test.identityTelemetry && !reflect.DeepEqual(ingress[1], map[string]any{"from": []any{map[string]any{"podSelector": map[string]any{"matchLabels": map[string]any{
				"app":                          "keycloak",
				"app.kubernetes.io/instance":   keycloakconfig.InstanceName,
				"app.kubernetes.io/managed-by": "keycloak-operator",
			}}}}, "ports": tcpPolicyPorts(4317)}) {
				t.Errorf("identity ingress = %#v", ingress[1])
			}
		})
	}
}

func TestEDOTGatewayRemovesIdentityIngressWithoutCredentials(t *testing.T) {
	namespace := "telemetry"
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(gatewayPrerequisites(namespace)...).Build()
	component := NewEDOTGatewayComponent(c)
	args := []string{"https://192.0.2.10:9200"}
	if outcome := component.Ensure(context.Background(), namespace, &neteye.NetEyeEDOTGatewaySpec{}, args, "image", true, resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("enable identity ingress outcome = %+v", outcome)
	}
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(resources.NetworkPolicyGVK())
	key := types.NamespacedName{Namespace: namespace, Name: EDOTGatewayIngressPolicyName}
	if err := c.Get(context.Background(), key, policy); err != nil {
		t.Fatal(err)
	}
	if rules, _, _ := unstructured.NestedSlice(policy.Object, "spec", "ingress"); len(rules) != 2 {
		t.Fatalf("enabled ingress rules = %#v", rules)
	}
	apiKey := &corev1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: DefaultAPMAPIKeySecretName}, apiKey); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(context.Background(), apiKey); err != nil {
		t.Fatal(err)
	}
	if outcome := component.Ensure(context.Background(), namespace, &neteye.NetEyeEDOTGatewaySpec{}, args, "image", false, resources.Proxy{}, owner()); outcome.Phase != PhaseDegraded {
		t.Fatalf("disable identity ingress without credentials outcome = %+v", outcome)
	}
	if err := c.Get(context.Background(), key, policy); err != nil {
		t.Fatal(err)
	}
	if rules, _, _ := unstructured.NestedSlice(policy.Object, "spec", "ingress"); len(rules) != 1 {
		t.Errorf("identity ingress survived disable: %#v", rules)
	}
}

func TestInputResourceVersionsChangeDeploymentTemplate(t *testing.T) {
	namespace := "telemetry"
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(collectorPrerequisites(namespace)...).Build()
	component := NewOTelCollectorComponent(c)
	if outcome := component.Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("outcome=%+v", outcome)
	}
	before := deploymentAnnotations(t, c, namespace, DeploymentName)
	config := configMap(t, c, namespace, ConfigMapName)
	config.Data["rollout-test"] = "changed"
	if err := c.Update(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	secret := basicAuth(namespace, map[string][]byte{"htpasswd": []byte("replacement")})
	if err := c.Update(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	if outcome := component.Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("outcome=%+v", outcome)
	}
	after := deploymentAnnotations(t, c, namespace, DeploymentName)
	if before["neteye.cloud/config-resource-version"] == after["neteye.cloud/config-resource-version"] || before["neteye.cloud/basic-auth-resource-version"] == after["neteye.cloud/basic-auth-resource-version"] {
		t.Fatalf("template annotations did not track input versions: before=%v after=%v", before, after)
	}
	if _, ok := after["neteye.cloud/variables-resource-version"]; ok {
		t.Fatalf("variables-resource-version annotation must not exist: %v", after)
	}
	if len(after) != 4 {
		t.Fatalf("collector rollout annotations = %v, want exactly 4 fixed keys", after)
	}
}

func TestEDOTInputVersionsUseFixedAnnotationKeysWithLongSecretName(t *testing.T) {
	namespace := "telemetry"
	longName := strings.Repeat("a", 61) + ".example"
	spec := &neteye.NetEyeEDOTGatewaySpec{Replicas: 2, APIKeySecret: &neteye.NetEyeSecretKeySelector{Name: longName, Key: "key"}}
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: longName}, Data: map[string][]byte{"key": []byte("v1")}}, rootCA(namespace)).Build()
	component := NewEDOTGatewayComponent(c)
	if outcome := component.Ensure(context.Background(), namespace, spec, []string{"https://198.51.100.23:9243"}, "gateway-image", false, resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("outcome=%+v", outcome)
	}
	before := deploymentAnnotations(t, c, namespace, EDOTGatewayDeploymentName)
	secret := &corev1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: longName}, secret); err != nil {
		t.Fatal(err)
	}
	secret.Data["key"] = []byte("v2")
	if err := c.Update(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	if outcome := component.Ensure(context.Background(), namespace, spec, []string{"https://198.51.100.23:9243"}, "image", false, resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("outcome=%+v", outcome)
	}
	after := deploymentAnnotations(t, c, namespace, EDOTGatewayDeploymentName)
	if before["neteye.cloud/api-key-resource-version"] == after["neteye.cloud/api-key-resource-version"] || len(after) != 3 {
		t.Fatalf("annotations=%v", after)
	}
	if _, ok := after["neteye.cloud/variables-resource-version"]; ok {
		t.Fatalf("variables-resource-version annotation must not exist: %v", after)
	}
	for key := range after {
		if len(key) > 253 {
			t.Fatalf("invalid annotation key %q", key)
		}
	}
}

func TestChangingOIDCHostnameChangesCollectorPodTemplate(t *testing.T) {
	namespace := "telemetry"
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(collectorPrerequisites(namespace)...).Build()
	component := NewOTelCollectorComponent(c)
	if outcome := component.Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("outcome=%+v", outcome)
	}
	first := deploymentEnvValue(t, c, namespace, DeploymentName, "OIDC_ISSUER")
	if outcome := component.Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.other.example.com", gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("outcome=%+v", outcome)
	}
	second := deploymentEnvValue(t, c, namespace, DeploymentName, "OIDC_ISSUER")
	if first == second || second != "https://identity.other.example.com/auth/realms/master" {
		t.Fatalf("OIDC hostname change did not update the collector pod template: %q -> %q", first, second)
	}
}

func TestChangingElasticsearchEndpointsChangesEDOTPodTemplate(t *testing.T) {
	namespace := "telemetry"
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(gatewayPrerequisites(namespace)...).Build()
	component := NewEDOTGatewayComponent(c)
	if outcome := component.Ensure(context.Background(), namespace, &neteye.NetEyeEDOTGatewaySpec{}, []string{"https://203.0.113.1:9200"}, "image", false, resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("outcome=%+v", outcome)
	}
	first := deploymentEnvValue(t, c, namespace, EDOTGatewayDeploymentName, "ELASTICSEARCH_ENDPOINTS")
	if outcome := component.Ensure(context.Background(), namespace, &neteye.NetEyeEDOTGatewaySpec{}, []string{"https://203.0.113.2:9200"}, "image", false, resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("outcome=%+v", outcome)
	}
	second := deploymentEnvValue(t, c, namespace, EDOTGatewayDeploymentName, "ELASTICSEARCH_ENDPOINTS")
	if first == second || second != `["https://203.0.113.2:9200"]` {
		t.Fatalf("endpoint change did not update the EDOT pod template: %q -> %q", first, second)
	}
}

func TestLegacyVariablesConfigMapsArePrunedOnlyWhenOwned(t *testing.T) {
	namespace := "telemetry"
	controller := true
	for _, test := range []struct {
		name   string
		owners []metav1.OwnerReference
		pruned bool
	}{
		{"owned by this NetEye", []metav1.OwnerReference{owner()}, true},
		{"unowned", nil, false},
		{"controlled by another owner", []metav1.OwnerReference{{APIVersion: "neteye.cloud/v1alpha1", Kind: "NetEye", Name: "other", UID: "other", Controller: &controller}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			legacy := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: VariablesConfigMapName, OwnerReferences: test.owners}, Data: map[string]string{"OIDC_ISSUER": "stale"}}
			objects := append(collectorPrerequisites(namespace), legacy)
			c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(objects...).Build()
			if outcome := NewOTelCollectorComponent(c).Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
				t.Fatalf("outcome=%+v", outcome)
			}
			if test.pruned {
				assertMissing(t, c, namespace, VariablesConfigMapName, &corev1.ConfigMap{})
			} else {
				assertPresent(t, c, namespace, VariablesConfigMapName, &corev1.ConfigMap{})
			}
		})
	}
}

func TestDeleteRemovesLegacyVariablesConfigMapsWhenOwned(t *testing.T) {
	namespace := "telemetry"
	controller := true
	foreign := metav1.OwnerReference{APIVersion: "neteye.cloud/v1alpha1", Kind: "NetEye", Name: "other", UID: "other", Controller: &controller}
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: VariablesConfigMapName, OwnerReferences: []metav1.OwnerReference{owner()}}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: EDOTGatewayVariablesConfigMapName, OwnerReferences: []metav1.OwnerReference{foreign}}},
	).Build()
	if err := NewOTelCollectorComponent(c).Delete(context.Background(), namespace, owner()); err != nil {
		t.Fatal(err)
	}
	if err := NewEDOTGatewayComponent(c).Delete(context.Background(), namespace, owner()); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, c, namespace, VariablesConfigMapName, &corev1.ConfigMap{})
	assertPresent(t, c, namespace, EDOTGatewayVariablesConfigMapName, &corev1.ConfigMap{})
}

func TestDeleteRemovesOwnedLegacyCiliumPolicies(t *testing.T) {
	namespace := "telemetry"
	controller := true
	foreign := metav1.OwnerReference{APIVersion: "neteye.cloud/v1alpha1", Kind: "NetEye", Name: "other", UID: "other", Controller: &controller}
	legacy := func(name string, owner metav1.OwnerReference) *unstructured.Unstructured {
		policy := &unstructured.Unstructured{}
		policy.SetGroupVersionKind(resources.LegacyCiliumNetworkPolicyGVK())
		policy.SetNamespace(namespace)
		policy.SetName(name)
		policy.SetOwnerReferences([]metav1.OwnerReference{owner})
		return policy
	}
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(
		legacy(IngressPolicyName, owner()), legacy(EgressPolicyName, owner()),
		legacy(EDOTGatewayIngressPolicyName, owner()), legacy(EDOTGatewayEgressPolicyName, foreign),
	).Build()
	if err := NewOTelCollectorComponent(c).Delete(context.Background(), namespace, owner()); err != nil {
		t.Fatal(err)
	}
	if err := NewEDOTGatewayComponent(c).Delete(context.Background(), namespace, owner()); err != nil {
		t.Fatal(err)
	}
	for name, wantPresent := range map[string]bool{IngressPolicyName: false, EgressPolicyName: false, EDOTGatewayIngressPolicyName: false, EDOTGatewayEgressPolicyName: true} {
		policy := &unstructured.Unstructured{}
		policy.SetGroupVersionKind(resources.LegacyCiliumNetworkPolicyGVK())
		err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, policy)
		if wantPresent && err != nil {
			t.Errorf("foreign legacy policy %s was deleted: %v", name, err)
		}
		if !wantPresent && !apierrors.IsNotFound(err) {
			t.Errorf("legacy policy %s lookup = %v, want not found", name, err)
		}
	}
}

func TestDeleteToleratesMissingCiliumCRD(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if gvk := obj.GetObjectKind().GroupVersionKind(); gvk == resources.LegacyCiliumNetworkPolicyGVK() {
			return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
		}
		return c.Get(ctx, key, obj, opts...)
	}}).Build()
	if err := NewOTelCollectorComponent(c).Delete(context.Background(), "telemetry", owner()); err != nil {
		t.Errorf("collector delete = %v", err)
	}
	if err := NewEDOTGatewayComponent(c).Delete(context.Background(), "telemetry", owner()); err != nil {
		t.Errorf("edot delete = %v", err)
	}
}

func deploymentEnvValue(t *testing.T, c client.Client, namespace, name, env string) string {
	t.Helper()
	deployment := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, deployment); err != nil {
		t.Fatal(err)
	}
	value := findEnv(deployment.Spec.Template.Spec.Containers[0].Env, env)
	if value == nil {
		t.Fatalf("env %q not found on deployment %q", env, name)
	}
	return value.Value
}

func TestRouteReadyUsesMatchingParentStatus(t *testing.T) {
	namespace := "telemetry"
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).Build()
	owner := owner()
	if err := resources.EnsureGRPCRoute(context.Background(), c, namespace, GRPCRouteName, namespace, "gateway", GRPCListenerName, GRPCRouteHostname, ServiceName, 4317, &owner); err != nil {
		t.Fatal(err)
	}
	expected := resources.RouteParent{Group: "gateway.networking.k8s.io", Kind: "Gateway", Namespace: namespace, Name: "gateway", Section: GRPCListenerName}
	if ready, _, err := resources.RouteReady(context.Background(), c, namespace, GRPCRouteName, "GRPCRoute", expected); err != nil || ready {
		t.Fatalf("no parents ready=%t err=%v", ready, err)
	}
	markRouteParentConditions(t, c, namespace, GRPCRouteName, "GRPCRoute", GRPCListenerName, "other", true, true, 0)
	if ready, _, err := resources.RouteReady(context.Background(), c, namespace, GRPCRouteName, "GRPCRoute", expected); err != nil || ready {
		t.Fatalf("unrelated parent ready=%t err=%v", ready, err)
	}
	markRouteParentConditions(t, c, namespace, GRPCRouteName, "GRPCRoute", GRPCListenerName, "gateway", false, true, 0)
	if ready, _, err := resources.RouteReady(context.Background(), c, namespace, GRPCRouteName, "GRPCRoute", expected); err != nil || ready {
		t.Fatalf("rejected parent ready=%t err=%v", ready, err)
	}
	markRouteParentConditions(t, c, namespace, GRPCRouteName, "GRPCRoute", GRPCListenerName, "gateway", true, false, 0)
	if ready, _, err := resources.RouteReady(context.Background(), c, namespace, GRPCRouteName, "GRPCRoute", expected); err != nil || ready {
		t.Fatalf("unresolved parent ready=%t err=%v", ready, err)
	}
	markRouteParentConditions(t, c, namespace, GRPCRouteName, "GRPCRoute", GRPCListenerName, "gateway", true, true, -1)
	if ready, _, err := resources.RouteReady(context.Background(), c, namespace, GRPCRouteName, "GRPCRoute", expected); err != nil || ready {
		t.Fatalf("stale parent ready=%t err=%v", ready, err)
	}
	markRouteParentConditions(t, c, namespace, GRPCRouteName, "GRPCRoute", GRPCListenerName, "gateway", true, true, 0)
	if ready, _, err := resources.RouteReady(context.Background(), c, namespace, GRPCRouteName, "GRPCRoute", expected); err != nil || !ready {
		t.Fatalf("accepted parent ready=%t err=%v", ready, err)
	}
}

func TestTelemetryDeploymentsTrustRootCAWithoutHostPath(t *testing.T) {
	collector := collectorDeployment("telemetry", &neteye.NetEyeOtelCollectorSpec{}, "collector-image", testCABundle, "https://identity.example.com/auth/realms/master", neteye.NetEyeSecretKeySelector{Name: DefaultIcingaApiKeySecretName, Key: DefaultIcingaApiKeySecretKey}, `["https://198.51.100.10:9200"]`, nil)
	gateway := edotGatewayDeployment("telemetry", &neteye.NetEyeEDOTGatewaySpec{}, "gateway-image", `["https://198.51.100.10:9200"]`, nil)
	for name, pod := range map[string]corev1.PodSpec{"collector": collector.Spec.Template.Spec, "gateway": gateway.Spec.Template.Spec} {
		if len(pod.InitContainers) != 0 {
			t.Errorf("%s init containers = %#v, want none", name, pod.InitContainers)
		}
		for _, volume := range pod.Volumes {
			if volume.HostPath != nil {
				t.Errorf("%s volume %q uses hostPath", name, volume.Name)
			}
		}
		if mount := findMount(pod.Containers[0].VolumeMounts, "root-ca"); mount == nil || mount.MountPath != rootCAMountPath {
			t.Errorf("%s root-ca mount = %+v", name, mount)
		}
	}
	for _, config := range []string{collectorConfig, edotGatewayConfig} {
		if !strings.Contains(config, "ca_file: "+rootCAMountPath+"/ca.crt") {
			t.Errorf("config does not trust only the mounted root CA")
		}
		assertNoExporterMapping(t, config)
	}
	if findVolumeOK(gateway.Spec.Template.Spec.Volumes, resources.UserCABundleVolumeName) {
		t.Error("gateway only talks to Elasticsearch and must not mount the user CA bundle")
	}
	volume := findVolume(collector.Spec.Template.Spec.Volumes, resources.UserCABundleVolumeName)
	if volume.ConfigMap == nil || volume.ConfigMap.Name != testCABundle.Name || volume.ConfigMap.Optional == nil || !*volume.ConfigMap.Optional {
		t.Errorf("collector user CA volume = %+v, want optional ConfigMap", volume)
	}
	if env := findEnv(collector.Spec.Template.Spec.Containers[0].Env, "SSL_CERT_DIR"); env == nil || !strings.HasSuffix(env.Value, ":"+userCAMountPath) {
		t.Errorf("SSL_CERT_DIR = %+v, want system dir plus user CA dir", env)
	}
}

func TestCollectorUsesConfiguredCABundle(t *testing.T) {
	custom := resources.CABundleRef{Name: "corp-cas", Key: "roots.pem"}
	collector := collectorDeployment("telemetry", &neteye.NetEyeOtelCollectorSpec{}, "collector-image", custom, "https://identity.example.com/auth/realms/master", neteye.NetEyeSecretKeySelector{Name: DefaultIcingaApiKeySecretName, Key: DefaultIcingaApiKeySecretKey}, `["https://198.51.100.10:9200"]`, nil)
	volume := findVolume(collector.Spec.Template.Spec.Volumes, resources.UserCABundleVolumeName)
	if volume.ConfigMap == nil || volume.ConfigMap.Name != "corp-cas" || len(volume.ConfigMap.Items) != 1 || volume.ConfigMap.Items[0].Key != "roots.pem" || volume.ConfigMap.Items[0].Path != resources.UserCABundleFile {
		t.Errorf("collector user CA volume = %+v, want corp-cas/roots.pem", volume.ConfigMap)
	}
}

func TestCollectorRollsOnUserCABundleChange(t *testing.T) {
	namespace := "telemetry"
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(collectorPrerequisites(namespace)...).Build()
	ensure := func() map[string]string {
		NewOTelCollectorComponent(c).Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner())
		deployment := &appsv1.Deployment{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: DeploymentName}, deployment); err != nil {
			t.Fatal(err)
		}
		return deployment.Spec.Template.Annotations
	}
	if _, has := ensure()[resources.UserCABundleVersionAnnotation]; has {
		t.Fatal("annotation set although the user CA bundle does not exist")
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: testCABundle.Name}, Data: map[string]string{testCABundle.Key: "a"}}
	if err := c.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	first := ensure()[resources.UserCABundleVersionAnnotation]
	if first == "" {
		t.Fatal("annotation missing once the user CA bundle exists")
	}
	cm.Data[testCABundle.Key] = "b"
	if err := c.Update(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	if second := ensure()[resources.UserCABundleVersionAnnotation]; second == first {
		t.Fatalf("annotation %q did not change after the bundle changed", second)
	}
}

func TestCollectorEgressAllowsDNSEDOTAndElasticsearch(t *testing.T) {
	if !strings.Contains(collectorConfig, "endpoint: otel-edot-gateway:4317") {
		t.Fatal("collector must export to the short EDOT service endpoint otel-edot-gateway:4317")
	}
	if strings.Contains(collectorConfig, ".svc") || strings.Contains(collectorConfig, "cluster.local") {
		t.Fatal("collector must not hardcode a cluster domain")
	}
	egress := collectorEgressPolicy([]egressTarget{{"192.0.2.10", 9200}, {"elastic.example.com", 9200}, {"logs.example.com", 9243}})["egress"]
	want := []any{
		dnsEgress(),
		map[string]any{"to": []any{map[string]any{"podSelector": map[string]any{"matchLabels": map[string]any{"app": edotGatewayAppLabel}}}}, "ports": tcpPolicyPorts(4317)},
		map[string]any{"to": []any{map[string]any{"ipBlock": map[string]any{"cidr": "192.0.2.10/32"}}}, "ports": tcpPolicyPorts(9200)},
		// OIDC discovery, Elasticsearch on the nodes, and the endpoints given by hostname.
		map[string]any{"ports": tcpPolicyPorts(443, 9200, 9243)},
	}
	if !reflect.DeepEqual(egress, want) {
		t.Errorf("collector egress = %#v, want %#v", egress, want)
	}
}

func TestDNSEgressReachesAnyResolver(t *testing.T) {
	want := map[string]any{"ports": []any{
		map[string]any{"protocol": "UDP", "port": int64(53)},
		map[string]any{"protocol": "UDP", "port": int64(5353)},
		map[string]any{"protocol": "TCP", "port": int64(53)},
		map[string]any{"protocol": "TCP", "port": int64(5353)},
	}}
	if got := dnsEgress(); !reflect.DeepEqual(got, want) {
		t.Errorf("dns egress = %#v, want %#v", got, want)
	}
}

func TestCollectorIngressOpensOnlyOTLPPorts(t *testing.T) {
	want := map[string]any{
		"podSelector": map[string]any{"matchLabels": map[string]any{"app": collectorAppLabel}},
		"policyTypes": []any{"Ingress"},
		"ingress":     []any{map[string]any{"ports": tcpPolicyPorts(4317, 4318)}},
	}
	if got := collectorIngressPolicy(); !reflect.DeepEqual(got, want) {
		t.Errorf("collector ingress = %#v, want %#v", got, want)
	}
}

func tcpPolicyPorts(ports ...int64) []any {
	entries := make([]any, 0, len(ports))
	for _, port := range ports {
		entries = append(entries, map[string]any{"protocol": "TCP", "port": port})
	}
	return entries
}

func TestCollectorWaitsForRouteReadiness(t *testing.T) {
	namespace := "telemetry"
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(collectorPrerequisites(namespace)...).Build()
	component := NewOTelCollectorComponent(c)
	outcome := component.Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner())
	if outcome.Phase != PhaseProgressing || outcome.Reason != ReasonCertificateNotReady {
		t.Fatalf("outcome=%+v", outcome)
	}
	markCertificateReady(t, c, namespace, GRPCTLSCertName)
	markCertificateReady(t, c, namespace, CrossTenantTLSCertName)
	outcome = component.Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner())
	if outcome.Phase != PhaseProgressing || outcome.Reason != ReasonRouteNotReady {
		t.Fatalf("outcome=%+v", outcome)
	}
	markRouteParentConditions(t, c, namespace, GRPCRouteName, "GRPCRoute", GRPCListenerName, "gateway", true, true, 0)
	markRouteParentConditions(t, c, namespace, HTTPRouteName, "HTTPRoute", CrossTenantListenerName, "gateway", true, true, 0)
	markReadyDeployment(t, c, namespace, DeploymentName)
	outcome = component.Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner())
	if outcome.Phase != PhaseReady {
		t.Fatalf("outcome=%+v", outcome)
	}
}

func TestCollectorWithUnmanagedGatewayDeletesItsExposure(t *testing.T) {
	namespace := "telemetry"
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(collectorPrerequisites(namespace)...).Build()
	component := NewOTelCollectorComponent(c)
	if outcome := component.Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "image", testCABundle, issuerRef(), resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("managed outcome=%+v", outcome)
	}
	exposure := []managedResource{
		{schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "GRPCRoute"}, GRPCRouteName},
		{schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"}, HTTPRouteName},
		{schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}, GRPCTLSCertName},
		{schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}, CrossTenantTLSCertName},
	}
	for _, resource := range exposure {
		object := &unstructured.Unstructured{}
		object.SetGroupVersionKind(resource.gvk)
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: resource.name}, object); err != nil {
			t.Fatalf("managed gateway: %s %s: %v", resource.gvk.Kind, resource.name, err)
		}
	}
	markReadyDeployment(t, c, namespace, DeploymentName)
	outcome := component.Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", nil, "image", testCABundle, issuerRef(), resources.Proxy{}, owner())
	if outcome.Phase != PhaseReady {
		t.Fatalf("unmanaged outcome=%+v", outcome)
	}
	for _, resource := range exposure {
		object := &unstructured.Unstructured{}
		object.SetGroupVersionKind(resource.gvk)
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: resource.name}, object); !apierrors.IsNotFound(err) {
			t.Errorf("unmanaged gateway: %s %s still exists or lookup failed: %v", resource.gvk.Kind, resource.name, err)
		}
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: ServiceName}, &corev1.Service{}); err != nil {
		t.Errorf("collector Service must remain for a user-managed route: %v", err)
	}
}

func TestEDOTGatewayRejectsInvalidPrerequisitesAndEndpoints(t *testing.T) {
	namespace := "telemetry"
	for _, test := range []struct {
		name      string
		endpoints []string
		spec      *neteye.NetEyeEDOTGatewaySpec
		objects   []client.Object
	}{
		{"empty endpoint", nil, &neteye.NetEyeEDOTGatewaySpec{}, nil},
		{"http endpoint", []string{"http://192.0.2.1"}, &neteye.NetEyeEDOTGatewaySpec{}, nil},
		{"malformed host endpoint", []string{"https://bad_host:9200"}, &neteye.NetEyeEDOTGatewaySpec{}, nil},
		{"invalid endpoint port", []string{"https://192.0.2.1:65536"}, &neteye.NetEyeEDOTGatewaySpec{}, nil},
		{"empty secret selector", []string{"https://192.0.2.1"}, &neteye.NetEyeEDOTGatewaySpec{APIKeySecret: &neteye.NetEyeSecretKeySelector{}}, nil},
		{"missing key", []string{"https://192.0.2.1"}, &neteye.NetEyeEDOTGatewaySpec{}, []client.Object{rootCA(namespace), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: DefaultAPMAPIKeySecretName}}}},
		{"negative replicas", []string{"https://192.0.2.1"}, &neteye.NetEyeEDOTGatewaySpec{Replicas: -1}, gatewayPrerequisites(namespace)},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(test.objects...).Build()
			outcome := NewEDOTGatewayComponent(c).Ensure(context.Background(), namespace, test.spec, test.endpoints, "gateway-image", false, resources.Proxy{}, owner())
			if outcome.Phase != PhaseDegraded || outcome.Message == "" {
				t.Fatalf("outcome=%+v", outcome)
			}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: EDOTGatewayDeploymentName}, &appsv1.Deployment{}); err == nil {
				t.Fatal("gateway workload created from invalid configuration")
			}
		})
	}
}

func TestEDOTGatewayEgressRestrictsToEndpoints(t *testing.T) {
	targets := []egressTarget{{"192.0.2.10", 9200}, {"2001:db8::1", 9243}, {"elastic.example.com", 9200}}
	want := map[string]any{
		"podSelector": map[string]any{"matchLabels": map[string]any{"app": edotGatewayAppLabel}},
		"policyTypes": []any{"Egress"},
		"egress": []any{
			dnsEgress(),
			map[string]any{"to": []any{map[string]any{"ipBlock": map[string]any{"cidr": "192.0.2.10/32"}}}, "ports": tcpPolicyPorts(9200)},
			map[string]any{"to": []any{map[string]any{"ipBlock": map[string]any{"cidr": "2001:db8::1/128"}}}, "ports": tcpPolicyPorts(9243)},
			map[string]any{"ports": tcpPolicyPorts(9200)},
		},
	}
	if got := edotGatewayEgressPolicy(targets); !reflect.DeepEqual(got, want) {
		t.Errorf("edot egress = %#v, want %#v", got, want)
	}
}

func TestEDOTGatewayEgressOmitsDNSForIPOnlyEndpoints(t *testing.T) {
	egress := edotGatewayEgressPolicy([]egressTarget{{"192.0.2.10", 9243}})["egress"]
	want := []any{
		map[string]any{"to": []any{map[string]any{"ipBlock": map[string]any{"cidr": "192.0.2.10/32"}}}, "ports": tcpPolicyPorts(9243)},
		map[string]any{"ports": tcpPolicyPorts(9200)},
	}
	if !reflect.DeepEqual(egress, want) {
		t.Errorf("edot egress = %#v, want %#v", egress, want)
	}
}

func TestHostCIDRIsCanonical(t *testing.T) {
	for ip, want := range map[string]string{"192.0.2.10": "192.0.2.10/32", "::ffff:192.0.2.10": "192.0.2.10/32", "2001:0db8::0001": "2001:db8::1/128"} {
		if got := hostCIDR(ip); got != want {
			t.Errorf("hostCIDR(%q) = %q, want %q", ip, got, want)
		}
	}
}

func TestEDOTGatewayAcceptsDNSNameEndpoints(t *testing.T) {
	namespace := "telemetry"
	c := fake.NewClientBuilder().WithScheme(componentScheme(t)).WithObjects(gatewayPrerequisites(namespace)...).Build()
	outcome := NewEDOTGatewayComponent(c).Ensure(context.Background(), namespace, &neteye.NetEyeEDOTGatewaySpec{}, []string{"https://elastic.example.com:9200"}, "gateway-image", false, resources.Proxy{}, owner())
	if outcome.Phase != PhaseProgressing {
		t.Fatalf("outcome=%+v", outcome)
	}
	if value := deploymentEnvValue(t, c, namespace, EDOTGatewayDeploymentName, "ELASTICSEARCH_ENDPOINTS"); value != `["https://elastic.example.com:9200"]` {
		t.Fatalf("ELASTICSEARCH_ENDPOINTS env = %q", value)
	}
}

func TestComponentsReportReadinessAndDeleteOnlyOwnedResources(t *testing.T) {
	namespace := "telemetry"
	scheme := componentScheme(t)
	objects := append(collectorPrerequisites(namespace), gatewayPrerequisites(namespace)...)
	unique := objects[:0]
	seen := map[string]bool{}
	for _, object := range objects {
		key := object.GetNamespace() + "/" + object.GetName()
		if !seen[key] {
			seen[key] = true
			unique = append(unique, object)
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&appsv1.Deployment{}).WithObjects(unique...).Build()
	collector := NewOTelCollectorComponent(c)
	gateway := NewEDOTGatewayComponent(c)
	if outcome := collector.Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "collector-image", testCABundle, issuerRef(), resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("collector outcome=%+v", outcome)
	}
	if outcome := gateway.Ensure(context.Background(), namespace, &neteye.NetEyeEDOTGatewaySpec{}, []string{"https://192.0.2.1"}, "gateway-image", false, resources.Proxy{}, owner()); outcome.Phase != PhaseProgressing {
		t.Fatalf("gateway outcome=%+v", outcome)
	}
	markReadyDeployment(t, c, namespace, DeploymentName)
	markReadyDeployment(t, c, namespace, EDOTGatewayDeploymentName)
	markCertificateReady(t, c, namespace, GRPCTLSCertName)
	markCertificateReady(t, c, namespace, CrossTenantTLSCertName)
	markRouteParentConditions(t, c, namespace, GRPCRouteName, "GRPCRoute", GRPCListenerName, "gateway", true, true, 0)
	markRouteParentConditions(t, c, namespace, HTTPRouteName, "HTTPRoute", CrossTenantListenerName, "gateway", true, true, 0)
	if outcome := collector.Ensure(context.Background(), namespace, &neteye.NetEyeOtelCollectorSpec{}, []string{"https://192.0.2.10:9200"}, "identity.example.com", gatewayRef(namespace), "collector-image", testCABundle, issuerRef(), resources.Proxy{}, owner()); outcome.Phase != PhaseReady {
		t.Fatalf("collector outcome=%+v", outcome)
	}
	if outcome := gateway.Ensure(context.Background(), namespace, &neteye.NetEyeEDOTGatewaySpec{}, []string{"https://192.0.2.1"}, "gateway-image", false, resources.Proxy{}, owner()); outcome.Phase != PhaseReady {
		t.Fatalf("gateway outcome=%+v", outcome)
	}
	for name, app := range map[string]string{DeploymentName: collectorAppLabel, EDOTGatewayDeploymentName: edotGatewayAppLabel} {
		assertSpreadAcrossNodes(t, c, namespace, name, app)
		pdb := &policyv1.PodDisruptionBudget{}
		assertPresent(t, c, namespace, name, pdb)
		if pdb.Spec.Selector == nil || pdb.Spec.Selector.MatchLabels["app"] != app {
			t.Fatalf("%s budget selector=%#v", name, pdb.Spec.Selector)
		}
	}
	if err := collector.Delete(context.Background(), namespace, owner()); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, c, namespace, DeploymentName, &appsv1.Deployment{})
	assertMissing(t, c, namespace, DeploymentName, &policyv1.PodDisruptionBudget{})
	assertPresent(t, c, namespace, EDOTGatewayDeploymentName, &appsv1.Deployment{})
	assertPresent(t, c, namespace, EDOTGatewayDeploymentName, &policyv1.PodDisruptionBudget{})
	if err := gateway.Delete(context.Background(), namespace, owner()); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, c, namespace, EDOTGatewayDeploymentName, &appsv1.Deployment{})
	assertMissing(t, c, namespace, EDOTGatewayDeploymentName, &policyv1.PodDisruptionBudget{})
	if err := c.Create(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: EDOTGatewayConfigMapName, OwnerReferences: []metav1.OwnerReference{{UID: "other", Controller: boolPtr(true)}}}}); err != nil {
		t.Fatal(err)
	}
	if err := gateway.Delete(context.Background(), namespace, owner()); err != nil {
		t.Fatal(err)
	}
	assertPresent(t, c, namespace, EDOTGatewayConfigMapName, &corev1.ConfigMap{})
	assertPresent(t, c, namespace, DefaultAPMAPIKeySecretName, &corev1.Secret{})
}

func assertPipelineReferences(t *testing.T, document string, expectElasticsearch bool) {
	t.Helper()
	var config map[string]any
	if err := yaml.Unmarshal([]byte(document), &config); err != nil {
		t.Fatal(err)
	}
	for _, section := range []string{"receivers", "processors", "exporters", "extensions"} {
		if _, ok := config[section].(map[string]any); !ok {
			t.Fatalf("missing %s", section)
		}
	}
	exporters := config["exporters"].(map[string]any)
	_, elasticsearch := exporters["elasticsearch/otel"]
	if elasticsearch != expectElasticsearch {
		t.Fatalf("Elasticsearch exporter=%t want=%t", elasticsearch, expectElasticsearch)
	}
	pipelines := config["service"].(map[string]any)["pipelines"].(map[string]any)
	for name, pipeline := range pipelines {
		pipelineMap := pipeline.(map[string]any)
		for _, field := range []string{"receivers", "processors", "connectors", "exporters"} {
			refs, exists := pipelineMap[field]
			if !exists {
				continue
			}
			for _, ref := range refs.([]any) {
				if !pipelineReferenceDefined(config, field, ref.(string)) {
					t.Fatalf("pipeline %s references undefined %s %q", name, field, ref)
				}
			}
		}
	}
	service := config["service"].(map[string]any)
	for _, ref := range service["extensions"].([]any) {
		if _, ok := config["extensions"].(map[string]any)[ref.(string)]; !ok {
			t.Fatalf("service references undefined extension %q", ref)
		}
	}
}

func pipelineReferenceDefined(config map[string]any, section, reference string) bool {
	contains := func(name string) bool {
		values, ok := config[name].(map[string]any)
		if !ok {
			return false
		}
		_, ok = values[reference]
		return ok
	}
	switch section {
	case "receivers":
		return contains("receivers") || contains("connectors")
	case "exporters":
		return contains("exporters") || contains("connectors")
	default:
		return contains(section)
	}
}

func assertNoExporterMapping(t *testing.T, document string) {
	t.Helper()
	var config map[string]any
	if err := yaml.Unmarshal([]byte(document), &config); err != nil {
		t.Fatal(err)
	}
	// The exporter defaults to otel mapping; collector-contrib 0.165 rejects mapping.mode.
	if mapping, ok := config["exporters"].(map[string]any)["elasticsearch/otel"].(map[string]any)["mapping"]; ok {
		t.Fatalf("mapping must not be set, got %v", mapping)
	}
}

func assertEDOTPipelineTopology(t *testing.T, document string) {
	t.Helper()
	var config map[string]any
	if err := yaml.Unmarshal([]byte(document), &config); err != nil {
		t.Fatal(err)
	}
	if _, ok := config["processors"].(map[string]any)["elasticapm"]; !ok {
		t.Fatal("elasticapm processor missing")
	}
	if _, ok := config["connectors"].(map[string]any)["elasticapm"]; !ok {
		t.Fatal("elasticapm connector missing")
	}
	if _, ok := config["processors"].(map[string]any)["attributes/tenant"]; ok {
		t.Fatal("EDOT must not define attributes/tenant")
	}
	pipelines := config["service"].(map[string]any)["pipelines"].(map[string]any)
	aggregated := pipelines["metrics/aggregated-otel-metrics"].(map[string]any)
	if !stringListEquals(aggregated["receivers"].([]any), []string{"elasticapm"}) || !stringListEquals(aggregated["exporters"].([]any), []string{"elasticsearch/otel"}) {
		t.Fatalf("aggregated pipeline=%v", aggregated)
	}
}

func assertCollectorBatching(t *testing.T, document string) {
	t.Helper()
	var config map[string]any
	if err := yaml.Unmarshal([]byte(document), &config); err != nil {
		t.Fatal(err)
	}
	processors := config["processors"].(map[string]any)
	if processors["batch"].(map[string]any)["send_batch_max_size"] != float64(1500) || processors["batch/metrics"].(map[string]any)["send_batch_max_size"] != float64(0) {
		t.Fatalf("processors=%v", processors)
	}
	pipelines := config["service"].(map[string]any)["pipelines"].(map[string]any)
	for _, name := range []string{"metrics", "metrics/crosstenant"} {
		if !containsString(pipelines[name].(map[string]any)["processors"].([]any), "batch/metrics") {
			t.Fatalf("%s does not use batch/metrics", name)
		}
	}
	for _, name := range []string{"logs", "traces"} {
		if !containsString(pipelines[name].(map[string]any)["processors"].([]any), "batch") {
			t.Fatalf("%s does not use batch", name)
		}
	}
}

func containsString(values []any, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func stringListEquals(values []any, target []string) bool {
	if len(values) != len(target) {
		return false
	}
	got := make([]string, 0, len(values))
	for _, value := range values {
		s, ok := value.(string)
		if !ok {
			return false
		}
		got = append(got, s)
	}
	return slices.Equal(got, target)
}

func deploymentAnnotations(t *testing.T, c client.Client, namespace, name string) map[string]string {
	t.Helper()
	deployment := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, deployment); err != nil {
		t.Fatal(err)
	}
	return deployment.Spec.Template.Annotations
}

func assertPolicySelector(t *testing.T, c client.Client, namespace, name, app string) {
	t.Helper()
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(resources.NetworkPolicyGVK())
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, object); err != nil {
		t.Fatal(err)
	}
	selector, _, _ := unstructured.NestedString(object.Object, "spec", "podSelector", "matchLabels", "app")
	if selector != app {
		t.Fatalf("policy %s selects %q", name, selector)
	}
}

// assertPodPeer checks that the policy names app as a peer by pod labels alone,
// which scopes the peer to the policy's own namespace.
func assertPodPeer(t *testing.T, c client.Client, namespace, policyName, direction, peerField, app string) {
	t.Helper()
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(resources.NetworkPolicyGVK())
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: policyName}, object); err != nil {
		t.Fatal(err)
	}
	rules, _, _ := unstructured.NestedSlice(object.Object, "spec", direction)
	for _, rule := range rules {
		peers, _, _ := unstructured.NestedSlice(rule.(map[string]any), peerField)
		for _, peer := range peers {
			labels, _, _ := unstructured.NestedStringMap(peer.(map[string]any), "podSelector", "matchLabels")
			if labels["app"] == app {
				if _, hasNamespaceSelector := peer.(map[string]any)["namespaceSelector"]; hasNamespaceSelector {
					t.Fatalf("policy %s peer %v reaches beyond namespace %s", policyName, peer, namespace)
				}
				return
			}
		}
	}
	t.Fatalf("policy %s has no %s peer for %s", policyName, peerField, app)
}

func assertSpreadAcrossNodes(t *testing.T, c client.Client, namespace, name, app string) {
	t.Helper()
	deployment := &appsv1.Deployment{}
	assertPresent(t, c, namespace, name, deployment)
	if got, want := deployment.Spec.Template.Spec.Affinity, resources.PreferSpreadAcrossNodes(map[string]string{"app": app}); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s affinity=%#v want=%#v", name, got, want)
	}
}

func assertMissing(t *testing.T, c client.Client, namespace, name string, object client.Object) {
	t.Helper()
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, object); err == nil {
		t.Fatalf("%T %s was not deleted", object, name)
	}
}

func assertPresent(t *testing.T, c client.Client, namespace, name string, object client.Object) {
	t.Helper()
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, object); err != nil {
		t.Fatalf("%T %s missing: %v", object, name, err)
	}
}

func configMap(t *testing.T, c client.Client, namespace, name string) *corev1.ConfigMap {
	t.Helper()
	result := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, result); err != nil {
		t.Fatal(err)
	}
	return result
}

func findEnv(values []corev1.EnvVar, name string) *corev1.EnvVar {
	for i := range values {
		if values[i].Name == name {
			return &values[i]
		}
	}
	return nil
}

func findVolume(values []corev1.Volume, name string) corev1.Volume {
	for _, value := range values {
		if value.Name == name {
			return value
		}
	}
	return corev1.Volume{}
}

func componentScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	result := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(result); err != nil {
		t.Fatal(err)
	}
	return result
}

func collectorPrerequisites(namespace string) []client.Object {
	return []client.Object{basicAuth(namespace, map[string][]byte{"htpasswd": []byte("hash")}), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: DefaultIcingaApiKeySecretName}, Data: map[string][]byte{DefaultIcingaApiKeySecretKey: []byte("key")}}, rootCA(namespace)}
}

func gatewayPrerequisites(namespace string) []client.Object {
	return []client.Object{&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: DefaultAPMAPIKeySecretName}, Data: map[string][]byte{DefaultAPMAPIKeySecretKey: []byte("key")}}, rootCA(namespace)}
}

func basicAuth(namespace string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: DefaultBasicAuthSecretName}, Data: data}
}

func rootCA(namespace string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: DefaultRootCASecretName}, Data: map[string][]byte{"tls.crt": []byte("certificate")}}
}

func owner() metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: "neteye.cloud/v1alpha1", Kind: "NetEye", Name: "platform", UID: "owner", Controller: boolPtr(true)}
}
func boolPtr(value bool) *bool { return &value }
func gatewayRef(namespace string) *resources.GatewayRef {
	return &resources.GatewayRef{Namespace: namespace, Name: "gateway"}
}
func issuerRef() resources.CertificateIssuerRef {
	return resources.CertificateIssuerRef{Name: "internal-issuer"}
}

func markReadyDeployment(t *testing.T, c client.Client, namespace, name string) {
	t.Helper()
	d := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, d); err != nil {
		t.Fatal(err)
	}
	d.Status.ObservedGeneration = d.Generation
	d.Status.ReadyReplicas = *d.Spec.Replicas
	d.Status.UpdatedReplicas = *d.Spec.Replicas
	if err := c.Status().Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
}

func markCertificateReady(t *testing.T, c client.Client, namespace, name string) {
	t.Helper()
	certificate := &unstructured.Unstructured{}
	certificate.SetGroupVersionKind(schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"})
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, certificate); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(certificate.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if err := c.Update(context.Background(), certificate); err != nil {
		t.Fatal(err)
	}
}

func markRouteParentConditions(t *testing.T, c client.Client, namespace, name, kind, section, gateway string, accepted, resolved bool, generationOffset int64) {
	t.Helper()
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: kind})
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, route); err != nil {
		t.Fatal(err)
	}
	generation := route.GetGeneration() + generationOffset
	if err := unstructured.SetNestedSlice(route.Object, []any{map[string]any{"parentRef": map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "namespace": namespace, "name": gateway, "sectionName": section}, "conditions": []any{map[string]any{"type": "Accepted", "status": map[bool]string{true: "True", false: "False"}[accepted], "observedGeneration": generation}, map[string]any{"type": "ResolvedRefs", "status": map[bool]string{true: "True", false: "False"}[resolved], "observedGeneration": generation}}}}, "status", "parents"); err != nil {
		t.Fatal(err)
	}
	if err := c.Update(context.Background(), route); err != nil {
		t.Fatal(err)
	}
}

func findMount(values []corev1.VolumeMount, name string) *corev1.VolumeMount {
	for i := range values {
		if values[i].Name == name {
			return &values[i]
		}
	}
	return nil
}

func findVolumeOK(values []corev1.Volume, name string) bool {
	for _, value := range values {
		if value.Name == name {
			return true
		}
	}
	return false
}

var testCABundle = resources.CABundleRef{Name: "neteye-ca-bundle", Key: "ca-bundle.pem"}
