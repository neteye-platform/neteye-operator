// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package keycloak

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/keycloakconfig"
	"github.com/neteye-platform/neteye-operator/internal/resources"
)

func TestIdentityReplicas(t *testing.T) {
	tests := []struct {
		name     string
		replicas int32
		want     int32
	}{
		{name: "defaults to one", replicas: 0, want: 1},
		{name: "uses configured value", replicas: 3, want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := identityReplicas(neteye.NetEyeIdentitySpec{Replicas: tt.replicas}); got != tt.want {
				t.Errorf("identityReplicas() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestResourceURI(t *testing.T) {
	want := "https://kc.example.com" + HTTPRelativePath
	if got := resourceURI("kc.example.com"); got != want {
		t.Errorf("resourceURI() = %q, want %q", got, want)
	}
}

func TestKeycloakEnv(t *testing.T) {
	got := keycloakEnv([]neteye.NetEyeEnvVar{
		{Name: "KC_FEATURES", Value: "preview"},
		{Name: "JAVA_OPTS", Value: "-Xmx1g"},
		{Name: "EMPTY", Value: ""},
	})
	want := []any{
		map[string]any{"name": "KC_FEATURES", "value": "preview"},
		map[string]any{"name": "JAVA_OPTS", "value": "-Xmx1g"},
		map[string]any{"name": "EMPTY", "value": ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("keycloakEnv() = %#v, want %#v", got, want)
	}
	if len(keycloakEnv(nil)) != 0 {
		t.Errorf("keycloakEnv(nil) should be empty")
	}
}

func TestKeycloakAdditionalOptions(t *testing.T) {
	got := keycloakAdditionalOptions([]neteye.NetEyeKeycloakOption{
		{Name: "cache-embedded-cluster-name", Value: "custom-cluster"},
		{Name: "proxy-headers", Value: "forwarded"},
		{Name: "spi-connections-http-client--default--connection-pool-size", Value: "20"},
	}, nil)
	want := []any{
		map[string]any{"name": "http-relative-path", "value": HTTPRelativePath},
		map[string]any{"name": "cache-embedded-cluster-name", "value": InfinispanClusterName},
		map[string]any{"name": "truststore-paths", "value": keycloakconfig.TruststoreFolder},
		map[string]any{"name": "spi-connections-http-client--default--connection-pool-size", "value": "20"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("keycloakAdditionalOptions() = %#v, want %#v", got, want)
	}
}

func TestClusterExtensionSpec(t *testing.T) {
	spec := clusterExtensionSpec()
	if spec["namespace"] != OperatorNamespace {
		t.Errorf("namespace = %v, want %v", spec["namespace"], OperatorNamespace)
	}
	source, ok := spec["source"].(map[string]any)
	if !ok {
		t.Fatalf("source is not a map: %T", spec["source"])
	}
	catalog, ok := source["catalog"].(map[string]any)
	if !ok {
		t.Fatalf("catalog is not a map: %T", source["catalog"])
	}
	if catalog["packageName"] != extensionName {
		t.Errorf("packageName = %v, want %v", catalog["packageName"], extensionName)
	}
	if catalog["version"] != operatorVersion || catalog["upgradeConstraintPolicy"] != "CatalogProvided" {
		t.Errorf("catalog version = %v, upgradeConstraintPolicy = %v", catalog["version"], catalog["upgradeConstraintPolicy"])
	}
}

func TestKeycloakInstanceSpec(t *testing.T) {
	identity := neteye.NetEyeIdentitySpec{
		Replicas: 2,
		Hostname: "kc.example.com",
		PodExtraEnvVars: []neteye.NetEyeEnvVar{
			{Name: "KC_FEATURES", Value: "preview"},
		},
		AdditionalOptions: []neteye.NetEyeKeycloakOption{
			{Name: "spi-connections-http-client--default--connection-pool-size", Value: "20"},
		},
		DBConnection: neteye.NetEyeDBConnectionSpec{
			Host:           "db.example.com",
			Port:           3307,
			DBName:         "keycloak",
			UsernameSecret: &neteye.NetEyeSecretKeySelector{Name: "kc-db", Key: "username"},
			PasswordSecret: &neteye.NetEyeSecretKeySelector{Name: "kc-db", Key: "password"},
		},
	}
	spec := keycloakInstanceSpec("ghcr.io/example/keycloak:1.0.0", testCABundle, "", identity)

	if spec["image"] != "ghcr.io/example/keycloak:1.0.0" {
		t.Errorf("image = %v", spec["image"])
	}
	if spec["instances"] != int64(2) {
		t.Errorf("instances = %v, want int64(2)", spec["instances"])
	}
	db, ok := spec["db"].(map[string]any)
	if !ok {
		t.Fatalf("db is not a map: %T", spec["db"])
	}
	if db["host"] != "db.example.com" {
		t.Errorf("db.host = %v", db["host"])
	}
	if db["port"] != int64(3307) {
		t.Errorf("db.port = %v, want int64(3307)", db["port"])
	}
	ingress, ok := spec["ingress"].(map[string]any)
	if !ok {
		t.Fatalf("ingress is not a map: %T", spec["ingress"])
	}
	if ingress["enabled"] != false {
		t.Errorf("ingress.enabled = %v, want false", ingress["enabled"])
	}
	hostname, ok := spec["hostname"].(map[string]any)
	if !ok {
		t.Fatalf("hostname is not a map: %T", spec["hostname"])
	}
	if hostname["hostname"] != resourceURI("kc.example.com") {
		t.Errorf("hostname.hostname = %v, want %v", hostname["hostname"], resourceURI("kc.example.com"))
	}
	if want := keycloakEnv(identity.PodExtraEnvVars); !reflect.DeepEqual(spec["env"], want) {
		t.Errorf("env = %#v, want %#v", spec["env"], want)
	}
	if want := keycloakAdditionalOptions(identity.AdditionalOptions, identity.Telemetry); !reflect.DeepEqual(spec["additionalOptions"], want) {
		t.Errorf("additionalOptions = %#v, want %#v", spec["additionalOptions"], want)
	}
	if _, ok := spec["networkPolicy"]; !ok {
		t.Error("networkPolicy should always be configured")
	}
}

func TestKeycloakInstanceSpecDatabaseDefaultsAndOverrides(t *testing.T) {
	tests := []struct {
		name     string
		database neteye.NetEyeDBConnectionSpec
		want     map[string]any
	}{
		{
			name:     "uses defaults when admission is bypassed",
			database: neteye.NetEyeDBConnectionSpec{Host: "db.example.com"},
			want: map[string]any{
				"vendor":         "mariadb",
				"host":           "db.example.com",
				"port":           int64(neteye.DefaultKeycloakDatabasePort),
				"database":       "keycloak",
				"usernameSecret": map[string]any{"name": "keycloak-db-credentials", "key": "username"},
				"passwordSecret": map[string]any{"name": "keycloak-db-credentials", "key": "password"},
			},
		},
		{
			name: "preserves explicit overrides",
			database: neteye.NetEyeDBConnectionSpec{
				Host:           "db.example.com",
				Port:           3307,
				DBName:         "custom-keycloak",
				UsernameSecret: &neteye.NetEyeSecretKeySelector{Name: "custom-credentials", Key: "user"},
				PasswordSecret: &neteye.NetEyeSecretKeySelector{Name: "custom-credentials", Key: "pass"},
			},
			want: map[string]any{
				"vendor":         "mariadb",
				"host":           "db.example.com",
				"port":           int64(3307),
				"database":       "custom-keycloak",
				"usernameSecret": map[string]any{"name": "custom-credentials", "key": "user"},
				"passwordSecret": map[string]any{"name": "custom-credentials", "key": "pass"},
			},
		},
		{
			name:     "uses postgres vendor",
			database: neteye.NetEyeDBConnectionSpec{Vendor: neteye.DBVendorPostgres, Host: "pg.example.com", Port: 5432},
			want: map[string]any{
				"vendor":         "postgres",
				"host":           "pg.example.com",
				"port":           int64(5432),
				"database":       "keycloak",
				"usernameSecret": map[string]any{"name": "keycloak-db-credentials", "key": "username"},
				"passwordSecret": map[string]any{"name": "keycloak-db-credentials", "key": "password"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := keycloakInstanceSpec("img", testCABundle, "", neteye.NetEyeIdentitySpec{Hostname: "kc.example.com", DBConnection: tt.database})
			if got := spec["db"]; !reflect.DeepEqual(got, tt.want) {
				t.Errorf("database spec = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestKeycloakInstanceSpecOmitsEnvWhenEmpty(t *testing.T) {
	spec := keycloakInstanceSpec("img", testCABundle, "", neteye.NetEyeIdentitySpec{Hostname: "h"})
	if _, ok := spec["env"]; ok {
		t.Errorf("env should not be set when Env is empty")
	}
}

func TestKeycloakInstanceSpecTelemetrySignals(t *testing.T) {
	tests := []struct {
		name      string
		telemetry *neteye.NetEyeIdentityTelemetrySpec
		features  []any
		options   []any
	}{
		{name: "omitted"},
		{name: "both disabled", telemetry: &neteye.NetEyeIdentityTelemetrySpec{}},
		{name: "logs", telemetry: &neteye.NetEyeIdentityTelemetrySpec{LogsEnabled: true}, features: []any{"opentelemetry-logs"}, options: []any{map[string]any{"name": "telemetry-logs-enabled", "value": "true"}}},
		{name: "metrics", telemetry: &neteye.NetEyeIdentityTelemetrySpec{MetricsEnabled: true}, features: []any{"opentelemetry-metrics"}, options: []any{map[string]any{"name": "telemetry-metrics-enabled", "value": "true"}, map[string]any{"name": "metrics-enabled", "value": "true"}}},
		{name: "both", telemetry: &neteye.NetEyeIdentityTelemetrySpec{LogsEnabled: true, MetricsEnabled: true}, features: []any{"opentelemetry-logs", "opentelemetry-metrics"}, options: []any{map[string]any{"name": "telemetry-logs-enabled", "value": "true"}, map[string]any{"name": "telemetry-metrics-enabled", "value": "true"}, map[string]any{"name": "metrics-enabled", "value": "true"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := keycloakInstanceSpec("img", testCABundle, "", neteye.NetEyeIdentitySpec{Hostname: "keycloak.example.com", Telemetry: tt.telemetry})
			if got, found := spec["features"]; (len(tt.features) > 0 && (!reflect.DeepEqual(got, map[string]any{"enabled": tt.features}) || !found)) || (len(tt.features) == 0 && found) {
				t.Errorf("features = %#v, found=%t", got, found)
			}
			if got, found := spec["telemetry"]; (len(tt.features) > 0 && (!reflect.DeepEqual(got, map[string]any{"endpoint": "http://otel-edot-gateway:4317", "protocol": "grpc", "serviceName": "neteye-keycloak", "resourceAttributes": map[string]any{"data_stream.namespace": "neteye_system_internal"}}) || !found)) || (len(tt.features) == 0 && found) {
				t.Errorf("telemetry = %#v, found=%t", got, found)
			}
			options := spec["additionalOptions"].([]any)
			for _, want := range tt.options {
				if !containsOption(options, want) {
					t.Errorf("additionalOptions = %#v, missing %#v", options, want)
				}
			}
			if len(options) != emittedManagedOptionCount()+len(tt.options) {
				t.Errorf("additionalOptions = %#v, want no telemetry option leakage", options)
			}
			if spec["startOptimized"] != false {
				t.Errorf("startOptimized = %#v, want false", spec["startOptimized"])
			}
			if want := map[string]any{"strategy": "Auto"}; !reflect.DeepEqual(spec["update"], want) {
				t.Errorf("update = %#v, want %#v", spec["update"], want)
			}
		})
	}
}

func TestKeycloakInstanceSpecEnabledFeatures(t *testing.T) {
	tests := []struct {
		name      string
		features  []string
		telemetry *neteye.NetEyeIdentityTelemetrySpec
		want      []any
	}{
		{name: "none"},
		{name: "spec features", features: []string{"token-exchange", "admin-fine-grained-authz:v2"}, want: []any{"token-exchange", "admin-fine-grained-authz:v2"}},
		{
			name:      "merged with telemetry",
			features:  []string{"token-exchange"},
			telemetry: &neteye.NetEyeIdentityTelemetrySpec{LogsEnabled: true},
			want:      []any{"opentelemetry-logs", "token-exchange"},
		},
		{
			name:      "managed features are dropped",
			features:  []string{"opentelemetry-logs", "opentelemetry-metrics", "token-exchange"},
			telemetry: &neteye.NetEyeIdentityTelemetrySpec{LogsEnabled: true},
			want:      []any{"opentelemetry-logs", "token-exchange"},
		},
		{name: "duplicates collapse", features: []string{"token-exchange", "token-exchange"}, want: []any{"token-exchange"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := keycloakInstanceSpec("img", testCABundle, "", neteye.NetEyeIdentitySpec{Hostname: "keycloak.example.com", EnabledFeatures: tt.features, Telemetry: tt.telemetry})
			got, found := spec["features"]
			if len(tt.want) == 0 {
				if found {
					t.Fatalf("features = %#v, want omitted", got)
				}
				return
			}
			if !found || !reflect.DeepEqual(got, map[string]any{"enabled": tt.want}) {
				t.Errorf("features = %#v, found=%t, want %#v", got, found, map[string]any{"enabled": tt.want})
			}
		})
	}
}

func TestKeycloakTelemetryResourceAttributes(t *testing.T) {
	attributes := map[string]string{
		"data_stream.namespace":  "tenant-a",
		"deployment.environment": "production",
	}
	identity := neteye.NetEyeIdentitySpec{Hostname: "keycloak.example.com", Telemetry: &neteye.NetEyeIdentityTelemetrySpec{LogsEnabled: true, ResourceAttributes: attributes}}

	for _, flags := range []neteye.NetEyeIdentityTelemetrySpec{
		{LogsEnabled: true, ResourceAttributes: attributes},
		{MetricsEnabled: true, ResourceAttributes: attributes},
		{LogsEnabled: true, MetricsEnabled: true, ResourceAttributes: attributes},
		{ResourceAttributes: attributes},
	} {
		*identity.Telemetry = flags
		spec := keycloakInstanceSpec("img", testCABundle, "", identity)
		telemetry, found := spec["telemetry"].(map[string]any)
		if enabled := flags.LogsEnabled || flags.MetricsEnabled; !enabled {
			if found {
				t.Errorf("telemetry = %#v, want omitted when signals are disabled", telemetry)
			}
			continue
		}
		if !found {
			t.Fatal("telemetry is missing when a signal is enabled")
		}
		if got, want := telemetry["serviceName"], "neteye-keycloak"; got != want {
			t.Errorf("serviceName = %q, want %q", got, want)
		}
		want := map[string]any{"data_stream.namespace": "tenant-a", "deployment.environment": "production"}
		if got := telemetry["resourceAttributes"]; !reflect.DeepEqual(got, want) {
			t.Errorf("resourceAttributes = %#v, want %#v", got, want)
		}
	}
	if !reflect.DeepEqual(attributes, map[string]string{"data_stream.namespace": "tenant-a", "deployment.environment": "production"}) {
		t.Errorf("input resource attributes mutated: %#v", attributes)
	}

	merged := keycloakTelemetryResourceAttributes(attributes)
	merged["deployment.environment"] = "staging"
	if attributes["deployment.environment"] != "production" {
		t.Errorf("resource attributes alias input map: %#v", attributes)
	}
}

// emittedManagedOptionCount counts the operator-managed options every instance
// carries, so the telemetry expectations do not hardcode their number.
func emittedManagedOptionCount() int {
	count := 0
	for _, option := range keycloakconfig.ManagedOptions() {
		if option.EmitAsServerOption {
			count++
		}
	}
	return count
}

func containsOption(options []any, want any) bool {
	for _, option := range options {
		if reflect.DeepEqual(option, want) {
			return true
		}
	}
	return false
}

func TestKeycloakUserCATrust(t *testing.T) {
	spec := keycloakInstanceSpec("img", testCABundle, "", neteye.NetEyeIdentitySpec{Hostname: "kc.example.com"})

	options, ok := spec["additionalOptions"].([]any)
	if !ok {
		t.Fatalf("additionalOptions is not a slice: %T", spec["additionalOptions"])
	}
	if want := nameValue("truststore-paths", keycloakconfig.TruststoreFolder); !containsOption(options, want) {
		t.Errorf("additionalOptions = %#v, want %#v", options, want)
	}

	unsupported, ok := spec["unsupported"].(map[string]any)
	if !ok {
		t.Fatalf("unsupported is not a map: %T", spec["unsupported"])
	}
	template, ok := unsupported["podTemplate"].(map[string]any)
	if !ok {
		t.Fatalf("podTemplate is not a map: %T", unsupported["podTemplate"])
	}
	podSpec, ok := template["spec"].(map[string]any)
	if !ok {
		t.Fatalf("podTemplate.spec is not a map: %T", template["spec"])
	}

	if _, has := podSpec["initContainers"]; has {
		t.Errorf("podTemplate must not add init containers: %#v", podSpec["initContainers"])
	}

	// The Keycloak Operator matches the Keycloak container by position, so the
	// entry must stay unnamed and must only add the truststore mount.
	containers, ok := podSpec["containers"].([]any)
	if !ok || len(containers) != 1 {
		t.Fatalf("containers = %#v, want one entry", podSpec["containers"])
	}
	container, ok := containers[0].(map[string]any)
	if !ok {
		t.Fatalf("container is not a map: %T", containers[0])
	}
	if _, named := container["name"]; named {
		t.Errorf("container = %#v, want no name so the operator matches it by position", container)
	}
	want := []any{map[string]any{"name": resources.UserCABundleVolumeName, "mountPath": UserCATruststorePath, "readOnly": true}}
	if got := container["volumeMounts"]; !reflect.DeepEqual(got, want) {
		t.Errorf("container volumeMounts = %#v, want %#v", got, want)
	}
	if !strings.HasPrefix(UserCATruststorePath, keycloakconfig.TruststoreFolder+"/") {
		t.Errorf("truststore mount %q is outside the scanned folder %q", UserCATruststorePath, keycloakconfig.TruststoreFolder)
	}

	wantVolumes := []any{
		map[string]any{"name": resources.UserCABundleVolumeName, "configMap": map[string]any{"name": "neteye-ca-bundle", "optional": true, "items": []any{map[string]any{"key": "ca-bundle.pem", "path": resources.UserCABundleFile}}}},
	}
	if got := podSpec["volumes"]; !reflect.DeepEqual(got, wantVolumes) {
		t.Errorf("volumes = %#v, want %#v", got, wantVolumes)
	}
	if _, has := template["metadata"]; has {
		t.Errorf("podTemplate metadata = %#v, want none without a user CA bundle", template["metadata"])
	}

	rolled, _ := keycloakInstanceSpec("img", testCABundle, "42", neteye.NetEyeIdentitySpec{Hostname: "kc.example.com"})["unsupported"].(map[string]any)["podTemplate"].(map[string]any)["metadata"].(map[string]any)["annotations"].(map[string]any)
	if rolled[resources.UserCABundleVersionAnnotation] != "42" {
		t.Errorf("annotations = %#v, want the bundle version", rolled)
	}
}

func TestKeycloakNetworkPolicies(t *testing.T) {
	instance := keycloakInstanceSpec("img", testCABundle, "", neteye.NetEyeIdentitySpec{Hostname: "h"})
	if !reflect.DeepEqual(instance["networkPolicy"], map[string]any{"enabled": false}) {
		t.Errorf("Keycloak Operator network policy = %#v, want disabled", instance["networkPolicy"])
	}
	keycloakPods := map[string]any{"matchLabels": map[string]any{
		"app":                          "keycloak",
		"app.kubernetes.io/instance":   InstanceName,
		"app.kubernetes.io/managed-by": "keycloak-operator",
	}}
	tcp := func(ports ...int64) []any {
		entries := make([]any, 0, len(ports))
		for _, port := range ports {
			entries = append(entries, map[string]any{"protocol": "TCP", "port": port})
		}
		return entries
	}
	for _, test := range []struct {
		name string
		got  map[string]any
		want map[string]any
	}{
		{
			// An external Keycloak must not reach the Infinispan cluster transport.
			name: "ingress",
			got:  keycloakIngressNetworkPolicySpec(),
			want: map[string]any{
				"podSelector": keycloakPods,
				"policyTypes": []any{"Ingress"},
				"ingress": []any{
					map[string]any{"from": []any{map[string]any{"podSelector": keycloakPods}}, "ports": tcp(7800, 57800)},
					map[string]any{"from": []any{map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": OperatorSystemNamespace}}}}, "ports": tcp(8080)},
				},
			},
		},
		{
			// No rule for the management port: kubelet probes from the pod's node
			// are always allowed.
			name: "gateway",
			got:  keycloakHostManagementPolicySpec(),
			want: map[string]any{
				"podSelector": keycloakPods,
				"policyTypes": []any{"Ingress"},
				"ingress":     []any{map[string]any{"ports": tcp(8080)}},
			},
		},
		{
			name: "egress",
			got:  keycloakEgressNetworkPolicySpec(),
			want: map[string]any{
				"podSelector": keycloakPods,
				"policyTypes": []any{"Egress"},
				"egress":      []any{map[string]any{}},
			},
		},
	} {
		if !reflect.DeepEqual(test.got, test.want) {
			t.Errorf("%s policy = %#v, want %#v", test.name, test.got, test.want)
		}
	}
}

func TestKeycloakSchedulingMatchesOtherWorkloads(t *testing.T) {
	spec := keycloakInstanceSpec("img", testCABundle, "", neteye.NetEyeIdentitySpec{Hostname: "h"})
	want, err := runtime.DefaultUnstructuredConverter.ToUnstructured(resources.PreferSpreadAcrossNodes(keycloakPodLabels()))
	if err != nil {
		t.Fatal(err)
	}
	if got := spec["scheduling"]; !reflect.DeepEqual(got, map[string]any{"affinity": want}) {
		t.Errorf("scheduling = %#v, want affinity %#v", got, want)
	}
}

func TestKeycloakPodDisruptionBudgetSelectsKeycloakPods(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	owner := metav1.OwnerReference{APIVersion: "neteye.cloud/v1alpha1", Kind: "NetEye", Name: "platform", UID: "owner", Controller: ptr.To(true)}
	if err := NewComponent(c, logr.Discard()).EnsurePodDisruptionBudget(context.Background(), WorkloadNamespace, owner); err != nil {
		t.Fatal(err)
	}
	pdb := &policyv1.PodDisruptionBudget{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: WorkloadNamespace, Name: InstanceName}, pdb); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"app": "keycloak", "app.kubernetes.io/instance": InstanceName, "app.kubernetes.io/managed-by": "keycloak-operator"}
	if pdb.Spec.Selector == nil || !reflect.DeepEqual(pdb.Spec.Selector.MatchLabels, want) {
		t.Fatalf("selector = %#v, want %#v", pdb.Spec.Selector, want)
	}
}

var testCABundle = resources.CABundleRef{Name: "neteye-ca-bundle", Key: "ca-bundle.pem"}

func TestWithKeycloakProxy(t *testing.T) {
	identity := neteye.NetEyeIdentitySpec{Hostname: "h", PodExtraEnvVars: []neteye.NetEyeEnvVar{{Name: "KEEP", Value: "1"}}}
	spec := keycloakInstanceSpec("img", testCABundle, "", identity)
	if got := withKeycloakProxy(spec, resources.Proxy{}); !reflect.DeepEqual(got, keycloakInstanceSpec("img", testCABundle, "", identity)) {
		t.Fatalf("no proxy changed the spec: %#v", got)
	}
	proxy, err := resources.EnsureProxySecret(context.Background(), fake.NewClientBuilder().WithScheme(internalAdminScheme(t)).Build(), WorkloadNamespace, &resources.ProxySettings{HTTPSProxy: "http://proxy:3128", Addresses: []string{"192.0.2.10"}, Ports: []int64{3128}}, nil, metav1.OwnerReference{APIVersion: "neteye.cloud/v1alpha1", Kind: "NetEye", Name: "n", UID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	spec = withKeycloakProxy(keycloakInstanceSpec("img", testCABundle, "", identity), proxy)
	env := spec["env"].([]any)
	if env[0].(map[string]any)["name"] != "KEEP" || len(env) != 5 {
		t.Fatalf("env = %#v, want KEEP and four proxy variables", env)
	}
	for _, entry := range env[1:] {
		e := entry.(map[string]any)
		secret, _ := e["secret"].(map[string]any)
		if _, hasValue := e["value"]; hasValue || secret["name"] != resources.ProxySecretName || secret["key"] != e["name"] {
			t.Errorf("env %v does not read the proxy Secret", e)
		}
	}
	annotations := spec["unsupported"].(map[string]any)["podTemplate"].(map[string]any)["metadata"].(map[string]any)["annotations"].(map[string]any)
	if annotations[resources.ProxyVersionAnnotation] != proxy.Version {
		t.Errorf("annotations = %#v, want the proxy version", annotations)
	}
}
