// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package v1alpha1

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

func TestNetEyeEDOTGatewaySpecDeepCopy(t *testing.T) {
	original := &NetEyeElasticStackSpec{
		ElasticsearchEndpoints: []string{"https://192.0.2.10:9200"},
		Telemetry: &NetEyeTelemetrySpec{
			OTelCollector: &NetEyeOtelCollectorSpec{BasicAuthSecretName: "basic-auth", RootCASecretName: "collector-ca"},
			EDOTGateway: &NetEyeEDOTGatewaySpec{
				Replicas:         2,
				APIKeySecret:     &NetEyeSecretKeySelector{Name: "api-key", Key: "api_key"},
				RootCASecretName: "root-ca",
			},
		},
	}
	copied := original.DeepCopy()
	copied.Telemetry.OTelCollector.BasicAuthSecretName = "other-basic-auth"
	copied.ElasticsearchEndpoints[0] = "https://192.0.2.20:9200"
	copied.Telemetry.EDOTGateway.APIKeySecret.Name = "other-api-key"
	copied.Telemetry.EDOTGateway.RootCASecretName = "other-root-ca"

	if original.Telemetry.OTelCollector.BasicAuthSecretName != "basic-auth" {
		t.Error("DeepCopy shared collector configuration")
	}
	if original.ElasticsearchEndpoints[0] != "https://192.0.2.10:9200" {
		t.Error("DeepCopy shared Elasticsearch endpoint slice")
	}
	if original.Telemetry.EDOTGateway.APIKeySecret.Name != "api-key" {
		t.Error("DeepCopy shared EDOT API key selector")
	}
	if original.Telemetry.EDOTGateway.RootCASecretName != "root-ca" {
		t.Error("DeepCopy shared EDOT root CA name")
	}
}

func TestGeneratedCRDDefaultsEDOTGatewayReplicas(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/neteye.cloud_neteyes.yaml")
	if err != nil {
		t.Fatalf("read generated NetEye CRD: %v", err)
	}
	crd := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(data, crd); err != nil {
		t.Fatalf("decode generated NetEye CRD: %v", err)
	}
	versions, found, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil || !found || len(versions) == 0 {
		t.Fatalf("find versions in generated CRD: found=%t err=%v", found, err)
	}
	version, ok := versions[0].(map[string]interface{})
	if !ok {
		t.Fatalf("generated CRD version has unexpected type %T", versions[0])
	}
	value, found, err := unstructured.NestedFieldCopy(version, "schema", "openAPIV3Schema", "properties", "spec", "properties", "elasticStack", "properties", "telemetry", "properties", "edotGateway", "properties", "replicas", "default")
	if err != nil || !found {
		t.Fatalf("find EDOT replicas default in generated CRD: found=%t err=%v", found, err)
	}
	if value != int64(1) && value != float64(1) {
		t.Errorf("EDOT replicas default = %v, want 1", value)
	}
}

func TestKeycloakDatabaseConnectionDefaults(t *testing.T) {
	var database *NetEyeDBConnectionSpec
	if got := database.EffectiveVendor(); got != DBVendorMariaDB {
		t.Errorf("nil database vendor = %q, want %q", got, DBVendorMariaDB)
	}
	if got := database.EffectivePort(); got != 3306 {
		t.Errorf("nil database port = %d, want 3306", got)
	}
	if got := database.EffectiveDBName(); got != DefaultKeycloakDatabaseName {
		t.Errorf("nil database name = %q, want %q", got, DefaultKeycloakDatabaseName)
	}
	if got, want := database.EffectiveUsernameSecret(), (NetEyeSecretKeySelector{Name: DefaultKeycloakDatabaseCredentialsName, Key: DefaultKeycloakDatabaseUsernameSecretKey}); got != want {
		t.Errorf("nil username selector = %+v, want %+v", got, want)
	}
	if got, want := database.EffectivePasswordSecret(), (NetEyeSecretKeySelector{Name: DefaultKeycloakDatabaseCredentialsName, Key: DefaultKeycloakDatabasePasswordSecretKey}); got != want {
		t.Errorf("nil password selector = %+v, want %+v", got, want)
	}
}

func TestKeycloakDatabaseConnectionEffectiveValuesPreserveExplicitConfiguration(t *testing.T) {
	username := &NetEyeSecretKeySelector{Name: "custom-credentials", Key: "user"}
	password := &NetEyeSecretKeySelector{Name: "custom-credentials", Key: "pass"}
	database := &NetEyeDBConnectionSpec{Vendor: DBVendorPostgres, Port: 5432, DBName: " custom-keycloak ", UsernameSecret: username, PasswordSecret: password}
	if got := database.EffectiveVendor(); got != DBVendorPostgres {
		t.Errorf("database vendor = %q, want explicit value", got)
	}
	if got := database.EffectivePort(); got != 5432 {
		t.Errorf("database port = %d, want explicit value", got)
	}
	if got := database.EffectiveDBName(); got != " custom-keycloak " {
		t.Errorf("database name = %q, want explicit value", got)
	}
	if got := database.EffectiveUsernameSecret(); got != *username {
		t.Errorf("username selector = %+v, want %+v", got, *username)
	}
	if got := database.EffectivePasswordSecret(); got != *password {
		t.Errorf("password selector = %+v, want %+v", got, *password)
	}
}

func TestGeneratedCRDDefaultsIdentityTelemetrySignals(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/neteye.cloud_neteyes.yaml")
	if err != nil {
		t.Fatal(err)
	}
	crd := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(data, crd); err != nil {
		t.Fatal(err)
	}
	versions, found, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil || !found || len(versions) == 0 {
		t.Fatalf("find CRD versions: found=%t err=%v", found, err)
	}
	version, ok := versions[0].(map[string]interface{})
	if !ok {
		t.Fatalf("CRD version has unexpected type %T", versions[0])
	}
	path := []string{"schema", "openAPIV3Schema", "properties", "spec", "properties", "identity", "properties", "telemetry"}
	for _, signal := range []string{"logsEnabled", "metricsEnabled"} {
		value, found, err := unstructured.NestedFieldCopy(version, append(append([]string{}, path...), "properties", signal, "default")...)
		if err != nil || !found || value != false {
			t.Errorf("%s default = %v, found=%t, err=%v; want false", signal, value, found, err)
		}
	}
	identityRequired, found, err := unstructured.NestedStringSlice(version, "schema", "openAPIV3Schema", "properties", "spec", "properties", "identity", "required")
	if err != nil || !found {
		t.Fatalf("identity required fields: found=%t err=%v", found, err)
	}
	for _, field := range identityRequired {
		if field == "telemetry" {
			t.Fatal("identity telemetry must remain optional")
		}
	}
	resourceAttributes, found, err := unstructured.NestedMap(version, append(path, "properties", "resourceAttributes")...)
	if err != nil || !found || resourceAttributes["type"] != "object" {
		t.Fatalf("resourceAttributes schema = %#v, found=%t, err=%v", resourceAttributes, found, err)
	}
	additionalProperties, ok := resourceAttributes["additionalProperties"].(map[string]interface{})
	if !ok || additionalProperties["type"] != "string" {
		t.Errorf("resourceAttributes additionalProperties = %#v, want string map", resourceAttributes["additionalProperties"])
	}
	if _, hasDefault := resourceAttributes["default"]; hasDefault {
		t.Errorf("resourceAttributes default = %#v, want no CRD default", resourceAttributes["default"])
	}
}

func TestGeneratedCRDConstrainsIdentityEnabledFeatures(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/neteye.cloud_neteyes.yaml")
	if err != nil {
		t.Fatal(err)
	}
	crd := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(data, crd); err != nil {
		t.Fatal(err)
	}
	versions, found, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil || !found || len(versions) == 0 {
		t.Fatalf("find CRD versions: found=%t err=%v", found, err)
	}
	version, ok := versions[0].(map[string]interface{})
	if !ok {
		t.Fatalf("CRD version has unexpected type %T", versions[0])
	}
	path := []string{"schema", "openAPIV3Schema", "properties", "spec", "properties", "identity", "properties", "enabledFeatures"}
	features, found, err := unstructured.NestedMap(version, path...)
	if err != nil || !found {
		t.Fatalf("enabledFeatures schema: found=%t err=%v", found, err)
	}
	if features["type"] != "array" {
		t.Errorf("enabledFeatures type = %#v, want array", features["type"])
	}
	if features["x-kubernetes-list-type"] != "set" {
		t.Errorf("enabledFeatures list type = %#v, want set", features["x-kubernetes-list-type"])
	}
	items, ok := features["items"].(map[string]interface{})
	if !ok {
		t.Fatalf("enabledFeatures items has unexpected type %T", features["items"])
	}
	if items["type"] != "string" || items["pattern"] != `^[a-z][a-z0-9-]*(:v[0-9]+)?$` {
		t.Errorf("enabledFeatures items = %#v, want pattern-constrained strings", items)
	}
	identityRequired, found, err := unstructured.NestedStringSlice(version, "schema", "openAPIV3Schema", "properties", "spec", "properties", "identity", "required")
	if err != nil || !found {
		t.Fatalf("identity required fields: found=%t err=%v", found, err)
	}
	for _, field := range identityRequired {
		if field == "enabledFeatures" {
			t.Fatal("identity enabledFeatures must remain optional")
		}
	}
}

func TestIdentityTelemetryDeepCopy(t *testing.T) {
	original := &NetEyeIdentitySpec{Telemetry: &NetEyeIdentityTelemetrySpec{LogsEnabled: true, ResourceAttributes: map[string]string{"data_stream.namespace": "custom"}}}
	copied := original.DeepCopy()
	copied.Telemetry.LogsEnabled = false
	copied.Telemetry.MetricsEnabled = true
	copied.Telemetry.ResourceAttributes["data_stream.namespace"] = "other"
	if !original.Telemetry.LogsEnabled || original.Telemetry.MetricsEnabled || original.Telemetry.ResourceAttributes["data_stream.namespace"] != "custom" {
		t.Fatal("identity telemetry deepcopy shares fields with original")
	}
}

func TestTelemetryDefaults(t *testing.T) {
	collector := &NetEyeOtelCollectorSpec{}
	if collector.EffectiveReplicas() != 1 || collector.EffectiveBasicAuthSecretName() != "otel-collector-basicauth" || collector.EffectiveRootCASecretName() != "neteye-root-ca" || collector.EffectiveAPIKeySecret() != (NetEyeSecretKeySelector{Name: "otel-collector-icinga-api-key-secret", Key: "api_key"}) {
		t.Fatalf("collector defaults are incorrect: replicas=%d basicAuth=%q rootCA=%q apiKey=%+v", collector.EffectiveReplicas(), collector.EffectiveBasicAuthSecretName(), collector.EffectiveRootCASecretName(), collector.EffectiveAPIKeySecret())
	}
	gateway := &NetEyeEDOTGatewaySpec{}
	if gateway.EffectiveReplicas() != 1 || gateway.EffectiveAPIKeySecret() != (NetEyeSecretKeySelector{Name: "otel-collector-apm-api-key-secret", Key: "api_key"}) || gateway.EffectiveRootCASecretName() != "neteye-root-ca" {
		t.Fatalf("gateway defaults are incorrect: replicas=%d apiKey=%+v rootCA=%q", gateway.EffectiveReplicas(), gateway.EffectiveAPIKeySecret(), gateway.EffectiveRootCASecretName())
	}
}

func TestTelemetryEffectiveValuesPreserveExplicitConfiguration(t *testing.T) {
	collector := &NetEyeOtelCollectorSpec{
		Replicas:            -2,
		BasicAuthSecretName: " basic-auth ",
		RootCASecretName:    " root-ca ",
	}
	if got := collector.EffectiveReplicas(); got != -2 {
		t.Errorf("collector negative replicas = %d, want -2", got)
	}
	if got := collector.EffectiveBasicAuthSecretName(); got != " basic-auth " {
		t.Errorf("collector basic-auth name = %q, want explicit whitespace-preserving value", got)
	}
	if got := collector.EffectiveRootCASecretName(); got != " root-ca " {
		t.Errorf("collector root CA name = %q, want explicit whitespace-preserving value", got)
	}

	partial := &NetEyeSecretKeySelector{Name: "api-key"}
	gateway := &NetEyeEDOTGatewaySpec{Replicas: -3, APIKeySecret: partial, RootCASecretName: " root-ca "}
	if got := gateway.EffectiveReplicas(); got != -3 {
		t.Errorf("gateway negative replicas = %d, want -3", got)
	}
	if got := gateway.EffectiveAPIKeySecret(); got != *partial {
		t.Errorf("partial API-key selector = %+v, want %+v", got, *partial)
	}
	if got := gateway.EffectiveRootCASecretName(); got != " root-ca " {
		t.Errorf("gateway root CA name = %q, want explicit whitespace-preserving value", got)
	}
}

func TestTelemetryEffectiveValuesDefaultOnlyOmittedValues(t *testing.T) {
	var collector *NetEyeOtelCollectorSpec
	if collector.EffectiveReplicas() != DefaultOTelCollectorReplicas || collector.EffectiveBasicAuthSecretName() != DefaultOTelCollectorBasicAuthName || collector.EffectiveRootCASecretName() != DefaultOTelCollectorRootCAName || collector.EffectiveAPIKeySecret() != (NetEyeSecretKeySelector{Name: DefaultOTelCollectorAPIKeySecretName, Key: DefaultOTelCollectorAPIKeySecretKey}) {
		t.Fatal("nil collector did not use documented defaults")
	}
	if got := (&NetEyeOtelCollectorSpec{}).EffectiveReplicas(); got != DefaultOTelCollectorReplicas {
		t.Errorf("zero collector replicas = %d, want %d", got, DefaultOTelCollectorReplicas)
	}
	if got := (&NetEyeOtelCollectorSpec{BasicAuthSecretName: "   "}).EffectiveBasicAuthSecretName(); got != "   " {
		t.Errorf("whitespace-only basic-auth name = %q, want explicit value", got)
	}

	var gateway *NetEyeEDOTGatewaySpec
	if gateway.EffectiveReplicas() != DefaultEDOTGatewayReplicas || gateway.EffectiveAPIKeySecret() != (NetEyeSecretKeySelector{Name: DefaultEDOTGatewayAPIKeySecretName, Key: DefaultEDOTGatewayAPIKeySecretKey}) || gateway.EffectiveRootCASecretName() != DefaultEDOTGatewayRootCAName {
		t.Fatal("nil gateway did not use documented defaults")
	}
	if got := (&NetEyeEDOTGatewaySpec{}).EffectiveReplicas(); got != DefaultEDOTGatewayReplicas {
		t.Errorf("zero gateway replicas = %d, want %d", got, DefaultEDOTGatewayReplicas)
	}
}

func TestGeneratedCRDUsesFinalTelemetrySchema(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/neteye.cloud_neteyes.yaml")
	if err != nil {
		t.Fatal(err)
	}
	crd := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(data, crd); err != nil {
		t.Fatal(err)
	}
	versions, found, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil || !found || len(versions) == 0 {
		t.Fatalf("find CRD versions: found=%t err=%v", found, err)
	}
	version := versions[0].(map[string]interface{})
	elasticStack, found, err := unstructured.NestedMap(version, "schema", "openAPIV3Schema", "properties", "spec", "properties", "elasticStack", "properties")
	if err != nil || !found {
		t.Fatalf("find elastic stack schema: found=%t err=%v", found, err)
	}
	endpoints, found, err := unstructured.NestedMap(elasticStack, "elasticsearchEndpoints")
	if err != nil || !found || endpoints["type"] != "array" {
		t.Fatalf("find elasticsearch endpoints schema: found=%t err=%v schema=%v", found, err, endpoints)
	}
	if fmt.Sprint(endpoints["minItems"]) != "1" {
		t.Errorf("elasticsearchEndpoints minItems = %v, want 1", endpoints["minItems"])
	}
	properties, found, err := unstructured.NestedMap(elasticStack, "telemetry", "properties")
	if err != nil || !found {
		t.Fatalf("find telemetry schema: found=%t err=%v", found, err)
	}
	collector := properties["otelCollector"].(map[string]interface{})["properties"].(map[string]interface{})
	for _, removed := range []string{"elasticsearchEndpoints", "oidcIssuerURL"} {
		if _, exists := collector[removed]; exists {
			t.Errorf("collector schema still contains removed field %q", removed)
		}
	}
	if _, exists := properties["edotGateway"]; !exists {
		t.Error("telemetry schema is missing edotGateway")
	}
	edotGateway := properties["edotGateway"].(map[string]interface{})["properties"].(map[string]interface{})
	if _, exists := edotGateway["elasticsearchEndpoints"]; exists {
		t.Error("edotGateway schema still contains moved field elasticsearchEndpoints")
	}
	for field, want := range map[string]interface{}{"replicas": float64(1), "basicAuthSecretName": "otel-collector-basicauth", "rootCASecretName": "neteye-root-ca"} {
		got := collector[field].(map[string]interface{})["default"]
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("collector %s default = %v, want %v", field, got, want)
		}
	}
	collectorAPIKeyDefault := collector["apiKeySecret"].(map[string]interface{})["default"].(map[string]interface{})
	if collectorAPIKeyDefault["name"] != "otel-collector-icinga-api-key-secret" || collectorAPIKeyDefault["key"] != "api_key" {
		t.Errorf("collector API key default = %#v", collectorAPIKeyDefault)
	}
	gateway := edotGateway
	for field, want := range map[string]interface{}{"replicas": float64(1), "rootCASecretName": "neteye-root-ca"} {
		got := gateway[field].(map[string]interface{})["default"]
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("gateway %s default = %v, want %v", field, got, want)
		}
	}
	apiKeyDefault := gateway["apiKeySecret"].(map[string]interface{})["default"].(map[string]interface{})
	if apiKeyDefault["name"] != "otel-collector-apm-api-key-secret" || apiKeyDefault["key"] != "api_key" {
		t.Errorf("gateway API key default = %#v", apiKeyDefault)
	}
}

func TestAddToSchemeRegistersNetEyeResourceTypes(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("add NetEye types to scheme: %v", err)
	}

	for _, kind := range []string{"NetEye", "NetEyeList"} {
		if _, err := scheme.New(GroupVersion.WithKind(kind)); err != nil {
			t.Errorf("scheme does not register %s: %v", kind, err)
		}
	}
}

func TestIsLatestVersion(t *testing.T) {
	if !IsLatestVersion(CurrentNetEyeVersion) {
		t.Errorf("IsLatestVersion(%q) = false, want true", CurrentNetEyeVersion)
	}
	if IsLatestVersion(PreviousNetEyeVersion) {
		t.Errorf("IsLatestVersion(%q) = true, want false", PreviousNetEyeVersion)
	}
	if IsLatestVersion("0.0") {
		t.Error("IsLatestVersion(\"0.0\") = true, want false")
	}
}

func TestIsPreviousVersion(t *testing.T) {
	if !IsPreviousVersion(PreviousNetEyeVersion) {
		t.Errorf("IsPreviousVersion(%q) = false, want true", PreviousNetEyeVersion)
	}
	if IsPreviousVersion(CurrentNetEyeVersion) {
		t.Errorf("IsPreviousVersion(%q) = true, want false", CurrentNetEyeVersion)
	}
}

func TestIsSupportedVersion(t *testing.T) {
	if !IsSupportedVersion(CurrentNetEyeVersion) {
		t.Errorf("IsSupportedVersion(%q) = false, want true", CurrentNetEyeVersion)
	}
	if IsSupportedVersion("0.0") {
		t.Error("IsSupportedVersion(\"0.0\") = true, want false")
	}
}

func TestComponentsForVersion(t *testing.T) {
	c, ok := ComponentsForVersion(CurrentNetEyeVersion)
	if !ok {
		t.Fatalf("ComponentsForVersion(%q) not found", CurrentNetEyeVersion)
	}
	if c.KeycloakImage == "" {
		t.Error("expected a resolved Keycloak image")
	}
	if c.OTelCollectorImage == "" {
		t.Error("expected a resolved OpenTelemetry Collector image")
	}
	if c.EDOTGatewayImage == "" {
		t.Error("expected a resolved EDOT Gateway image")
	}
	if _, ok := ComponentsForVersion("0.0"); ok {
		t.Error("ComponentsForVersion(\"0.0\") found, want not found")
	}
}

func TestComponentsForVersionEDOTGatewayImageOverride(t *testing.T) {
	t.Setenv(RelatedImageEnv(RelatedImageEDOTGatewayEnv, CurrentNetEyeVersion), "registry.example/edot-gateway:dev")

	components, ok := ComponentsForVersion(CurrentNetEyeVersion)
	if !ok {
		t.Fatalf("ComponentsForVersion(%q) not found", CurrentNetEyeVersion)
	}
	if got, want := components.EDOTGatewayImage, "registry.example/edot-gateway:dev"; got != want {
		t.Errorf("EDOTGatewayImage = %q, want %q", got, want)
	}
}

func TestComponentsForVersionKeycloakImageOverride(t *testing.T) {
	t.Setenv(RelatedImageEnv(RelatedImageKeycloakEnv, CurrentNetEyeVersion), "registry.example/neteye-keycloak:dev")

	components, ok := ComponentsForVersion(CurrentNetEyeVersion)
	if !ok {
		t.Fatalf("ComponentsForVersion(%q) not found", CurrentNetEyeVersion)
	}
	if got, want := components.KeycloakImage, "registry.example/neteye-keycloak:dev"; got != want {
		t.Errorf("KeycloakImage = %q, want %q", got, want)
	}
}

func TestComponentsForVersionWhitespaceKeycloakImageOverrideUsesDefault(t *testing.T) {
	t.Setenv(RelatedImageEnv(RelatedImageKeycloakEnv, CurrentNetEyeVersion), " \t ")

	components, ok := ComponentsForVersion(CurrentNetEyeVersion)
	if !ok {
		t.Fatalf("ComponentsForVersion(%q) not found", CurrentNetEyeVersion)
	}
	if got, want := components.KeycloakImage, netEyeVersionMap[CurrentNetEyeVersion].KeycloakImage; got != want {
		t.Errorf("KeycloakImage = %q, want %q", got, want)
	}
}

func TestComponentsForVersionOTelCollectorImageOverride(t *testing.T) {
	t.Setenv(RelatedImageEnv(RelatedImageOTelCollectorEnv, CurrentNetEyeVersion), "registry.example/otel-collector:dev")

	components, ok := ComponentsForVersion(CurrentNetEyeVersion)
	if !ok {
		t.Fatalf("ComponentsForVersion(%q) not found", CurrentNetEyeVersion)
	}
	if got, want := components.OTelCollectorImage, "registry.example/otel-collector:dev"; got != want {
		t.Errorf("OTelCollectorImage = %q, want %q", got, want)
	}
}

func TestSupportedVersions(t *testing.T) {
	versions := SupportedVersions()
	for _, v := range versions {
		if v == CurrentNetEyeVersion {
			return
		}
	}
	t.Errorf("SupportedVersions() = %v, missing %q", versions, CurrentNetEyeVersion)
}

// The map is keyed by literal lines, so it must move with the constants.
func TestVersionMapHoldsExactlyThePreviousAndCurrentLines(t *testing.T) {
	want := []string{PreviousNetEyeVersion, CurrentNetEyeVersion}
	sort.Strings(want)
	if got := SupportedVersions(); !slices.Equal(got, want) {
		t.Errorf("netEyeVersionMap keys = %v, want %v", got, want)
	}
}

func TestEffectiveCABundle(t *testing.T) {
	tests := []struct {
		name string
		spec *NetEyeSpec
		want NetEyeConfigMapKeySelector
	}{
		{"unset", &NetEyeSpec{}, NetEyeConfigMapKeySelector{Name: "neteye-ca-bundle", Key: "ca-bundle.pem"}},
		{"nil spec", nil, NetEyeConfigMapKeySelector{Name: "neteye-ca-bundle", Key: "ca-bundle.pem"}},
		{"name only", &NetEyeSpec{CABundle: &NetEyeConfigMapKeySelector{Name: "corp-cas"}}, NetEyeConfigMapKeySelector{Name: "corp-cas", Key: "ca-bundle.pem"}},
		{"custom", &NetEyeSpec{CABundle: &NetEyeConfigMapKeySelector{Name: "corp-cas", Key: "roots.pem"}}, NetEyeConfigMapKeySelector{Name: "corp-cas", Key: "roots.pem"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.spec.EffectiveCABundle(); got != tt.want {
				t.Errorf("EffectiveCABundle() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestEffectiveUseProcedureGates(t *testing.T) {
	enabled, disabled := true, false
	tests := []struct {
		name string
		spec *NetEyeSpec
		want bool
	}{
		{name: "nil spec", want: true},
		{name: "omitted", spec: &NetEyeSpec{}, want: true},
		{name: "enabled", spec: &NetEyeSpec{UseProcedureGates: &enabled}, want: true},
		{name: "disabled", spec: &NetEyeSpec{UseProcedureGates: &disabled}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.spec.EffectiveUseProcedureGates(); got != tt.want {
				t.Errorf("EffectiveUseProcedureGates() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestGeneratedCRDDefaultsUseProcedureGates(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/neteye.cloud_neteyes.yaml")
	if err != nil {
		t.Fatalf("read generated NetEye CRD: %v", err)
	}
	crd := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(data, crd); err != nil {
		t.Fatalf("decode generated NetEye CRD: %v", err)
	}
	versions, found, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil || !found || len(versions) == 0 {
		t.Fatalf("find versions in generated CRD: found=%t err=%v", found, err)
	}
	version, ok := versions[0].(map[string]interface{})
	if !ok {
		t.Fatalf("generated CRD version has unexpected type %T", versions[0])
	}
	value, found, err := unstructured.NestedFieldCopy(version, "schema", "openAPIV3Schema", "properties", "spec", "properties", "useProcedureGates", "default")
	if err != nil || !found {
		t.Fatalf("find useProcedureGates default in generated CRD: found=%t err=%v", found, err)
	}
	if value != true {
		t.Errorf("useProcedureGates default = %v, want true", value)
	}
}

func TestComponentsForVersionGuacamoleImageOverrides(t *testing.T) {
	t.Setenv(RelatedImageEnv(RelatedImageGuacamoleEnv, CurrentNetEyeVersion), "registry.example/guacamole:dev")
	t.Setenv(RelatedImageEnv(RelatedImageGuacdEnv, CurrentNetEyeVersion), "registry.example/guacd:dev")

	components, ok := ComponentsForVersion(CurrentNetEyeVersion)
	if !ok {
		t.Fatalf("ComponentsForVersion(%q) not found", CurrentNetEyeVersion)
	}
	if got, want := components.GuacamoleImage, "registry.example/guacamole:dev"; got != want {
		t.Errorf("GuacamoleImage = %q, want %q", got, want)
	}
	if got, want := components.GuacdImage, "registry.example/guacd:dev"; got != want {
		t.Errorf("GuacdImage = %q, want %q", got, want)
	}
}

func TestComponentsForVersionPinsTheGuacamoleImagesByDigest(t *testing.T) {
	// The defaults, not an override that the test process inherits.
	t.Setenv(RelatedImageEnv(RelatedImageGuacamoleEnv, CurrentNetEyeVersion), "")
	t.Setenv(RelatedImageEnv(RelatedImageGuacdEnv, CurrentNetEyeVersion), "")
	components, ok := ComponentsForVersion(CurrentNetEyeVersion)
	if !ok {
		t.Fatalf("ComponentsForVersion(%q) not found", CurrentNetEyeVersion)
	}
	digest := regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	for name, image := range map[string]string{"guacamole": components.GuacamoleImage, "guacd": components.GuacdImage} {
		if !digest.MatchString(image) {
			t.Errorf("%s image %q is not pinned by a SHA-256 digest", name, image)
		}
	}
}

func TestComponentsForVersionOverrideAppliesToOneLine(t *testing.T) {
	t.Setenv(RelatedImageEnv(RelatedImageEDOTGatewayEnv, CurrentNetEyeVersion), "registry.example/edot-gateway:dev")

	previous, ok := ComponentsForVersion(PreviousNetEyeVersion)
	if !ok {
		t.Fatalf("ComponentsForVersion(%q) not found", PreviousNetEyeVersion)
	}
	if got, want := previous.EDOTGatewayImage, netEyeVersionMap[PreviousNetEyeVersion].EDOTGatewayImage; got != want {
		t.Errorf("previous line EDOTGatewayImage = %q, want %q", got, want)
	}
}

func TestRelatedImagesCoverEveryLineAndOperand(t *testing.T) {
	images := RelatedImages()
	// A line advertises the operands it runs: the current line runs every
	// one, an older line may predate some, such as the Classis Server.
	want := 0
	for _, version := range SupportedVersions() {
		c := netEyeVersionMap[version]
		for _, operand := range operandImages {
			if *operand.image(&c) != "" {
				want++
			} else if version == CurrentNetEyeVersion {
				t.Errorf("the current line has no %s image", operand.name)
			}
		}
	}
	if got := len(images); got != want {
		t.Fatalf("got %d related images, want %d", got, want)
	}
	names, envs := map[string]bool{}, map[string]bool{}
	for _, image := range images {
		if image.Image == "" {
			t.Errorf("related image %+v has no image", image)
		}
		if names[image.Name] || envs[image.EnvName] {
			t.Errorf("duplicate related image %+v", image)
		}
		names[image.Name], envs[image.EnvName] = true, true
	}
	keycloak := RelatedImage{
		Name:    "neteye-keycloak-" + strings.ReplaceAll(CurrentNetEyeVersion, ".", "-"),
		EnvName: RelatedImageEnv(RelatedImageKeycloakEnv, CurrentNetEyeVersion),
		Image:   netEyeVersionMap[CurrentNetEyeVersion].KeycloakImage,
	}
	if !slices.Contains(images, keycloak) {
		t.Errorf("related images miss %+v", keycloak)
	}
}

// The vulnerability management module starts with 4.52: the previous line
// advertises no image for it.
func TestTheVulnerabilityManagementIsOnlyOnTheCurrentLine(t *testing.T) {
	if image := netEyeVersionMap[PreviousNetEyeVersion].VulnerabilityManagementImage; image != "" {
		t.Errorf("%s ships the vulnerability management image %q, want none", PreviousNetEyeVersion, image)
	}
	if netEyeVersionMap[CurrentNetEyeVersion].VulnerabilityManagementImage == "" {
		t.Errorf("%s ships no vulnerability management image", CurrentNetEyeVersion)
	}
	for _, image := range RelatedImages() {
		if strings.HasPrefix(image.Name, "neteye-vulnerability-management-") && !strings.HasSuffix(image.Name, strings.ReplaceAll(CurrentNetEyeVersion, ".", "-")) {
			t.Errorf("related image %+v is on a line without the module", image)
		}
	}
}

// Renovate finds the current line by this comment, so it must stay on it.
func TestRenovateMarkerIsOnTheCurrentLine(t *testing.T) {
	source, err := os.ReadFile("neteyeconfig_types.go")
	if err != nil {
		t.Fatal(err)
	}
	marker := regexp.MustCompile(`// The current NetEye line: Renovate updates only the images below\.\n\s*"([0-9]+\.[0-9]+)": \{`)
	matches := marker.FindAllSubmatch(source, -1)
	if len(matches) != 1 || string(matches[0][1]) != CurrentNetEyeVersion {
		t.Fatalf("marker matches = %q, want one on %q", matches, CurrentNetEyeVersion)
	}
}

// The Classis Server and its Packages come from one Classis release, and their
// tags must match, so Renovate must update both images in one pull request:
// both must end on the same fixed groupSlug. Renovate applies every matching
// rule in order, and a later groupSlug replaces an earlier one. The rule for
// each operand image matches every image and templates its groupSlug on the
// image, so a rule that names both images must come after it. Of the matchers,
// the test reads only matchPackageNames, the one that these rules differ by.
func TestRenovateUpdatesTheClassisImagesTogether(t *testing.T) {
	source, err := os.ReadFile("../../../renovate.json")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		PackageRules []struct {
			MatchPackageNames []string `json:"matchPackageNames"`
			GroupSlug         string   `json:"groupSlug"`
		} `json:"packageRules"`
	}
	if err := json.Unmarshal(source, &config); err != nil {
		t.Fatal(err)
	}
	groupSlug := func(image string) string {
		name, _, _ := strings.Cut(image, "@")
		name = name[:strings.LastIndex(name, ":")]
		slug := ""
		for _, rule := range config.PackageRules {
			if rule.GroupSlug != "" && (rule.MatchPackageNames == nil || slices.Contains(rule.MatchPackageNames, name)) {
				slug = rule.GroupSlug
			}
		}
		return slug
	}
	images := netEyeVersionMap[CurrentNetEyeVersion]
	server, packages := groupSlug(images.ClassisServerImage), groupSlug(images.ClassisPackagesImage)
	if server == "" || strings.Contains(server, "{{") || server != packages {
		t.Errorf("Renovate groups the Classis Server image as %q and the Packages image as %q, want one fixed groupSlug", server, packages)
	}
}

func TestEveryOperandImageOfTheCurrentLineIsPinnedByDigest(t *testing.T) {
	components := netEyeVersionMap[CurrentNetEyeVersion]
	for _, image := range []string{components.PostgreSQLImage, components.ClassisServerImage, components.VulnerabilityManagementImage} {
		if !strings.Contains(image, "@sha256:") {
			t.Errorf("image %q is not pinned by digest", image)
		}
	}
	if !strings.HasPrefix(components.PostgreSQLImage, "ghcr.io/cloudnative-pg/postgresql:19.") {
		t.Errorf("PostgreSQL image = %q, want the 19 major that the records of the tenants live in", components.PostgreSQLImage)
	}
	var found bool
	for _, image := range RelatedImages() {
		if image.EnvName == RelatedImageEnv(RelatedImagePostgreSQLEnv, CurrentNetEyeVersion) && image.Image == components.PostgreSQLImage {
			found = true
		}
	}
	if !found {
		t.Error("the bundle does not advertise the PostgreSQL image")
	}
}
