// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package v1alpha1

import (
	"maps"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// TenantNamePrefix starts the name of every tenant. The namespace and the
	// NetEyeTenant of a tenant share one name: TenantNamePrefix followed by the
	// tenant id.
	TenantNamePrefix = "neteye-tenant-"

	// TenantNamePattern is the only accepted tenant name. The id has 8
	// lowercase letters and digits, without the characters that look alike
	// (0, o, 1, l, i). A fixed length keeps derived names short enough for the
	// 63 character limit of a DNS label, and it excludes the shared namespace,
	// which has the same prefix. The CRD upgrade check of OLM
	// (crdUpgradeSafety Strict) refuses any change of a CEL rule, so this
	// rule, like the rules of spec.displayName, cannot change in a later
	// release of this API version. The installer generates the id:
	// metadata.generateName cannot produce it, because the API server adds 5
	// characters.
	TenantNamePattern = `^neteye-tenant-[a-hjkmnp-z2-9]{8}$`

	// TenantLabel marks the namespace of a tenant. Its value is the name of the
	// tenant, which is also the name of the namespace. Scripts select the tenant
	// namespaces with this label rather than with the name prefix, because the
	// shared namespace starts with the same prefix. Only the operator sets it.
	TenantLabel = "neteye.cloud/tenant"

	// TenantDisplayNameAnnotation shows the display name of a tenant on its
	// namespace. Only the operator sets it. An annotation is used instead of a
	// label because the display name is free text, which a label value cannot
	// hold.
	TenantDisplayNameAnnotation = "neteye.cloud/tenant-display-name"
)

// NetEyeTenantSpec defines the desired state of a NetEye tenant. The rules
// that tie classisServer to database are checked by the validating webhook,
// not by CEL: OLM refuses a CRD upgrade that adds a validation rule to spec.
type NetEyeTenantSpec struct {
	// Version is the NetEye product version string of the tenant, e.g. "4.51".
	// The rules are the same as for the version of the NetEye resource: a new
	// tenant uses the version that this operator installs, and an existing
	// tenant can only keep it or upgrade to it from the previous version. A
	// tenant cannot use a newer version than the NetEye resource.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[0-9]+\.[0-9]+$`
	// +kubebuilder:example="4.51"
	Version string `json:"version"`

	// DisplayName is the name of the tenant that people see and use. It can
	// change, except while the tenant is at the previous version: then, as for
	// the NetEye resource, the tenant accepts no change until it upgrades.
	// Resources derived from the tenant use metadata.name, which never changes. It has at least one letter or digit, so a name made
	// only of blank characters is refused; the Hangul fillers, which are
	// letters that show nothing, do not count. The length counts characters,
	// not bytes. Only one tenant holds a display name: the webhook refuses a
	// name that another tenant uses, and when two writes pass the webhook at
	// the same time, the operator gives the name to one tenant and reports the
	// other one as Failed until it gets another display name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self == self.trim()",message="must not contain surrounding whitespace"
	// +kubebuilder:validation:XValidation:rule="!self.matches('[\\\\p{Cc}\\\\p{Cf}\\\\p{Zl}\\\\p{Zp}]')",message="must not contain control or format characters, or line or paragraph separators"
	// +kubebuilder:validation:XValidation:rule="self.matches('[^\\\\P{L}\\\\x{115F}\\\\x{1160}\\\\x{3164}\\\\x{FFA0}]|\\\\p{N}')",message="must contain at least one letter or digit"
	DisplayName string `json:"displayName"`

	// Gateway configures the Gateway of the tenant, in the namespace of the
	// tenant. Each field that is unset has its default. Set gateway.managed to
	// false to manage the Gateway of the tenant outside the operator.
	// +kubebuilder:validation:Optional
	Gateway *NetEyeTenantGatewaySpec `json:"gateway,omitempty"`

	// CABundle selects the optional ConfigMap with extra PEM CA certificates
	// that the components of the tenant trust in addition to their built-in
	// roots. The ConfigMap lives in the namespace of the tenant and may be
	// absent. The default is neteye-ca-bundle/ca-bundle.pem.
	// +kubebuilder:validation:Optional
	CABundle *NetEyeConfigMapKeySelector `json:"caBundle,omitempty"`

	// UseProcedureGates makes the operator wait for and create
	// NetEyeProcedureGates in the namespace of the tenant during its installs
	// and upgrades. Disable it where no NetEye Ansible procedure runs and an
	// administrator performs those steps.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=true
	UseProcedureGates *bool `json:"useProcedureGates,omitempty"`

	// Alyvix enables the Alyvix feature module for the tenant. The images
	// come from the release data of the NetEye resource.
	// +kubebuilder:validation:Optional
	Alyvix *NetEyeAlyvixSpec `json:"alyvix,omitempty"`

	// Database is the PostgreSQL of the tenant, shared by the services of the
	// tenant that need one: each service has a database and a role of its own
	// on it. The default is a database of type Internal, which the operator
	// runs in the namespace of the tenant. The type can change only from
	// Internal to External, and the operator does not move the records: that
	// is a migration, not an edit.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default={}
	Database *TenantDatabaseSpec `json:"database,omitempty"`

	// ClassisServer holds the settings of the Classis Server of the tenant. It
	// does not turn the server on: the operator always runs it, on the
	// database of the tenant. On a database of type External this field is
	// required, for the credentials of the server. On a database of type
	// Internal it is optional, and dbConnection must not name credentials: the
	// operator creates the role of the server and its password.
	// +kubebuilder:validation:Optional
	ClassisServer *NetEyeClassisServerSpec `json:"classisServer,omitempty"`

	// VulnerabilityManagement enables the vulnerability management feature
	// module for the tenant. The service stores the current findings of the
	// vulnerability scanners, separated by space, and serves them to GLPI and
	// other consumers. It is disabled unless enabled is true. The image comes
	// from the release data of the NetEye resource.
	// +kubebuilder:validation:Optional
	VulnerabilityManagement *NetEyeVulnerabilityManagementSpec `json:"vulnerabilityManagement,omitempty"`
}

const (
	DefaultVulnerabilityManagementReplicas              int32 = 1
	DefaultVulnerabilityManagementDBName                      = "vulnerability_management"
	DefaultVulnerabilityManagementDeletionRetentionDays int32 = 30
)

// NetEyeVulnerabilityManagementSpec configures the vulnerability management
// feature module of a tenant. While it is enabled, the tenant runs the service
// in its namespace, exposed by the Gateway of the tenant on the hostname
// vulnerability-management.tenant-<tenant>.neteyelocal. The operator creates no
// Keycloak client for it: neteye satellite config create and the setup of the
// asset module of the tenant create the clients that call it.
type NetEyeVulnerabilityManagementSpec struct {
	// Enabled enables the module for the tenant. Disabling it removes what the
	// operator created for it and leaves the Secrets that people provided. On
	// a database of type Internal the operator also leaves the database and
	// the role of the module, with their records.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// Replicas is the number of service replicas to deploy.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	Replicas int32 `json:"replicas,omitempty"`

	// DBConnection is how the service connects to the PostgreSQL of the tenant:
	// the host, the port and the CA come from spec.database, which the module
	// needs. On a database of type External the database and its role must
	// exist, the operator creates nothing on the PostgreSQL, and
	// usernameSecret and passwordSecret are required. The role must not be a
	// superuser, because row-level security does not apply to superusers, and
	// it must be able to create tables in the database, because the service
	// migrates its schema. On a database of type Internal the operator creates
	// the database and the role, which owns it, and the two Secrets must not
	// be set.
	// +kubebuilder:validation:Optional
	DBConnection *VulnerabilityManagementDBConnectionSpec `json:"dbConnection,omitempty"`

	// DeletionRetentionDays is how long the markers of resolved findings are
	// kept, so that readers that import incrementally can remove them.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3650
	// +kubebuilder:default=30
	DeletionRetentionDays int32 `json:"deletionRetentionDays,omitempty"`
}

// VulnerabilityManagementEnabled reports whether the vulnerability management
// feature module is enabled for the tenant.
func (s *NetEyeTenantSpec) VulnerabilityManagementEnabled() bool {
	return s != nil && s.VulnerabilityManagement != nil && s.VulnerabilityManagement.Enabled
}

// EffectiveReplicas returns the replica count, applying the default for
// objects that bypassed admission defaulting.
func (s *NetEyeVulnerabilityManagementSpec) EffectiveReplicas() int32 {
	if s == nil || s.Replicas == 0 {
		return DefaultVulnerabilityManagementReplicas
	}
	return s.Replicas
}

// VulnerabilityManagementDBConnectionSpec is how the vulnerability management
// service connects to the PostgreSQL of the tenant. The credentials are in
// Secrets of the tenant namespace, so no password is ever in the resource.
type VulnerabilityManagementDBConnectionSpec struct {
	// DBName is the database of the service.
	// +kubebuilder:default=vulnerability_management
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z_][a-z0-9_]*$`
	DBName string `json:"dbName,omitempty"`

	// UsernameSecret references the Secret key that holds the user name.
	// +kubebuilder:validation:Optional
	UsernameSecret *NetEyeSecretKeySelector `json:"usernameSecret,omitempty"`

	// PasswordSecret references the Secret key that holds the password.
	// +kubebuilder:validation:Optional
	PasswordSecret *NetEyeSecretKeySelector `json:"passwordSecret,omitempty"`
}

// EffectiveDBName returns the database of the service, applying the default
// for objects that bypassed admission defaulting.
func (s *NetEyeVulnerabilityManagementSpec) EffectiveDBName() string {
	if s == nil || s.DBConnection == nil || s.DBConnection.DBName == "" {
		return DefaultVulnerabilityManagementDBName
	}
	return s.DBConnection.DBName
}

// DBCredentials returns the Secret keys of the user name and the password. A
// key that is not set is empty: the webhook refuses an enabled module without
// them.
func (s *NetEyeVulnerabilityManagementSpec) DBCredentials() (username, password NetEyeSecretKeySelector) {
	if s == nil || s.DBConnection == nil {
		return NetEyeSecretKeySelector{}, NetEyeSecretKeySelector{}
	}
	if s.DBConnection.UsernameSecret != nil {
		username = *s.DBConnection.UsernameSecret
	}
	if s.DBConnection.PasswordSecret != nil {
		password = *s.DBConnection.PasswordSecret
	}
	return username, password
}

// EffectiveDeletionRetentionDays returns how long deletion markers are kept,
// applying the default for objects that bypassed admission defaulting.
func (s *NetEyeVulnerabilityManagementSpec) EffectiveDeletionRetentionDays() int32 {
	if s == nil || s.DeletionRetentionDays == 0 {
		return DefaultVulnerabilityManagementDeletionRetentionDays
	}
	return s.DeletionRetentionDays
}

// DefaultTenantGatewayName is the name of the Gateway of a tenant when
// spec.gateway.name is unset.
const DefaultTenantGatewayName = "neteye"

// NetEyeTenantGatewaySpec configures the Gateway API Gateway of a tenant. It
// has the fields of the Gateway of the NetEye resource. The certificates of
// its listeners are signed with the CA of the tenant, which
// spec.internalCertificateIssuerRef of the NetEye resource signs.
type NetEyeTenantGatewaySpec struct {
	// Managed makes the operator create the Gateway of the tenant, its CA, and
	// the routes of the services of the tenant. Disable it where the Gateway of
	// the tenant is managed outside the operator; the operator then deletes the
	// ones it created. The operator creates them only while it also manages the
	// Gateway of the NetEye resource.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=true
	Managed *bool `json:"managed,omitempty"`

	// Name is the Gateway name in the namespace of the tenant. The operator
	// creates the Gateway, and deletes the Gateway that it created with another
	// name. The Gateway with the new name gets a new address from the load
	// balancer pool, unless its annotations ask for one, so the clients must
	// resolve the hostnames of the tenant again. An existing Gateway that this
	// tenant does not control is rejected and is not changed. The default is
	// neteye.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:example="neteye"
	Name string `json:"name,omitempty"`

	// ClassName is the GatewayClass used when the operator creates or reconciles
	// the Gateway. The default is spec.gateway.className of the NetEye
	// resource.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:example="cilium"
	ClassName string `json:"className,omitempty"`

	// Annotations are written to spec.infrastructure.annotations on the
	// Gateway. Use this for implementation-specific settings such as Cilium LB
	// IPAM. The Gateway of the tenant does not take the annotations of the
	// Gateway of the NetEye resource, which can ask for the address of that
	// Gateway. The webhook refuses an address in lbipam.cilium.io/ips that the
	// annotations of the Gateway of the NetEye resource or of another tenant
	// already ask for.
	// +kubebuilder:validation:Optional
	// +kubebuilder:example={"lbipam.cilium.io/ips":"192.0.2.11"}
	Annotations map[string]string `json:"annotations,omitempty"`
}

// EffectiveManaged reports whether the tenant asks the operator to manage its
// Gateway, defaulting to true for an unset spec.gateway or for objects that
// bypassed admission defaulting. The operator also requires the Gateway of the
// NetEye resource to be managed.
func (s *NetEyeTenantGatewaySpec) EffectiveManaged() bool {
	return s == nil || s.Managed == nil || *s.Managed
}

// EffectiveName returns the name of the Gateway of the tenant, applying the
// default for an unset name.
func (s *NetEyeTenantGatewaySpec) EffectiveName() string {
	if s == nil || s.Name == "" {
		return DefaultTenantGatewayName
	}
	return s.Name
}

// EffectiveClassName returns the GatewayClass of the Gateway of the tenant:
// its className, or sharedClassName, the class of the Gateway of the NetEye
// resource, when unset.
func (s *NetEyeTenantGatewaySpec) EffectiveClassName(sharedClassName string) string {
	if s == nil || s.ClassName == "" {
		return sharedClassName
	}
	return s.ClassName
}

// EffectiveAnnotations returns a copy of the annotations of the Gateway of
// the tenant.
func (s *NetEyeTenantGatewaySpec) EffectiveAnnotations() map[string]string {
	if s == nil {
		return nil
	}
	return maps.Clone(s.Annotations)
}

// NetEyeAlyvixSpec configures the Alyvix feature module of a tenant. While it
// is enabled, the tenant runs the RDP access to the Alyvix sessions: an Apache
// Guacamole web application and proxy daemon (guacd) in the tenant namespace,
// which the Gateway of the tenant exposes on the hostname of the tenant. The Guacamole
// JSON authentication key of the tenant is generated once, in a Secret of the
// tenant namespace.
type NetEyeAlyvixSpec struct {
	// Enabled enables the Alyvix feature module for the tenant.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`

	// RDP configures the RDP access to the Alyvix sessions.
	// +kubebuilder:validation:Optional
	RDP *NetEyeAlyvixRDPSpec `json:"rdp,omitempty"`
}

// NetEyeAlyvixRDPSpec configures the RDP access to the Alyvix sessions of a
// tenant.
type NetEyeAlyvixRDPSpec struct {
	// Ports lists the TCP ports of the RDP service on the Alyvix nodes. The
	// proxy daemon may open connections to these ports on any address. The
	// default is 3389.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	// +listType=set
	Ports []int32 `json:"ports,omitempty"`
}

// DefaultAlyvixRDPPort is the TCP port of the RDP service on the Alyvix nodes
// when spec.alyvix.rdp.ports is unset.
const DefaultAlyvixRDPPort int32 = 3389

// AlyvixEnabled reports whether the Alyvix feature module is enabled for the
// tenant.
func (s *NetEyeTenantSpec) AlyvixEnabled() bool {
	return s != nil && s.Alyvix != nil && s.Alyvix.Enabled
}

// EffectiveRDPPorts returns the RDP ports, applying the default for an unset
// list.
func (s *NetEyeAlyvixSpec) EffectiveRDPPorts() []int32 {
	if s == nil || s.RDP == nil || len(s.RDP.Ports) == 0 {
		return []int32{DefaultAlyvixRDPPort}
	}
	return append([]int32(nil), s.RDP.Ports...)
}

// EffectiveUseProcedureGates reports whether procedure gates are honored,
// defaulting to true for objects that bypassed admission defaulting.
func (s *NetEyeTenantSpec) EffectiveUseProcedureGates() bool {
	return s == nil || s.UseProcedureGates == nil || *s.UseProcedureGates
}

// EffectiveInternalDatabase returns the settings of the Internal database,
// applying the defaults for an unset spec.database.internal.
func (s *NetEyeTenantSpec) EffectiveInternalDatabase() *TenantInternalDatabaseSpec {
	if s == nil || s.Database == nil || s.Database.Internal == nil {
		return &TenantInternalDatabaseSpec{}
	}
	return s.Database.Internal
}

// EffectiveDatabaseType returns the type of the database of the tenant,
// applying the default for objects that bypassed admission defaulting.
func (s *NetEyeTenantSpec) EffectiveDatabaseType() TenantDatabaseType {
	if s == nil || s.Database == nil || s.Database.Type == "" {
		return DefaultTenantDatabaseType
	}
	return s.Database.Type
}

// EffectiveCABundle returns the CA bundle ConfigMap selector, applying the
// defaults for objects that bypassed admission defaulting.
func (s *NetEyeTenantSpec) EffectiveCABundle() NetEyeConfigMapKeySelector {
	if s == nil {
		return effectiveCABundle(nil)
	}
	return effectiveCABundle(s.CABundle)
}

// NetEyeTenantStatus defines the observed state of a NetEye tenant. It has the
// same fields as the status of the NetEye resource. Its services are the
// components of the tenant that serve something: the Gateway and the RDP
// access. The namespace of the tenant has no entry; status.message names it
// when it is not ready.
type NetEyeTenantStatus struct {
	// Phase is the aggregate lifecycle state of the tenant.
	Phase NetEyePhase `json:"phase,omitempty"`

	// Message is a human-readable aggregate status message.
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the generation of the most recently observed
	// NetEyeTenant.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// CurrentVersion is the NetEye release whose install or upgrade of the
	// tenant has completed. While it differs from spec.version the operator is
	// installing (when empty) or upgrading the tenant, and waits for the
	// required NetEyeProcedureGates. The NetEye resource can upgrade only when
	// every tenant has completed its version.
	CurrentVersion string `json:"currentVersion,omitempty"`

	// ServicesStatus reports observed state for the Gateway, the RDP access, the
	// database and the vulnerability management of the tenant, in the same form as the services of the NetEye resource.
	// A reconciliation that stops before it reaches them reports them as
	// Unknown.
	ServicesStatus NetEyeTenantServicesStatus `json:"servicesStatus,omitempty"`
}

// NetEyeTenantServicesStatus groups the observed state of the Gateway and the
// RDP access of a tenant.
type NetEyeTenantServicesStatus struct {
	// Gateway reports the observed state of the Gateway of the tenant. It is
	// Disabled once the Gateway is managed outside the operator, by
	// spec.gateway.managed of the tenant or of the NetEye resource, and the
	// operator has removed the Gateway that it created. While the removal
	// fails, it is Failed.
	Gateway *NetEyeServiceStatus `json:"gateway,omitempty"`

	// Alyvix reports the observed state of the RDP access to the Alyvix
	// sessions. It is Disabled once the tenant does not enable the Alyvix
	// feature module and the operator has removed the RDP access. While the
	// removal fails, it is Failed.
	Alyvix *NetEyeAlyvixStatus `json:"alyvix,omitempty"`

	// Database reports the observed state of the Internal database: its
	// CloudNativePG Cluster, and the databases and the roles of the services.
	// It is Failed while CloudNativePG is not installed in the cluster. It is
	// Disabled while the database of the tenant is of type External.
	Database *NetEyeServiceStatus `json:"database,omitempty"`

	// VulnerabilityManagement reports the observed state of the vulnerability
	// management service: its Deployment, and its route on the Gateway of the
	// tenant. It is Disabled while the tenant does not enable the module and
	// the operator has removed the service, and Failed while the removal fails
	// or a Secret that the module needs is missing. resolvedImage is the image
	// of the service while the module is enabled.
	VulnerabilityManagement *NetEyeServiceStatus `json:"vulnerabilityManagement,omitempty"`
}

// NetEyeAlyvixStatus reports observed state for the RDP access to the Alyvix
// sessions of a tenant.
type NetEyeAlyvixStatus struct {
	// Status is the observed state of the RDP access.
	Status ServiceState `json:"status,omitempty"`

	// Guacamole reports the observed state of the Guacamole web application:
	// its Deployment as the reconciliation reads it. It is not ready while the
	// cache of the operator still shows the Deployment as it was before the
	// operator wrote it. It is set by every reconciliation that reaches the
	// workloads of the RDP access, also by one that stops before it applies
	// the Deployment. It is absent while the RDP access is disabled, and while
	// the reconciliation stops earlier: the NetEye resource is missing or
	// cannot be read, its version is not supported, or the tenant waits for
	// the procedure gates of the RDP access.
	Guacamole *NetEyeServiceStatus `json:"guacamole,omitempty"`

	// Guacd reports the observed state of guacd, which connects to the RDP
	// server of the Alyvix node. It is set like guacamole.
	Guacd *NetEyeServiceStatus `json:"guacd,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=neteyetenants,shortName=netenant
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^neteye-tenant-[a-hjkmnp-z2-9]{8}$')",message="metadata.name must be neteye-tenant- followed by an id of 8 characters from abcdefghjkmnpqrstuvwxyz23456789",reason=FieldValueInvalid
// +kubebuilder:printcolumn:name="Display Name",type=string,JSONPath=`.spec.displayName`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:printcolumn:name="Database",type=string,JSONPath=`.spec.database.type`
// +kubebuilder:printcolumn:name="Current",type=string,JSONPath=`.status.currentVersion`,priority=1
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// NetEyeTenant is the Schema for the neteyetenants API. It represents one
// NetEye tenant and its dedicated resources. It lives in the namespace of the
// tenant and has the same name as that namespace.
type NetEyeTenant struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   NetEyeTenantSpec   `json:"spec"`
	Status NetEyeTenantStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NetEyeTenantList contains a list of NetEyeTenant.
type NetEyeTenantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetEyeTenant `json:"items"`
}
