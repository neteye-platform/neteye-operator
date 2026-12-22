// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package v1alpha1

import (
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NetEyeComponents holds resolved image references for a given NetEye version.
type NetEyeComponents struct {
	// Full image reference for the Keycloak container, e.g. quay.io/keycloak/keycloak:27.0.0
	KeycloakImage string
	// Full image reference for the OpenTelemetry Collector container.
	OTelCollectorImage string
	// Full image reference for the EDOT Gateway container.
	EDOTGatewayImage string
	// Full image reference for the Apache Guacamole web application container
	// of the Alyvix RDP access.
	GuacamoleImage string
	// Full image reference for the Apache Guacamole proxy daemon (guacd)
	// container of the Alyvix RDP access.
	GuacdImage string
	// Full image reference for the Classis Server container of a tenant.
	ClassisServerImage string
	// Full image reference for the Classis Packages image, whose repository the
	// init container of the Classis Server copies into the pod. It names the
	// same Classis version as ClassisServerImage.
	ClassisPackagesImage string
	// Full image reference for the vulnerability management service container.
	VulnerabilityManagementImage string
	// Full image reference for the PostgreSQL of the Internal database of a
	// tenant, a CloudNativePG operand image. Its major version is the one that
	// the records of the tenants live in: a new major is a migration, not an
	// update. It is a standard image, not a system one: the system images
	// carry the Barman Cloud binaries of the in-core backup of CloudNativePG,
	// which the project deprecates and which the operator does not use.
	PostgreSQLImage string
}

// NetEyeSecretKeySelector identifies one key inside a Secret in the NetEye CR
// namespace.
type NetEyeSecretKeySelector struct {
	// Name is the name of the Secret containing the referenced value.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key is the key inside the Secret containing the referenced value.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// NetEyeProxySpec configures the HTTP(S) proxy of the NetEye workloads.
type NetEyeProxySpec struct {
	// HTTPProxy is the proxy URL for plain HTTP requests, for example
	// http://proxy.example.com:3128. It must not carry credentials: put them
	// in the Secret of credentialsSecretName. At least one of httpProxy and
	// httpsProxy is required.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:example="http://proxy.example.com:3128"
	HTTPProxy string `json:"httpProxy,omitempty"`

	// HTTPSProxy is the proxy URL for HTTPS requests, for example
	// http://proxy.example.com:3128. It must not carry credentials.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:example="http://proxy.example.com:3128"
	HTTPSProxy string `json:"httpsProxy,omitempty"`

	// NoProxy lists the destinations that the workloads reach directly:
	// hostnames, domains (a leading dot matches the subdomains), IP addresses
	// and CIDRs. The operator adds the cluster DNS domains, the Services that
	// it manages, the identity hostname and the Elasticsearch endpoints.
	// +kubebuilder:validation:Optional
	// +listType=atomic
	NoProxy []string `json:"noProxy,omitempty"`

	// Addresses are the IP addresses or CIDRs of the proxy. The egress
	// NetworkPolicies of the workloads allow them on the ports of httpProxy
	// and httpsProxy, since a NetworkPolicy cannot select a hostname.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +listType=atomic
	Addresses []string `json:"addresses"`

	// CredentialsSecretName names an optional Secret in the shared NetEye
	// namespace whose username and password keys authenticate to the proxy.
	// The operator adds them to the proxy URLs in a Secret of its own in every
	// namespace with workloads, so they never appear in a pod spec.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	CredentialsSecretName string `json:"credentialsSecretName,omitempty"`
}

const (
	// ProxyCredentialsUsernameKey is the key of the proxy username in the
	// Secret of credentialsSecretName.
	ProxyCredentialsUsernameKey = "username"
	// ProxyCredentialsPasswordKey is the key of the proxy password in the
	// Secret of credentialsSecretName.
	ProxyCredentialsPasswordKey = "password"
)

// Ports returns the ports of the proxy URLs, sorted and without duplicates.
// A URL without a port uses the default port of its scheme.
func (s *NetEyeProxySpec) Ports() []int64 {
	if s == nil {
		return nil
	}
	seen := map[int64]struct{}{}
	for _, raw := range []string{s.HTTPProxy, s.HTTPSProxy} {
		if port, ok := proxyURLPort(raw); ok {
			seen[port] = struct{}{}
		}
	}
	ports := make([]int64, 0, len(seen))
	for port := range seen {
		ports = append(ports, port)
	}
	slices.Sort(ports)
	return ports
}

func proxyURLPort(raw string) (int64, bool) {
	if raw == "" {
		return 0, false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return 0, false
	}
	if port := u.Port(); port != "" {
		value, err := strconv.ParseInt(port, 10, 64)
		return value, err == nil && value > 0 && value <= 65535
	}
	switch u.Scheme {
	case "http":
		return 80, true
	case "https":
		return 443, true
	}
	return 0, false
}

// NetEyeConfigMapKeySelector identifies one key inside a ConfigMap in the
// namespace of the resource that uses it.
type NetEyeConfigMapKeySelector struct {
	// Name is the name of the ConfigMap containing the referenced value.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key is the key inside the ConfigMap holding the PEM bundle.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:default=ca-bundle.pem
	Key string `json:"key,omitempty"`
}

// NetEyeDBVendor is a database engine, named as in the Keycloak db vendor.
// +kubebuilder:validation:Enum=mariadb;postgres
type NetEyeDBVendor string

const (
	DBVendorMariaDB  NetEyeDBVendor = "mariadb"
	DBVendorPostgres NetEyeDBVendor = "postgres"
)

// NetEyeDBConnectionSpec defines the database connection used by a
// NetEye component.
type NetEyeDBConnectionSpec struct {
	// Vendor is the database engine.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=mariadb
	Vendor NetEyeDBVendor `json:"vendor,omitempty"`

	// Host is the DNS name or IP address of the external service.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:example="mariadb.example.com"
	Host string `json:"host"`

	// Port is the service port. The default is the MariaDB port; set it for
	// PostgreSQL, usually to 5432.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=3306
	Port int32 `json:"port,omitempty"`

	// DBName is the database name used by Keycloak.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:default=keycloak
	// +kubebuilder:example="keycloak"
	DBName string `json:"dbName,omitempty"`

	// UsernameSecret references the Secret key containing the database username.
	// The Secret must exist in the shared Keycloak workload namespace.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default={name:keycloak-db-credentials,key:username}
	UsernameSecret *NetEyeSecretKeySelector `json:"usernameSecret,omitempty"`

	// PasswordSecret references the Secret key containing the database password.
	// The Secret must exist in the shared Keycloak workload namespace.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default={name:keycloak-db-credentials,key:password}
	PasswordSecret *NetEyeSecretKeySelector `json:"passwordSecret,omitempty"`
}

const (
	DefaultKeycloakDatabaseVendor                  = DBVendorMariaDB
	DefaultKeycloakDatabasePort              int32 = 3306
	DefaultKeycloakDatabaseName                    = "keycloak"
	DefaultKeycloakDatabaseCredentialsName         = "keycloak-db-credentials"
	DefaultKeycloakDatabaseUsernameSecretKey       = "username"
	DefaultKeycloakDatabasePasswordSecretKey       = "password"
)

// EffectiveVendor returns the Keycloak database vendor for objects that
// bypassed admission defaulting.
func (s *NetEyeDBConnectionSpec) EffectiveVendor() NetEyeDBVendor {
	if s == nil || s.Vendor == "" {
		return DefaultKeycloakDatabaseVendor
	}
	return s.Vendor
}

// EffectivePort returns the Keycloak database port for objects that bypassed
// admission defaulting.
func (s *NetEyeDBConnectionSpec) EffectivePort() int32 {
	if s == nil || s.Port == 0 {
		return DefaultKeycloakDatabasePort
	}
	return s.Port
}

// EffectiveDBName returns the Keycloak database name for objects that bypassed
// admission defaulting.
func (s *NetEyeDBConnectionSpec) EffectiveDBName() string {
	if s == nil || s.DBName == "" {
		return DefaultKeycloakDatabaseName
	}
	return s.DBName
}

// EffectiveUsernameSecret returns the Keycloak database username selector for
// objects that bypassed admission defaulting.
func (s *NetEyeDBConnectionSpec) EffectiveUsernameSecret() NetEyeSecretKeySelector {
	if s == nil || s.UsernameSecret == nil {
		return NetEyeSecretKeySelector{Name: DefaultKeycloakDatabaseCredentialsName, Key: DefaultKeycloakDatabaseUsernameSecretKey}
	}
	return *s.UsernameSecret
}

// EffectivePasswordSecret returns the Keycloak database password selector for
// objects that bypassed admission defaulting.
func (s *NetEyeDBConnectionSpec) EffectivePasswordSecret() NetEyeSecretKeySelector {
	if s == nil || s.PasswordSecret == nil {
		return NetEyeSecretKeySelector{Name: DefaultKeycloakDatabaseCredentialsName, Key: DefaultKeycloakDatabasePasswordSecretKey}
	}
	return *s.PasswordSecret
}

// NetEyeEnvVar defines an environment variable.
type NetEyeEnvVar struct {
	// Name is the environment variable name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	Name string `json:"name"`

	// Value is the environment variable value. It is stored in plaintext and
	// must not contain secrets.
	// +kubebuilder:validation:Required
	Value string `json:"value"`
}

// NetEyeKeycloakOption defines an additional Keycloak server option.
type NetEyeKeycloakOption struct {
	// Name is the Keycloak server option name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9-]*$`
	Name string `json:"name"`

	// Value is the Keycloak server option value. It is stored in plaintext in the
	// NetEye and Keycloak resources and must not contain secrets.
	// +kubebuilder:validation:Required
	Value string `json:"value"`
}

// NetEyeIdentitySpec defines the identity service deployment options.
type NetEyeIdentitySpec struct {
	// Replicas is the number of identity service replicas to deploy.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	Replicas int32 `json:"replicas,omitempty"`

	// Hostname is the public hostname configured for the identity service.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?\.)+[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:example="keycloak.example.com"
	Hostname string `json:"hostname"`

	// PodExtraEnvVars lists extra non-sensitive environment variables for
	// Keycloak pods.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=name
	PodExtraEnvVars []NetEyeEnvVar `json:"podExtraEnvVars,omitempty"`

	// AdditionalOptions lists non-sensitive Keycloak server options. Options
	// managed by the operator cannot be configured here.
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=name
	AdditionalOptions []NetEyeKeycloakOption `json:"additionalOptions,omitempty"`

	// EnabledFeatures lists additional Keycloak features to enable, in the
	// Keycloak feature-name form optionally suffixed with a version
	// (for example "token-exchange" or "admin-fine-grained-authz:v2").
	// Features managed by the operator cannot be requested here; the telemetry
	// features are enabled through Telemetry instead.
	// +kubebuilder:validation:Optional
	// +listType=set
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:Pattern=`^[a-z][a-z0-9-]*(:v[0-9]+)?$`
	// +kubebuilder:example={"token-exchange"}
	EnabledFeatures []string `json:"enabledFeatures,omitempty"`

	// Telemetry configures opt-in identity service telemetry export to the shared
	// EDOT Gateway. Each signal is disabled by default.
	// +kubebuilder:validation:Optional
	Telemetry *NetEyeIdentityTelemetrySpec `json:"telemetry,omitempty"`

	// DBConnection configures the database used by identity services.
	// Credential Secrets must exist in the shared Keycloak workload namespace.
	// +kubebuilder:validation:Required
	DBConnection NetEyeDBConnectionSpec `json:"dbConnection"`
}

// NetEyeIdentityTelemetrySpec configures opt-in Keycloak telemetry signals.
type NetEyeIdentityTelemetrySpec struct {
	// LogsEnabled exports Keycloak logs through the EDOT Gateway.
	// +kubebuilder:default=false
	LogsEnabled bool `json:"logsEnabled,omitempty"`

	// MetricsEnabled exports Keycloak metrics through the EDOT Gateway.
	// +kubebuilder:default=false
	MetricsEnabled bool `json:"metricsEnabled,omitempty"`

	// ResourceAttributes adds OpenTelemetry resource attributes to Keycloak
	// telemetry. When either signal is enabled, attributes are merged over the
	// default data_stream.namespace=neteye_system_internal. The service.name
	// attribute is forbidden because the operator owns the Keycloak service name
	// (neteye-keycloak).
	// +kubebuilder:validation:Optional
	ResourceAttributes map[string]string `json:"resourceAttributes,omitempty"`
}

// NetEyeElasticStackSpec configures the shared Elastic Stack telemetry pipeline.
type NetEyeElasticStackSpec struct {
	// Enabled enables the shared telemetry pipeline. Enabling it reconciles both
	// the OTel Collector and EDOT Gateway.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// ElasticsearchEndpoints is the explicitly configured list of HTTPS
	// Elasticsearch endpoints consumed by both telemetry components. Each
	// endpoint host must be an IP address literal or a DNS name.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinItems=1
	ElasticsearchEndpoints []string `json:"elasticsearchEndpoints,omitempty"`

	// Telemetry groups the OTel Collector and EDOT Gateway configuration; it is
	// not independently enabled and is required when Enabled is true.
	// +kubebuilder:validation:Optional
	Telemetry *NetEyeTelemetrySpec `json:"telemetry,omitempty"`
}

// NetEyeTelemetrySpec configures the shared telemetry components. Both
// components are reconciled whenever NetEyeElasticStackSpec.Enabled is true.
type NetEyeTelemetrySpec struct {
	// OTelCollector configures the shared OpenTelemetry Collector.
	// +kubebuilder:validation:Optional
	OTelCollector *NetEyeOtelCollectorSpec `json:"otelCollector,omitempty"`

	// EDOTGateway configures the EDOT Gateway that exports telemetry to
	// Elasticsearch. Its API-key Secret and trusted CA belong here; the image
	// is resolved from release data.
	// +kubebuilder:validation:Optional
	EDOTGateway *NetEyeEDOTGatewaySpec `json:"edotGateway,omitempty"`
}

const (
	DefaultOTelCollectorReplicas         int32 = 1
	DefaultOTelCollectorBasicAuthName          = "otel-collector-basicauth"
	DefaultOTelCollectorAPIKeySecretName       = "otel-collector-icinga-api-key-secret"
	DefaultOTelCollectorAPIKeySecretKey        = "api_key"
	DefaultOTelCollectorRootCAName             = "neteye-root-ca"
	DefaultEDOTGatewayReplicas           int32 = 1
	DefaultEDOTGatewayAPIKeySecretName         = "otel-collector-apm-api-key-secret"
	DefaultEDOTGatewayAPIKeySecretKey          = "api_key"
	DefaultEDOTGatewayRootCAName               = "neteye-root-ca"
)

// NetEyeEDOTGatewaySpec configures the EDOT Gateway used to export telemetry
// to Elasticsearch.
type NetEyeEDOTGatewaySpec struct {
	// Replicas is the number of EDOT Gateway replicas to deploy.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	Replicas int32 `json:"replicas,omitempty"`

	// APIKeySecret selects the Secret key containing the Elasticsearch API key.
	// +kubebuilder:validation:Optional
	// The default is otel-collector-apm-api-key-secret/api_key.
	// +kubebuilder:default={name:otel-collector-apm-api-key-secret,key:api_key}
	APIKeySecret *NetEyeSecretKeySelector `json:"apiKeySecret,omitempty"`

	// RootCASecretName selects the trusted CA for Elasticsearch.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:default=neteye-root-ca
	RootCASecretName string `json:"rootCASecretName,omitempty"`
}

// EffectiveReplicas returns the collector default for objects that bypassed
// admission defaulting.
func (s *NetEyeOtelCollectorSpec) EffectiveReplicas() int32 {
	if s == nil || s.Replicas == 0 {
		return DefaultOTelCollectorReplicas
	}
	return s.Replicas
}

// EffectiveReplicas returns the gateway default for objects that bypassed
// admission defaulting.
func (s *NetEyeEDOTGatewaySpec) EffectiveReplicas() int32 {
	if s == nil || s.Replicas == 0 {
		return DefaultEDOTGatewayReplicas
	}
	return s.Replicas
}

// EffectiveBasicAuthSecretName returns the collector basic-auth Secret name.
func (s *NetEyeOtelCollectorSpec) EffectiveBasicAuthSecretName() string {
	if s == nil || s.BasicAuthSecretName == "" {
		return DefaultOTelCollectorBasicAuthName
	}
	return s.BasicAuthSecretName
}

// EffectiveRootCASecretName returns the collector trusted-CA Secret name.
func (s *NetEyeOtelCollectorSpec) EffectiveRootCASecretName() string {
	if s == nil || s.RootCASecretName == "" {
		return DefaultOTelCollectorRootCAName
	}
	return s.RootCASecretName
}

// EffectiveAPIKeySecret returns the collector API-key Secret selector.
func (s *NetEyeOtelCollectorSpec) EffectiveAPIKeySecret() NetEyeSecretKeySelector {
	if s == nil || s.APIKeySecret == nil {
		return NetEyeSecretKeySelector{Name: DefaultOTelCollectorAPIKeySecretName, Key: DefaultOTelCollectorAPIKeySecretKey}
	}
	return *s.APIKeySecret
}

// EffectiveAPIKeySecret returns the gateway API-key Secret selector.
func (s *NetEyeEDOTGatewaySpec) EffectiveAPIKeySecret() NetEyeSecretKeySelector {
	if s == nil || s.APIKeySecret == nil {
		return NetEyeSecretKeySelector{Name: DefaultEDOTGatewayAPIKeySecretName, Key: DefaultEDOTGatewayAPIKeySecretKey}
	}
	return *s.APIKeySecret
}

// EffectiveRootCASecretName returns the gateway trusted-CA Secret name.
func (s *NetEyeEDOTGatewaySpec) EffectiveRootCASecretName() string {
	if s == nil || s.RootCASecretName == "" {
		return DefaultEDOTGatewayRootCAName
	}
	return s.RootCASecretName
}

// NetEyeOtelCollectorSpec configures the shared OpenTelemetry Collector.
type NetEyeOtelCollectorSpec struct {
	// Replicas is the number of OTel Collector replicas to deploy.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	Replicas int32 `json:"replicas,omitempty"`

	// BasicAuthSecretName selects the Secret containing the collector's ingress
	// basic-auth data. The default is otel-collector-basicauth.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:default=otel-collector-basicauth
	BasicAuthSecretName string `json:"basicAuthSecretName,omitempty"`

	// RootCASecretName selects the trusted CA for the collector. The default is
	// neteye-root-ca. The OIDC issuer is derived from identity.hostname using
	// the fixed master realm and is not configurable.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:default=neteye-root-ca
	RootCASecretName string `json:"rootCASecretName,omitempty"`

	// APIKeySecret selects the Secret key exposed to the collector as the
	// ELASTICSEARCH_API_KEY environment variable. The default is
	// otel-collector-icinga-api-key-secret/api_key.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default={name:otel-collector-icinga-api-key-secret,key:api_key}
	APIKeySecret *NetEyeSecretKeySelector `json:"apiKeySecret,omitempty"`
}

// NetEyeGatewaySpec defines the Gateway API resources managed by NetEye.
type NetEyeGatewaySpec struct {
	// Managed makes the operator create the Gateway, its routes, and their TLS
	// certificates. Disable it where the Gateway or ingress is managed outside
	// the operator; the operator then deletes the ones it created.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=true
	Managed *bool `json:"managed,omitempty"`

	// Name is the Gateway name in the shared NetEye namespace. The operator
	// creates the Gateway. An existing Gateway that this NetEye does not control
	// is rejected and is not changed. Required when managed is true.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:example="neteye"
	Name string `json:"name,omitempty"`

	// ClassName is the GatewayClass used when the operator creates or reconciles
	// the Gateway. Required when managed is true.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:example="cilium"
	ClassName string `json:"className,omitempty"`

	// Annotations are written to spec.infrastructure.annotations on the Gateway.
	// Use this for implementation-specific settings such as Cilium LB IPAM. The
	// webhook refuses an address in lbipam.cilium.io/ips that the annotations
	// of the Gateway of a tenant already ask for.
	// +kubebuilder:validation:Optional
	// +kubebuilder:example={"lbipam.cilium.io/ips":"192.0.2.10"}
	Annotations map[string]string `json:"annotations,omitempty"`
}

// EffectiveManaged reports whether the operator manages the Gateway,
// defaulting to true for objects that bypassed admission defaulting.
func (s *NetEyeGatewaySpec) EffectiveManaged() bool {
	return s == nil || s.Managed == nil || *s.Managed
}

// netEyeVersionMap maps each supported NetEye line to the operand images it
// runs. A line's images change only on that line: a bump of the previous line
// must also reach its release branch, since users upgrade from there.
var netEyeVersionMap = map[string]NetEyeComponents{
	"4.51": {
		KeycloakImage:      "ghcr.io/neteye-platform/neteye-keycloak:1.0.14@sha256:c306b196eb5eb2681e04068f924cd0a08b7cce7cb07d35aee079dba1cb4b8b0f",
		OTelCollectorImage: "docker.io/otel/opentelemetry-collector-contrib:0.165.0@sha256:e40d61f10c9a617cca1ffd1be4d7e2b3a4b0f0001798ff07e58cabe82e618cea",
		EDOTGatewayImage:   "docker.elastic.co/elastic-agent/elastic-otel-collector:9.5.7@sha256:cf610854505d489d151c303fd67c5e740efa2819e84339f1d236db806f4c2161",
		GuacamoleImage:     "docker.io/guacamole/guacamole:1.6.0@sha256:f344085e618bb05e22b964b0208dbd06d3468275bac70206f93805245e067b40",
		GuacdImage:         "docker.io/guacamole/guacd:1.6.0@sha256:8974eaa9ba32f713daf311e7cc8cd7e4cdfba1edea39eed75524e78ef4b08f4f",
		// No vulnerability management: the module starts with 4.52.
	},
	// The current NetEye line: Renovate updates only the images below.
	"4.52": {
		KeycloakImage:                "ghcr.io/neteye-platform/neteye-keycloak:1.0.14@sha256:c306b196eb5eb2681e04068f924cd0a08b7cce7cb07d35aee079dba1cb4b8b0f",
		OTelCollectorImage:           "docker.io/otel/opentelemetry-collector-contrib:0.165.0@sha256:e40d61f10c9a617cca1ffd1be4d7e2b3a4b0f0001798ff07e58cabe82e618cea",
		EDOTGatewayImage:             "docker.elastic.co/elastic-agent/elastic-otel-collector:9.5.7@sha256:cf610854505d489d151c303fd67c5e740efa2819e84339f1d236db806f4c2161",
		GuacamoleImage:               "docker.io/guacamole/guacamole:1.6.0@sha256:f344085e618bb05e22b964b0208dbd06d3468275bac70206f93805245e067b40",
		GuacdImage:                   "docker.io/guacamole/guacd:1.6.0@sha256:8974eaa9ba32f713daf311e7cc8cd7e4cdfba1edea39eed75524e78ef4b08f4f",
		ClassisServerImage:           "ghcr.io/neteye-platform/classis-server:0.7.0@sha256:a0a8dc8ae89c8b0ea343568140713f1237b8c3126d6c76107e6b88a02e6e84d6",
		ClassisPackagesImage:         "ghcr.io/neteye-platform/classis-packages:0.7.0@sha256:304e2b56041b296b468e94b90748915a9c2bcc942070e57ce182c12ec6685968",
		VulnerabilityManagementImage: "ghcr.io/neteye-platform/vulnerability-management:0.1.0@sha256:9dca0dfbdb2775fb6999ed819dffdbd28539faa5da7e49a0a4bf6d1504f9a0b9",
		PostgreSQLImage:              "ghcr.io/cloudnative-pg/postgresql:19.0-standard-trixie@sha256:3cf030e4f55fe5cc8f1ca8b8cd8ae0de8f6a3e532500a6d6e4c13131e99f559c",
	},
}

const (
	// The RelatedImage*Env prefixes name the variables that override an operand
	// image of one NetEye line; RelatedImageEnv adds the line.
	RelatedImageKeycloakEnv                = "RELATED_IMAGE_KEYCLOAK"
	RelatedImageOTelCollectorEnv           = "RELATED_IMAGE_OTEL_COLLECTOR"
	RelatedImageEDOTGatewayEnv             = "RELATED_IMAGE_EDOT_GATEWAY"
	RelatedImageGuacamoleEnv               = "RELATED_IMAGE_GUACAMOLE"
	RelatedImageGuacdEnv                   = "RELATED_IMAGE_GUACD"
	RelatedImageClassisServerEnv           = "RELATED_IMAGE_CLASSIS_SERVER"
	RelatedImageClassisPackagesEnv         = "RELATED_IMAGE_CLASSIS_PACKAGES"
	RelatedImageVulnerabilityManagementEnv = "RELATED_IMAGE_VULNERABILITY_MANAGEMENT"
	RelatedImagePostgreSQLEnv              = "RELATED_IMAGE_POSTGRESQL"
	// DefaultCABundleConfigMapName and DefaultCABundleKey select the optional
	// CA bundle when spec.caBundle is unset.
	DefaultCABundleConfigMapName = "neteye-ca-bundle"
	DefaultCABundleKey           = "ca-bundle.pem"

	CurrentNetEyeVersion  = "4.52"
	PreviousNetEyeVersion = "4.51"
)

// operandImages lists the images of NetEyeComponents with the names the
// bundle advertises them under.
var operandImages = []struct {
	name, env string
	image     func(*NetEyeComponents) *string
}{
	{"neteye-keycloak", RelatedImageKeycloakEnv, func(c *NetEyeComponents) *string { return &c.KeycloakImage }},
	{"neteye-otel-collector", RelatedImageOTelCollectorEnv, func(c *NetEyeComponents) *string { return &c.OTelCollectorImage }},
	{"neteye-edot-gateway", RelatedImageEDOTGatewayEnv, func(c *NetEyeComponents) *string { return &c.EDOTGatewayImage }},
	{"neteye-guacamole", RelatedImageGuacamoleEnv, func(c *NetEyeComponents) *string { return &c.GuacamoleImage }},
	{"neteye-guacd", RelatedImageGuacdEnv, func(c *NetEyeComponents) *string { return &c.GuacdImage }},
	{"neteye-classis-server", RelatedImageClassisServerEnv, func(c *NetEyeComponents) *string { return &c.ClassisServerImage }},
	{"neteye-classis-packages", RelatedImageClassisPackagesEnv, func(c *NetEyeComponents) *string { return &c.ClassisPackagesImage }},
	{"neteye-vulnerability-management", RelatedImageVulnerabilityManagementEnv, func(c *NetEyeComponents) *string { return &c.VulnerabilityManagementImage }},
	{"neteye-postgresql", RelatedImagePostgreSQLEnv, func(c *NetEyeComponents) *string { return &c.PostgreSQLImage }},
}

// RelatedImageEnv names the variable that overrides one operand image of a
// NetEye line, e.g. RELATED_IMAGE_KEYCLOAK_4_52.
func RelatedImageEnv(prefix, version string) string {
	return prefix + "_" + strings.ReplaceAll(version, ".", "_")
}

// ComponentsForVersion returns the component image set for the given NetEye
// version. If the version is not found in the map the second return value is
// false.
func ComponentsForVersion(version string) (NetEyeComponents, bool) {
	c, ok := netEyeVersionMap[version]
	if !ok {
		return NetEyeComponents{}, false
	}
	for _, operand := range operandImages {
		if image := strings.TrimSpace(os.Getenv(RelatedImageEnv(operand.env, version))); image != "" {
			*operand.image(&c) = image
		}
	}
	return c, ok
}

// RelatedImage is an operand image of one NetEye line as the bundle
// advertises it: in relatedImages and in the manager environment.
// +kubebuilder:object:generate=false
type RelatedImage struct {
	Name    string
	EnvName string
	Image   string
}

// RelatedImages returns the operand images of every supported NetEye line,
// ordered by line. An operand that a line does not ship has no entry.
func RelatedImages() []RelatedImage {
	var images []RelatedImage
	for _, version := range SupportedVersions() {
		c := netEyeVersionMap[version]
		for _, operand := range operandImages {
			if *operand.image(&c) == "" {
				continue
			}
			images = append(images, RelatedImage{
				Name:    operand.name + "-" + strings.ReplaceAll(version, ".", "-"),
				EnvName: RelatedImageEnv(operand.env, version),
				Image:   *operand.image(&c),
			})
		}
	}
	return images
}

// SupportedVersions returns the NetEye versions supported by this operator.
func SupportedVersions() []string {
	versions := make([]string, 0, len(netEyeVersionMap))
	for version := range netEyeVersionMap {
		versions = append(versions, version)
	}
	sort.Strings(versions)
	return versions
}

// IsSupportedVersion returns true if the given NetEye version is supported by this operator.
func IsSupportedVersion(version string) bool {
	_, ok := netEyeVersionMap[version]
	return ok
}

// IsPreviousVersion returns true if given NetEye version is the latest supported version.
func IsPreviousVersion(version string) bool {
	return version == PreviousNetEyeVersion
}

// IsLatestVersion returns true if the given NetEye version is the latest supported version.
func IsLatestVersion(version string) bool {
	return version == CurrentNetEyeVersion
}

// NetEyeSpec defines the desired state of NetEyeConfig.
type NetEyeSpec struct {
	// Version is the NetEye product version string, e.g. "4.52".
	// It is used to resolve the correct component images (Keycloak, etc.).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[0-9]+\.[0-9]+$`
	// +kubebuilder:example="4.51"
	Version string `json:"version"`

	// Gateway configures the Gateway API Gateway and default routes managed by
	// NetEye. Set gateway.managed to false to manage them outside the operator.
	// +kubebuilder:validation:Required
	Gateway NetEyeGatewaySpec `json:"gateway"`

	// InternalCertificateIssuerRef is the cert-manager Issuer name used for TLS
	// certificates consumed by common NetEye components. The Issuer must already
	// exist in the shared NetEye namespace and is managed by the user. Required
	// when gateway.managed is true.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:example="neteye-internal-issuer"
	InternalCertificateIssuerRef string `json:"internalCertificateIssuerRef,omitempty"`

	// Identity configures identity services such as Keycloak.
	// +kubebuilder:validation:Required
	Identity NetEyeIdentitySpec `json:"identity"`

	// ElasticStack configures the shared telemetry pipeline. Its telemetry group
	// is not independently enabled, and enabling Elastic Stack deploys both the
	// OTel Collector and EDOT Gateway. Images are resolved from release data.
	// +kubebuilder:validation:Optional
	ElasticStack *NetEyeElasticStackSpec `json:"elasticStack,omitempty"`

	// CABundle selects the optional ConfigMap with extra PEM CA certificates
	// that Keycloak and the OpenTelemetry Collector trust in addition to their
	// built-in roots. The ConfigMap lives in the shared NetEye namespace and may
	// be absent. The default is neteye-ca-bundle/ca-bundle.pem.
	// +kubebuilder:validation:Optional
	CABundle *NetEyeConfigMapKeySelector `json:"caBundle,omitempty"`

	// Proxy routes the outbound traffic of the NetEye workloads through an
	// HTTP(S) proxy. The operator sets HTTP_PROXY, HTTPS_PROXY and NO_PROXY on
	// every workload that it manages, in the shared NetEye namespace and in
	// every tenant, and lets their egress NetworkPolicies reach the proxy.
	// +kubebuilder:validation:Optional
	Proxy *NetEyeProxySpec `json:"proxy,omitempty"`

	// UseProcedureGates makes the operator wait for and create
	// NetEyeProcedureGates during installs and upgrades. Disable it where no
	// NetEye Ansible procedure runs and an administrator performs those steps.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=true
	UseProcedureGates *bool `json:"useProcedureGates,omitempty"`

	// ClassisServer holds the settings that the Classis Server of every tenant
	// applies.
	// +kubebuilder:validation:Optional
	ClassisServer *NetEyeClassisServersSpec `json:"classisServer,omitempty"`
}

// NetEyeClassisServersSpec holds the settings that the Classis Server of every
// tenant applies.
type NetEyeClassisServersSpec struct {
	// RevokedPackageSigners lists the Package Signers that every Classis Server
	// refuses, each the SHA-256 of the DER certificate of the signer, as 64
	// lowercase hex digits. A Server refuses a signature of a listed signer on
	// upload, and offers to nobody the entries that the signer signed until
	// another signer signs them again. Clients are not told. The operator writes
	// the list into the configuration of the Server of every tenant and restarts
	// each Server, because a Server reads the list only at start. A Classis
	// Server release without the list (Classis ADR-0067) refuses to start when
	// the list is not empty.
	// +kubebuilder:validation:Optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:Pattern=`^[0-9a-f]{64}$`
	RevokedPackageSigners []string `json:"revokedPackageSigners,omitempty"`
}

// EffectiveRevokedPackageSigners returns the Package Signers that every
// Classis Server refuses, none when the spec sets no list.
func (s *NetEyeSpec) EffectiveRevokedPackageSigners() []string {
	if s == nil || s.ClassisServer == nil {
		return nil
	}
	return s.ClassisServer.RevokedPackageSigners
}

// EffectiveUseProcedureGates reports whether procedure gates are honored,
// defaulting to true for objects that bypassed admission defaulting.
func (s *NetEyeSpec) EffectiveUseProcedureGates() bool {
	return s == nil || s.UseProcedureGates == nil || *s.UseProcedureGates
}

// EffectiveCABundle returns the CA bundle ConfigMap selector, applying the
// defaults for objects that bypassed admission defaulting.
func (s *NetEyeSpec) EffectiveCABundle() NetEyeConfigMapKeySelector {
	if s == nil {
		return effectiveCABundle(nil)
	}
	return effectiveCABundle(s.CABundle)
}

func effectiveCABundle(configured *NetEyeConfigMapKeySelector) NetEyeConfigMapKeySelector {
	selector := NetEyeConfigMapKeySelector{Name: DefaultCABundleConfigMapName, Key: DefaultCABundleKey}
	if configured == nil {
		return selector
	}
	if configured.Name != "" {
		selector.Name = configured.Name
	}
	if configured.Key != "" {
		selector.Key = configured.Key
	}
	return selector
}

// ServiceState is the per-service state reported in NetEyeServiceStatus.Status.
type ServiceState string

const (
	ServiceStateUnknown  ServiceState = "Unknown"
	ServiceStateNotReady ServiceState = "NotReady"
	ServiceStateReady    ServiceState = "Ready"
	ServiceStateFailed   ServiceState = "Failed"
	ServiceStateDisabled ServiceState = "Disabled"
)

// NetEyePhase is the aggregate lifecycle state reported in NetEyeStatus.Phase.
type NetEyePhase string

const (
	PhasePendingUpgrades NetEyePhase = "PendingUpgrades"
	PhaseInstalling      NetEyePhase = "Installing"
	PhaseUpgrading       NetEyePhase = "Upgrading"
	PhaseNotReady        NetEyePhase = "NotReady"
	PhaseReady           NetEyePhase = "Ready"
	PhaseFailed          NetEyePhase = "Failed"
)

// NetEyeServiceStatus defines the observed state of one NetEye service.
type NetEyeServiceStatus struct {
	Status ServiceState `json:"status,omitempty"`

	// Message is a human-readable status message for this service.
	Message string `json:"message,omitempty"`

	// ResolvedImage is the container image resolved for this service.
	ResolvedImage string `json:"resolvedImage,omitempty"`
}

// NetEyeElasticStackStatus reports observed state for Elastic Stack components.
type NetEyeElasticStackStatus struct {
	// Status is the observed state of the Elastic Stack feature module.
	Status ServiceState `json:"status,omitempty"`

	// Message is a human-readable status message for the Elastic Stack feature module.
	Message string `json:"message,omitempty"`

	// OTelCollector reports the observed state of the shared OpenTelemetry Collector.
	OTelCollector *NetEyeServiceStatus `json:"otelCollector,omitempty"`

	// EDOTGateway reports the observed state of the EDOT Gateway.
	EDOTGateway *NetEyeServiceStatus `json:"edotGateway,omitempty"`
}

// NetEyeServicesStatus groups observed state by NetEye service/component.
type NetEyeServicesStatus struct {
	// Identity reports the observed state of identity services such as Keycloak.
	Identity     *NetEyeServiceStatus      `json:"identity,omitempty"`
	ElasticStack *NetEyeElasticStackStatus `json:"elasticStack,omitempty"`
}

// NetEyeStatus defines the observed state of NetEyeConfig.
type NetEyeStatus struct {
	Phase NetEyePhase `json:"phase,omitempty"`

	// Message is a human-readable aggregate status message.
	Message string `json:"message,omitempty"`

	// ServicesStatus reports observed state for each managed NetEye service.
	ServicesStatus NetEyeServicesStatus `json:"servicesStatus,omitempty"`

	// ObservedGeneration is the generation of the most recently observed
	// NetEye.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// CurrentVersion is the NetEye release whose install or upgrade has
	// completed. While it differs from spec.version the operator is installing
	// (when empty) or upgrading, and waits for the required
	// NetEyeProcedureGates.
	CurrentVersion string `json:"currentVersion,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=neteyes,shortName=ne
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:printcolumn:name="Current",type=string,JSONPath=`.status.currentVersion`,priority=1
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.metadata.namespace`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// NetEye is the Schema for the neteyes API.
// It declares which NetEye product version is being deployed and in which
// Kubernetes namespace, driving the selection of component images (e.g. Keycloak 27).
type NetEye struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NetEyeSpec   `json:"spec,omitempty"`
	Status NetEyeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NetEyeList contains a list of NetEye.
type NetEyeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetEye `json:"items"`
}
