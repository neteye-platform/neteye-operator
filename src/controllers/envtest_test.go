// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/elasticstack"
	"github.com/neteye-platform/neteye-operator/internal/keycloak"
	"github.com/neteye-platform/neteye-operator/internal/resources"
)

var (
	certificateGVK   = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
	issuerGVK        = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Issuer"}
	gatewayGVK       = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "Gateway"}
	httpRouteGVK     = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"}
	grpcRouteGVK     = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "GRPCRoute"}
	networkPolicyGVK = schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "NetworkPolicy"}
	ciliumPolicyGVK  = schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}
)

// startEnvtest boots a real API server via envtest. It skips the test when the
// envtest binaries are not installed (run "make envtest" / set KUBEBUILDER_ASSETS)
// so that a plain "go test ./..." stays green without them.
func startEnvtest(t *testing.T) (client.Client, *runtime.Scheme) {
	t.Helper()
	c, s, _ := startEnvtestWithConfig(t)
	return c, s
}

// startEnvtestWithConfig is startEnvtest for tests that also need the REST
// configuration, for example to act as another user.
func startEnvtestWithConfig(t *testing.T) (client.Client, *runtime.Scheme, *rest.Config) {
	t.Helper()
	return startEnvtestWithCloudNativePG(t, true)
}

// cnpgCRDPaths are the CRDs of the Cluster and of the Database of
// CloudNativePG 1.31.0, the release that the installer installs, as the
// project publishes them (config/crd/bases of its repository). They are the
// real ones, so the API server checks the objects of the operator against their
// schema. Update them with the release of the installer.
func cnpgCRDPaths() []string {
	return []string{filepath.Join("testdata", "cnpg", "postgresql.cnpg.io_clusters.yaml"), filepath.Join("testdata", "cnpg", "postgresql.cnpg.io_databases.yaml")}
}

// startEnvtestWithCloudNativePG is startEnvtestWithConfig on an API server that
// has the CRDs of CloudNativePG only when installed is true.
func startEnvtestWithCloudNativePG(t *testing.T, installed bool) (client.Client, *runtime.Scheme, *rest.Config) {
	t.Helper()

	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := neteye.AddToScheme(s); err != nil {
		t.Fatalf("neteye scheme: %v", err)
	}

	env := &envtest.Environment{
		CRDInstallOptions: envtest.CRDInstallOptions{
			Paths: []string{
				filepath.Join("testdata", "crds"),
				filepath.Join("..", "config", "crd", "bases", "neteye.cloud_neteyes.yaml"),
				filepath.Join("..", "config", "crd", "bases", "neteye.cloud_neteyetenants.yaml"),
				filepath.Join("..", "config", "crd", "bases", "neteye.cloud_keycloakclients.yaml"),
				filepath.Join("..", "config", "crd", "bases", "neteye.cloud_keycloakusers.yaml"),
				filepath.Join("..", "config", "crd", "bases", "neteye.cloud_keycloakauthflows.yaml"),
				filepath.Join("..", "config", "crd", "bases", "neteye.cloud_keycloakrealms.yaml"),
				filepath.Join("..", "config", "crd", "bases", "neteye.cloud_neteyeproceduregates.yaml"),
			},
		},
	}
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("envtest binaries not available (run 'make envtest' / set KUBEBUILDER_ASSETS)")
	}
	if installed {
		env.CRDInstallOptions.Paths = append(env.CRDInstallOptions.Paths, cnpgCRDPaths()...)
	}
	cfg, err := env.Start()
	t.Cleanup(func() { _ = env.Stop() })
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}

	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatalf("build client: %v", err)
	}
	return c, s, cfg
}

func TestReconcileElasticStackDisabledDoesNotCreateCollector(t *testing.T) {
	c, s, ctx, ne, r := readyElasticStackTestPlatform(t, nil)
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ne)}); err != nil {
		t.Fatalf("reconcile ready platform: %v", err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.DeploymentName}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("Elastic Stack feature module deployment exists or lookup failed while disabled: %v", err)
	}
	_ = s
}

func TestReconcileKeycloakCustomConfiguration(t *testing.T) {
	c, _, ctx, _, _ := readyElasticStackTestPlatform(t, nil)
	kc := requireExists(ctx, t, c, schema.GroupVersionKind{Group: "k8s.keycloak.org", Version: "v2beta1", Kind: "Keycloak"}, keycloak.WorkloadNamespace, keycloak.InstanceName)

	env, found, err := unstructured.NestedSlice(kc.Object, "spec", "env")
	if err != nil || !found {
		t.Fatalf("read Keycloak env: found=%t err=%v", found, err)
	}
	wantEnv := []any{map[string]any{"name": "JAVA_OPTS_APPEND", "value": "-Djava.net.preferIPv6Addresses=true"}}
	if !reflect.DeepEqual(env, wantEnv) {
		t.Errorf("Keycloak env = %#v, want %#v", env, wantEnv)
	}

	features, found, err := unstructured.NestedStringSlice(kc.Object, "spec", "features", "enabled")
	if err != nil || !found {
		t.Fatalf("read Keycloak features: found=%t err=%v", found, err)
	}
	if !reflect.DeepEqual(features, []string{"token-exchange"}) {
		t.Errorf("Keycloak features = %#v, want %#v", features, []string{"token-exchange"})
	}

	options, found, err := unstructured.NestedSlice(kc.Object, "spec", "additionalOptions")
	if err != nil || !found {
		t.Fatalf("read Keycloak additionalOptions: found=%t err=%v", found, err)
	}
	wantOption := map[string]any{"name": "spi-connections-http-client--default--connection-pool-size", "value": "20"}
	for _, option := range options {
		if reflect.DeepEqual(option, wantOption) {
			return
		}
	}
	t.Errorf("Keycloak additionalOptions = %#v, missing %#v", options, wantOption)
}

func TestReconcileTelemetryFailureDoesNotReturnGlobalErrorOrHideIdentityStatus(t *testing.T) {
	config := &neteye.NetEyeElasticStackSpec{Enabled: true, ElasticsearchEndpoints: []string{"https://192.0.2.10:9200"}, Telemetry: &neteye.NetEyeTelemetrySpec{OTelCollector: &neteye.NetEyeOtelCollectorSpec{}, EDOTGateway: &neteye.NetEyeEDOTGatewaySpec{}}}
	c, _, ctx, ne, r := readyElasticStackTestPlatform(t, config)
	if err := c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.DefaultBasicAuthSecretName}, Data: map[string][]byte{"htpasswd": []byte("hash")}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.DefaultRootCASecretName}, Data: map[string][]byte{"tls.crt": []byte("ca")}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.DefaultIcingaApiKeySecretName}, Data: map[string][]byte{elasticstack.DefaultIcingaApiKeySecretKey: []byte("key")}}); err != nil {
		t.Fatal(err)
	}

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ne)})
	if err != nil {
		t.Fatalf("reconcile returned component failure globally: %v", err)
	}
	if result.RequeueAfter != DefaultWaitForProgressingRequeueAfter {
		t.Errorf("requeueAfter = %v, want %v", result.RequeueAfter, DefaultWaitForProgressingRequeueAfter)
	}
	current := &neteye.NetEye{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatalf("get neteye: %v", err)
	}
	if current.Status.Phase != neteye.PhaseFailed {
		t.Errorf("phase = %q, want %q", current.Status.Phase, neteye.PhaseFailed)
	}
	if identity := current.Status.ServicesStatus.Identity; identity == nil || identity.Status != neteye.ServiceStateReady {
		t.Errorf("identity status = %+v, want Ready", identity)
	}
	if module := current.Status.ServicesStatus.ElasticStack; module == nil || module.EDOTGateway == nil || module.EDOTGateway.Status != neteye.ServiceStateFailed || module.EDOTGateway.Message == "" {
		t.Errorf("EDOT gateway status = %+v, want Failed/missing Secret", module)
	}
}

func TestReconcileElasticStackEnabledCreatesCollector(t *testing.T) {
	config := &neteye.NetEyeElasticStackSpec{
		Enabled:                true,
		ElasticsearchEndpoints: []string{"https://192.0.2.10:9200"},
		Telemetry:              &neteye.NetEyeTelemetrySpec{OTelCollector: &neteye.NetEyeOtelCollectorSpec{Replicas: 3}, EDOTGateway: &neteye.NetEyeEDOTGatewaySpec{}},
	}
	c, _, ctx, ne, r := readyElasticStackTestPlatform(t, config)
	prerequisites := []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.DefaultIcingaApiKeySecretName}, Data: map[string][]byte{elasticstack.DefaultIcingaApiKeySecretKey: []byte("key")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.DefaultAPMAPIKeySecretName}, Data: map[string][]byte{elasticstack.DefaultAPMAPIKeySecretKey: []byte("key")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.DefaultBasicAuthSecretName}, Data: map[string][]byte{"htpasswd": []byte("user:hash")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.DefaultRootCASecretName}, Data: map[string][]byte{"tls.crt": []byte("certificate")}},
	}
	for _, prerequisite := range prerequisites {
		if err := c.Create(ctx, prerequisite); err != nil {
			t.Fatalf("create prerequisite %s: %v", prerequisite.GetName(), err)
		}
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ne)}); err != nil {
		t.Fatalf("reconcile elastic stack: %v", err)
	}
	for _, resource := range telemetryResourceInventory() {
		requireExists(ctx, t, c, resource.gvk, keycloak.WorkloadNamespace, resource.name)
	}
	assertReconcileKeepsNetworkPolicies(ctx, t, r, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ne)})
	deployment := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.DeploymentName}, deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 3 {
		t.Errorf("replicas = %v, want 3", deployment.Spec.Replicas)
	}
	collectorContainer := deployment.Spec.Template.Spec.Containers[0]
	if len(collectorContainer.EnvFrom) != 0 {
		t.Errorf("collector must not use envFrom: %#v", collectorContainer.EnvFrom)
	}
	if got := deploymentEnvValueFor(collectorContainer.Env, "OIDC_ISSUER"); got != "https://keycloak.example.com/auth/realms/master" {
		t.Errorf("collector OIDC_ISSUER env = %q", got)
	}
	if got := deploymentEnvValueFor(collectorContainer.Env, "ELASTICSEARCH_ENDPOINTS"); got != `["https://192.0.2.10:9200"]` {
		t.Errorf("collector ELASTICSEARCH_ENDPOINTS env = %q", got)
	}
	if apiKey := deploymentEnvVar(collectorContainer.Env, "ELASTICSEARCH_API_KEY"); apiKey == nil || apiKey.ValueFrom == nil || apiKey.ValueFrom.SecretKeyRef == nil {
		t.Errorf("collector API key must be a SecretKeyRef: %+v", apiKey)
	}
	edotDeployment := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.EDOTGatewayDeploymentName}, edotDeployment); err != nil {
		t.Fatal(err)
	}
	edotContainer := edotDeployment.Spec.Template.Spec.Containers[0]
	if len(edotContainer.EnvFrom) != 0 {
		t.Errorf("edot must not use envFrom: %#v", edotContainer.EnvFrom)
	}
	if got := deploymentEnvValueFor(edotContainer.Env, "ELASTICSEARCH_ENDPOINTS"); got != `["https://192.0.2.10:9200"]` {
		t.Errorf("edot ELASTICSEARCH_ENDPOINTS env = %q", got)
	}
	if apiKey := deploymentEnvVar(edotContainer.Env, "ELASTICSEARCH_API_KEY"); apiKey == nil || apiKey.ValueFrom == nil || apiKey.ValueFrom.SecretKeyRef == nil {
		t.Errorf("edot API key must be a SecretKeyRef: %+v", apiKey)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.VariablesConfigMapName}, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Errorf("collector variables ConfigMap must not exist: %v", err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: keycloak.WorkloadNamespace, Name: elasticstack.EDOTGatewayVariablesConfigMapName}, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Errorf("edot variables ConfigMap must not exist: %v", err)
	}
	current := &neteye.NetEye{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatal(err)
	}
	if current.Status.ServicesStatus.ElasticStack.OTelCollector.Status != neteye.ServiceStateNotReady {
		t.Errorf("Elastic Stack collector status before deployment readiness = %q", current.Status.ServicesStatus.ElasticStack.OTelCollector.Status)
	}
	markDeploymentReady(ctx, t, c, elasticstack.DeploymentName)
	markDeploymentReady(ctx, t, c, elasticstack.EDOTGatewayDeploymentName)
	markReady(ctx, t, c, requireExists(ctx, t, c, certificateGVK, keycloak.WorkloadNamespace, elasticstack.GRPCTLSCertName))
	markReady(ctx, t, c, requireExists(ctx, t, c, certificateGVK, keycloak.WorkloadNamespace, elasticstack.CrossTenantTLSCertName))
	markRouteAccepted(ctx, t, c, grpcRouteGVK, keycloak.WorkloadNamespace, elasticstack.GRPCRouteName, elasticstack.GRPCListenerName, ne.Spec.Gateway.Name)
	markRouteAccepted(ctx, t, c, httpRouteGVK, keycloak.WorkloadNamespace, elasticstack.HTTPRouteName, elasticstack.CrossTenantListenerName, ne.Spec.Gateway.Name)
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ne)}); err != nil {
		t.Fatalf("reconcile ready telemetry deployments: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatal(err)
	}
	if current.Status.ServicesStatus.ElasticStack.OTelCollector.Status != neteye.ServiceStateReady {
		t.Errorf("collector status after readiness = %q", current.Status.ServicesStatus.ElasticStack.OTelCollector.Status)
	}
	if current.Status.ServicesStatus.ElasticStack.EDOTGateway.Status != neteye.ServiceStateReady {
		t.Errorf("edot gateway status after readiness = %q", current.Status.ServicesStatus.ElasticStack.EDOTGateway.Status)
	}
	if current.Status.ServicesStatus.ElasticStack.Status != neteye.ServiceStateReady {
		t.Errorf("elastic stack aggregate status after readiness = %q", current.Status.ServicesStatus.ElasticStack.Status)
	}
	for _, route := range []struct {
		gvk  schema.GroupVersionKind
		name string
	}{{grpcRouteGVK, elasticstack.GRPCRouteName}, {httpRouteGVK, elasticstack.HTTPRouteName}} {
		object := requireExists(ctx, t, c, route.gvk, keycloak.WorkloadNamespace, route.name)
		parents, _, _ := unstructured.NestedSlice(object.Object, "spec", "parentRefs")
		if parents[0].(map[string]any)["namespace"] != keycloak.WorkloadNamespace {
			t.Errorf("%s parent refs = %#v", route.name, parents)
		}
	}
	for _, prerequisite := range prerequisites {
		current := prerequisite.DeepCopyObject().(client.Object)
		if err := c.Get(ctx, client.ObjectKeyFromObject(prerequisite), current); err != nil {
			t.Fatal(err)
		}
		if len(current.GetOwnerReferences()) != 0 {
			t.Errorf("prerequisite %s owner refs = %#v", current.GetName(), current.GetOwnerReferences())
		}
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.ElasticStack.Enabled = false
	if err := c.Update(ctx, current); err != nil {
		t.Fatalf("disable elastic stack: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ne)}); err != nil {
		t.Fatalf("reconcile disabled elastic stack: %v", err)
	}
	for _, resource := range telemetryResourceInventory() {
		object := newUnstructured(resource.gvk, keycloak.WorkloadNamespace, resource.name)
		if err := c.Get(ctx, client.ObjectKeyFromObject(object), object); !apierrors.IsNotFound(err) {
			t.Errorf("%s %s still exists or lookup failed: %v", resource.gvk.Kind, resource.name, err)
		}
	}
	for _, prerequisite := range prerequisites {
		preserved := prerequisite.DeepCopyObject().(client.Object)
		if err := c.Get(ctx, client.ObjectKeyFromObject(prerequisite), preserved); err != nil {
			t.Errorf("external Secret %s was not preserved on disable: %v", prerequisite.GetName(), err)
		}
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.ElasticStack.Enabled = true
	if err := c.Update(ctx, current); err != nil {
		t.Fatalf("re-enable elastic stack: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ne)}); err != nil {
		t.Fatalf("reconcile re-enabled elastic stack: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.ElasticStack = nil
	if err := c.Update(ctx, current); err != nil {
		t.Fatalf("remove elastic stack block: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ne)}); err != nil {
		t.Fatalf("reconcile removed elastic stack block: %v", err)
	}
	for _, resource := range telemetryResourceInventory() {
		object := newUnstructured(resource.gvk, keycloak.WorkloadNamespace, resource.name)
		if err := c.Get(ctx, client.ObjectKeyFromObject(object), object); !apierrors.IsNotFound(err) {
			t.Errorf("%s %s still exists after block removal or lookup failed: %v", resource.gvk.Kind, resource.name, err)
		}
	}
}

func TestAPIServerAppliesTelemetryDefaults(t *testing.T) {
	config := &neteye.NetEyeElasticStackSpec{Enabled: true, ElasticsearchEndpoints: []string{"https://192.0.2.10:9200"}, Telemetry: &neteye.NetEyeTelemetrySpec{OTelCollector: &neteye.NetEyeOtelCollectorSpec{}, EDOTGateway: &neteye.NetEyeEDOTGatewaySpec{}}}
	c, _, ctx, ne, _ := readyElasticStackTestPlatform(t, config)
	current := &neteye.NetEye{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatal(err)
	}
	collector := current.Spec.ElasticStack.Telemetry.OTelCollector
	if collector.Replicas != 1 || collector.BasicAuthSecretName != "otel-collector-basicauth" || collector.RootCASecretName != "neteye-root-ca" || collector.APIKeySecret == nil || *collector.APIKeySecret != (neteye.NetEyeSecretKeySelector{Name: "otel-collector-icinga-api-key-secret", Key: "api_key"}) {
		t.Errorf("collector defaults = %+v", collector)
	}
	gateway := current.Spec.ElasticStack.Telemetry.EDOTGateway
	if gateway.Replicas != 1 || gateway.RootCASecretName != "neteye-root-ca" || gateway.APIKeySecret == nil || *gateway.APIKeySecret != (neteye.NetEyeSecretKeySelector{Name: "otel-collector-apm-api-key-secret", Key: "api_key"}) {
		t.Errorf("gateway defaults = %+v", gateway)
	}
}

func TestAPIServerAppliesKeycloakDatabaseDefaults(t *testing.T) {
	c, _ := startEnvtest(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: keycloak.WorkloadNamespace}}); err != nil {
		t.Fatal(err)
	}
	ne := &neteye.NetEye{
		ObjectMeta: metav1.ObjectMeta{Name: "platform", Namespace: keycloak.WorkloadNamespace},
		Spec: neteye.NetEyeSpec{
			Version:                      neteye.CurrentNetEyeVersion,
			Gateway:                      neteye.NetEyeGatewaySpec{Name: "neteye", ClassName: "cilium"},
			InternalCertificateIssuerRef: "internal-issuer",
			Identity: neteye.NetEyeIdentitySpec{
				Hostname:     "keycloak.example.com",
				DBConnection: neteye.NetEyeDBConnectionSpec{Host: "mariadb.example.com"},
			},
		},
	}
	if err := c.Create(ctx, ne); err != nil {
		t.Fatalf("create NetEye with omitted database fields: %v", err)
	}
	current := &neteye.NetEye{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatal(err)
	}
	db := current.Spec.Identity.DBConnection
	if db.Vendor != neteye.DBVendorMariaDB || db.Port != 3306 || db.DBName != "keycloak" || db.UsernameSecret == nil || *db.UsernameSecret != (neteye.NetEyeSecretKeySelector{Name: "keycloak-db-credentials", Key: "username"}) || db.PasswordSecret == nil || *db.PasswordSecret != (neteye.NetEyeSecretKeySelector{Name: "keycloak-db-credentials", Key: "password"}) {
		t.Errorf("database defaults = %+v", db)
	}

	unsupported := ne.DeepCopy()
	unsupported.ObjectMeta = metav1.ObjectMeta{Name: "unsupported-vendor", Namespace: keycloak.WorkloadNamespace}
	unsupported.Spec.Identity.DBConnection.Vendor = "mysql"
	if err := c.Create(ctx, unsupported); !apierrors.IsInvalid(err) {
		t.Errorf("create NetEye with unsupported database vendor: err = %v, want Invalid", err)
	}
}

// The API server admits only what the Classis Server accepts in
// revoked_signers: SHA-256 fingerprints as 64 lowercase hex digits, each once,
// at most 64.
func TestAPIServerValidatesTheRevokedPackageSigners(t *testing.T) {
	c, _ := startEnvtest(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: keycloak.WorkloadNamespace}}); err != nil {
		t.Fatal(err)
	}
	netEyeRevoking := func(name string, signers ...string) *neteye.NetEye {
		return &neteye.NetEye{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: keycloak.WorkloadNamespace},
			Spec: neteye.NetEyeSpec{
				Version:                      neteye.CurrentNetEyeVersion,
				Gateway:                      neteye.NetEyeGatewaySpec{Name: "neteye", ClassName: "cilium"},
				InternalCertificateIssuerRef: "internal-issuer",
				Identity:                     neteye.NetEyeIdentitySpec{Hostname: "keycloak.example.com", DBConnection: neteye.NetEyeDBConnectionSpec{Host: "mariadb.example.com"}},
				ClassisServer:                &neteye.NetEyeClassisServersSpec{RevokedPackageSigners: signers},
			},
		}
	}
	many := make([]string, 65)
	for i := range many {
		many[i] = fmt.Sprintf("%064x", i)
	}

	if err := c.Create(ctx, netEyeRevoking("valid", strings.Repeat("a", 64), many[1])); err != nil {
		t.Errorf("create NetEye with two valid fingerprints: %v", err)
	}
	for name, signers := range map[string][]string{
		"uppercase":    {strings.Repeat("A", 64)},
		"too short":    {strings.Repeat("a", 63)},
		"colons":       {strings.TrimSuffix(strings.Repeat("aa:", 32), ":")},
		"duplicate":    {strings.Repeat("a", 64), strings.Repeat("a", 64)},
		"over the cap": many,
	} {
		if err := c.Create(ctx, netEyeRevoking(strings.ReplaceAll(name, " ", "-"), signers...)); !apierrors.IsInvalid(err) {
			t.Errorf("%s: err = %v, want Invalid", name, err)
		}
	}
}

func TestAPIServerDefaultsGatewayToManaged(t *testing.T) {
	c, _ := startEnvtest(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: keycloak.WorkloadNamespace}}); err != nil {
		t.Fatal(err)
	}
	ne := &neteye.NetEye{
		ObjectMeta: metav1.ObjectMeta{Name: "platform", Namespace: keycloak.WorkloadNamespace},
		Spec: neteye.NetEyeSpec{
			Version:                      neteye.CurrentNetEyeVersion,
			Gateway:                      neteye.NetEyeGatewaySpec{Name: "neteye", ClassName: "cilium"},
			InternalCertificateIssuerRef: "internal-issuer",
			Identity:                     neteye.NetEyeIdentitySpec{Hostname: "keycloak.example.com", DBConnection: neteye.NetEyeDBConnectionSpec{Host: "mariadb.example.com"}},
		},
	}
	if err := c.Create(ctx, ne); err != nil {
		t.Fatal(err)
	}
	if ne.Spec.Gateway.Managed == nil || !*ne.Spec.Gateway.Managed {
		t.Errorf("gateway.managed default = %v, want true", ne.Spec.Gateway.Managed)
	}
}

func TestReconcileUnmanagedGatewayDeletesOwnedExposure(t *testing.T) {
	c, _, ctx, ne, r := readyElasticStackTestPlatform(t, nil)
	ns := keycloak.WorkloadNamespace
	owned := []struct {
		gvk  schema.GroupVersionKind
		name string
	}{
		{gatewayGVK, ne.Spec.Gateway.Name},
		{httpRouteGVK, resources.HTTPToHTTPSRedirectRouteName},
		{httpRouteGVK, keycloak.HTTPRouteName},
		{certificateGVK, keycloak.TLSCertificateName},
	}
	for _, resource := range owned {
		requireExists(ctx, t, c, resource.gvk, ns, resource.name)
	}
	userGateway := newUnstructured(gatewayGVK, ns, "user-gateway")
	userGateway.Object["spec"] = map[string]any{"gatewayClassName": "aws", "listeners": []any{map[string]any{"name": "http", "protocol": "HTTP", "port": int64(80)}}}
	if err := c.Create(ctx, userGateway); err != nil {
		t.Fatalf("create user Gateway: %v", err)
	}

	current := &neteye.NetEye{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Gateway = neteye.NetEyeGatewaySpec{Managed: ptr.To(false)}
	current.Spec.InternalCertificateIssuerRef = ""
	if err := c.Update(ctx, current); err != nil {
		t.Fatalf("disable gateway management: %v", err)
	}
	if err := c.Delete(ctx, newUnstructured(issuerGVK, ns, "internal-issuer")); err != nil {
		t.Fatalf("delete issuer: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ne)}); err != nil {
		t.Fatalf("reconcile unmanaged gateway: %v", err)
	}

	for _, resource := range owned {
		object := newUnstructured(resource.gvk, ns, resource.name)
		if err := c.Get(ctx, client.ObjectKeyFromObject(object), object); !apierrors.IsNotFound(err) {
			t.Errorf("%s %s still exists or lookup failed: %v", resource.gvk.Kind, resource.name, err)
		}
	}
	requireExists(ctx, t, c, gatewayGVK, ns, "user-gateway")
	requireExists(ctx, t, c, schema.GroupVersionKind{Group: "k8s.keycloak.org", Version: "v2beta1", Kind: "Keycloak"}, ns, keycloak.InstanceName)
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatal(err)
	}
	if identity := current.Status.ServicesStatus.Identity; identity == nil || identity.Status != neteye.ServiceStateReady {
		t.Errorf("identity status = %+v, want Ready", identity)
	}
	if current.Status.Phase == neteye.PhaseFailed {
		t.Errorf("phase = %q: %s", current.Status.Phase, current.Status.Message)
	}
}

func TestAPIServerAcceptsNullableKeycloakRealmPasswordPolicy(t *testing.T) {
	c, _ := startEnvtest(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: keycloak.WorkloadNamespace}}); err != nil {
		t.Fatal(err)
	}
	for _, policy := range []struct {
		name  string
		value any
	}{
		{name: "policy-null", value: nil},
		{name: "policy-string", value: "length(12) and digits(2)"},
	} {
		realm := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "neteye.cloud/v1alpha1",
			"kind":       "KeycloakRealm",
			"metadata": map[string]any{
				"name": policy.name, "namespace": keycloak.WorkloadNamespace,
			},
			"spec": map[string]any{"realm": policy.name, "passwordPolicy": policy.value},
		}}
		if err := c.Create(ctx, realm); err != nil {
			t.Fatalf("create realm with passwordPolicy %v: %v", policy.value, err)
		}
		stored := &unstructured.Unstructured{}
		stored.SetGroupVersionKind(realm.GroupVersionKind())
		if err := c.Get(ctx, client.ObjectKeyFromObject(realm), stored); err != nil {
			t.Fatal(err)
		}
		got, found, err := unstructured.NestedFieldNoCopy(stored.Object, "spec", "passwordPolicy")
		if err != nil || !found || got != policy.value {
			t.Errorf("passwordPolicy = %v (found=%t, err=%v), want %v", got, found, err, policy.value)
		}
	}
}

func TestReconcileIdentityTelemetryEnableAndDisable(t *testing.T) {
	config := &neteye.NetEyeElasticStackSpec{Enabled: true, ElasticsearchEndpoints: []string{"https://192.0.2.10:9200"}, Telemetry: &neteye.NetEyeTelemetrySpec{OTelCollector: &neteye.NetEyeOtelCollectorSpec{}, EDOTGateway: &neteye.NetEyeEDOTGatewaySpec{}}}
	c, _, ctx, ne, r := readyElasticStackTestPlatform(t, config)
	namespace := keycloak.WorkloadNamespace
	for _, secret := range []struct {
		name string
		key  string
	}{
		{elasticstack.DefaultAPMAPIKeySecretName, elasticstack.DefaultAPMAPIKeySecretKey},
		{elasticstack.DefaultRootCASecretName, "tls.crt"},
	} {
		if err := c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: secret.name}, Data: map[string][]byte{secret.key: []byte("value")}}); err != nil {
			t.Fatal(err)
		}
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ne)}
	current := &neteye.NetEye{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Identity.Telemetry = &neteye.NetEyeIdentityTelemetrySpec{}
	if err := c.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
		t.Fatal(err)
	}
	if current.Spec.Identity.Telemetry.LogsEnabled || current.Spec.Identity.Telemetry.MetricsEnabled {
		t.Fatalf("identity telemetry defaults = %+v, want both false", current.Spec.Identity.Telemetry)
	}
	for _, flags := range []neteye.NetEyeIdentityTelemetrySpec{
		{LogsEnabled: true, ResourceAttributes: map[string]string{"data_stream.namespace": "tenant-a", "deployment.environment": "production"}},
		{MetricsEnabled: true, ResourceAttributes: map[string]string{"deployment.environment": "staging"}},
		{LogsEnabled: true, MetricsEnabled: true, ResourceAttributes: map[string]string{"data_stream.namespace": "tenant-b"}},
		{ResourceAttributes: map[string]string{"data_stream.namespace": "unused"}},
	} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(ne), current); err != nil {
			t.Fatal(err)
		}
		*current.Spec.Identity.Telemetry = flags
		if err := c.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Reconcile(ctx, request); err != nil {
			t.Fatal(err)
		}
		kc := requireExists(ctx, t, c, schema.GroupVersionKind{Group: "k8s.keycloak.org", Version: "v2beta1", Kind: "Keycloak"}, namespace, keycloak.InstanceName)
		telemetry, hasEndpoint, err := unstructured.NestedMap(kc.Object, "spec", "telemetry")
		if err != nil || hasEndpoint != (flags.LogsEnabled || flags.MetricsEnabled) {
			t.Errorf("Keycloak telemetry present=%t, flags=%+v, err=%v", hasEndpoint, flags, err)
		}
		if hasEndpoint {
			if got, want := telemetry["serviceName"], "neteye-keycloak"; got != want {
				t.Errorf("Keycloak serviceName = %q, want %q", got, want)
			}
			resourceAttributes, found, err := unstructured.NestedStringMap(telemetry, "resourceAttributes")
			if err != nil || !found {
				t.Fatalf("read Keycloak resourceAttributes: found=%t err=%v", found, err)
			}
			want := map[string]string{"data_stream.namespace": "neteye_system_internal"}
			for key, value := range flags.ResourceAttributes {
				want[key] = value
			}
			if !reflect.DeepEqual(resourceAttributes, want) {
				t.Errorf("Keycloak resourceAttributes = %#v, want %#v", resourceAttributes, want)
			}
		}
		optimized, found, err := unstructured.NestedBool(kc.Object, "spec", "startOptimized")
		if err != nil || !found || optimized {
			t.Errorf("startOptimized = %t, found=%t, err=%v", optimized, found, err)
		}
		if strategy, found, err := unstructured.NestedString(kc.Object, "spec", "update", "strategy"); err != nil || !found || strategy != "Auto" {
			t.Errorf("update strategy = %q, found=%t, err=%v", strategy, found, err)
		}
		gateway := requireExists(ctx, t, c, networkPolicyGVK, namespace, elasticstack.EDOTGatewayIngressPolicyName)
		gatewayRules, hasRules, err := unstructured.NestedSlice(gateway.Object, "spec", "ingress")
		if err != nil || !hasRules {
			t.Fatalf("read %s rules: found=%t err=%v", elasticstack.EDOTGatewayIngressPolicyName, hasRules, err)
		}
		wantRules := 1
		if flags.LogsEnabled || flags.MetricsEnabled {
			wantRules++
		}
		if len(gatewayRules) != wantRules {
			t.Errorf("%s rules = %#v, want %d", elasticstack.EDOTGatewayIngressPolicyName, gatewayRules, wantRules)
		}
		// Keycloak egress does not vary with telemetry.
		keycloakEgress := requireExists(ctx, t, c, networkPolicyGVK, namespace, keycloak.EgressPolicyName)
		egressRules, hasEgress, err := unstructured.NestedSlice(keycloakEgress.Object, "spec", "egress")
		if err != nil || !hasEgress || !reflect.DeepEqual(egressRules, []any{map[string]any{}}) {
			t.Errorf("keycloak egress rules = %#v, found=%t err=%v", egressRules, hasEgress, err)
		}
	}
}

func readyElasticStackTestPlatform(t *testing.T, elasticConfig *neteye.NetEyeElasticStackSpec) (client.Client, *runtime.Scheme, context.Context, *neteye.NetEye, *NetEyeReconciler) {
	t.Helper()
	c, s := startEnvtest(t)
	ctx := context.Background()
	namespace := keycloak.WorkloadNamespace
	for _, name := range []string{namespace} {
		if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatalf("create namespace: %v", err)
		}
	}
	if err := c.Create(ctx, newUnstructured(issuerGVK, namespace, "internal-issuer")); err != nil {
		t.Fatal(err)
	}
	ne := &neteye.NetEye{
		ObjectMeta: metav1.ObjectMeta{Name: "platform", Namespace: namespace},
		Spec: neteye.NetEyeSpec{
			Version:                      neteye.CurrentNetEyeVersion,
			InternalCertificateIssuerRef: "internal-issuer",
			Gateway:                      neteye.NetEyeGatewaySpec{Name: "neteye", ClassName: "cilium"},
			Identity: neteye.NetEyeIdentitySpec{
				Hostname: "keycloak.example.com",
				PodExtraEnvVars: []neteye.NetEyeEnvVar{
					{Name: "JAVA_OPTS_APPEND", Value: "-Djava.net.preferIPv6Addresses=true"},
				},
				AdditionalOptions: []neteye.NetEyeKeycloakOption{
					{Name: "spi-connections-http-client--default--connection-pool-size", Value: "20"},
				},
				EnabledFeatures: []string{"token-exchange"},
				DBConnection: neteye.NetEyeDBConnectionSpec{
					Host:           "mariadb.example.com",
					DBName:         "keycloak",
					UsernameSecret: &neteye.NetEyeSecretKeySelector{Name: "kc-db", Key: "username"},
					PasswordSecret: &neteye.NetEyeSecretKeySelector{Name: "kc-db", Key: "password"},
				},
			},
			ElasticStack: elasticConfig,
		},
	}
	if err := c.Create(ctx, ne); err != nil {
		t.Fatal(err)
	}
	r := &NetEyeReconciler{Client: c, Log: logr.Discard(), Scheme: s, KeycloakComponent: keycloak.NewComponent(c, logr.Discard()), OTelCollectorComponent: elasticstack.NewOTelCollectorComponent(c), EDOTGatewayComponent: elasticstack.NewEDOTGatewayComponent(c)}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ne)}
	if _, err := r.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	markReady(ctx, t, c, requireExists(ctx, t, c, certificateGVK, namespace, keycloak.TLSCertificateName))
	if _, err := r.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	kc := requireExists(ctx, t, c, schema.GroupVersionKind{Group: "k8s.keycloak.org", Version: "v2beta1", Kind: "Keycloak"}, namespace, keycloak.InstanceName)
	if err := unstructured.SetNestedField(kc.Object, kc.GetGeneration(), "status", "observedGeneration"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(kc.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(ctx, kc); err != nil {
		t.Fatal(err)
	}
	// No KeycloakRealm or KeycloakUser controller runs under envtest, so drive
	// the identity readiness gates by hand: one reconcile per gate, since the
	// master realm is declared before any account and the root user is only
	// declared once the internal admin is Ready.
	if _, err := r.Reconcile(ctx, request); err != nil {
		t.Fatalf("reconcile to declare the master realm: %v", err)
	}
	markRealmReady(ctx, t, c, namespace, keycloak.MasterRealmResourceName)
	if _, err := r.Reconcile(ctx, request); err != nil {
		t.Fatalf("reconcile to declare the internal admin user: %v", err)
	}
	markUserReady(ctx, t, c, namespace, keycloak.InternalAdminResourceName)
	if _, err := r.Reconcile(ctx, request); err != nil {
		t.Fatalf("reconcile to declare the root user: %v", err)
	}
	markUserReady(ctx, t, c, namespace, keycloak.RootResourceName)
	return c, s, ctx, ne, r
}

func markReady(ctx context.Context, t *testing.T, c client.Client, object *unstructured.Unstructured) {
	t.Helper()
	if err := unstructured.SetNestedSlice(object.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(ctx, object); err != nil {
		t.Fatal(err)
	}
}

func markRealmReady(ctx context.Context, t *testing.T, c client.Client, namespace, name string) {
	t.Helper()
	realm := &neteye.KeycloakRealm{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, realm); err != nil {
		t.Fatalf("get keycloak realm %q: %v", name, err)
	}
	realm.Status.Status = neteye.ServiceStateReady
	if err := c.Status().Update(ctx, realm); err != nil {
		t.Fatalf("mark keycloak realm %q ready: %v", name, err)
	}
}

func markUserReady(ctx context.Context, t *testing.T, c client.Client, namespace, name string) {
	t.Helper()
	user := &neteye.KeycloakUser{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, user); err != nil {
		t.Fatalf("get keycloak user %q: %v", name, err)
	}
	user.Status.Status = neteye.ServiceStateReady
	if err := c.Status().Update(ctx, user); err != nil {
		t.Fatalf("mark keycloak user %q ready: %v", name, err)
	}
}

func newUnstructured(gvk schema.GroupVersionKind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

func requireExists(ctx context.Context, t *testing.T, c client.Client, gvk schema.GroupVersionKind, namespace, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, u); err != nil {
		t.Fatalf("expected %s %s/%s to exist: %v", gvk.Kind, namespace, name, err)
	}
	return u
}

func TestReconcileBaseResourcesAgainstAPIServer(t *testing.T) {
	c, s := startEnvtest(t)
	ctx := context.Background()
	ns := keycloak.WorkloadNamespace

	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	if err := c.Create(ctx, newUnstructured(issuerGVK, ns, "internal-issuer")); err != nil {
		t.Fatalf("create issuer: %v", err)
	}

	ne := &neteye.NetEye{
		ObjectMeta: metav1.ObjectMeta{Name: "platform", Namespace: ns},
		Spec: neteye.NetEyeSpec{
			Version:                      neteye.CurrentNetEyeVersion,
			InternalCertificateIssuerRef: "internal-issuer",
			Gateway: neteye.NetEyeGatewaySpec{
				Name:      "neteye-gw",
				ClassName: "cilium",
			},
			Identity: neteye.NetEyeIdentitySpec{
				Hostname: "keycloak.example.com",
				DBConnection: neteye.NetEyeDBConnectionSpec{
					Host:           "mariadb.example.com",
					DBName:         "keycloak",
					UsernameSecret: &neteye.NetEyeSecretKeySelector{Name: "kc-db", Key: "username"},
					PasswordSecret: &neteye.NetEyeSecretKeySelector{Name: "kc-db", Key: "password"},
				},
			},
		},
	}
	if err := c.Create(ctx, ne); err != nil {
		t.Fatalf("create neteye: %v", err)
	}

	r := &NetEyeReconciler{
		Client:                 c,
		Log:                    logr.Discard(),
		Scheme:                 s,
		KeycloakComponent:      keycloak.NewComponent(c, logr.Discard()),
		OTelCollectorComponent: elasticstack.NewOTelCollectorComponent(c),
		EDOTGatewayComponent:   elasticstack.NewEDOTGatewayComponent(c),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "platform"}}

	// Earlier releases created CiliumNetworkPolicies under the same names.
	foreignOwner := ownerReferenceFor(ne)
	foreignOwner.Name, foreignOwner.UID = "other", "other-uid"
	legacyPolicies := map[string]metav1.OwnerReference{
		resources.DefaultDenyPolicyName: ownerReferenceFor(ne),
		keycloak.EgressPolicyName:       ownerReferenceFor(ne),
		keycloak.HostPolicyName:         foreignOwner,
	}
	for name, owner := range legacyPolicies {
		legacy := newUnstructured(ciliumPolicyGVK, keycloak.WorkloadNamespace, name)
		legacy.SetOwnerReferences([]metav1.OwnerReference{owner})
		legacy.Object["spec"] = map[string]any{"endpointSelector": map[string]any{}}
		if err := c.Create(ctx, legacy); err != nil {
			t.Fatalf("create legacy CiliumNetworkPolicy %s: %v", name, err)
		}
	}

	res, err := r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter != DefaultWaitForProgressingRequeueAfter {
		t.Errorf("requeueAfter = %v, want %v", res.RequeueAfter, DefaultWaitForProgressingRequeueAfter)
	}

	gateway := requireExists(ctx, t, c, gatewayGVK, ns, "neteye-gw")
	assertNetEyeOwner(t, gateway)
	listeners, _, _ := unstructured.NestedSlice(gateway.Object, "spec", "listeners")
	if len(listeners) != 2 {
		t.Fatalf("gateway listeners = %d, want 2 (http + keycloak)", len(listeners))
	}
	for _, listener := range listeners {
		namespaces, _, _ := unstructured.NestedMap(listener.(map[string]any), "allowedRoutes", "namespaces")
		if namespaces["from"] != "Same" {
			t.Errorf("allowedRoutes.namespaces.from = %v, want Same", namespaces["from"])
		}
	}
	keycloakListener := gatewayListenerByName(t, listeners, keycloak.GatewayListenerName)
	if keycloakListener["hostname"] != keycloak.RouteHostname {
		t.Errorf("keycloak listener hostname = %v, want %q", keycloakListener["hostname"], keycloak.RouteHostname)
	}
	certRefs, _, _ := unstructured.NestedSlice(keycloakListener, "tls", "certificateRefs")
	if len(certRefs) != 1 || certRefs[0].(map[string]any)["name"] != keycloak.TLSSecretName {
		t.Errorf("keycloak listener certificateRefs = %v, want secret %q", certRefs, keycloak.TLSSecretName)
	}
	requireExists(ctx, t, c, httpRouteGVK, ns, resources.HTTPToHTTPSRedirectRouteName)

	for name, owner := range legacyPolicies {
		legacy := newUnstructured(ciliumPolicyGVK, keycloak.WorkloadNamespace, name)
		err := c.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)
		if owner.UID == ne.UID && !apierrors.IsNotFound(err) {
			t.Errorf("owned legacy CiliumNetworkPolicy %s still exists or lookup failed: %v", name, err)
		}
		if owner.UID != ne.UID && err != nil {
			t.Errorf("foreign legacy CiliumNetworkPolicy %s was not preserved: %v", name, err)
		}
	}

	keycloakEgress := requireExists(ctx, t, c, networkPolicyGVK, keycloak.WorkloadNamespace, keycloak.EgressPolicyName)
	assertNetEyeOwner(t, keycloakEgress)
	keycloakEgressRules, found, err := unstructured.NestedSlice(keycloakEgress.Object, "spec", "egress")
	if err != nil || !found || !reflect.DeepEqual(keycloakEgressRules, []any{map[string]any{}}) {
		t.Errorf("keycloak egress = %#v, want every destination allowed", keycloakEgressRules)
	}
	defaultDeny := requireExists(ctx, t, c, networkPolicyGVK, keycloak.WorkloadNamespace, resources.DefaultDenyPolicyName)
	assertNetEyeOwner(t, defaultDeny)
	assertNetEyeOwner(t, requireExists(ctx, t, c, schema.GroupVersionKind{Group: "coordination.k8s.io", Version: "v1", Kind: "Lease"}, keycloak.WorkloadNamespace, clusterAuthorityLeaseName))
	defaultDenySpec, _, _ := unstructured.NestedMap(defaultDeny.Object, "spec")
	if want := map[string]any{"podSelector": map[string]any{}, "policyTypes": []any{"Ingress", "Egress"}}; !reflect.DeepEqual(defaultDenySpec, want) {
		t.Errorf("default deny spec = %#v, want %#v", defaultDenySpec, want)
	}

	got := &neteye.NetEye{}
	if err := c.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatalf("get neteye: %v", err)
	}
	if got.Status.Phase != neteye.PhaseInstalling {
		t.Errorf("phase = %q, want %q", got.Status.Phase, neteye.PhaseInstalling)
	}

	keycloakCertificate := requireExists(ctx, t, c, certificateGVK, keycloak.WorkloadNamespace, keycloak.TLSCertificateName)
	assertNetEyeOwner(t, keycloakCertificate)
	if dnsNames, _, _ := unstructured.NestedStringSlice(keycloakCertificate.Object, "spec", "dnsNames"); len(dnsNames) != 1 || dnsNames[0] != keycloak.RouteHostname {
		t.Errorf("keycloak certificate dnsNames = %v, want [%s]", dnsNames, keycloak.RouteHostname)
	}
	if err := unstructured.SetNestedSlice(keycloakCertificate.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(ctx, keycloakCertificate); err != nil {
		t.Fatalf("update shared Keycloak certificate status: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	keycloakInstance := requireExists(ctx, t, c, schema.GroupVersionKind{Group: "k8s.keycloak.org", Version: "v2beta1", Kind: "Keycloak"}, keycloak.WorkloadNamespace, keycloak.InstanceName)
	if err := unstructured.SetNestedField(keycloakInstance.Object, keycloakInstance.GetGeneration(), "status", "observedGeneration"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(keycloakInstance.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(ctx, keycloakInstance); err != nil {
		t.Fatalf("update keycloak instance status: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("third reconcile: %v", err)
	}
	route := requireExists(ctx, t, c, httpRouteGVK, keycloak.WorkloadNamespace, keycloak.HTTPRouteName)
	assertNetEyeOwner(t, route)
	assertNetEyeOwner(t, keycloakInstance)
	for _, name := range []string{keycloak.EgressPolicyName, keycloak.IngressPolicyName, keycloak.HostPolicyName} {
		assertNetEyeOwner(t, requireExists(ctx, t, c, networkPolicyGVK, keycloak.WorkloadNamespace, name))
	}
	assertReconcileKeepsNetworkPolicies(ctx, t, r, req)
	parentRefs, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs")
	parentRef := parentRefs[0].(map[string]any)
	if parentRef["namespace"] != keycloak.WorkloadNamespace {
		t.Errorf("route parent namespace = %v, want %q", parentRef["namespace"], keycloak.WorkloadNamespace)
	}
	if parentRef["sectionName"] != keycloak.GatewayListenerName {
		t.Errorf("route sectionName = %v, want %q", parentRef["sectionName"], keycloak.GatewayListenerName)
	}
	hostnames, _, _ := unstructured.NestedSlice(route.Object, "spec", "hostnames")
	if len(hostnames) != 1 || hostnames[0] != keycloak.RouteHostname {
		t.Errorf("route hostnames = %v, want [%s]", hostnames, keycloak.RouteHostname)
	}
}

func telemetryResourceInventory() []struct {
	gvk  schema.GroupVersionKind
	name string
} {
	return []struct {
		gvk  schema.GroupVersionKind
		name string
	}{
		{schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, elasticstack.ConfigMapName},
		{schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, elasticstack.DeploymentName},
		{schema.GroupVersionKind{Version: "v1", Kind: "Service"}, elasticstack.ServiceName},
		{grpcRouteGVK, elasticstack.GRPCRouteName},
		{httpRouteGVK, elasticstack.HTTPRouteName},
		{certificateGVK, elasticstack.GRPCTLSCertName},
		{certificateGVK, elasticstack.CrossTenantTLSCertName},
		{networkPolicyGVK, elasticstack.IngressPolicyName},
		{networkPolicyGVK, elasticstack.EgressPolicyName},
		{schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, elasticstack.EDOTGatewayConfigMapName},
		{schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, elasticstack.EDOTGatewayDeploymentName},
		{schema.GroupVersionKind{Version: "v1", Kind: "Service"}, elasticstack.EDOTGatewayServiceName},
		{networkPolicyGVK, elasticstack.EDOTGatewayIngressPolicyName},
		{networkPolicyGVK, elasticstack.EDOTGatewayEgressPolicyName},
	}
}

func deploymentEnvVar(env []corev1.EnvVar, name string) *corev1.EnvVar {
	for i := range env {
		if env[i].Name == name {
			return &env[i]
		}
	}
	return nil
}

func deploymentEnvValueFor(env []corev1.EnvVar, name string) string {
	if v := deploymentEnvVar(env, name); v != nil {
		return v.Value
	}
	return ""
}

func markDeploymentReady(ctx context.Context, t *testing.T, c client.Client, name string) {
	t.Helper()
	deployment := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: keycloak.WorkloadNamespace, Name: name}, deployment); err != nil {
		t.Fatalf("get deployment %q: %v", name, err)
	}
	deployment.Status.ObservedGeneration = deployment.Generation
	deployment.Status.Replicas = *deployment.Spec.Replicas
	deployment.Status.ReadyReplicas = *deployment.Spec.Replicas
	deployment.Status.UpdatedReplicas = *deployment.Spec.Replicas
	if err := c.Status().Update(ctx, deployment); err != nil {
		t.Fatalf("mark deployment %q ready: %v", name, err)
	}
}

func markRouteAccepted(ctx context.Context, t *testing.T, c client.Client, gvk schema.GroupVersionKind, namespace, name, section, gatewayName string) {
	t.Helper()
	route := requireExists(ctx, t, c, gvk, namespace, name)
	generation := route.GetGeneration()
	parent := map[string]any{
		"parentRef": map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "namespace": namespace, "name": gatewayName, "sectionName": section},
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": "True", "observedGeneration": generation},
			map[string]any{"type": "ResolvedRefs", "status": "True", "observedGeneration": generation},
		},
	}
	if err := unstructured.SetNestedSlice(route.Object, []any{parent}, "status", "parents"); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(ctx, route); err != nil {
		t.Fatalf("mark route %q accepted: %v", name, err)
	}
}

// networkPolicyUpdates records the NetworkPolicy updates sent through it.
type networkPolicyUpdates struct {
	client.Client
	names []string
}

func (c *networkPolicyUpdates) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if obj.GetObjectKind().GroupVersionKind() == networkPolicyGVK {
		c.names = append(c.names, obj.GetName())
	}
	return c.Client.Update(ctx, obj, opts...)
}

// assertReconcileKeepsNetworkPolicies fails when an unchanged reconcile updates
// a NetworkPolicy: the desired spec then differs from the one the API server
// stores after defaulting, and every reconcile sends an update.
func assertReconcileKeepsNetworkPolicies(ctx context.Context, t *testing.T, r *NetEyeReconciler, req ctrl.Request) {
	t.Helper()
	updates := &networkPolicyUpdates{Client: r.Client}
	repeat := *r
	repeat.Client = updates
	repeat.KeycloakComponent = keycloak.NewComponent(updates, logr.Discard())
	repeat.OTelCollectorComponent = elasticstack.NewOTelCollectorComponent(updates)
	repeat.EDOTGatewayComponent = elasticstack.NewEDOTGatewayComponent(updates)
	if _, err := repeat.Reconcile(ctx, req); err != nil {
		t.Fatalf("repeat reconcile: %v", err)
	}
	if len(updates.names) != 0 {
		t.Errorf("unchanged reconcile updated NetworkPolicies %v", updates.names)
	}
}

func assertNetEyeOwner(t *testing.T, object *unstructured.Unstructured) {
	t.Helper()
	owners := object.GetOwnerReferences()
	if len(owners) != 1 || owners[0].Name != "platform" || owners[0].Kind != "NetEye" || owners[0].Controller == nil || !*owners[0].Controller {
		t.Errorf("%s %s/%s owner references = %v, want NetEye/platform controller owner", object.GetKind(), object.GetNamespace(), object.GetName(), owners)
	}
}

func gatewayListenerByName(t *testing.T, listeners []any, name string) map[string]any {
	t.Helper()
	for _, listener := range listeners {
		listenerSpec := listener.(map[string]any)
		if listenerSpec["name"] == name {
			return listenerSpec
		}
	}
	t.Fatalf("gateway listener %q not found", name)
	return nil
}

func TestAPIServerValidatesNetEyeTenantSchema(t *testing.T) {
	c, _ := startEnvtest(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testTenant}}); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		name, version, displayName, want string
	}{
		"empty version":        {testTenant, "", "Default", "spec.version"},
		"version format":       {testTenant, "4.51.0", "Default", "spec.version"},
		"empty display name":   {testTenant, "4.51", "", "spec.displayName"},
		"too long":             {testTenant, "4.51", strings.Repeat("x", 64), "spec.displayName"},
		"surrounding spaces":   {testTenant, "4.51", " Default", "surrounding whitespace"},
		"control character":    {testTenant, "4.51", "De\nfault", "control or format characters"},
		"format character":     {testTenant, "4.51", "De\u200bfault", "control or format characters"},
		"line separator":       {testTenant, "4.51", "Acme\u2028Corp", "line or paragraph separators"},
		"only a blank symbol":  {testTenant, "4.51", "\u2800", "at least one letter or digit"},
		"only punctuation":     {testTenant, "4.51", "---", "at least one letter or digit"},
		"Hangul filler":        {testTenant, "4.51", "\u3164", "at least one letter or digit"},
		"choseong filler":      {testTenant, "4.51", "\u115f", "at least one letter or digit"},
		"jungseong filler":     {testTenant, "4.51", "\u1160", "at least one letter or digit"},
		"half-width filler":    {testTenant, "4.51", "\uffa0\uffa0", "at least one letter or digit"},
		"64 characters":        {testTenant, "4.51", strings.Repeat("ü", 64), "spec.displayName"},
		"id too short":         {"neteye-tenant-abc", "4.51", "Default", "metadata.name must be"},
		"look-alike character": {"neteye-tenant-2bh46bf0", "4.51", "Default", "metadata.name must be"},
		"shared namespace":     {neteye.NetEyeNamespace, "4.51", "Default", "metadata.name must be"},
	} {
		t.Run(name, func(t *testing.T) {
			tenant := &neteye.NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: test.name}, Spec: neteye.NetEyeTenantSpec{Version: test.version, DisplayName: test.displayName}}
			if err := c.Create(ctx, tenant); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want it to contain %q", err, test.want)
			}
		})
	}

	// A request without a required field is refused, not only one with an
	// empty value.
	for _, field := range []string{"version", "displayName"} {
		spec := map[string]any{"version": neteye.CurrentNetEyeVersion, "displayName": "Default"}
		delete(spec, field)
		omitted := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": neteye.GroupVersion.String(),
			"kind":       "NetEyeTenant",
			"metadata":   map[string]any{"namespace": testTenant, "name": testTenant},
			"spec":       spec,
		}}
		if err := c.Create(ctx, omitted, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "spec."+field+": Required value") {
			t.Errorf("tenant without spec.%s: error = %v, want a required value", field, err)
		}
	}

	// The length counts characters, not bytes: 63 two-byte characters fit.
	// A real letter or a digit is enough, also next to a Hangul filler.
	for _, displayName := range []string{strings.Repeat("ü", 63), "한국", "\u3164A", "42"} {
		valid := &neteye.NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: testTenant}, Spec: neteye.NetEyeTenantSpec{Version: neteye.CurrentNetEyeVersion, DisplayName: displayName}}
		if err := c.Create(ctx, valid, client.DryRunAll); err != nil {
			t.Errorf("display name %q rejected: %v", displayName, err)
		}
	}
	// The CRD schema accepts an external member without a type and sets the
	// type to Internal. The unit tests of the webhook cover the rejection of
	// this database.
	untyped := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": neteye.GroupVersion.String(),
		"kind":       "NetEyeTenant",
		"metadata":   map[string]any{"namespace": testTenant, "name": testTenant},
		"spec": map[string]any{
			"version":     neteye.CurrentNetEyeVersion,
			"displayName": "Untyped",
			"database":    map[string]any{"external": map[string]any{"host": "pg.example.com", "caSecret": map[string]any{"name": "pg-ca", "key": "ca.crt"}}},
		},
	}}
	if err := c.Create(ctx, untyped, client.DryRunAll); err != nil {
		t.Fatalf("tenant with an untyped database rejected: %v", err)
	}
	if got, _, _ := unstructured.NestedString(untyped.Object, "spec", "database", "type"); got != string(neteye.TenantDatabaseInternal) {
		t.Errorf("type of an untyped database = %q, want the default Internal", got)
	}
	tenant := &neteye.NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: testTenant}, Spec: neteye.NetEyeTenantSpec{Version: neteye.CurrentNetEyeVersion, DisplayName: "Würth Italy"}}
	if err := c.Create(ctx, tenant); err != nil {
		t.Fatalf("valid tenant rejected: %v", err)
	}
	if !tenant.Spec.EffectiveUseProcedureGates() || tenant.Spec.UseProcedureGates == nil {
		t.Errorf("useProcedureGates = %v, want the default true", tenant.Spec.UseProcedureGates)
	}
	// A tenant without spec.database is stored with a database of type
	// Internal, so every tenant shows the type of its database.
	if tenant.Spec.Database == nil || tenant.Spec.Database.Type != neteye.TenantDatabaseInternal {
		t.Errorf("database = %+v, want the default type Internal", tenant.Spec.Database)
	}
	tenant.Status = neteye.NetEyeTenantStatus{
		Phase:              neteye.PhaseReady,
		Message:            "All components are ready",
		ObservedGeneration: tenant.Generation,
		CurrentVersion:     neteye.CurrentNetEyeVersion,
	}
	if err := c.Status().Update(ctx, tenant); err != nil {
		t.Fatalf("status subresource update: %v", err)
	}
}

func TestAPIServerGivesADisplayNameToOneTenantOnly(t *testing.T) {
	c, s := startEnvtest(t)
	ctx := context.Background()
	for _, name := range []string{neteye.NetEyeNamespace, testTenant, otherTenant} {
		if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	// Without the admission webhook, both tenants are created with the same
	// display name, as after two concurrent creates.
	for _, name := range []string{testTenant, otherTenant} {
		tenant := &neteye.NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: name}, Spec: neteye.NetEyeTenantSpec{Version: neteye.CurrentNetEyeVersion, DisplayName: "Default"}}
		if err := c.Create(ctx, tenant); err != nil {
			t.Fatal(err)
		}
	}
	r := &NetEyeTenantReconciler{Client: c, Log: logr.Discard(), Scheme: s, OperatorUsername: testOperatorUsername}
	reconcile := func(name string) *neteye.NetEyeTenant {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: name, Name: name}}); err != nil {
			t.Fatalf("reconcile %s: %v", name, err)
		}
		tenant := &neteye.NetEyeTenant{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: name, Name: name}, tenant); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			t.Fatal(err)
		}
		return tenant
	}

	if first := reconcile(testTenant); strings.Contains(first.Status.Message, "already used") {
		t.Fatalf("first tenant = %q: %s", first.Status.Phase, first.Status.Message)
	}
	if second := reconcile(otherTenant); second.Status.Phase != neteye.PhaseFailed || !strings.Contains(second.Status.Message, "already used by tenant "+testTenant) {
		t.Fatalf("second tenant = %q: %s, want it refused", second.Status.Phase, second.Status.Message)
	}

	// Once the first tenant is gone, the second one gets the display name.
	first := &neteye.NetEyeTenant{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testTenant, Name: testTenant}, first); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	if gone := reconcile(testTenant); gone != nil {
		t.Fatalf("first tenant still exists after its deletion: %#v", gone.Finalizers)
	}
	if second := reconcile(otherTenant); strings.Contains(second.Status.Message, "already used") {
		t.Fatalf("second tenant = %q: %s, want the display name", second.Status.Phase, second.Status.Message)
	}
	lease := &coordinationv1.Lease{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: neteye.NetEyeNamespace, Name: tenantDisplayNameLeaseName("Default")}, lease); err != nil {
		t.Fatal(err)
	}
	if lease.Labels[neteye.TenantLabel] != otherTenant {
		t.Errorf("display name lease labels = %v, want the second tenant", lease.Labels)
	}
}
