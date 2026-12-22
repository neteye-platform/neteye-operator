// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/resources"
)

const testTenant = "neteye-tenant-2bh46bfv"

func tenantScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := neteye.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func tenantResource() *neteye.NetEyeTenant {
	return &neteye.NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: testTenant, UID: "tenant-uid", Generation: 1}, Spec: neteye.NetEyeTenantSpec{Version: neteye.CurrentNetEyeVersion, DisplayName: "Default"}}
}

// plainNamespace is a namespace as the installer creates it: without the tenant
// metadata, which only the operator sets.
func plainNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

// tenantNamespacePolicyObjects returns the admission policy and its binding as
// TenantNamespacePolicy writes them: controlled by the NetEyeTenant CRD, with a
// binding that denies.
func tenantNamespacePolicyObjects() []client.Object {
	return append([]client.Object{tenantCRD()}, tenantAdmissionPolicyObjects(tenantNamespacePolicy(testOperatorUsername))...)
}

func tenantAdmissionPolicyObjects(p tenantAdmissionPolicy) []client.Object {
	owner := metav1.OwnerReference{APIVersion: customResourceDefinitionGVK.GroupVersion().String(), Kind: customResourceDefinitionGVK.Kind, Name: netEyeTenantCRDName, UID: "crd-uid", Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(false)}
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(validatingAdmissionPolicyGVK)
	policy.SetName(p.name)
	policy.SetOwnerReferences([]metav1.OwnerReference{owner})
	policy.Object["spec"] = p.spec
	binding := &unstructured.Unstructured{}
	binding.SetGroupVersionKind(validatingAdmissionPolicyBindingGVK)
	binding.SetName(p.name)
	binding.SetOwnerReferences([]metav1.OwnerReference{owner})
	binding.Object["spec"] = tenantAdmissionPolicyBindingSpec(p.name)
	return []client.Object{policy, binding}
}

// tenantCRD is the NetEyeTenant CRD that controls the policy objects.
func tenantCRD() *unstructured.Unstructured {
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(customResourceDefinitionGVK)
	crd.SetName(netEyeTenantCRDName)
	crd.SetUID("crd-uid")
	return crd
}

// newTenantReconciler builds a reconciler on a fake cluster where the tenant
// admission policies are in place.
func newTenantReconciler(t *testing.T, objects ...client.Object) (*NetEyeTenantReconciler, client.Client) {
	t.Helper()
	return newTenantReconcilerWithoutPolicy(t, append(tenantNamespacePolicyObjects(), objects...)...)
}

// newTenantReconcilerWithoutPolicy builds a reconciler on a fake cluster that
// contains only the given objects. The cluster has a CloudNativePG that is
// quick: it makes every Cluster and Database that the operator writes ready at
// once, and a kubelet that rolls out the Classis Server at once, so that the
// tests of the other components need not wait for what every tenant runs.
func newTenantReconcilerWithoutPolicy(t *testing.T, objects ...client.Object) (*NetEyeTenantReconciler, client.Client) {
	t.Helper()
	return newFakeTenantReconciler(t, true, true, objects...)
}

// newTenantReconcilerWithSlowDatabase is newTenantReconciler on a cluster whose
// CloudNativePG does nothing: the tests make the database ready themselves.
func newTenantReconcilerWithSlowDatabase(t *testing.T, objects ...client.Object) (*NetEyeTenantReconciler, client.Client) {
	t.Helper()
	return newFakeTenantReconciler(t, false, true, append(tenantNamespacePolicyObjects(), objects...)...)
}

// newTenantReconcilerWithSlowRollout is newTenantReconciler on a cluster whose
// kubelet rolls out no Deployment of the Classis Server.
func newTenantReconcilerWithSlowRollout(t *testing.T, objects ...client.Object) (*NetEyeTenantReconciler, client.Client) {
	t.Helper()
	return newFakeTenantReconciler(t, true, false, append(tenantNamespacePolicyObjects(), objects...)...)
}

func newFakeTenantReconciler(t *testing.T, quickDatabase, quickRollout bool, objects ...client.Object) (*NetEyeTenantReconciler, client.Client) {
	t.Helper()
	scheme := tenantScheme(t)
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&neteye.NetEyeTenant{})
	if quickDatabase {
		quick := quickCloudNativePG
		if !quickRollout {
			quick = func(ctx context.Context, c client.WithWatch, obj client.Object) {
				if _, ok := obj.(*appsv1.Deployment); !ok {
					quickCloudNativePG(ctx, c, obj)
				}
			}
		}
		builder = builder.WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				quick(ctx, c, obj)
				if err := c.Create(ctx, obj, opts...); err != nil {
					return err
				}
				if cluster, ok := obj.(*unstructured.Unstructured); ok && cluster.GroupVersionKind() == cnpgClusterGVK {
					ca := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cluster.GetNamespace(), Name: cluster.GetName() + "-ca"}, Data: map[string][]byte{"ca.crt": []byte("ca")}}
					return client.IgnoreAlreadyExists(c.Create(ctx, ca))
				}
				return nil
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				quick(ctx, c, obj)
				return c.Update(ctx, obj, opts...)
			},
		})
	}
	c := builder.Build()
	return &NetEyeTenantReconciler{Client: c, Log: logr.Discard(), Scheme: scheme, OperatorUsername: testOperatorUsername}, c
}

// quickCloudNativePG writes the status that CloudNativePG gives a Cluster, or a
// Database, that works, and the one of a rolled out Classis Server.
func quickCloudNativePG(_ context.Context, _ client.WithWatch, obj client.Object) {
	switch object := obj.(type) {
	case *unstructured.Unstructured:
		switch object.GroupVersionKind() {
		case cnpgClusterGVK:
			markClusterReady(object)
		case cnpgDatabaseGVK:
			_ = unstructured.SetNestedField(object.Object, true, "status", "applied")
		}
	case *appsv1.Deployment:
		// Every tenant runs the Classis Server, and no kubelet rolls it out.
		if object.Name == classisServerName {
			replicas := ptr.Deref(object.Spec.Replicas, 1)
			object.Status = appsv1.DeploymentStatus{ObservedGeneration: object.Generation, Replicas: replicas, UpdatedReplicas: replicas, ReadyReplicas: replicas, AvailableReplicas: replicas}
		}
	}
}

// markClusterReady writes the status of a Cluster that CloudNativePG made
// ready, with the roles of its spec reconciled.
func markClusterReady(cluster *unstructured.Unstructured) {
	reconciled := []any{}
	roles, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "managed", "roles")
	for _, role := range roles {
		reconciled = append(reconciled, role.(map[string]any)["name"])
	}
	instances, found, _ := unstructured.NestedInt64(cluster.Object, "spec", "instances")
	if !found {
		instances = 1
	}
	_ = unstructured.SetNestedField(cluster.Object, "Cluster in healthy state", "status", "phase")
	_ = unstructured.SetNestedField(cluster.Object, instances, "status", "instances")
	_ = unstructured.SetNestedField(cluster.Object, instances, "status", "readyInstances")
	_ = unstructured.SetNestedField(cluster.Object, "neteye-database-1", "status", "currentPrimary")
	_ = unstructured.SetNestedField(cluster.Object, "neteye-database-1", "status", "targetPrimary")
	_ = unstructured.SetNestedSlice(cluster.Object, []any{map[string]any{"type": "Ready", "status": "True", "reason": "ClusterIsReady", "message": "Cluster is Ready", "lastTransitionTime": "2026-12-21T12:00:00Z"}}, "status", "conditions")
	_ = unstructured.SetNestedSlice(cluster.Object, reconciled, "status", "managedRolesStatus", "byStatus", "reconciled")
}

func reconcileTenantRequest(t *testing.T, r *NetEyeTenantReconciler, namespace, name string) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), requestFor(&neteye.NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})); err != nil {
		t.Fatalf("reconcile tenant: %v", err)
	}
}

func reconcileTenant(t *testing.T, r *NetEyeTenantReconciler) {
	t.Helper()
	reconcileTenantRequest(t, r, testTenant, testTenant)
}

func getTenant(t *testing.T, c client.Client, namespace, name string) *neteye.NetEyeTenant {
	t.Helper()
	tenant := &neteye.NetEyeTenant{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, tenant); err != nil {
		t.Fatal(err)
	}
	return tenant
}

func getNamespace(t *testing.T, c client.Client, name string) *corev1.Namespace {
	t.Helper()
	namespace := &corev1.Namespace{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, namespace); err != nil {
		t.Fatal(err)
	}
	return namespace
}

func defaultDenyPolicy(t *testing.T, c client.Client, namespace string) *unstructured.Unstructured {
	t.Helper()
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(resources.NetworkPolicyGVK())
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: resources.TenantDefaultDenyPolicyName}, policy); err != nil {
		t.Fatalf("default-deny policy of namespace %q: %v", namespace, err)
	}
	return policy
}

// assertTenantPhase checks the phase of the tenant and that its message
// contains want.
func assertTenantPhase(t *testing.T, tenant *neteye.NetEyeTenant, phase neteye.NetEyePhase, want string) {
	t.Helper()
	if tenant.Status.Phase != phase || !strings.Contains(tenant.Status.Message, want) {
		t.Errorf("phase = %q, message = %q; want %q with a message that contains %q", tenant.Status.Phase, tenant.Status.Message, phase, want)
	}
}

func TestNetEyeTenantPreparesItsNamespace(t *testing.T) {
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource())
	reconcileTenant(t, r)

	namespace := getNamespace(t, c, testTenant)
	if namespace.Labels[neteye.TenantLabel] != testTenant || namespace.Annotations[neteye.TenantDisplayNameAnnotation] != "Default" {
		t.Errorf("namespace labels = %v, annotations = %v", namespace.Labels, namespace.Annotations)
	}

	policy := defaultDenyPolicy(t, c, testTenant)
	spec, _, _ := unstructured.NestedMap(policy.Object, "spec")
	if want := map[string]any{"podSelector": map[string]any{}, "policyTypes": []any{"Ingress", "Egress"}}; !reflect.DeepEqual(spec, want) {
		t.Errorf("default-deny spec = %v, want every Pod selected with ingress and egress denied", spec)
	}
	if owners := policy.GetOwnerReferences(); len(owners) != 1 || owners[0].Kind != "NetEyeTenant" || owners[0].UID != "tenant-uid" {
		t.Errorf("default-deny policy owners = %#v, want the tenant", owners)
	}

	tenant := getTenant(t, c, testTenant, testTenant)
	if !slices.Contains(tenant.Finalizers, NetEyeTenantFinalizer) {
		t.Error("tenant finalizer missing")
	}
	assertTenantPhase(t, tenant, neteye.PhaseReady, "All components are ready")
	if tenant.Status.ObservedGeneration != tenant.Generation || tenant.Status.CurrentVersion != neteye.CurrentNetEyeVersion {
		t.Errorf("status = %#v, want the current generation and the completed version", tenant.Status)
	}
}

func TestNetEyeTenantDisplayNameChangeReachesTheNamespace(t *testing.T) {
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource())
	reconcileTenant(t, r)

	tenant := getTenant(t, c, testTenant, testTenant)
	tenant.Spec.DisplayName = "Würth Italy"
	if err := c.Update(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	if got := getNamespace(t, c, testTenant).Annotations[neteye.TenantDisplayNameAnnotation]; got != "Würth Italy" {
		t.Errorf("namespace display name annotation = %q", got)
	}
}

func TestNetEyeTenantRefusesToAdoptAForeignNetworkPolicy(t *testing.T) {
	foreign := &unstructured.Unstructured{}
	foreign.SetGroupVersionKind(resources.NetworkPolicyGVK())
	foreign.SetNamespace(testTenant)
	foreign.SetName(resources.TenantDefaultDenyPolicyName)
	foreign.Object["spec"] = map[string]any{"podSelector": map[string]any{}}
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource(), foreign)
	reconcileTenant(t, r)

	tenant := getTenant(t, c, testTenant, testTenant)
	assertTenantPhase(t, tenant, neteye.PhaseFailed, "namespace: failed to apply the default-deny network policy")
	if tenant.Status.CurrentVersion != "" {
		t.Errorf("current version = %q, want none while the install fails", tenant.Status.CurrentVersion)
	}
	if spec, _, _ := unstructured.NestedMap(defaultDenyPolicy(t, c, testTenant).Object, "spec"); !reflect.DeepEqual(spec, foreign.Object["spec"]) {
		t.Errorf("a network policy the tenant does not own was changed: %v", spec)
	}
}

func TestNetEyeTenantWaitsForTheNamespaceAdmissionPolicy(t *testing.T) {
	policyOnly := tenantNamespacePolicyObjects()[:2]
	denyless := tenantNamespacePolicyObjects()
	denyless[2].(*unstructured.Unstructured).Object["spec"] = map[string]any{"policyName": TenantNamespacePolicyName, "validationActions": []any{"Audit"}}
	permissive := tenantNamespacePolicyObjects()
	permissiveSpec := tenantNamespacePolicySpec(testOperatorUsername)
	permissiveSpec["validations"] = []any{map[string]any{"expression": "true"}}
	permissive[1].(*unstructured.Unstructured).Object["spec"] = permissiveSpec
	otherExemption := tenantNamespacePolicyObjects()
	otherExemption[1].(*unstructured.Unstructured).Object["spec"] = tenantNamespacePolicySpec("system:serviceaccount:default:default")
	for name, objects := range map[string][]client.Object{
		"no policy":                 {tenantCRD()},
		"no binding":                policyOnly,
		"binding does not deny":     denyless,
		"policy validates nothing":  permissive,
		"policy exempts other user": otherExemption,
	} {
		t.Run(name, func(t *testing.T) {
			r, c := newTenantReconcilerWithoutPolicy(t, append(objects, plainNamespace(testTenant), tenantResource())...)
			reconcileTenant(t, r)

			assertTenantPhase(t, getTenant(t, c, testTenant, testTenant), neteye.PhaseInstalling, "that protects the tenant metadata")
		})
	}
}

func TestNetEyeTenantWithoutTheOperatorUsernameIsNotReady(t *testing.T) {
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource())
	r.OperatorUsername = ""
	reconcileTenant(t, r)

	assertTenantPhase(t, getTenant(t, c, testTenant, testTenant), neteye.PhaseInstalling, "the operator username is unknown")
}

func TestNetEyeTenantReportsAForeignNamespaceAdmissionPolicy(t *testing.T) {
	for _, gvk := range []schema.GroupVersionKind{validatingAdmissionPolicyGVK, validatingAdmissionPolicyBindingGVK} {
		t.Run(gvk.Kind, func(t *testing.T) {
			objects := tenantNamespacePolicyObjects()
			for _, object := range objects {
				if object.GetObjectKind().GroupVersionKind() == gvk {
					object.SetOwnerReferences(nil)
				}
			}
			r, c := newTenantReconcilerWithoutPolicy(t, append(objects, plainNamespace(testTenant), tenantResource())...)
			reconcileTenant(t, r)

			assertTenantPhase(t, getTenant(t, c, testTenant, testTenant), neteye.PhaseFailed, "is not controlled by")
		})
	}
}

func TestTenantNamespacePolicyCheckAcceptsDefaultsOutsideTheScope(t *testing.T) {
	// The check works on the specs directly: a fake client drops the fields
	// that its scheme does not know, so a test through it would not see them.
	desired := tenantNamespacePolicySpec(testOperatorUsername)
	live := tenantNamespacePolicySpec(testOperatorUsername)
	live["futureDefault"] = "value"
	live["validations"].([]any)[0].(map[string]any)["futureDefault"] = "value"
	if !containsSpec(live, desired) || !sameScope(live, desired) {
		t.Error("a policy with defaults outside the scope does not count as enforced")
	}
}

func TestTenantNamespacePolicyCheckRefusesAnyChangeOfTheScope(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"default added to the match constraints": func(spec map[string]any) {
			spec["matchConstraints"].(map[string]any)["futureDefault"] = "value"
		},
		"narrowed namespace selector": func(spec map[string]any) {
			spec["matchConstraints"].(map[string]any)["namespaceSelector"] = map[string]any{"matchLabels": map[string]any{"protected": "true"}}
		},
		"parameter kind": func(spec map[string]any) {
			spec["paramKind"] = map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			live := tenantNamespacePolicySpec(testOperatorUsername)
			change(live)
			if sameScope(live, tenantNamespacePolicySpec(testOperatorUsername)) {
				t.Error("the changed policy counts as enforced")
			}
		})
	}
	binding := tenantAdmissionPolicyBindingSpec(TenantNamespacePolicyName)
	binding["paramRef"] = map[string]any{"name": "params", "parameterNotFoundAction": "Allow"}
	if sameScope(binding, tenantAdmissionPolicyBindingSpec(TenantNamespacePolicyName)) {
		t.Error("a binding with a parameter reference counts as enforced")
	}
}

func TestNetEyeTenantReportsAPolicyOfAnEarlierCRD(t *testing.T) {
	// After the CRD is created again, the old policy objects still name the
	// old CRD and garbage collection removes them.
	objects := tenantNamespacePolicyObjects()
	objects[0].SetUID("new-crd-uid")
	r, c := newTenantReconcilerWithoutPolicy(t, append(objects, plainNamespace(testTenant), tenantResource())...)
	reconcileTenant(t, r)
	assertTenantPhase(t, getTenant(t, c, testTenant, testTenant), neteye.PhaseFailed, "is not controlled by")
}

func TestNetEyeTenantReportsAMissingNamespace(t *testing.T) {
	r, c := newTenantReconciler(t, tenantResource())
	reconcileTenant(t, r)
	assertTenantPhase(t, getTenant(t, c, testTenant, testTenant), neteye.PhaseFailed, "namespace: get namespace")
}

func TestNetEyeTenantThatBypassedAdmissionChangesNothing(t *testing.T) {
	for name, test := range map[string]struct {
		tenant *neteye.NetEyeTenant
		want   string
	}{
		"other namespace": {&neteye.NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Namespace: neteye.NetEyeNamespace, Name: testTenant}, Spec: neteye.NetEyeTenantSpec{Version: neteye.CurrentNetEyeVersion, DisplayName: "Default"}}, "must equal metadata.name"},
		"invalid name":    {&neteye.NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "acme"}, Spec: neteye.NetEyeTenantSpec{Version: neteye.CurrentNetEyeVersion, DisplayName: "Default"}}, "does not match"},
	} {
		tenant := test.tenant
		t.Run(name, func(t *testing.T) {
			r, c := newTenantReconciler(t, plainNamespace(tenant.Namespace), tenant)
			reconcileTenantRequest(t, r, tenant.Namespace, tenant.Name)

			if labels := getNamespace(t, c, tenant.Namespace).Labels; labels[neteye.TenantLabel] != "" {
				t.Errorf("namespace %q was marked as a tenant namespace", tenant.Namespace)
			}
			stored := getTenant(t, c, tenant.Namespace, tenant.Name)
			if len(stored.Finalizers) != 0 {
				t.Errorf("finalizers = %v", stored.Finalizers)
			}
			assertTenantPhase(t, stored, neteye.PhaseFailed, test.want)
		})
	}
}

func TestNetEyeTenantDeletionRemovesTheTenantMetadataAndKeepsTheNamespace(t *testing.T) {
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource())
	reconcileTenant(t, r)
	if err := c.Delete(context.Background(), getTenant(t, c, testTenant, testTenant)); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)

	namespace := getNamespace(t, c, testTenant)
	if _, labeled := namespace.Labels[neteye.TenantLabel]; labeled {
		t.Error("tenant label left on the namespace")
	}
	if _, annotated := namespace.Annotations[neteye.TenantDisplayNameAnnotation]; annotated {
		t.Error("display name annotation left on the namespace")
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: testTenant}, &neteye.NetEyeTenant{}); err == nil {
		t.Error("tenant finalizer was not removed")
	}
}

func TestNetEyeTenantDeletionLeavesTheMetadataOfAnotherTenant(t *testing.T) {
	namespace := plainNamespace(testTenant)
	namespace.Labels = map[string]string{neteye.TenantLabel: "neteye-tenant-aaaaaaaa"}
	namespace.Annotations = map[string]string{neteye.TenantDisplayNameAnnotation: "Other"}
	tenant := tenantResource()
	tenant.Finalizers = []string{NetEyeTenantFinalizer}
	r, c := newTenantReconciler(t, namespace, tenant)
	if err := c.Delete(context.Background(), getTenant(t, c, testTenant, testTenant)); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)

	if got := getNamespace(t, c, testTenant); got.Labels[neteye.TenantLabel] != "neteye-tenant-aaaaaaaa" || got.Annotations[neteye.TenantDisplayNameAnnotation] != "Other" {
		t.Errorf("metadata of another tenant changed: labels %v, annotations %v", got.Labels, got.Annotations)
	}
}

func TestNetEyeTenantDeletionOfAnInvalidTenantChangesNoNamespace(t *testing.T) {
	// A tenant in the wrong namespace that got a finalizer by hand must not
	// remove the metadata of the tenant that owns that namespace.
	namespace := plainNamespace(testTenant)
	namespace.Labels = map[string]string{neteye.TenantLabel: testTenant}
	namespace.Annotations = map[string]string{neteye.TenantDisplayNameAnnotation: "Default"}
	invalid := &neteye.NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: "neteye-tenant-aaaaaaaa", Finalizers: []string{NetEyeTenantFinalizer}}, Spec: neteye.NetEyeTenantSpec{Version: neteye.CurrentNetEyeVersion, DisplayName: "Other"}}
	r, c := newTenantReconciler(t, namespace, invalid)
	if err := c.Delete(context.Background(), invalid); err != nil {
		t.Fatal(err)
	}
	reconcileTenantRequest(t, r, testTenant, invalid.Name)

	if got := getNamespace(t, c, testTenant); got.Labels[neteye.TenantLabel] != testTenant || got.Annotations[neteye.TenantDisplayNameAnnotation] != "Default" {
		t.Errorf("deleting an invalid tenant changed the namespace: labels %v, annotations %v", got.Labels, got.Annotations)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: invalid.Name}, &neteye.NetEyeTenant{}); err == nil {
		t.Error("finalizer of the invalid tenant was not removed")
	}
}

func TestNetEyeTenantDeletionReadsTheNamespaceFromTheAPIServer(t *testing.T) {
	// The cache can still show the namespace without the metadata that the
	// first reconciliation wrote. The deletion must not trust it.
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource())
	reconcileTenant(t, r)
	r.Client = staleNamespaceClient{Client: c}
	r.APIReader = c
	if err := c.Delete(context.Background(), getTenant(t, c, testTenant, testTenant)); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	if _, labeled := getNamespace(t, c, testTenant).Labels[neteye.TenantLabel]; labeled {
		t.Error("tenant label left on the namespace after a stale cache read")
	}
}

// staleNamespaceClient returns every namespace without labels and
// annotations, like a cache that has not seen the last change yet.
type staleNamespaceClient struct {
	client.Client
}

func (c staleNamespaceClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if namespace, ok := obj.(*corev1.Namespace); ok {
		namespace.Labels, namespace.Annotations = nil, nil
	}
	return nil
}

func TestNetEyeTenantDeletionWithTheNamespaceAlreadyGone(t *testing.T) {
	r, c := newTenantReconciler(t, plainNamespace(testTenant), tenantResource())
	reconcileTenant(t, r)
	if err := c.Delete(context.Background(), getNamespace(t, c, testTenant)); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(context.Background(), getTenant(t, c, testTenant, testTenant)); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: testTenant}, &neteye.NetEyeTenant{}); err == nil {
		t.Error("tenant finalizer was not removed")
	}
}

func TestTenantForNamespaceMapsOnlyTenantNamespaces(t *testing.T) {
	if requests := tenantForNamespace(context.Background(), plainNamespace(testTenant)); len(requests) != 1 || requests[0].Namespace != testTenant || requests[0].Name != testTenant {
		t.Errorf("requests for a tenant namespace = %v", requests)
	}
	if requests := tenantForNamespace(context.Background(), plainNamespace("kube-system")); len(requests) != 0 {
		t.Errorf("requests for another namespace = %v", requests)
	}
}

func TestTenantComponentPhaseIsStableAcrossComponentOrder(t *testing.T) {
	results := map[componentID]componentResult{
		"zeta":  {State: componentStateProgressing, Message: "z"},
		"alpha": {State: componentStateBlocked, Message: "a"},
		"beta":  {State: componentStateDegraded, Message: "b"},
		"delta": {State: componentStateDegraded, Message: "d"},
		"gamma": {State: componentStateReady, Message: "g"},
	}
	for range 20 {
		if phase, message := tenantComponentPhase(results); phase != neteye.PhaseFailed || message != "Failed components: beta: b; delta: d" {
			t.Fatalf("phase = %q, message = %q", phase, message)
		}
	}
	delete(results, "beta")
	delete(results, "delta")
	for range 20 {
		if phase, message := tenantComponentPhase(results); phase != neteye.PhaseNotReady || message != "Waiting for components: alpha: a; zeta: z" {
			t.Fatalf("phase = %q, message = %q", phase, message)
		}
	}
}
