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

// DefaultTenantInternalDatabaseInstances is the number of instances of the
// Internal database when spec.database.internal.instances is unset, and
// MaxTenantInternalDatabaseInstances is the most that the CRD admits.
const (
	DefaultTenantInternalDatabaseInstances int32 = 1
	MaxTenantInternalDatabaseInstances     int32 = 5
)

// DefaultTenantInternalDatabaseStorageSize is the size of the volume of the
// Internal database when spec.database.internal.storageSize is unset.
const DefaultTenantInternalDatabaseStorageSize = "10Gi"

// TenantInternalDatabaseSpec sets the PostgreSQL that the operator runs for a
// tenant: one instance, with one volume of the StorageClass that
// storageClassName names, or of the default one of the cluster. Each service that needs a database has a database and a role of its
// own on it, with a generated password.
type TenantInternalDatabaseSpec struct {
	// StorageSize is the size of the volume of the PostgreSQL. It can grow but
	// not shrink: the StorageClass must allow the expansion of volumes for the
	// growth to reach the volume. The default is 10Gi.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default="10Gi"
	StorageSize resource.Quantity `json:"storageSize,omitempty"`

	// Instances is the number of PostgreSQL instances of the database: one
	// primary and the others replicas that take over when the primary fails.
	// The default is 1, which has no failover: with a single instance the
	// database is down while its pod or its node is. The instances never share a
	// node (required pod anti-affinity, whatever the number, so that changing
	// the number does not restart the primary), so the cluster needs a node for
	// each instance, and a database that cannot get them is Degraded with a
	// message that says so. Every instance has a volume
	// of its own of storageSize on the same StorageClass, and with volumeGroup
	// the volume group must exist on every node that hosts an instance. The
	// value can grow or shrink after the creation: CloudNativePG adds a
	// replica, or removes one and keeps the primary. The maximum is 5 because
	// each instance costs a volume and a node, and a tenant database gains
	// nothing from more replicas than that.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=5
	// +kubebuilder:default=1
	Instances int32 `json:"instances,omitempty"`

	// StorageClassName is the StorageClass of the volume of the PostgreSQL.
	// With volumeGroup unset, an empty name is the default StorageClass of the
	// cluster, and a name is another StorageClass, which must exist: a name
	// that no StorageClass has makes the database Degraded, and the operator
	// uses the class as it is. With volumeGroup set, the operator creates the
	//  It cannot change once the database exists,
	// because the volume does not change its class.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=253
	StorageClassName string `json:"storageClassName,omitempty"`

	// VolumeGroup is the LVM volume group of the OpenEBS LVM driver. When it
	// is set the operator creates the StorageClass that storageClassName
	// names, or <tenant>-database when that is empty. The volume group must
	// exist on every node that hosts an instance of the database: with
	// instances above 1 the volume of an instance stays Pending on a node that
	// has no such group, and the database says so. The class has the provisioner
	// local.csi.openebs.io, the parameters storage=lvm, volgroup=<volumeGroup>
	// and fsType=xfs, the binding mode WaitForFirstConsumer, the reclaim policy
	// Delete and the expansion of volumes allowed. The StorageClass is a
	// resource of the cluster, so it has no owner and stays when the tenant
	// goes. The operator refuses to change a StorageClass of that name that it
	// did not create or that has other parameters. It cannot change once the
	// database exists.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=127
	VolumeGroup string `json:"volumeGroup,omitempty"`
}

// EffectiveStorageSize returns the size of the volume of the Internal
// database, applying the default for an unset size.
func (s *TenantInternalDatabaseSpec) EffectiveStorageSize() resource.Quantity {
	if s == nil || s.StorageSize.IsZero() {
		return resource.MustParse(DefaultTenantInternalDatabaseStorageSize)
	}
	return s.StorageSize
}

// TenantInternalDatabaseStorageClassSuffix ends the name of the StorageClass
// that the operator creates for a volume group when
// spec.database.internal.storageClassName is unset: <tenant>-database.
const TenantInternalDatabaseStorageClassSuffix = "-database"

// EffectiveInstances returns the number of instances of the Internal database,
// applying the default for an unset number.
func (s *TenantInternalDatabaseSpec) EffectiveInstances() int32 {
	if s == nil || s.Instances < 1 {
		return DefaultTenantInternalDatabaseInstances
	}
	return s.Instances
}

// EffectiveStorageClassName returns the StorageClass of the Internal database
// of the tenant with that name: the name in the spec; for a volume group
// without a name, <tenant>-database, a class of the tenant; else empty, for
// the default StorageClass of the cluster.
func (s *TenantInternalDatabaseSpec) EffectiveStorageClassName(tenant string) string {
	if s == nil {
		return ""
	}
	if s.StorageClassName == "" && s.VolumeGroup != "" {
		return tenant + TenantInternalDatabaseStorageClassSuffix
	}
	return s.StorageClassName
}

// EffectiveVolumeGroup returns the LVM volume group of the Internal database:
// empty when the operator does not create the StorageClass.
func (s *TenantInternalDatabaseSpec) EffectiveVolumeGroup() string {
	if s == nil {
		return ""
	}
	return s.VolumeGroup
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
