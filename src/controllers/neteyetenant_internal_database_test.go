// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	apimachineryvalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/resources"
	"github.com/neteye-platform/neteye-operator/internal/vulnerabilitymanagement"
)

func internalCluster(t *testing.T, c client.Client) *unstructured.Unstructured {
	t.Helper()
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(cnpgClusterGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: internalDatabaseClusterName}, cluster); err != nil {
		t.Fatalf("get the Cluster: %v", err)
	}
	return cluster
}

func internalDatabases(t *testing.T, c client.Client) []unstructured.Unstructured {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(cnpgDatabaseGVK.GroupVersion().WithKind("DatabaseList"))
	if err := c.List(context.Background(), list, client.InNamespace(testTenant)); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

// roleNames are the names of the managed roles of the Cluster.
func roleNames(cluster *unstructured.Unstructured) []string {
	roles, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "managed", "roles")
	names := []string{}
	for _, role := range roles {
		names = append(names, role.(map[string]any)["name"].(string))
	}
	return names
}

// makeInternalDatabaseReady does what CloudNativePG does with the Cluster of
// the tenant: it makes the Cluster ready with its roles reconciled, writes the
// Secret of its CA, and applies the Databases.
func makeInternalDatabaseReady(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	cluster := internalCluster(t, c)
	markClusterReady(cluster)
	if err := c.Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, secretWithData("neteye-database-ca", map[string]string{"ca.crt": "ca"})); err != nil && !strings.Contains(err.Error(), "already exists") {
		t.Fatal(err)
	}
	databases := internalDatabases(t, c)
	for i := range databases {
		_ = unstructured.SetNestedField(databases[i].Object, true, "status", "applied")
		if err := c.Update(ctx, &databases[i]); err != nil {
			t.Fatal(err)
		}
	}
}

func nested[T any](t *testing.T, object *unstructured.Unstructured, path ...string) T {
	t.Helper()
	value, found, err := unstructured.NestedFieldNoCopy(object.Object, path...)
	typed, ok := value.(T)
	if err != nil || !found || !ok {
		t.Fatalf("%s %s: %s = %v (found %t, err %v), want a %T", object.GetKind(), object.GetName(), strings.Join(path, "."), value, found, err, typed)
	}
	return typed
}

func TestInternalDatabaseCreatesAClusterWithTheDefaultVolume(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantResource(), netEyeResource())
	reconcileTenant(t, r)

	cluster := internalCluster(t, c)
	if got := nested[int64](t, cluster, "spec", "instances"); got != 1 {
		t.Errorf("instances = %d, want 1", got)
	}
	if got := nested[string](t, cluster, "spec", "storage", "size"); got != "10Gi" {
		t.Errorf("size = %q, want 10Gi", got)
	}
	if _, found, _ := unstructured.NestedString(cluster.Object, "spec", "storage", "storageClass"); found {
		t.Error("the Cluster names a StorageClass: it must use the default of the cluster")
	}
	if got := nested[bool](t, cluster, "spec", "enableSuperuserAccess"); got {
		t.Error("the superuser of the PostgreSQL is enabled")
	}
	images, _ := neteye.ComponentsForVersion(neteye.CurrentNetEyeVersion)
	if got := nested[string](t, cluster, "spec", "imageName"); got != images.PostgreSQLImage || !strings.Contains(got, "@sha256:") {
		t.Errorf("imageName = %q, want the image of the release, pinned by digest", got)
	}
	roles := nested[[]any](t, cluster, "spec", "managed", "roles")
	role, _ := roles[0].(map[string]any)
	if len(roles) != 1 || role["name"] != "classis" || role["login"] != true || role["superuser"] != nil || role["passwordSecret"].(map[string]any)["name"] != "classis-server-db" {
		t.Errorf("roles = %v, want one login role classis with the Secret classis-server-db", roles)
	}
	databases := internalDatabases(t, c)
	if len(databases) != 1 || databases[0].GetName() != "neteye-database-classis" {
		t.Fatalf("Databases = %v, want the one of the server", databases)
	}
	if got := nested[map[string]any](t, &databases[0], "spec"); !reflect.DeepEqual(got, internalDatabaseObjectSpec(internalDatabaseService{Name: classisServerName, Database: "classis"})) {
		t.Errorf("Database spec = %v", got)
	}
	if state, _ := tenantComponentState(t, c, tenantDatabaseComponentID); state != "waiting" {
		t.Errorf("database is %q before the Cluster is ready, want waiting", state)
	}
	if got := getTenant(t, c, testTenant, testTenant).Status.ServicesStatus.Database; got == nil || got.Status != neteye.ServiceStateNotReady {
		t.Errorf("status.servicesStatus.database = %+v, want NotReady", got)
	}
}

// Each service reaches its own database over TLS with its password, and nothing
// else reaches any: the rules follow the services that the tenant runs.
func TestInternalDatabaseAdmitsEachServiceToItsOwnDatabaseOnly(t *testing.T) {
	tenant := vulnerabilityTenant(true)
	tenant.Spec.Database, tenant.Spec.ClassisServer = nil, nil
	tenant.Spec.VulnerabilityManagement.DBConnection = nil
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenant, netEyeResource())
	reconcileTenant(t, r)

	got := nested[[]any](t, internalCluster(t, c), "spec", "postgresql", "pg_hba")
	want := []any{
		`hostssl "classis" "classis" all scram-sha-256`,
		`hostssl "vulnerability_management" "vulnerability_management" all scram-sha-256`,
		"host all all all reject",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pg_hba = %v, want %v", got, want)
	}

	disabled := getTenant(t, c, testTenant, testTenant)
	disabled.Spec.VulnerabilityManagement.Enabled = false
	if err := c.Update(context.Background(), disabled); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	// The role of a module that stops stays, but nothing is admitted to it.
	if got := nested[[]any](t, internalCluster(t, c), "spec", "postgresql", "pg_hba"); !reflect.DeepEqual(got, []any{want[0], want[2]}) {
		t.Errorf("pg_hba of a tenant without the module = %v", got)
	}
}

func TestInternalDatabaseUsesTheStorageSizeOfTheSpec(t *testing.T) {
	tenant := tenantResource()
	tenant.Spec.Database = &neteye.TenantDatabaseSpec{Internal: &neteye.TenantInternalDatabaseSpec{StorageSize: resource.MustParse("25Gi")}}
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenant, netEyeResource())
	reconcileTenant(t, r)
	if size := nested[string](t, internalCluster(t, c), "spec", "storage", "size"); size != "25Gi" {
		t.Fatalf("size = %q, want 25Gi", size)
	}

	// The volume grows with the spec, and the rest of the Cluster, which
	// CloudNativePG defaulted or someone set, stays.
	cluster := internalCluster(t, c)
	_ = unstructured.SetNestedField(cluster.Object, "200", "spec", "postgresql", "parameters", "max_connections")
	if err := c.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	grown := getTenant(t, c, testTenant, testTenant)
	grown.Spec.Database.Internal.StorageSize = resource.MustParse("40Gi")
	if err := c.Update(context.Background(), grown); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	cluster = internalCluster(t, c)
	if size := nested[string](t, cluster, "spec", "storage", "size"); size != "40Gi" {
		t.Errorf("size = %q, want 40Gi", size)
	}
	if got := nested[string](t, cluster, "spec", "postgresql", "parameters", "max_connections"); got != "200" {
		t.Errorf("max_connections = %q, want the parameter kept", got)
	}
}

func TestInternalDatabaseIsReadyWhenCloudNativePGIs(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantResource(), netEyeResource())
	reconcileTenant(t, r)
	makeInternalDatabaseReady(t, c)
	reconcileTenant(t, r)

	status := getTenant(t, c, testTenant, testTenant).Status.ServicesStatus.Database
	if status == nil || status.Status != neteye.ServiceStateReady || !strings.Contains(status.Message, "neteye-database-rw."+testTenant+".svc:5432") {
		t.Errorf("status.servicesStatus.database = %+v, want Ready on the Service of the primary", status)
	}
}

func TestInternalDatabaseWaitsForTheRoleAndFailsOnAnUnreconcilableOne(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantResource(), netEyeResource())
	reconcileTenant(t, r)
	makeInternalDatabaseReady(t, c)
	cluster := internalCluster(t, c)
	unstructured.RemoveNestedField(cluster.Object, "status", "managedRolesStatus")
	if err := c.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	if state, message := tenantComponentState(t, c, tenantDatabaseComponentID); state != "waiting" || !strings.Contains(message, "role classis") {
		t.Errorf("database is %q: %q, want waiting for the role classis", state, message)
	}

	cluster = internalCluster(t, c)
	_ = unstructured.SetNestedSlice(cluster.Object, []any{"password Secret missing"}, "status", "managedRolesStatus", "cannotReconcile", "classis")
	if err := c.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	if state, message := tenantComponentState(t, c, tenantDatabaseComponentID); state != "failed" || !strings.Contains(message, "password Secret missing") {
		t.Errorf("database is %q: %q, want failed with the reason of CloudNativePG", state, message)
	}
}

// The credentials of a role are drawn once: a second pass, and a Secret that
// someone changed, leave the password as it is.
func TestInternalDatabaseGeneratesTheCredentialsOnce(t *testing.T) {
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource(), netEyeResource())
	reconcileTenant(t, r)
	first := getSecret(t, c, "classis-server-db")
	if first.Type != corev1.SecretTypeBasicAuth || string(first.Data["username"]) != "classis" || len(first.Data["password"]) != internalDatabasePasswordLength {
		t.Fatalf("Secret = type %s, data %v", first.Type, first.Data)
	}
	if len(first.OwnerReferences) != 0 {
		t.Errorf("the Secret has the owners %v: it must outlive the tenant resource", first.OwnerReferences)
	}
	if first.Labels["cnpg.io/reload"] != "true" {
		t.Errorf("labels = %v, want cnpg.io/reload so that CloudNativePG reads the password again", first.Labels)
	}
	reconcileTenant(t, r)
	if second := getSecret(t, c, "classis-server-db"); string(second.Data["password"]) != string(first.Data["password"]) {
		t.Error("the password changed on the second pass")
	}
}

// A Secret that someone made, or that an earlier release made without the label,
// gets the label and keeps its password.
func TestInternalDatabaseLabelsAnExistingSecretAndKeepsItsPassword(t *testing.T) {
	existing := secretWithData("classis-server-db", map[string]string{"username": "classis", "password": "mine"})
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource(), netEyeResource(), existing)
	reconcileTenant(t, r)
	secret := getSecret(t, c, "classis-server-db")
	if secret.Labels["cnpg.io/reload"] != "true" || string(secret.Data["password"]) != "mine" {
		t.Errorf("Secret = labels %v, password %q", secret.Labels, secret.Data["password"])
	}
}

func TestInternalDatabaseRefusesASecretWithoutItsKeys(t *testing.T) {
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource(), netEyeResource(), secretWithData("classis-server-db", map[string]string{"username": "classis"}))
	reconcileTenantRequestAllowingError(t, r)
	if state, message := tenantComponentState(t, c, tenantDatabaseComponentID); state != "failed" || !strings.Contains(message, "classis-server-db") {
		t.Errorf("database is %q: %q, want failed naming the Secret", state, message)
	}
}

// CloudNativePG refuses a password Secret whose user name is not the role. A
// service whose database was renamed after its Secret was made is told what to
// do, and its role is not left in a failure that CloudNativePG alone reports.
func TestInternalDatabaseTellsWhenTheSecretIsOfAnotherRole(t *testing.T) {
	tenant := tenantResource()
	tenant.Spec.ClassisServer = &neteye.NetEyeClassisServerSpec{DBConnection: &neteye.ClassisServerDBConnectionSpec{DBName: "classis_lab"}}
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenant, netEyeResource(), secretWithData("classis-server-db", map[string]string{"username": "classis", "password": "mine"}))
	reconcileTenantRequestAllowingError(t, r)
	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "failed" || !strings.Contains(message, `role "classis"`) || !strings.Contains(message, `"classis_lab"`) {
		t.Errorf("database is %q: %q, want failed naming both roles", state, message)
	}
}

func TestInternalDatabaseHasAnAccessPolicy(t *testing.T) {
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource(), netEyeResource())
	reconcileTenant(t, r)
	spec := internalDatabaseNetworkPolicySpec()
	selector := spec["podSelector"].(map[string]any)["matchLabels"].(map[string]any)
	if selector[internalDatabaseClusterLabel] != internalDatabaseClusterName {
		t.Errorf("selector = %v, want the pods of the Cluster", selector)
	}
	if ingress := spec["ingress"].([]any); len(ingress) != 2 {
		t.Errorf("ingress = %v, want the services and the operator of CloudNativePG", ingress)
	}
	// A replica reaches the primary on the port of PostgreSQL.
	found := false
	for _, rule := range spec["egress"].([]any) {
		rule := rule.(map[string]any)
		to, _ := rule["to"].([]any)
		if len(to) != 1 {
			continue
		}
		labels := to[0].(map[string]any)["podSelector"].(map[string]any)["matchLabels"].(map[string]any)
		ports, _ := rule["ports"].([]any)
		if labels[internalDatabaseClusterLabel] == internalDatabaseClusterName && len(ports) == 1 && reflect.DeepEqual(ports[0], resources.NetworkPolicyPorts("TCP", int64(internalDatabasePort))[0]) {
			found = true
		}
	}
	if !found {
		t.Errorf("egress = %v, want the port 5432 to the pods of the Cluster", spec["egress"])
	}
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(resources.NetworkPolicyGVK())
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: internalDatabaseClusterName}, policy); err != nil {
		t.Errorf("the NetworkPolicy of the database is missing: %v", err)
	}
}

func TestInternalDatabaseHasARoleAndADatabaseForEveryService(t *testing.T) {
	tenant := vulnerabilityTenant(true)
	tenant.Spec.Database, tenant.Spec.ClassisServer = nil, nil
	tenant.Spec.VulnerabilityManagement.DBConnection = &neteye.VulnerabilityManagementDBConnectionSpec{DBName: "vulnerability_management"}
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenant, netEyeResource())
	reconcileTenant(t, r)

	if names := roleNames(internalCluster(t, c)); strings.Join(names, ",") != "classis,vulnerability_management" {
		t.Errorf("roles = %v", names)
	}
	var names []string
	for _, database := range internalDatabases(t, c) {
		names = append(names, database.GetName())
	}
	if strings.Join(names, ",") != "neteye-database-classis,neteye-database-vulnerability-management" {
		t.Errorf("Databases = %v", names)
	}
	if secret := getSecret(t, c, "vulnerability-management-db"); string(secret.Data["username"]) != "vulnerability_management" {
		t.Errorf("Secret = %v", secret.Data)
	}
}

// Disabling the module leaves its role: the database, and the records in it,
// stay with the tenant.
func TestInternalDatabaseKeepsTheRoleOfADisabledModule(t *testing.T) {
	tenant := vulnerabilityTenant(true)
	tenant.Spec.Database, tenant.Spec.ClassisServer = nil, nil
	tenant.Spec.VulnerabilityManagement.DBConnection = nil
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenant, netEyeResource())
	reconcileTenant(t, r)
	disabled := getTenant(t, c, testTenant, testTenant)
	disabled.Spec.VulnerabilityManagement.Enabled = false
	if err := c.Update(context.Background(), disabled); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	if names := roleNames(internalCluster(t, c)); len(names) != 2 {
		t.Errorf("roles = %v, want both kept", names)
	}
}

func TestInternalDatabaseWithoutCloudNativePGFailsClearly(t *testing.T) {
	scheme := tenantScheme(t)
	missing := &meta.NoKindMatchError{GroupKind: cnpgClusterGVK.GroupKind(), SearchedVersions: []string{"v1"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tenantNamespacePolicyObjects()...).WithObjects(plainNamespace(testTenant), tenantResource(), netEyeResource()).
		WithStatusSubresource(&neteye.NetEyeTenant{}).
		WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if object, ok := obj.(*unstructured.Unstructured); ok && object.GroupVersionKind() == cnpgClusterGVK {
				return missing
			}
			return c.Get(ctx, key, obj, opts...)
		}}).Build()
	r := &NetEyeTenantReconciler{Client: c, Log: logr.Discard(), Scheme: scheme, OperatorUsername: testOperatorUsername}
	reconcileTenantRequestAllowingError(t, r)

	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "failed" || !strings.Contains(message, "CloudNativePG is not installed") {
		t.Errorf("database is %q: %q, want failed because CloudNativePG is not installed", state, message)
	}
	tenant := getTenant(t, c, testTenant, testTenant)
	if tenant.Status.Phase != neteye.PhaseFailed || tenant.Status.ServicesStatus.Database.Status != neteye.ServiceStateFailed {
		t.Errorf("tenant = %s, database = %+v", tenant.Status.Phase, tenant.Status.ServicesStatus.Database)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: classisServerName}, &corev1.ConfigMap{}); err == nil {
		t.Error("the server was applied without a database")
	}
}

// On an External database the operator runs nothing, and leaves the Cluster
// that it made while the database was Internal.
func TestExternalDatabaseRunsNoClusterAndKeepsTheOldOne(t *testing.T) {
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource(), netEyeResource())
	reconcileTenant(t, r)
	external := classisServerTenant()
	live := getTenant(t, c, testTenant, testTenant)
	live.Spec.Database, live.Spec.ClassisServer = external.Spec.Database, external.Spec.ClassisServer
	if err := c.Update(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	for _, secret := range externalSecrets() {
		if err := c.Create(context.Background(), secret); err != nil {
			t.Fatal(err)
		}
	}
	reconcileTenant(t, r)

	internalCluster(t, c)
	if got := getTenant(t, c, testTenant, testTenant).Status.ServicesStatus.Database; got == nil || got.Status != neteye.ServiceStateDisabled {
		t.Errorf("status.servicesStatus.database = %+v, want Disabled", got)
	}
	if state, message := tenantComponentState(t, c, classisServerComponentID); state == "failed" {
		t.Errorf("server failed on the External database: %s", message)
	}
}

// A Cluster of that name that the operator did not make is not taken over.
func TestInternalDatabaseRefusesAClusterOfSomeoneElse(t *testing.T) {
	other := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"instances": int64(3)}}}
	other.SetGroupVersionKind(cnpgClusterGVK)
	other.SetNamespace(testTenant)
	other.SetName(internalDatabaseClusterName)
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantResource(), netEyeResource(), other)
	reconcileTenantRequestAllowingError(t, r)
	if state, message := tenantComponentState(t, c, tenantDatabaseComponentID); state != "failed" || !strings.Contains(message, "was not made by the operator") {
		t.Errorf("database is %q: %q", state, message)
	}
	if got := nested[int64](t, internalCluster(t, c), "spec", "instances"); got != 3 {
		t.Errorf("instances = %d: the Cluster of someone else was changed", got)
	}
}

// Vulnerability management runs on the database of the operator with the role
// that the operator made for it, and no Secret of the user.
func TestVulnerabilityManagementOnTheInternalDatabaseUsesItsGeneratedRole(t *testing.T) {
	tenant := vulnerabilityTenant(true)
	tenant.Spec.Database, tenant.Spec.ClassisServer = nil, nil
	tenant.Spec.VulnerabilityManagement.DBConnection = nil
	r, c := newTenantReconcilerWithVulnerabilityManagement(t, plainNamespace(testTenant), tenant, rdpNetEye())
	reconcileTenant(t, r)
	makeInternalDatabaseReady(t, c)
	reconcileTenant(t, r)

	deployment := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: vulnerabilitymanagement.DeploymentName}, deployment); err != nil {
		t.Fatalf("the module does not run on the Internal database: %v", err)
	}
	container := deployment.Spec.Template.Spec.Containers[0]
	if env := envNamed(container, "VM_DB_HOST"); env == nil || env.Value != "neteye-database-rw."+testTenant+".svc" {
		t.Errorf("VM_DB_HOST = %+v", env)
	}
	var user *corev1.EnvVar
	for i := range container.Env {
		if ref := container.Env[i].ValueFrom; ref != nil && ref.SecretKeyRef != nil && ref.SecretKeyRef.Name == "vulnerability-management-db" && ref.SecretKeyRef.Key == "username" {
			user = &container.Env[i]
		}
	}
	if user == nil {
		t.Errorf("no variable reads the user name from the Secret vulnerability-management-db: %+v", container.Env)
	}
}

func TestMergeManagedRolesKeepsWhatCloudNativePGDefaultedAndWhatIsNotOurs(t *testing.T) {
	desired := []any{map[string]any{"name": "classis", "login": true, "ensure": "present"}}
	live := []any{
		map[string]any{"name": "classis", "login": true, "ensure": "present", "inherit": true, "connectionLimit": int64(-1)},
		map[string]any{"name": "other", "login": true},
	}
	merged, changed := mergeManagedRoles(live, desired)
	if changed || !reflect.DeepEqual(merged, live) {
		t.Errorf("merged = %v, changed = %t; want the live roles as they are", merged, changed)
	}
	merged, changed = mergeManagedRoles(live, []any{map[string]any{"name": "classis", "login": false, "ensure": "present"}})
	if !changed || merged[0].(map[string]any)["login"] != false || merged[0].(map[string]any)["inherit"] != true || len(merged) != 2 {
		t.Errorf("merged = %v, changed = %t; want login changed, the default and the other role kept", merged, changed)
	}
	merged, changed = mergeManagedRoles(nil, desired)
	if !changed || len(merged) != 1 {
		t.Errorf("merged = %v, changed = %t; want the role added", merged, changed)
	}
}

// reconcilerOnAPIServer is a reconciler on a real API server, for the tests that
// check what the operator writes against the schemas of the CRDs.
func reconcilerOnAPIServer(c client.Client) *NetEyeTenantReconciler {
	return &NetEyeTenantReconciler{Client: c, Log: logr.Discard(), Scheme: c.Scheme(), OperatorUsername: testOperatorUsername}
}

func internalTenantOnAPIServer(t *testing.T, c client.Client) *neteye.NetEyeTenant {
	t.Helper()
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testTenant}}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	tenant := &neteye.NetEyeTenant{
		ObjectMeta: metav1.ObjectMeta{Name: testTenant, Namespace: testTenant},
		Spec:       neteye.NetEyeTenantSpec{Version: neteye.CurrentNetEyeVersion, DisplayName: "Default", VulnerabilityManagement: &neteye.NetEyeVulnerabilityManagementSpec{Enabled: true}},
	}
	if err := c.Create(ctx, tenant); err != nil {
		t.Fatalf("create the tenant: %v", err)
	}
	return tenant
}

// ownerReferencesOf lists what the garbage collector would follow from the
// object: the owners of the Cluster, the Databases and the Secrets.
func ownerReferencesOf(t *testing.T, c client.Client) map[string][]metav1.OwnerReference {
	t.Helper()
	ctx := context.Background()
	owners := map[string][]metav1.OwnerReference{"Cluster " + internalDatabaseClusterName: internalCluster(t, c).GetOwnerReferences()}
	for _, database := range internalDatabases(t, c) {
		owners["Database "+database.GetName()] = database.GetOwnerReferences()
	}
	for _, name := range []string{"classis-server-db", "vulnerability-management-db"} {
		secret := &corev1.Secret{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: testTenant, Name: name}, secret); err != nil {
			t.Fatal(err)
		}
		owners["Secret "+name] = secret.OwnerReferences
	}
	return owners
}

// The Cluster, the Databases and the Secrets of the roles pass the schemas of
// CloudNativePG 1.31.0, and the tenant becomes ready once CloudNativePG reports
// the Cluster, the roles and the Databases. They have no owner, so the garbage
// collector, which an envtest API server does not run, has nothing to follow
// when the tenant goes: CloudNativePG gives the Cluster as owner to its volumes,
// and a Cluster that is deleted takes the records with it. A tenant that comes
// back finds them and takes them over.
func TestInternalDatabaseAgainstAPIServer(t *testing.T) {
	c, _, _ := startEnvtestWithCloudNativePG(t, true)
	ctx := context.Background()
	tenant := internalTenantOnAPIServer(t, c)
	if size := tenant.Spec.EffectiveInternalDatabase().EffectiveStorageSize(); size.String() != "10Gi" || tenant.Spec.Database == nil || tenant.Spec.Database.Type != neteye.TenantDatabaseInternal {
		t.Fatalf("the API server did not default the database: %+v", tenant.Spec.Database)
	}
	r := reconcilerOnAPIServer(c)

	result, err := r.reconcileInternalDatabase(ctx, tenant)
	if err != nil || result.State != componentStateProgressing {
		t.Fatalf("first pass = %+v, %v; want progressing", result, err)
	}
	cluster := internalCluster(t, c)
	if got := nested[string](t, cluster, "spec", "storage", "size"); got != "10Gi" || len(roleNames(cluster)) != 2 {
		t.Errorf("Cluster spec = %v", cluster.Object["spec"])
	}
	if got := nested[string](t, cluster, "spec", "imageName"); !strings.HasPrefix(got, "ghcr.io/cloudnative-pg/postgresql:19") {
		t.Errorf("imageName = %q", got)
	}
	if databases := internalDatabases(t, c); len(databases) != 2 {
		t.Fatalf("Databases = %d; want 2", len(databases))
	}
	for name, owners := range ownerReferencesOf(t, c) {
		if len(owners) != 0 {
			t.Errorf("%s has the owners %v: the records would not survive the tenant", name, owners)
		}
	}

	// What CloudNativePG does.
	markClusterReady(cluster)
	if err := c.Status().Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	for _, database := range internalDatabases(t, c) {
		_ = unstructured.SetNestedField(database.Object, true, "status", "applied")
		if err := c.Status().Update(ctx, &database); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Create(ctx, secretWithData("neteye-database-ca", map[string]string{"ca.crt": "ca"})); err != nil {
		t.Fatal(err)
	}
	result, err = r.reconcileInternalDatabase(ctx, tenant)
	if err != nil || result.State != componentStateReady {
		t.Fatalf("second pass = %+v, %v; want ready", result, err)
	}
	// A pass that changes nothing writes nothing, although the API server
	// defaulted fields of the roles that the operator does not set.
	before := internalCluster(t, c)
	if _, err := r.reconcileInternalDatabase(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	if after := internalCluster(t, c); after.GetResourceVersion() != before.GetResourceVersion() {
		t.Errorf("resourceVersion of the Cluster went from %s to %s on a pass without changes", before.GetResourceVersion(), after.GetResourceVersion())
	}

	// The tenant goes, and the database stays with its Secrets, the namespace
	// being kept: when the tenant comes back it takes them over.
	if err := c.Delete(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	uid := before.GetUID()
	if got := internalCluster(t, c); got.GetUID() != uid {
		t.Fatal("the Cluster went with the tenant")
	}
	// What the garbage collector does with the objects that the tenant owns.
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(resources.NetworkPolicyGVK())
	policy.SetNamespace(testTenant)
	policy.SetName(internalDatabaseClusterName)
	if err := c.Delete(ctx, policy); err != nil {
		t.Fatal(err)
	}
	returned := internalTenantOnAPIServer2(t, c)
	result, err = r.reconcileInternalDatabase(ctx, returned)
	if err != nil || result.State != componentStateReady || internalCluster(t, c).GetUID() != uid {
		t.Errorf("the returned tenant: result = %+v, %v; want ready on the same Cluster", result, err)
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testTenant, Name: "classis-server-db"}, secret); err != nil || secret.Type != corev1.SecretTypeBasicAuth || string(secret.Data["username"]) != "classis" || secret.Labels["cnpg.io/reload"] != "true" {
		t.Errorf("Secret = %+v, %v", secret, err)
	}
}

// internalTenantOnAPIServer2 creates the tenant again in its namespace, which
// stays when the tenant goes.
func internalTenantOnAPIServer2(t *testing.T, c client.Client) *neteye.NetEyeTenant {
	t.Helper()
	tenant := &neteye.NetEyeTenant{
		ObjectMeta: metav1.ObjectMeta{Name: testTenant, Namespace: testTenant},
		Spec:       neteye.NetEyeTenantSpec{Version: neteye.CurrentNetEyeVersion, DisplayName: "Default", VulnerabilityManagement: &neteye.NetEyeVulnerabilityManagementSpec{Enabled: true}},
	}
	if err := c.Create(context.Background(), tenant); err != nil {
		t.Fatalf("create the tenant again: %v", err)
	}
	return tenant
}

// Without the CRDs of CloudNativePG the database says so, for the tenant to
// show, and the manager does not watch what the API server does not have.
func TestInternalDatabaseWithoutCloudNativePGAgainstAPIServer(t *testing.T) {
	c, scheme, cfg := startEnvtestWithCloudNativePG(t, false)
	ctx := context.Background()
	tenant := internalTenantOnAPIServer(t, c)

	result, err := reconcilerOnAPIServer(c).reconcileInternalDatabase(ctx, tenant)
	if err != nil || result.Err == nil || result.State != componentStateDegraded || result.Reason != "CloudNativePGNotInstalled" || !strings.Contains(result.Message, "CloudNativePG is not installed") {
		t.Errorf("result = %+v, %v; want degraded because CloudNativePG is not installed", result, err)
	}

	manager, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	if cnpgInstalled(manager) {
		t.Error("the manager sees CloudNativePG on an API server without its CRDs")
	}
	// The client of the manager is the one that the operator runs with.
	timeout, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	go func() { _ = manager.GetCache().Start(timeout) }()
	if !manager.GetCache().WaitForCacheSync(timeout) {
		t.Fatal("the cache does not start")
	}
	result, err = reconcilerOnAPIServer(manager.GetClient()).reconcileInternalDatabase(timeout, tenant)
	if err != nil || result.Reason != "CloudNativePGNotInstalled" {
		t.Errorf("through the client of the manager: result = %+v, %v; want CloudNativePGNotInstalled", result, err)
	}
}

func tenantWithStorage(class, group string) *neteye.NetEyeTenant {
	tenant := tenantResource()
	tenant.Spec.Database = &neteye.TenantDatabaseSpec{Internal: &neteye.TenantInternalDatabaseSpec{StorageClassName: class, VolumeGroup: group}}
	return tenant
}

func storageClassNamed(name string, expansion bool) *storagev1.StorageClass {
	return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: "example.com/csi", AllowVolumeExpansion: &expansion}
}

func TestInternalDatabaseUsesAStorageClassThatExists(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithStorage("fast", ""), netEyeResource(), storageClassNamed("fast", true))
	reconcileTenant(t, r)
	if got := nested[string](t, internalCluster(t, c), "spec", "storage", "storageClass"); got != "fast" {
		t.Errorf("storageClass = %q, want fast", got)
	}
	// The class is the one of the cluster: the operator did not make another.
	classes := &storagev1.StorageClassList{}
	if err := c.List(context.Background(), classes); err != nil || len(classes.Items) != 1 {
		t.Errorf("StorageClasses = %v, %v; want only the one that existed", classes.Items, err)
	}
}

func TestInternalDatabaseWithAMissingStorageClassIsDegraded(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithStorage("absent", ""), netEyeResource())
	reconcileTenantRequestAllowingError(t, r)
	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "failed" || !strings.Contains(message, "StorageClass absent") {
		t.Errorf("database = %q %q, want failed with a message that names the StorageClass absent", state, message)
	}
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(cnpgClusterGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: internalDatabaseClusterName}, cluster); err == nil {
		t.Error("the Cluster exists although its StorageClass does not")
	}
}

func TestInternalDatabaseCreatesTheStorageClassOfAVolumeGroup(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithStorage("neteye-db", "vg_data"), netEyeResource())
	reconcileTenant(t, r)
	class := &storagev1.StorageClass{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "neteye-db"}, class); err != nil {
		t.Fatalf("get the StorageClass: %v", err)
	}
	want := internalDatabaseStorageClassOf(testTenant, "neteye-db", "vg_data")
	if class.Labels[internalDatabaseTenantLabel] != testTenant {
		t.Errorf("labels = %v, want the tenant that created the class", class.Labels)
	}
	if class.Provisioner != "local.csi.openebs.io" || !reflect.DeepEqual(class.Parameters, map[string]string{"storage": "lvm", "volgroup": "vg_data", "fsType": "xfs"}) ||
		*class.ReclaimPolicy != corev1.PersistentVolumeReclaimDelete || *class.VolumeBindingMode != storagev1.VolumeBindingWaitForFirstConsumer || !*class.AllowVolumeExpansion ||
		class.Labels[internalDatabaseManagedLabel] != internalDatabaseManagedValue || len(class.OwnerReferences) != 0 {
		t.Errorf("StorageClass = %+v, want %+v, labeled, without an owner", class, want)
	}
	if got := nested[string](t, internalCluster(t, c), "spec", "storage", "storageClass"); got != "neteye-db" {
		t.Errorf("storageClass = %q, want neteye-db", got)
	}

	// A second pass changes nothing, and the class stays when the tenant goes.
	reconcileTenant(t, r)
	if err := c.Delete(context.Background(), getTenant(t, c, testTenant, testTenant)); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "neteye-db"}, class); err != nil {
		t.Errorf("the StorageClass is gone with the tenant: %v", err)
	}
}

func TestInternalDatabaseDoesNotTouchAStorageClassThatIsNotItsOwn(t *testing.T) {
	foreign := internalDatabaseStorageClassOf(testTenant, "neteye-db", "vg_data")
	foreign.Labels = nil
	other := internalDatabaseStorageClassOf(testTenant, "neteye-db", "vg_other")
	for name, class := range map[string]*storagev1.StorageClass{"not made by the operator": foreign, "other parameters": other} {
		r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithStorage("neteye-db", "vg_data"), netEyeResource(), class.DeepCopy())
		reconcileTenantRequestAllowingError(t, r)
		state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
		if state != "failed" || !strings.Contains(message, "StorageClass neteye-db") {
			t.Errorf("%s: database = %q %q, want failed with a message that names the StorageClass", name, state, message)
		}
		if name == "not made by the operator" && !strings.Contains(message, "exists and was not made by the operator") {
			t.Errorf("%s: message = %q", name, message)
		}
		live := &storagev1.StorageClass{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: "neteye-db"}, live); err != nil || !reflect.DeepEqual(live.Parameters, class.Parameters) || !reflect.DeepEqual(live.Labels, class.Labels) {
			t.Errorf("%s: the StorageClass changed: %+v, %v", name, live, err)
		}
	}
}

func TestInternalDatabaseDoesNotGrowOnAStorageClassThatCannotExpand(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithStorage("fixed", ""), netEyeResource(), storageClassNamed("fixed", false))
	reconcileTenant(t, r)
	grown := getTenant(t, c, testTenant, testTenant)
	grown.Spec.Database.Internal.StorageSize = resource.MustParse("20Gi")
	if err := c.Update(context.Background(), grown); err != nil {
		t.Fatal(err)
	}
	reconcileTenantRequestAllowingError(t, r)
	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "failed" || !strings.Contains(message, "StorageClass fixed") || !strings.Contains(message, "expansion") {
		t.Errorf("database = %q %q, want failed because the StorageClass fixed cannot expand", state, message)
	}
	if size := nested[string](t, internalCluster(t, c), "spec", "storage", "size"); size != "10Gi" {
		t.Errorf("size = %q, want 10Gi kept", size)
	}
}

func TestInternalDatabaseGrowsOnTheDefaultStorageClassThatCanExpand(t *testing.T) {
	class := storageClassNamed("standard", true)
	class.Annotations = map[string]string{defaultStorageClassAnnotation: "true"}
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantResource(), netEyeResource(), class)
	reconcileTenant(t, r)
	if _, found, _ := unstructured.NestedString(internalCluster(t, c).Object, "spec", "storage", "storageClass"); found {
		t.Error("the Cluster names a StorageClass: it must use the default of the cluster")
	}
	grown := getTenant(t, c, testTenant, testTenant)
	grown.Spec.Database = &neteye.TenantDatabaseSpec{Internal: &neteye.TenantInternalDatabaseSpec{StorageSize: resource.MustParse("20Gi")}}
	if err := c.Update(context.Background(), grown); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	if size := nested[string](t, internalCluster(t, c), "spec", "storage", "size"); size != "20Gi" {
		t.Errorf("size = %q, want 20Gi", size)
	}
}

// A volume group without a name for the class makes the operator create the
// class of the tenant, and the Cluster uses it.
func TestInternalDatabaseCreatesTheStorageClassOfTheTenantForAVolumeGroup(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithStorage("", "vg01"), netEyeResource())
	reconcileTenant(t, r)
	name := testTenant + "-database"
	class := &storagev1.StorageClass{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, class); err != nil || class.Parameters["volgroup"] != "vg01" || class.Labels[internalDatabaseTenantLabel] != testTenant {
		t.Fatalf("StorageClass %s = %+v, %v; want one of the tenant on the volume group vg01", name, class, err)
	}
	if got := nested[string](t, internalCluster(t, c), "spec", "storage", "storageClass"); got != name {
		t.Errorf("storageClass = %q, want %s", got, name)
	}
}

// A database name that ends with an underscore still gives the name of a
// Database that Kubernetes accepts, and two names never give the same one.
func TestInternalDatabaseObjectNamesAreValid(t *testing.T) {
	seen := map[string]string{}
	for _, name := range []string{"classis", "classis_", "classis__", "_classis", "a_b", "a__b", "_"} {
		object := internalDatabaseService{Database: name}.ObjectName()
		if errs := apimachineryvalidation.NameIsDNSSubdomain(object, false); len(errs) > 0 {
			t.Errorf("database %q gives the invalid name %q: %v", name, object, errs)
		}
		if other, found := seen[object]; found {
			t.Errorf("databases %q and %q give the same name %q", other, name, object)
		}
		seen[object] = name
	}
}

// The names of the roles are quoted in pg_hba, so that a name that is a keyword
// is a name.
func TestInternalDatabaseHBAQuotesTheNames(t *testing.T) {
	rules := internalDatabaseHBA([]internalDatabaseService{{Name: "classis-server", Database: "all"}})
	if rules[0] != `hostssl "all" "all" all scram-sha-256` {
		t.Errorf("rule = %v, want the names quoted", rules[0])
	}
}

// A tenant that is created again takes over a Cluster that has grown: the
// volume does not shrink to the default.
func TestInternalDatabaseKeepsTheLargerVolumeOfAClusterItTakesOver(t *testing.T) {
	tenant := tenantResource()
	tenant.Spec.Database = &neteye.TenantDatabaseSpec{Internal: &neteye.TenantInternalDatabaseSpec{StorageSize: resource.MustParse("40Gi")}}
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenant, netEyeResource())
	reconcileTenant(t, r)

	again := getTenant(t, c, testTenant, testTenant)
	again.Spec.Database = nil
	if err := c.Update(context.Background(), again); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	if size := nested[string](t, internalCluster(t, c), "spec", "storage", "size"); size != "40Gi" {
		t.Errorf("size = %q, want the 40Gi of the Cluster kept", size)
	}
}

func TestInternalDatabaseRefusesTwoServicesOnOneDatabase(t *testing.T) {
	tenant := tenantResource()
	tenant.Spec.VulnerabilityManagement = &neteye.NetEyeVulnerabilityManagementSpec{Enabled: true, DBConnection: &neteye.VulnerabilityManagementDBConnectionSpec{DBName: "classis"}}
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenant, netEyeResource())
	reconcileTenantRequestAllowingError(t, r)
	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "failed" || !strings.Contains(message, "same database name") {
		t.Errorf("database = %q %q, want failed because two services share a database", state, message)
	}
}

// The class of a volume cannot change: a tenant that asks for another class
// than the one of the Cluster says so, and leaves the Cluster alone.
func TestInternalDatabaseRefusesAnotherStorageClassThanTheClusterHas(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithStorage("fast", ""), netEyeResource(), storageClassNamed("fast", true), storageClassNamed("slow", true))
	reconcileTenant(t, r)

	again := getTenant(t, c, testTenant, testTenant)
	again.Spec.Database.Internal.StorageClassName = "slow"
	if err := c.Update(context.Background(), again); err != nil {
		t.Fatal(err)
	}
	reconcileTenantRequestAllowingError(t, r)
	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "failed" || !strings.Contains(message, "uses the StorageClass fast") || !strings.Contains(message, "asks for slow") {
		t.Errorf("database = %q %q, want failed because the class differs from the one of the Cluster", state, message)
	}
	if got := nested[string](t, internalCluster(t, c), "spec", "storage", "storageClass"); got != "fast" {
		t.Errorf("storageClass = %q, want fast kept", got)
	}
}

func tenantWithInstances(n int32) *neteye.NetEyeTenant {
	tenant := tenantResource()
	tenant.Spec.Database = &neteye.TenantDatabaseSpec{Internal: &neteye.TenantInternalDatabaseSpec{Instances: n}}
	return tenant
}

func TestInternalDatabaseHasOneInstanceByDefault(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantResource(), netEyeResource())
	reconcileTenant(t, r)
	cluster := internalCluster(t, c)
	if got := nested[int64](t, cluster, "spec", "instances"); got != 1 {
		t.Errorf("instances = %d, want 1", got)
	}
	if got := nested[string](t, cluster, "spec", "affinity", "podAntiAffinityType"); got != "required" {
		t.Errorf("podAntiAffinityType = %q, want required", got)
	}
}

// More than one instance each get a node of their own, and the number follows
// the spec in both directions. The anti-affinity does not change with it, or
// CloudNativePG would restart the primary to apply the new pod template.
func TestInternalDatabaseFollowsTheNumberOfInstances(t *testing.T) {
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource())
	reconcileTenant(t, r)
	cluster := internalCluster(t, c)
	if got := nested[int64](t, cluster, "spec", "instances"); got != 2 {
		t.Errorf("instances = %d, want 2", got)
	}
	if got := nested[string](t, cluster, "spec", "affinity", "podAntiAffinityType"); got != "required" {
		t.Errorf("podAntiAffinityType = %q, want required", got)
	}

	for _, want := range []int32{1, 3} {
		again := getTenant(t, c, testTenant, testTenant)
		again.Spec.Database.Internal.Instances = want
		if err := c.Update(context.Background(), again); err != nil {
			t.Fatal(err)
		}
		reconcileTenant(t, r)
		cluster = internalCluster(t, c)
		if got := nested[int64](t, cluster, "spec", "instances"); got != int64(want) {
			t.Errorf("instances = %d, want %d", got, want)
		}
		if got := nested[string](t, cluster, "spec", "affinity", "podAntiAffinityType"); got != "required" {
			t.Errorf("with %d instances podAntiAffinityType = %q, want required", want, got)
		}
		if got := nested[map[string]any](t, cluster, "spec", "affinity"); !reflect.DeepEqual(got, map[string]any{"podAntiAffinityType": "required"}) {
			t.Errorf("with %d instances affinity = %v, want only the required anti-affinity", want, got)
		}
	}
}

func databasePod(name, node string, age time.Duration, message string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: name, Labels: map[string]string{internalDatabaseClusterLabel: internalDatabaseClusterName}, CreationTimestamp: metav1.NewTime(time.Now().Add(-age))},
		Status:     corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: message}}},
	}
}

// A pod that no node can take, with more instances than nodes, makes the
// database Degraded with the reason, once it has waited, and not before.
func TestInternalDatabaseSaysWhenAnInstanceCannotBeScheduled(t *testing.T) {
	young := databasePod("neteye-database-2", "", time.Second, "0/1 nodes are available")
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource(), young)
	reconcileTenant(t, r)
	if state, _ := tenantComponentState(t, c, tenantDatabaseComponentID); state != "waiting" {
		t.Errorf("database = %q with a pod that has just started waiting, want waiting", state)
	}

	r, c = newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenantWithInstances(2), netEyeResource(), databasePod("neteye-database-2", "", time.Hour, "0/1 nodes are available: 1 node(s) didn't match pod anti-affinity rules"))
	reconcileTenantRequestAllowingError(t, r)
	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "failed" || !strings.Contains(message, "neteye-database-2") || !strings.Contains(message, "anti-affinity") || !strings.Contains(message, "every one needs a node of its own") {
		t.Errorf("database = %q %q, want failed because an instance cannot be scheduled", state, message)
	}
}

// A volume that stays Pending on the node of its pod names the volume group.
func TestInternalDatabaseSaysWhenAVolumeStaysPending(t *testing.T) {
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: "neteye-database-2", Labels: map[string]string{internalDatabaseClusterLabel: internalDatabaseClusterName},
			Annotations: map[string]string{selectedNodeAnnotation: "node-b"}, CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour))},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
	}
	tenant := tenantWithStorage("", "vg01")
	tenant.Spec.Database.Internal.Instances = 2
	r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenant, netEyeResource(), claim, workerNode("node-b", true, false))
	reconcileTenantRequestAllowingError(t, r)
	state, message := tenantComponentState(t, c, tenantDatabaseComponentID)
	if state != "failed" || !strings.Contains(message, "neteye-database-2") || !strings.Contains(message, "node-b") || !strings.Contains(message, "volume group vg01") {
		t.Errorf("database = %q %q, want failed because a volume is Pending for the volume group", state, message)
	}
}

// workerNode is a node that takes pods, ready or not, cordoned or not.
func workerNode(name string, ready, cordoned bool) *corev1.Node {
	status := corev1.ConditionTrue
	if !ready {
		status = corev1.ConditionFalse
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{Unschedulable: cordoned},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}},
	}
}
