// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package v1alpha1

import "k8s.io/apimachinery/pkg/api/resource"

// TenantDatabaseType says who runs the database of a tenant.
// +kubebuilder:validation:Enum=Internal;External
type TenantDatabaseType string

const (
	// TenantDatabaseInternal is a PostgreSQL in the cluster that the operator
	// runs for the tenant, with CloudNativePG, in the namespace of the tenant.
	TenantDatabaseInternal TenantDatabaseType = "Internal"

	// TenantDatabaseExternal is a PostgreSQL that the operator does not run,
	// for example a managed PostgreSQL of a cloud provider.
	TenantDatabaseExternal TenantDatabaseType = "External"
)

// DefaultTenantDatabaseType is the type of the database of a tenant when
// spec.database.type is unset.
const DefaultTenantDatabaseType = TenantDatabaseInternal

// DefaultTenantExternalDatabasePort is the port of an external database when
// spec.database.external.port is unset.
const DefaultTenantExternalDatabasePort int32 = 5432

// TenantDatabaseSpec is the PostgreSQL of a tenant: the member named by type
// describes it.
type TenantDatabaseSpec struct {
	// Type says who runs the database: Internal, the default, for a
	// PostgreSQL in the cluster that the operator runs with CloudNativePG, or
	// External for a PostgreSQL that someone else runs, described by external.
	// The type changes only from Internal to External: the operator then stops
	// managing the Internal database and leaves it, with its records, where it
	// is.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=Internal
	Type TenantDatabaseType `json:"type,omitempty"`

	// Internal sets the PostgreSQL of type Internal. It is optional: its fields
	// have their defaults while it is unset. It must not be set when type is
	// External.
	// +kubebuilder:validation:Optional
	Internal *TenantInternalDatabaseSpec `json:"internal,omitempty"`

	// External is the PostgreSQL of type External.
	// +kubebuilder:validation:Optional
	External *TenantExternalDatabaseSpec `json:"external,omitempty"`
}

// DefaultTenantInternalDatabaseStorageSize is the size of the volume of the
// Internal database when spec.database.internal.storageSize is unset.
const DefaultTenantInternalDatabaseStorageSize = "10Gi"

// TenantInternalDatabaseSpec sets the PostgreSQL that the operator runs for a
// tenant: one instance, with one volume of the default StorageClass of the
// cluster. Each service that needs a database has a database and a role of its
// own on it, with a generated password.
type TenantInternalDatabaseSpec struct {
	// StorageSize is the size of the volume of the PostgreSQL. It uses the
	// default StorageClass of the cluster, and it can grow but not shrink:
	// the StorageClass must allow the expansion of volumes for the growth to
	// reach the volume. The default is 10Gi.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default="10Gi"
	StorageSize resource.Quantity `json:"storageSize,omitempty"`
}

// EffectiveStorageSize returns the size of the volume of the Internal
// database, applying the default for an unset size.
func (s *TenantInternalDatabaseSpec) EffectiveStorageSize() resource.Quantity {
	if s == nil || s.StorageSize.IsZero() {
		return resource.MustParse(DefaultTenantInternalDatabaseStorageSize)
	}
	return s.StorageSize
}

// TenantExternalDatabaseSpec is where an external PostgreSQL lives. The
// services connect with TLS and verify the certificate of the server with the
// CA of caSecret. The operator creates nothing on it: the databases and the
// roles of the services must exist.
type TenantExternalDatabaseSpec struct {
	// Host is the DNS name, in lowercase, or the IP address of the PostgreSQL,
	// without a scheme or a port.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Host string `json:"host"`

	// Port is the port of the PostgreSQL. The default is 5432.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// CASecret selects the key of a Secret of the tenant namespace that holds
	// the PEM of the CA that signs the certificate of the PostgreSQL.
	// +kubebuilder:validation:Required
	CASecret NetEyeSecretKeySelector `json:"caSecret"`
}

// EffectivePort returns the port of an external database, applying the
// default for an unset port.
func (s *TenantExternalDatabaseSpec) EffectivePort() int32 {
	if s == nil || s.Port == 0 {
		return DefaultTenantExternalDatabasePort
	}
	return s.Port
}
