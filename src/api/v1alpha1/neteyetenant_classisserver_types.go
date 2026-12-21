// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package v1alpha1

const (
	// DefaultClassisServerDBName is the database of the Classis Server on the
	// PostgreSQL of the tenant.
	DefaultClassisServerDBName = "classis"
	// DefaultClassisServerBasePath is the path under which the proxy of the PCS
	// nodes publishes the Agent plane of the Classis Server, as it publishes
	// Keycloak under /auth.
	DefaultClassisServerBasePath = "/classis"
	// DefaultClassisServerLogLevel and DefaultClassisServerLogFormat are the
	// defaults of logLevel and logFormat. A test compares them with the CRD.
	DefaultClassisServerLogLevel  = "info"
	DefaultClassisServerLogFormat = "json"
)

// NetEyeClassisServerSpec holds the settings of the Classis Server of a
// tenant: one instance, with its records in the PostgreSQL of the tenant. The
// artifacts of the packages uploaded to it live in an emptyDir of its pod and
// are lost when the pod is replaced. The image is the one the operator ships
// for the NetEye version.
type NetEyeClassisServerSpec struct {
	// DBConnection is how the server connects to the PostgreSQL of the tenant.
	// On a database of type External, the database and the role must exist,
	// and usernameSecret and passwordSecret are required.
	// +kubebuilder:validation:Optional
	DBConnection *ClassisServerDBConnectionSpec `json:"dbConnection,omitempty"`

	// AdminUsersSecretName names a Secret whose basic-users key holds the file
	// of the operator plane users, with their Argon2id password hashes. When it
	// is empty the operator generates one administrator, `admin`: the Secret
	// `classis-server-admin` holds its `username` and `password`, and the Secret
	// `classis-server-admin-users` holds the hash the server reads. Both are
	// created once, never overwritten and never rotated, and they survive the
	// deletion of the tenant resource.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	AdminUsersSecretName string `json:"adminUsersSecretName,omitempty"`

	// BasePath is the path under which the proxy in front of the server
	// publishes its Agent plane, such as /classis. The operator renders it as
	// base_path in the configuration of the server, and the Gateway route of the
	// tenant matches the same value, so that the two cannot disagree. The proxy
	// forwards the path as it is, so the server always has one: the default is
	// /classis. It starts with a slash, has no empty segment, no `.` or `..`
	// segment and no trailing slash, and its segments hold only letters, digits,
	// `-`, `.`, `_` and `~`. It cannot change or be removed, the default
	// included, because the hosts that enrolled keep the base URL they were
	// given.
	// +kubebuilder:default="/classis"
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=253
	BasePath string `json:"basePath,omitempty"`

	// LogLevel is the RUST_LOG filter of the server.
	// +kubebuilder:default=info
	// +kubebuilder:validation:MaxLength=256
	LogLevel string `json:"logLevel,omitempty"`

	// LogFormat is the format of the server log: json for a log collector, text
	// for a person.
	// +kubebuilder:default=json
	// +kubebuilder:validation:Enum=json;text
	LogFormat string `json:"logFormat,omitempty"`

	// Network narrows the network policies of the server.
	// +kubebuilder:validation:Optional
	Network ClassisServerNetworkSpec `json:"network,omitempty"`
}

// ClassisServerDBConnectionSpec is how the Classis Server connects to the
// PostgreSQL of the tenant: the host, the port and the CA come from
// spec.database.
type ClassisServerDBConnectionSpec struct {
	// DBName is the database of the server.
	// +kubebuilder:default=classis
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

// ClassisServerNetworkSpec narrows the network policies of the server. The
// policies are native (networking.k8s.io/v1) and follow the rule of the other
// components: where a native policy cannot name the peer (the Kubernetes API,
// the nodes, a service outside the cluster), the rule is open to any peer on
// its ports.
type ClassisServerNetworkSpec struct {
	// AdminIngressCIDRs are the only sources of the operator plane (4321).
	// When empty, the plane is closed to every source: list the addresses of
	// the PCS proxy to open it.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=32
	AdminIngressCIDRs []string `json:"adminIngressCIDRs,omitempty"`
}

// EffectiveBasePath returns the path of the Agent plane of the Classis Server.
func (s *NetEyeClassisServerSpec) EffectiveBasePath() string {
	if s == nil || s.BasePath == "" {
		return DefaultClassisServerBasePath
	}
	return s.BasePath
}

// EffectiveDBName returns the database of the Classis Server.
func (s *NetEyeClassisServerSpec) EffectiveDBName() string {
	if s == nil || s.DBConnection == nil || s.DBConnection.DBName == "" {
		return DefaultClassisServerDBName
	}
	return s.DBConnection.DBName
}

// EffectiveClassisServer returns the settings of the Classis Server of the
// tenant, with the defaults of the CRD when spec.classisServer is unset, which
// a tenant with a database of type Internal may leave.
func (s *NetEyeTenantSpec) EffectiveClassisServer() *NetEyeClassisServerSpec {
	if s != nil && s.ClassisServer != nil {
		return s.ClassisServer
	}
	return &NetEyeClassisServerSpec{BasePath: DefaultClassisServerBasePath, LogLevel: DefaultClassisServerLogLevel, LogFormat: DefaultClassisServerLogFormat}
}
