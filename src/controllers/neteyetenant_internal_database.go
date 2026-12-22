// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/resources"
)

const (
	// tenantDatabaseComponentID is the Internal database of the tenant: the
	// CloudNativePG Cluster, and the databases and the roles of the services.
	tenantDatabaseComponentID componentID = "database"

	// internalDatabaseClusterName names the CloudNativePG Cluster of a tenant,
	// in the namespace of the tenant.
	internalDatabaseClusterName = "neteye-database"
	// internalDatabaseServiceName is the Service of the primary: CloudNativePG
	// names it after the Cluster, with the suffix -rw.
	internalDatabaseServiceName = internalDatabaseClusterName + "-rw"
	// internalDatabaseCASecretName is the Secret with the CA that signs the
	// certificate of the server: CloudNativePG names it after the Cluster, with
	// the suffix -ca.
	internalDatabaseCASecretName = internalDatabaseClusterName + "-ca"
	// internalDatabasePort is the port of the Service of the primary.
	internalDatabasePort int32 = 5432
	// internalDatabaseCAKey is the key of the CA in the Secret that
	// CloudNativePG generates.
	internalDatabaseCAKey = "ca.crt"

	internalDatabaseUsernameKey = "username"
	internalDatabasePasswordKey = "password"
	// internalDatabasePasswordLength is the length of the generated password.
	internalDatabasePasswordLength = 32

	// internalDatabaseClusterLabel is the label that CloudNativePG puts on the
	// pods of a Cluster.
	internalDatabaseClusterLabel = "cnpg.io/cluster"
	// internalDatabaseReloadLabel makes CloudNativePG read a Secret again when
	// it changes, so that a password that someone replaces reaches the role.
	internalDatabaseReloadLabel = "cnpg.io/reload"
	// cnpgOperatorNamespace is where the installer puts CloudNativePG: it is a
	// contract with neteye-setup. The operator of CloudNativePG, in this
	// namespace, calls the instance manager of every pod.
	cnpgOperatorNamespace = "cnpg-system"
	// internalDatabaseStatusPort is the port of the instance manager.
	internalDatabaseStatusPort int64 = 8000

	// internalDatabaseManagedLabel marks what the operator made on the Internal
	// database, so that it never takes over a Cluster of someone else.
	internalDatabaseManagedLabel = "app.kubernetes.io/managed-by"
	internalDatabaseManagedValue = "neteye-operator"

	// internalDatabaseTenantLabel names the tenant that created a StorageClass.
	// The class is not owned by it and is shared by every tenant that names it.
	internalDatabaseTenantLabel = "neteye.cloud/tenant"

	databaseDisabledReason = "ExternalDatabase"

	// The StorageClass that the operator creates for a volume group of the
	// OpenEBS LVM driver.
	openEBSLVMProvisioner = "local.csi.openebs.io"
	openEBSLVMFSType      = "xfs"
	// defaultStorageClassAnnotation marks the default StorageClass of the
	// cluster.
	defaultStorageClassAnnotation = "storageclass.kubernetes.io/is-default-class"
	// selectedNodeAnnotation is the node that the scheduler chose for the volume
	// of a pod, which a volume of a class that waits for its first consumer
	// carries from then on.
	selectedNodeAnnotation = "volume.kubernetes.io/selected-node"
)

var (
	cnpgClusterGVK  = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}
	cnpgDatabaseGVK = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Database"}
)

// internalDatabaseService is a service of the tenant that has a database and a
// role of its own on the Internal database.
type internalDatabaseService struct {
	// Name is the name of the service, which names the Secret of its role.
	Name string
	// Database is the database of the service, and the name of its role too.
	Database string
}

// SecretName is the Secret with the credentials of the role of the service. It
// has the type kubernetes.io/basic-auth, which the managed roles of
// CloudNativePG read as they are.
func (s internalDatabaseService) SecretName() string { return s.Name + "-db" }

// ObjectName is the name of the Database resource of the service: the name of
// the database with its underscores turned into dashes. A database name that
// ends with an underscore would end with a dash, which a Kubernetes name does
// not allow, so it gets the suffix -0. No database name has a dash, so two
// names never give the same object name.
func (s internalDatabaseService) ObjectName() string {
	name := strings.ReplaceAll(s.Database, "_", "-")
	if strings.HasSuffix(name, "-") {
		name += "0"
	}
	return internalDatabaseClusterName + "-" + name
}

// internalDatabaseServices lists the services of the tenant that use its
// database: the Classis Server, always, and vulnerability management while the
// tenant enables it. The order is fixed, so that the Cluster does not change
// from a pass to the next.
func internalDatabaseServices(tenant *neteye.NetEyeTenant) []internalDatabaseService {
	services := []internalDatabaseService{{Name: classisServerName, Database: tenant.Spec.EffectiveClassisServer().EffectiveDBName()}}
	if tenant.Spec.VulnerabilityManagementEnabled() {
		services = append(services, internalDatabaseService{Name: "vulnerability-management", Database: tenant.Spec.VulnerabilityManagement.EffectiveDBName()})
	}
	return services
}

// duplicateInternalDatabaseName tells which two services have the same database
// name, or returns an empty string. The webhook refuses a name that an update
// sets twice, but a tenant stored before the services had databases of their
// own can have it, and two services cannot share one database and one role.
func duplicateInternalDatabaseName(services []internalDatabaseService) string {
	for i, service := range services {
		for _, other := range services[:i] {
			if other.Database == service.Database {
				return fmt.Sprintf("the services %s and %s have the same database name %q: each service needs a database and a role of its own, so change dbName of one of them", other.Name, service.Name, service.Database)
			}
		}
	}
	return ""
}

// internalDatabaseCredentials are the Secret keys of the user name and of the
// password of the role of a service on the Internal database.
func internalDatabaseCredentials(service internalDatabaseService) (username, password neteye.NetEyeSecretKeySelector) {
	return neteye.NetEyeSecretKeySelector{Name: service.SecretName(), Key: internalDatabaseUsernameKey},
		neteye.NetEyeSecretKeySelector{Name: service.SecretName(), Key: internalDatabasePasswordKey}
}

// internalDatabaseEndpoint is where the services of the tenant reach the
// Service of the primary of the Cluster, and the CA that CloudNativePG made for
// it. The certificate of the server names the Service with its namespace.
func internalDatabaseEndpoint(tenant *neteye.NetEyeTenant) tenantDatabaseEndpoint {
	return tenantDatabaseEndpoint{
		Host:     fmt.Sprintf("%s.%s.svc", internalDatabaseServiceName, tenant.Namespace),
		Port:     internalDatabasePort,
		CASecret: neteye.NetEyeSecretKeySelector{Name: internalDatabaseCASecretName, Key: internalDatabaseCAKey},
	}
}

// internalDatabaseRuns reports whether the operator runs the database of the
// tenant.
func internalDatabaseRuns(tenant *neteye.NetEyeTenant) bool {
	return tenant.Spec.EffectiveDatabaseType() == neteye.TenantDatabaseInternal
}

// cnpgNotInstalled reports whether err says that the cluster has no
// CloudNativePG API: its CRDs are not installed.
func cnpgNotInstalled(err error) bool {
	return meta.IsNoMatchError(err) || discovery.IsGroupDiscoveryFailedError(err)
}

// cnpgInstalled reports whether the API server serves the Cluster and the
// Database of CloudNativePG, which the manager must know before it watches
// them.
func cnpgInstalled(mgr ctrl.Manager) bool {
	for _, gvk := range []schema.GroupVersionKind{cnpgClusterGVK, cnpgDatabaseGVK} {
		if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
			return false
		}
	}
	return true
}

// internalDatabaseHBA admits each service to its own database over TLS with its
// password, and refuses every other connection over the network. CloudNativePG
// puts the rules after its fixed ones (the local access, and the replication of
// the instances) and before its own catch-all, which the last rule makes
// unreachable. Without them every role can reach every database of the
// Cluster.
func internalDatabaseHBA(services []internalDatabaseService) []any {
	rules := make([]any, 0, len(services)+1)
	for _, service := range services {
		rules = append(rules, fmt.Sprintf("hostssl %q %q all scram-sha-256", service.Database, service.Database))
	}
	return append(rules, "host all all all reject")
}

func internalDatabaseRoles(services []internalDatabaseService) []any {
	roles := make([]any, 0, len(services))
	for _, service := range services {
		roles = append(roles, map[string]any{
			"name":           service.Database,
			"comment":        "Role of the " + service.Name + " service of the tenant, created by the NetEye operator",
			"ensure":         "present",
			"login":          true,
			"passwordSecret": map[string]any{"name": service.SecretName()},
		})
	}
	return roles
}

// internalDatabaseClusterSpec is the part of the spec of the Cluster that the
// operator owns: the instances and their anti-affinity, a volume of the StorageClass of the spec (the
// default one of the cluster when it names none), the image
// of PostgreSQL, the pg_hba rules and a managed role for each service. The rest
// of the spec is what CloudNativePG defaulted. The image is empty on a NetEye
// line that does not ship one, and then CloudNativePG uses its own.
func internalDatabaseClusterSpec(tenant *neteye.NetEyeTenant, image string, services []internalDatabaseService) map[string]any {
	internal := tenant.Spec.EffectiveInternalDatabase()
	size := internal.EffectiveStorageSize()
	storage := map[string]any{"size": size.String()}
	if class := internal.EffectiveStorageClassName(tenant.Name); class != "" {
		storage["storageClass"] = class
	}
	instances := internal.EffectiveInstances()
	// The anti-affinity is required whatever the number of instances. A single
	// instance has no other of its Cluster to share a node with, so the setting
	// changes nothing for it, and keeping it the same means that changing the
	// number of instances does not change the pod template: CloudNativePG
	// compares the affinity of the pods, and a different one makes it restart
	// every pod, the primary included, in a rolling update.
	const antiAffinity = "required"
	spec := map[string]any{
		"instances":             int64(instances),
		"affinity":              map[string]any{"podAntiAffinityType": antiAffinity},
		"enableSuperuserAccess": false,
		"storage":               storage,
		"postgresql":            map[string]any{"pg_hba": internalDatabaseHBA(services)},
		"managed":               map[string]any{"roles": internalDatabaseRoles(services)},
	}
	if image != "" {
		spec["imageName"] = image
	}
	return spec
}

// internalDatabaseObjectSpec is the spec of the Database that makes
// CloudNativePG create the database of a service, owned by the role of the
// service. The database stays when the resource goes (the reclaim policy is
// retain).
func internalDatabaseObjectSpec(service internalDatabaseService) map[string]any {
	return map[string]any{
		"cluster":               map[string]any{"name": internalDatabaseClusterName},
		"name":                  service.Database,
		"owner":                 service.Database,
		"ensure":                "present",
		"databaseReclaimPolicy": "retain",
	}
}

// internalDatabaseNetworkPolicySpec opens, over the default deny of the tenant,
// what the pod of the PostgreSQL needs. Ingress: the port of PostgreSQL to the
// pods of the namespace, which are the services of the tenant, and the ports of
// PostgreSQL and of the instance manager to the namespace of CloudNativePG,
// whose operator reads the state of the instance. Egress: DNS, the port of
// PostgreSQL to the other instances of the Cluster, which the replicas use to
// follow the primary, and the
// Kubernetes API, which the instance manager calls and which a native policy
// cannot name, so the rule is open to any destination on its ports, as in the
// other policies of the tenant.
func internalDatabaseNetworkPolicySpec() map[string]any {
	return map[string]any{
		"podSelector": podSelector(map[string]string{internalDatabaseClusterLabel: internalDatabaseClusterName}),
		"policyTypes": []any{"Ingress", "Egress"},
		"ingress": []any{
			map[string]any{
				"from":  []any{map[string]any{"podSelector": map[string]any{}}},
				"ports": resources.NetworkPolicyPorts("TCP", int64(internalDatabasePort)),
			},
			map[string]any{
				"from":  []any{map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": cnpgOperatorNamespace}}}},
				"ports": resources.NetworkPolicyPorts("TCP", int64(internalDatabasePort), internalDatabaseStatusPort),
			},
		},
		"egress": []any{
			resources.DNSEgressRule(),
			anyPeerPorts(resources.NetworkPolicyPorts("TCP", 443, 6443)),
			// A replica streams from the primary, and rewinds from it: the
			// instances of the Cluster reach each other on the port of
			// PostgreSQL. The ingress rule of the namespace admits the other end.
			map[string]any{
				"to":    []any{map[string]any{"podSelector": podSelector(map[string]string{internalDatabaseClusterLabel: internalDatabaseClusterName})}},
				"ports": resources.NetworkPolicyPorts("TCP", int64(internalDatabasePort)),
			},
		},
	}
}

// databaseComponents returns the lifecycle node and the operation of the
// database. Every tenant has them, so that the services need no new node when
// the type of the database changes. The database waits for the namespace only
// while it runs.
func (r *NetEyeTenantReconciler) databaseComponents(ctx context.Context, tenant *neteye.NetEyeTenant) (lifecycleNode, componentOperation) {
	node := lifecycleNode{ID: tenantDatabaseComponentID}
	if internalDatabaseRuns(tenant) {
		node.Dependencies = []componentID{tenantNamespaceComponentID}
	}
	return node, func() (componentResult, error) { return r.reconcileInternalDatabase(ctx, tenant) }
}

// reconcileInternalDatabase keeps the Cluster, the databases, the roles and
// their Secrets, and reports whether the database is ready for the services.
// On a database of type External it does nothing, and leaves what it created
// while the type was Internal: the records are the property of the tenant.
//
// The Cluster and the Databases have no owner reference to the tenant, and the
// Secrets of the roles have none either, so that the records survive the
// deletion of the tenant resource: CloudNativePG gives the owner reference of
// the Cluster to its volumes, so a Cluster that the garbage collector deletes
// takes them with it. They stay in the namespace, which is kept too, and a
// tenant that is created again with the same name takes them over.
func (r *NetEyeTenantReconciler) reconcileInternalDatabase(ctx context.Context, tenant *neteye.NetEyeTenant) (componentResult, error) {
	id := tenantDatabaseComponentID
	if !internalDatabaseRuns(tenant) {
		return readyResult(id, databaseDisabledReason, "The database of the tenant is of type External: the operator runs no database")
	}
	images, err := tenantImages(tenant)
	if err != nil {
		return degradedResult(id, "ImagesUnresolved", err.Error(), r.failureRequeue(), err)
	}
	owner := resources.OwnerReference(neteye.GroupVersion.String(), "NetEyeTenant", tenant)
	services := internalDatabaseServices(tenant)
	if message := duplicateInternalDatabaseName(services); message != "" {
		return degradedResult(id, "InvalidSpec", message, r.failureRequeue(), fmt.Errorf("%s", message))
	}
	for _, service := range services {
		if err := r.ensureInternalDatabaseSecret(ctx, tenant.Namespace, service); err != nil {
			return degradedResult(id, "SecretFailed", err.Error(), r.failureRequeue(), err)
		}
	}
	if err := resources.EnsureNetworkPolicy(ctx, r.Client, tenant.Namespace, internalDatabaseClusterName, internalDatabaseNetworkPolicySpec(), owner); err != nil {
		return degradedResult(id, "NetworkPolicyFailed", err.Error(), r.failureRequeue(), err)
	}
	if failure := r.ensureInternalDatabaseStorage(ctx, tenant); failure != nil {
		return degradedResult(id, failure.reason, failure.Error(), r.failureRequeue(), failure)
	}
	if err := r.ensureInternalDatabaseCluster(ctx, tenant.Namespace, internalDatabaseClusterSpec(tenant, images.PostgreSQLImage, services)); err != nil {
		if cnpgNotInstalled(err) {
			message := "CloudNativePG is not installed in the cluster: the Internal database needs its CRDs (clusters.postgresql.cnpg.io), which the installer installs before the operator"
			return degradedResult(id, "CloudNativePGNotInstalled", message, r.failureRequeue(), err)
		}
		return degradedResult(id, "ClusterFailed", err.Error(), r.failureRequeue(), err)
	}
	for _, service := range services {
		if err := r.ensureInternalDatabaseObject(ctx, tenant.Namespace, service); err != nil {
			return degradedResult(id, "DatabaseFailed", err.Error(), r.failureRequeue(), err)
		}
	}
	return r.internalDatabaseResult(ctx, tenant, services)
}

// storageError is why the StorageClass of the database is not usable.
type storageError struct {
	reason string
	err    error
}

func (f *storageError) Error() string { return f.err.Error() }
func (f *storageError) Unwrap() error { return f.err }

// ensureInternalDatabaseStorage checks the StorageClass of the volume before
// the Cluster is written, so that a PVC never waits for a class that is not
// there. When the spec has a volume group it creates the StorageClass; when
// the spec names a class, it must exist; and a volume that grows needs a class
// that allows the expansion. A failure stops the reconciliation of the
// database.
func (r *NetEyeTenantReconciler) ensureInternalDatabaseStorage(ctx context.Context, tenant *neteye.NetEyeTenant) *storageError {
	internal := tenant.Spec.EffectiveInternalDatabase()
	className := internal.EffectiveStorageClassName(tenant.Name)
	if group := internal.EffectiveVolumeGroup(); group != "" {
		if err := r.ensureInternalDatabaseStorageClass(ctx, tenant.Name, className, group); err != nil {
			return &storageError{reason: "StorageClassFailed", err: err}
		}
	}
	class, err := r.internalDatabaseStorageClass(ctx, className)
	if err != nil {
		return &storageError{reason: "StorageClassFailed", err: err}
	}
	if className != "" && class == nil {
		message := fmt.Sprintf("the StorageClass %s of the database does not exist: create it, or name another one in spec.database.internal.storageClassName", className)
		return &storageError{reason: "StorageClassNotFound", err: fmt.Errorf("%s", message)}
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(cnpgClusterGVK)
	exists := r.Get(ctx, types.NamespacedName{Namespace: tenant.Namespace, Name: internalDatabaseClusterName}, live) == nil
	if exists {
		// The Cluster outlives the tenant and the class of a volume cannot
		// change, so a tenant that asks for another class than the one of the
		// Cluster that it takes over would silently keep the old one.
		have, _, _ := unstructured.NestedString(live.Object, "spec", "storage", "storageClass")
		if have != className {
			message := fmt.Sprintf("the Cluster %s uses the StorageClass %s but the tenant asks for %s: the StorageClass of a volume cannot change, so set spec.database.internal to the class of the Cluster, or move the Cluster and its volume away", internalDatabaseClusterName, quotedClass(have), quotedClass(className))
			return &storageError{reason: "StorageClassChanged", err: fmt.Errorf("%s", message)}
		}
	}
	if class != nil && (class.AllowVolumeExpansion == nil || !*class.AllowVolumeExpansion) {
		if exists {
			want := internal.EffectiveStorageSize()
			current, _, _ := unstructured.NestedString(live.Object, "spec", "storage", "size")
			if have, parseErr := resource.ParseQuantity(current); parseErr == nil && want.Cmp(have) > 0 {
				message := fmt.Sprintf("the volume of the database cannot grow from %s to %s: the StorageClass %s does not allow the expansion of volumes", have.String(), want.String(), class.Name)
				return &storageError{reason: "StorageExpansionNotAllowed", err: fmt.Errorf("%s", message)}
			}
		}
	}
	return nil
}

// quotedClass names a StorageClass in a message, or the default one of the
// cluster for an empty name.
func quotedClass(name string) string {
	if name == "" {
		return "the default one of the cluster"
	}
	return name
}

// internalDatabaseStorageClass returns the StorageClass of the volume: the one
// that is named or, for an empty name, the default one of the cluster. It is
// nil when there is none.
func (r *NetEyeTenantReconciler) internalDatabaseStorageClass(ctx context.Context, name string) (*storagev1.StorageClass, error) {
	if name != "" {
		class := &storagev1.StorageClass{}
		if err := r.Get(ctx, types.NamespacedName{Name: name}, class); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("read the StorageClass %s: %w", name, err)
		}
		return class, nil
	}
	classes := &storagev1.StorageClassList{}
	if err := r.List(ctx, classes); err != nil {
		return nil, fmt.Errorf("list the StorageClasses: %w", err)
	}
	for i := range classes.Items {
		if classes.Items[i].Annotations[defaultStorageClassAnnotation] == "true" {
			return &classes.Items[i], nil
		}
	}
	return nil, nil
}

// internalDatabaseStorageClassOf is the StorageClass that the operator creates
// for a volume group. Its parameters are immutable.
func internalDatabaseStorageClassOf(tenant, name, volumeGroup string) *storagev1.StorageClass {
	reclaim := corev1.PersistentVolumeReclaimDelete
	binding := storagev1.VolumeBindingWaitForFirstConsumer
	expansion := true
	return &storagev1.StorageClass{
		ObjectMeta:           metav1.ObjectMeta{Name: name, Labels: map[string]string{internalDatabaseManagedLabel: internalDatabaseManagedValue, internalDatabaseTenantLabel: tenant}},
		Provisioner:          openEBSLVMProvisioner,
		Parameters:           map[string]string{"storage": "lvm", "volgroup": volumeGroup, "fsType": openEBSLVMFSType},
		ReclaimPolicy:        &reclaim,
		VolumeBindingMode:    &binding,
		AllowVolumeExpansion: &expansion,
	}
}

// ensureInternalDatabaseStorageClass creates the StorageClass of a volume
// group. It has no owner reference, because it belongs to the cluster, and the
// operator never deletes it: the data of the database survive the tenant, and
// other tenants may use the class. A class of that name that the operator did
// not create, or that differs from the wanted one, is an error and is left as
// it is.
func (r *NetEyeTenantReconciler) ensureInternalDatabaseStorageClass(ctx context.Context, tenant, name, volumeGroup string) error {
	desired := internalDatabaseStorageClassOf(tenant, name, volumeGroup)
	live := &storagev1.StorageClass{}
	err := r.Get(ctx, types.NamespacedName{Name: name}, live)
	switch {
	case apierrors.IsNotFound(err):
		if err := r.Create(ctx, desired); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("the StorageClass %s was created meanwhile: it is checked at the next pass", name)
			}
			return fmt.Errorf("create the StorageClass %s: %w", name, err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("read the StorageClass %s: %w", name, err)
	}
	if live.Labels[internalDatabaseManagedLabel] != internalDatabaseManagedValue {
		return fmt.Errorf("the StorageClass %s exists and was not made by the operator: delete it, or use it as it is by unsetting spec.database.internal.volumeGroup", name)
	}
	if live.Provisioner != desired.Provisioner || !reflect.DeepEqual(live.Parameters, desired.Parameters) ||
		!ptrEqual(live.ReclaimPolicy, desired.ReclaimPolicy) || !ptrEqual(live.VolumeBindingMode, desired.VolumeBindingMode) ||
		!ptrEqual(live.AllowVolumeExpansion, desired.AllowVolumeExpansion) {
		return fmt.Errorf("the StorageClass %s was made by the operator with other parameters (%s, %v): they cannot change, so use another storageClassName for the volume group %s", name, live.Provisioner, live.Parameters, volumeGroup)
	}
	return nil
}

func ptrEqual[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// ensureInternalDatabaseSecret creates the Secret with the credentials of the
// role of a service, with a random password. Like the administrator of the
// Classis Server, it is created once and never overwritten or rotated: the
// role takes the password it holds. A Secret that exists without the keys, or
// for another role, is an error and is not repaired: CloudNativePG refuses a
// Secret whose user name is not the role, and replacing the password would cut
// the service off.
func (r *NetEyeTenantReconciler) ensureInternalDatabaseSecret(ctx context.Context, namespace string, service internalDatabaseService) error {
	existing, err := r.getSecretIfPresent(ctx, namespace, service.SecretName())
	if err != nil {
		return err
	}
	if existing != nil {
		if len(existing.Data[internalDatabaseUsernameKey]) == 0 || len(existing.Data[internalDatabasePasswordKey]) == 0 {
			return fmt.Errorf("the Secret %q has no %q or %q key: delete it to have it generated again", service.SecretName(), internalDatabaseUsernameKey, internalDatabasePasswordKey)
		}
		if role := string(existing.Data[internalDatabaseUsernameKey]); role != service.Database {
			return fmt.Errorf("the Secret %q holds the password of the role %q, and the database of the service is %q: set dbName back to %q, or delete the Secret to have the role %q made with a new password", service.SecretName(), role, service.Database, role, service.Database)
		}
		if existing.Labels[internalDatabaseReloadLabel] == "true" {
			return nil
		}
		patch := client.MergeFrom(existing.DeepCopy())
		if existing.Labels == nil {
			existing.Labels = map[string]string{}
		}
		existing.Labels[internalDatabaseReloadLabel] = "true"
		if err := r.Patch(ctx, existing, patch); err != nil {
			return fmt.Errorf("label the Secret %q: %w", service.SecretName(), err)
		}
		return nil
	}
	password, err := randomPassword(internalDatabasePasswordLength)
	if err != nil {
		return err
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: service.SecretName(), Namespace: namespace, Labels: map[string]string{
			internalDatabaseManagedLabel: internalDatabaseManagedValue,
			// The operator never changes the password, but whoever replaces it
			// must reach the role without a restart of the instance.
			internalDatabaseReloadLabel: "true",
		}},
		Type: corev1.SecretTypeBasicAuth,
		Data: map[string][]byte{internalDatabaseUsernameKey: []byte(service.Database), internalDatabasePasswordKey: []byte(password)},
	}
	if err := r.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create the Secret %q: %w", service.SecretName(), err)
	}
	ctrl.LoggerFrom(ctx).Info("generated the credentials of a service on the Internal database", "secret", service.SecretName(), "namespace", namespace)
	return nil
}

// ensureInternalDatabaseCluster creates the Cluster, or brings the fields that
// the operator owns to the desired state: the instances, the access of the
// superuser, the volume, the image, the pg_hba rules and its managed roles. The
// rest of the spec is what CloudNativePG defaulted, or what someone set on
// purpose. A role that is not a service of the tenant any more, a module that
// was disabled, stays: its database stays too.
func (r *NetEyeTenantReconciler) ensureInternalDatabaseCluster(ctx context.Context, namespace string, desired map[string]any) error {
	return r.ensureInternalDatabaseObjectOf(ctx, cnpgClusterGVK, namespace, internalDatabaseClusterName, desired, func(live map[string]any) bool {
		changed := false
		for _, path := range [][]string{{"instances"}, {"affinity", "podAntiAffinityType"}, {"enableSuperuserAccess"}, {"storage", "size"}, {"imageName"}, {"postgresql", "pg_hba"}} {
			want, found, _ := unstructured.NestedFieldNoCopy(desired, path...)
			if !found {
				continue
			}
			current, found, _ := unstructured.NestedFieldNoCopy(live, path...)
			if found && reflect.DeepEqual(current, want) {
				continue
			}
			if found && len(path) == 2 && path[1] == "size" && largerQuantity(current, want) {
				// A tenant that is created again takes over a Cluster that has
				// grown: a volume does not shrink, so the larger size stays.
				continue
			}
			_ = unstructured.SetNestedField(live, runtimeCopyValue(want), path...)
			changed = true
		}
		wantRoles, _, _ := unstructured.NestedSlice(desired, "managed", "roles")
		liveRoles, _, _ := unstructured.NestedSlice(live, "managed", "roles")
		if roles, rolesChanged := mergeManagedRoles(liveRoles, wantRoles); rolesChanged {
			_ = unstructured.SetNestedSlice(live, roles, "managed", "roles")
			changed = true
		}
		return changed
	})
}

// largerQuantity reports whether the quantity live, as a string, is larger than
// the quantity want.
func largerQuantity(live, want any) bool {
	liveText, _ := live.(string)
	wantText, _ := want.(string)
	liveSize, liveErr := resource.ParseQuantity(liveText)
	wantSize, wantErr := resource.ParseQuantity(wantText)
	return liveErr == nil && wantErr == nil && liveSize.Cmp(wantSize) > 0
}

// mergeManagedRoles returns the roles of the live Cluster with the desired
// ones brought in: a role that the desired ones name takes their fields and
// keeps the ones that CloudNativePG defaulted, and a role that they do not name
// stays. The roles are in the order of their names. It also tells whether
// anything changed.
func mergeManagedRoles(live, desired []any) ([]any, bool) {
	byName := map[string]map[string]any{}
	liveNames := make([]string, 0, len(live))
	for _, item := range live {
		role, _ := item.(map[string]any)
		name, _ := role["name"].(string)
		byName[name] = role
		liveNames = append(liveNames, name)
	}
	changed := false
	for _, item := range desired {
		want := item.(map[string]any)
		name := want["name"].(string)
		role, found := byName[name]
		if !found {
			role = map[string]any{}
			changed = true
		}
		for key, value := range want {
			if current, exists := role[key]; !exists || !reflect.DeepEqual(current, value) {
				role[key] = runtimeCopyValue(value)
				changed = true
			}
		}
		byName[name] = role
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	if !slices.Equal(names, liveNames) {
		changed = true
	}
	merged := make([]any, 0, len(names))
	for _, name := range names {
		merged = append(merged, byName[name])
	}
	return merged, changed
}

// ensureInternalDatabaseObject creates the Database of a service. Its spec is
// immutable but for the ensure and the reclaim policy, and the name of the
// object follows the name of the database, so an existing object is never
// rewritten beyond those.
func (r *NetEyeTenantReconciler) ensureInternalDatabaseObject(ctx context.Context, namespace string, service internalDatabaseService) error {
	desired := internalDatabaseObjectSpec(service)
	return r.ensureInternalDatabaseObjectOf(ctx, cnpgDatabaseGVK, namespace, service.ObjectName(), desired, func(live map[string]any) bool {
		changed := false
		for _, key := range []string{"ensure", "databaseReclaimPolicy"} {
			if current, _ := live[key].(string); current != desired[key] {
				live[key] = desired[key]
				changed = true
			}
		}
		return changed
	})
}

// ensureInternalDatabaseObjectOf creates an object of CloudNativePG with the
// spec, or lets update bring the spec of the live one to the desired state: it
// returns whether it changed it. It marks what it creates, and refuses an
// object of that name that it did not create, which it would otherwise take
// over.
func (r *NetEyeTenantReconciler) ensureInternalDatabaseObjectOf(ctx context.Context, gvk schema.GroupVersionKind, namespace, name string, spec map[string]any, update func(live map[string]any) bool) error {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(gvk)
		err := r.Get(ctx, key, live)
		switch {
		case apierrors.IsNotFound(err):
			created := &unstructured.Unstructured{Object: map[string]any{}}
			created.SetGroupVersionKind(gvk)
			created.SetNamespace(namespace)
			created.SetName(name)
			created.SetLabels(map[string]string{internalDatabaseManagedLabel: internalDatabaseManagedValue})
			if err := unstructured.SetNestedMap(created.Object, (&unstructured.Unstructured{Object: spec}).DeepCopy().Object, "spec"); err != nil {
				return err
			}
			if err := r.Create(ctx, created); err != nil {
				return fmt.Errorf("create the %s %s: %w", gvk.Kind, name, err)
			}
			return nil
		case err != nil:
			if cnpgNotInstalled(err) {
				return err
			}
			return fmt.Errorf("read the %s %s: %w", gvk.Kind, name, err)
		}
		if live.GetLabels()[internalDatabaseManagedLabel] != internalDatabaseManagedValue {
			return fmt.Errorf("the %s %s/%s exists and was not made by the operator: delete it or move it away", gvk.Kind, namespace, name)
		}
		liveSpec, _, _ := unstructured.NestedMap(live.Object, "spec")
		if liveSpec == nil {
			liveSpec = map[string]any{}
		}
		if !update(liveSpec) {
			return nil
		}
		if err := unstructured.SetNestedMap(live.Object, liveSpec, "spec"); err != nil {
			return err
		}
		if err := r.Update(ctx, live); err != nil {
			if apierrors.IsConflict(err) {
				return err
			}
			return fmt.Errorf("update the %s %s: %w", gvk.Kind, name, err)
		}
		return nil
	})
}

// runtimeCopyValue returns a deep copy of a JSON value.
func runtimeCopyValue(value any) any {
	return (&unstructured.Unstructured{Object: map[string]any{"v": value}}).DeepCopy().Object["v"]
}

// internalDatabaseResult says whether the database can serve the services: the
// Cluster is ready, its CA exists, each role is reconciled and each database is
// applied. A role that cannot be reconciled is a failure, since it needs a
// person; the rest is waiting.
func (r *NetEyeTenantReconciler) internalDatabaseResult(ctx context.Context, tenant *neteye.NetEyeTenant, services []internalDatabaseService) (componentResult, error) {
	id := tenantDatabaseComponentID
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(cnpgClusterGVK)
	if err := r.Get(ctx, types.NamespacedName{Namespace: tenant.Namespace, Name: internalDatabaseClusterName}, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return progressingResult(id, "WaitingForCluster", "waiting for the Cluster of the database to appear", r.progressingRequeue())
		}
		return degradedResult(id, "ClusterFailed", err.Error(), r.failureRequeue(), err)
	}
	assessment := r.assessInternalDatabase(ctx, tenant, cluster)
	if stuck := r.internalDatabaseStuck(ctx, tenant); stuck != nil {
		switch {
		case !stuck.temporary:
			return degradedResult(id, stuck.reason, stuck.Error(), r.failureRequeue(), stuck)
		case assessment.PrimaryServing:
			// A node is away and the primary is not on it: the database
			// serves without the instance that waits for it.
			result, err := progressingResult(id, stuck.reason, stuck.Error(), r.progressingRequeue())
			result.ServesDependants = true
			return result, err
		default:
			return progressingResult(id, stuck.reason, stuck.Error(), r.progressingRequeue())
		}
	}
	if assessment.Failed {
		return degradedResult(id, assessment.Reason, assessment.Message, r.failureRequeue(), fmt.Errorf("%s", assessment.Message))
	}
	if !assessment.PrimaryServing {
		return progressingResult(id, assessment.Reason, assessment.Message, r.progressingRequeue())
	}
	endpoint := internalDatabaseEndpoint(tenant)
	ca, err := r.getSecretIfPresent(ctx, tenant.Namespace, endpoint.CASecret.Name)
	if err != nil {
		return degradedResult(id, "SecretCheckFailed", err.Error(), r.failureRequeue(), err)
	}
	if ca == nil || len(ca.Data[endpoint.CASecret.Key]) == 0 {
		return progressingResult(id, "WaitingForCA", fmt.Sprintf("waiting for the Secret %s with the CA of the Cluster", endpoint.CASecret.Name), r.progressingRequeue())
	}
	reconciled, _, _ := unstructured.NestedStringSlice(cluster.Object, "status", "managedRolesStatus", "byStatus", "reconciled")
	cannot, _, _ := unstructured.NestedMap(cluster.Object, "status", "managedRolesStatus", "cannotReconcile")
	var waiting []string
	for _, service := range services {
		if failures, _ := cannot[service.Database].([]any); len(failures) > 0 {
			reasons := make([]string, 0, len(failures))
			for _, failure := range failures {
				reasons = append(reasons, fmt.Sprint(failure))
			}
			message := fmt.Sprintf("the role %s cannot be reconciled: %s", service.Database, strings.Join(reasons, "; "))
			return degradedResult(id, "RoleFailed", message, r.failureRequeue(), fmt.Errorf("%s", message))
		}
		if !slices.Contains(reconciled, service.Database) {
			waiting = append(waiting, "role "+service.Database)
		}
		database := &unstructured.Unstructured{}
		database.SetGroupVersionKind(cnpgDatabaseGVK)
		if err := r.Get(ctx, types.NamespacedName{Namespace: tenant.Namespace, Name: service.ObjectName()}, database); err != nil {
			if apierrors.IsNotFound(err) {
				waiting = append(waiting, "database "+service.Database)
				continue
			}
			return degradedResult(id, "DatabaseFailed", err.Error(), r.failureRequeue(), err)
		}
		if applied, found, _ := unstructured.NestedBool(database.Object, "status", "applied"); !found || !applied {
			entry := "database " + service.Database
			if message, _, _ := unstructured.NestedString(database.Object, "status", "message"); found && message != "" {
				entry += " (" + message + ")"
			}
			waiting = append(waiting, entry)
		}
	}
	if len(waiting) > 0 {
		return progressingResult(id, "WaitingForDatabases", "waiting for CloudNativePG to create: "+strings.Join(waiting, ", "), r.progressingRequeue())
	}
	if assessment.Health != databaseHealthy {
		// The primary serves and the services have their databases, but the
		// redundancy that the spec asks for is not there: not ready, and not
		// a reason to hold back the services that the primary serves.
		result, err := progressingResult(id, assessment.Reason, assessment.Message, r.progressingRequeue())
		result.ServesDependants = true
		return result, err
	}
	return readyResult(id, "ClusterReady", fmt.Sprintf("The database of the tenant is ready on %s:%d", endpoint.Host, endpoint.Port))
}

// assessInternalDatabase reads what the assessment needs outside the Cluster:
// its pods and the endpoints of the Service of the primary. What cannot be read
// is left out, and the assessment falls back to what CloudNativePG reports.
func (r *NetEyeTenantReconciler) assessInternalDatabase(ctx context.Context, tenant *neteye.NetEyeTenant, cluster *unstructured.Unstructured) databaseAssessment {
	pods := &corev1.PodList{}
	podsErr := r.apiReader().List(ctx, pods, client.InNamespace(tenant.Namespace), client.MatchingLabels{internalDatabaseClusterLabel: internalDatabaseClusterName})
	endpointSlices := &discoveryv1.EndpointSliceList{}
	slicesErr := r.apiReader().List(ctx, endpointSlices, client.InNamespace(tenant.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: internalDatabaseServiceName})
	return assessInternalDatabase(cluster, pods.Items, podsErr == nil, endpointSlices.Items, slicesErr == nil, time.Now())
}

// internalDatabaseStuckAfter is how long a pod or a volume of the database may
// wait before the database says why: the scheduler and the provisioner need a
// moment, and a wait that short is no failure.
const internalDatabaseStuckAfter = 2 * time.Minute

// internalDatabaseStuckError is why an instance of the database cannot start.
type internalDatabaseStuckError struct {
	reason string
	err    error
	// temporary is set when what is missing is a node that is down or cordoned
	// and that will come back, not a configuration that cannot be met.
	temporary bool
}

func (e *internalDatabaseStuckError) Error() string { return e.err.Error() }
func (e *internalDatabaseStuckError) Unwrap() error { return e.err }

// internalDatabaseStuck looks for an instance of the database that cannot
// start for lack of a node or of a volume, so that the tenant says it instead
// of installing for ever. A pod that the scheduler cannot place (with more than
// one instance, because the cluster has fewer nodes than instances), and a
// volume that stays Pending on the node chosen for it (with volumeGroup, a
// node without the volume group). It returns nil when nothing is stuck, or when
// the pods cannot be read: the diagnosis is a help, never a reason to fail.
func (r *NetEyeTenantReconciler) internalDatabaseStuck(ctx context.Context, tenant *neteye.NetEyeTenant) *internalDatabaseStuckError {
	internal := tenant.Spec.EffectiveInternalDatabase()
	selector := client.MatchingLabels{internalDatabaseClusterLabel: internalDatabaseClusterName}
	pods := &corev1.PodList{}
	if err := r.apiReader().List(ctx, pods, client.InNamespace(tenant.Namespace), selector); err == nil {
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.Status.Phase != corev1.PodPending || time.Since(pod.CreationTimestamp.Time) < internalDatabaseStuckAfter {
				continue
			}
			for _, condition := range pod.Status.Conditions {
				if condition.Type != corev1.PodScheduled || condition.Status != corev1.ConditionFalse || condition.Reason != corev1.PodReasonUnschedulable {
					continue
				}
				message := fmt.Sprintf("the instance %s of the database cannot be scheduled: %s", pod.Name, condition.Message)
				instances := int(internal.EffectiveInstances())
				switch r.nodesForInstances(ctx, instances) {
				case nodesAreAway:
					message += fmt.Sprintf(". The cluster has the %d nodes that the instances need, but some are not ready or not schedulable: the instance starts again when they are back", instances)
					return &internalDatabaseStuckError{reason: "WaitingForNode", err: fmt.Errorf("%s", message), temporary: true}
				case nodesAreMissing:
					message += fmt.Sprintf(". With %d instances every one needs a node of its own: add nodes, or lower spec.database.internal.instances", instances)
				}
				return &internalDatabaseStuckError{reason: "InstanceUnschedulable", err: fmt.Errorf("%s", message)}
			}
		}
	}
	claims := &corev1.PersistentVolumeClaimList{}
	if err := r.apiReader().List(ctx, claims, client.InNamespace(tenant.Namespace), selector); err == nil {
		for i := range claims.Items {
			claim := &claims.Items[i]
			node := claim.Annotations[selectedNodeAnnotation]
			if claim.Status.Phase != corev1.ClaimPending || node == "" || time.Since(claim.CreationTimestamp.Time) < internalDatabaseStuckAfter {
				continue
			}
			if r.nodeIsAway(ctx, node) {
				// The volume of this instance is local to a node that is down:
				// it is bound again when the node is back, never moved.
				message := fmt.Sprintf("the volume %s of the database is Pending on the node %s, which is not ready or not schedulable: the instance starts again when the node is back", claim.Name, node)
				return &internalDatabaseStuckError{reason: "WaitingForNode", err: fmt.Errorf("%s", message), temporary: true}
			}
			message := fmt.Sprintf("the volume %s of the database is still Pending on the node %s", claim.Name, node)
			if group := internal.EffectiveVolumeGroup(); group != "" {
				message += fmt.Sprintf(": the volume group %s of spec.database.internal.volumeGroup must exist on every node that hosts an instance", group)
			} else {
				message += ": check that its StorageClass can provision a volume on that node"
			}
			return &internalDatabaseStuckError{reason: "VolumePending", err: fmt.Errorf("%s", message)}
		}
	}
	return nil
}

// tenantForInternalDatabaseObject maps a Cluster or a Database that the
// operator made to the tenant of its namespace, whose name is the namespace.
// The objects have no owner reference, so the controller cannot use Owns.
func tenantForInternalDatabaseObject(_ context.Context, object client.Object) []reconcile.Request {
	if object.GetLabels()[internalDatabaseManagedLabel] != internalDatabaseManagedValue {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: object.GetNamespace(), Name: object.GetNamespace()}}}
}

// nodesVerdict tells whether the nodes of the cluster can host the instances.
type nodesVerdict int

const (
	// nodesUnknown: the nodes could not be read.
	nodesUnknown nodesVerdict = iota
	// nodesAreAway: the cluster has enough nodes, and some are down or
	// cordoned. A failure or a maintenance, which ends.
	nodesAreAway
	// nodesAreMissing: the cluster has fewer nodes than instances, up or not.
	// The configuration cannot be met until someone adds nodes or lowers the
	// number.
	nodesAreMissing
	// nodesAreEnough: the nodes are there and ready, and the instance waits for
	// something else.
	nodesAreEnough
)

// nodeTaintedAgainstPods reports whether the node refuses pods that tolerate
// nothing, as the control plane does. The pods of the database tolerate nothing.
func nodeTaintedAgainstPods(node *corev1.Node) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Effect == corev1.TaintEffectNoSchedule || taint.Effect == corev1.TaintEffectNoExecute {
			if taint.Key == corev1.TaintNodeNotReady || taint.Key == corev1.TaintNodeUnreachable || taint.Key == corev1.TaintNodeUnschedulable {
				// What a failure or a cordon adds: the node is away, not a
				// node that never takes the pods.
				continue
			}
			return true
		}
	}
	return false
}

func nodeIsReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// nodesForInstances counts the nodes that can host a pod of the database: the
// ones that do not refuse it for good (a control plane node does), up or not.
// With at least as many as the instances and one of them away, a pod that
// cannot be scheduled waits for it; with fewer, the cluster cannot host them at all.
// The count is of nodes, not of failure domains, and it does not look at the
// volume group: a node without it is a configuration error that the volume
// reports on its own.
func (r *NetEyeTenantReconciler) nodesForInstances(ctx context.Context, instances int) nodesVerdict {
	nodes := &corev1.NodeList{}
	if err := r.apiReader().List(ctx, nodes); err != nil {
		return nodesUnknown
	}
	hosts, ready := 0, 0
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if nodeTaintedAgainstPods(node) {
			continue
		}
		hosts++
		if nodeIsReady(node) && !node.Spec.Unschedulable {
			ready++
		}
	}
	switch {
	case hosts < instances:
		return nodesAreMissing
	case ready < hosts:
		// A node is away, and the volume of the instance may be on it: a local
		// volume holds its pod to the node that has it.
		return nodesAreAway
	}
	return nodesAreEnough
}

// nodeIsAway reports whether the named node is down, cordoned or gone.
func (r *NetEyeTenantReconciler) nodeIsAway(ctx context.Context, name string) bool {
	node := &corev1.Node{}
	if err := r.apiReader().Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
		return apierrors.IsNotFound(err)
	}
	return !nodeIsReady(node) || node.Spec.Unschedulable
}
