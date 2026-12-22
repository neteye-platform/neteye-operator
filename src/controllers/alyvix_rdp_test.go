// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/alyvix"
	"github.com/neteye-platform/neteye-operator/internal/tenantgateway"
)

// rdpNetEye is the NetEye resource that selects the images and the Gateway of
// the RDP access.
func rdpNetEye() *neteye.NetEye {
	return &neteye.NetEye{
		ObjectMeta: metav1.ObjectMeta{Name: "neteye", Namespace: neteye.NetEyeNamespace},
		Spec: neteye.NetEyeSpec{
			Version:                      neteye.CurrentNetEyeVersion,
			InternalCertificateIssuerRef: "internal-issuer",
			Gateway:                      neteye.NetEyeGatewaySpec{Name: "neteye", ClassName: "cilium"},
			Identity: neteye.NetEyeIdentitySpec{
				Hostname: "keycloak.example.com",
				DBConnection: neteye.NetEyeDBConnectionSpec{
					Host:           "mariadb.example.com",
					DBName:         "keycloak",
					UsernameSecret: &neteye.NetEyeSecretKeySelector{Name: "kc-db", Key: "username"},
					PasswordSecret: &neteye.NetEyeSecretKeySelector{Name: "kc-db", Key: "password"},
				},
			},
		},
	}
}

// alyvixTenant is a tenant that enables or disables the Alyvix feature module.
func alyvixTenant(name string, enabled bool) *neteye.NetEyeTenant {
	tenant := tenantResource()
	tenant.Name, tenant.Namespace, tenant.UID = name, name, types.UID(name+"-uid")
	tenant.Spec.Alyvix = &neteye.NetEyeAlyvixSpec{Enabled: enabled}
	return tenant
}

// readyRDPCA is the intermediate CA of a tenant in the shared namespace, as
// cert-manager leaves it when the Certificate is ready.
func readyRDPCA(tenant string) []client.Object {
	certificate := newUnstructured(certificateGVK, neteye.NetEyeNamespace, tenantgateway.SharedCAName(tenant))
	certificate.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "neteye-operator"})
	certificate.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
	secret := &corev1.Secret{
		// cert-manager names the Certificate that wrote the Secret.
		ObjectMeta: metav1.ObjectMeta{Namespace: neteye.NetEyeNamespace, Name: tenantgateway.SharedCAName(tenant), Annotations: map[string]string{"cert-manager.io/certificate-name": tenantgateway.SharedCAName(tenant)}},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: []byte("ca-chain"), corev1.TLSPrivateKeyKey: []byte("ca-key")},
	}
	// The shared Gateway has its address: the Gateway of the tenant waits for it.
	shared := newUnstructured(gatewayGVK, neteye.NetEyeNamespace, "neteye")
	shared.Object["status"] = map[string]any{"addresses": []any{map[string]any{"type": "IPAddress", "value": "192.0.2.128"}}}
	return []client.Object{certificate, secret, shared}
}

func newTenantReconcilerWithRDP(t *testing.T, objects ...client.Object) (*NetEyeTenantReconciler, client.Client) {
	t.Helper()
	r, c := newTenantReconciler(t, objects...)
	r.RDPComponent = alyvix.NewRDPComponent(c)
	r.GatewayComponent = tenantgateway.NewComponent(c)
	return r, c
}

// rdpResult runs the RDP component of the tenant once more, as a
// reconciliation does after the namespace, and returns its result: the status
// of the tenant names only the components that are not ready.
func rdpResult(t *testing.T, r *NetEyeTenantReconciler, c client.Client, tenant string) componentResult {
	t.Helper()
	result, err := r.reconcileAlyvixRDP(context.Background(), getTenant(t, c, tenant, tenant))
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestNetEyeTenantGivesGuacdTheCABundleOfTheTenant(t *testing.T) {
	for name, test := range map[string]struct {
		caBundle *neteye.NetEyeConfigMapKeySelector
		wantName string
		wantKey  string
	}{
		"default": {wantName: neteye.DefaultCABundleConfigMapName, wantKey: neteye.DefaultCABundleKey},
		"custom":  {caBundle: &neteye.NetEyeConfigMapKeySelector{Name: "tenant-cas", Key: "cas.pem"}, wantName: "tenant-cas", wantKey: "cas.pem"},
	} {
		t.Run(name, func(t *testing.T) {
			tenant := alyvixTenant(testTenant, true)
			tenant.Spec.CABundle = test.caBundle
			r, c := newTenantReconcilerWithRDP(t, plainNamespace(testTenant), tenant, rdpNetEye())
			reconcileTenant(t, r)

			guacd := &appsv1.Deployment{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.GuacdName}, guacd); err != nil {
				t.Fatalf("guacd Deployment: %v", err)
			}
			volumes := guacd.Spec.Template.Spec.Volumes
			if len(volumes) != 1 || volumes[0].ConfigMap == nil || volumes[0].ConfigMap.Name != test.wantName || volumes[0].ConfigMap.Items[0].Key != test.wantKey {
				t.Errorf("guacd volumes = %+v, want the ConfigMap key %s/%s of the tenant namespace", volumes, test.wantName, test.wantKey)
			}
		})
	}
}

func TestNetEyeTenantDeploysTheRDPAccessWhenTheTenantEnablesAlyvix(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, append(readyRDPCA(testTenant), plainNamespace(testTenant), alyvixTenant(testTenant, true), rdpNetEye())...)
	reconcileTenant(t, r)

	// The install of the tenant waits for the RDP access.
	tenant := getTenant(t, c, testTenant, testTenant)
	assertTenantPhase(t, tenant, neteye.PhaseInstalling, "alyvix-rdp: ")
	if result := rdpResult(t, r, c, testTenant); result.State != componentStateProgressing || result.Reason != alyvix.ReasonDeploymentNotAvailable {
		t.Fatalf("alyvix-rdp component = %#v, want progressing until the Deployments are ready", result)
	}
	images, _ := neteye.ComponentsForVersion(neteye.CurrentNetEyeVersion)

	deployment := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.GuacamoleName}, deployment); err != nil {
		t.Fatalf("guacamole Deployment: %v", err)
	}
	if owners := deployment.GetOwnerReferences(); len(owners) != 1 || owners[0].Kind != "NetEyeTenant" || owners[0].UID != tenant.UID {
		t.Errorf("guacamole Deployment owners = %#v, want the tenant", owners)
	}
	if got := deployment.Spec.Template.Spec.Containers[0].Image; got != images.GuacamoleImage {
		t.Errorf("guacamole image = %q, want %q", got, images.GuacamoleImage)
	}
	guacd := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.GuacdName}, guacd); err != nil || guacd.Spec.Template.Spec.Containers[0].Image != images.GuacdImage {
		t.Errorf("guacd Deployment = %v, err = %v, want the image %q", guacd.Spec.Template.Spec.Containers, err, images.GuacdImage)
	}
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(httpRouteGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.HTTPRouteName}, route); err != nil {
		t.Fatalf("route: %v", err)
	}
	if parents, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs"); len(parents) != 1 || parents[0].(map[string]any)["namespace"] != testTenant || parents[0].(map[string]any)["name"] != tenantgateway.GatewayName {
		t.Errorf("route parents = %v, want the Gateway of the tenant", parents)
	}
	// The tenant has its own Gateway, with the class of the NetEye resource, and
	// its CA is signed by the internal Issuer of the NetEye resource.
	gateway := requireExists(context.Background(), t, c, gatewayGVK, testTenant, tenantgateway.GatewayName)
	if class, _, _ := unstructured.NestedString(gateway.Object, "spec", "gatewayClassName"); class != "cilium" {
		t.Errorf("gatewayClassName = %q, want the class of the NetEye resource", class)
	}
	if hostname := alyvix.Hostname(testTenant); !strings.HasPrefix(hostname, "guacamole.tenant-") || !strings.HasSuffix(hostname, ".neteyelocal") {
		t.Errorf("hostname = %q", hostname)
	}
	// The Gateway has the listener of the RDP access, with its certificate.
	requireExists(context.Background(), t, c, certificateGVK, testTenant, tenantgateway.ListenerCertificateName(alyvix.ServiceName))
	secret := &corev1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.JSONAuthSecretName}, secret); err != nil || len(secret.Data[alyvix.JSONAuthSecretKey]) != 32 {
		t.Errorf("JSON authentication Secret = %v, err = %v", secret.Data, err)
	}
}

func TestNetEyeTenantReportsTheRDPAccessDisabledWithoutAlyvix(t *testing.T) {
	for name, tenant := range map[string]*neteye.NetEyeTenant{
		"no alyvix section": tenantResource(),
		"alyvix disabled":   alyvixTenant(testTenant, false),
	} {
		t.Run(name, func(t *testing.T) {
			r, c := newTenantReconcilerWithRDP(t, plainNamespace(testTenant), tenant, rdpNetEye())
			reconcileTenant(t, r)

			if result := rdpResult(t, r, c, testTenant); result.State != componentStateReady || result.Reason != "Disabled" {
				t.Errorf("alyvix-rdp component = %#v, want disabled", result)
			}
			// A disabled component does not keep the tenant from being ready: only
			// the Gateway of the tenant, which every tenant has, is still waited for.
			tenant := getTenant(t, c, testTenant, testTenant)
			if strings.Contains(tenant.Status.Message, string(tenantAlyvixRDPComponentID)) || !strings.Contains(tenant.Status.Message, string(tenantGatewayComponentID)+": ") {
				t.Errorf("status message = %q, want only the Gateway waited for", tenant.Status.Message)
			}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.GuacamoleName}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
				t.Errorf("guacamole Deployment err = %v, want not found", err)
			}
		})
	}
}

func TestNetEyeTenantsEnableAlyvixIndependently(t *testing.T) {
	const other = "neteye-tenant-3cj57cgw"
	r, c := newTenantReconcilerWithRDP(t, plainNamespace(testTenant), plainNamespace(other), alyvixTenant(testTenant, true), alyvixTenant(other, false), rdpNetEye())
	reconcileTenantRequest(t, r, testTenant, testTenant)
	reconcileTenantRequest(t, r, other, other)

	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.GuacamoleName}, &appsv1.Deployment{}); err != nil {
		t.Errorf("guacamole Deployment of the tenant with Alyvix: %v", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: other, Name: alyvix.GuacamoleName}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("guacamole Deployment of the tenant without Alyvix: err = %v, want not found", err)
	}
	if result := rdpResult(t, r, c, other); result.Reason != "Disabled" {
		t.Errorf("alyvix-rdp component of the tenant without Alyvix = %#v, want disabled", result)
	}
}

func TestNetEyeTenantRemovesTheRDPAccessAndKeepsItsKeyWhenDisabled(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, plainNamespace(testTenant), alyvixTenant(testTenant, true), rdpNetEye())
	reconcileTenant(t, r)
	secret := &corev1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.JSONAuthSecretName}, secret); err != nil {
		t.Fatal(err)
	}
	key := string(secret.Data[alyvix.JSONAuthSecretKey])

	tenant := getTenant(t, c, testTenant, testTenant)
	tenant.Spec.Alyvix.Enabled = false
	if err := c.Update(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)

	for _, object := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}} {
		for _, name := range []string{alyvix.GuacamoleName, alyvix.GuacdName} {
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: name}, object); !apierrors.IsNotFound(err) {
				t.Errorf("%T %s err = %v, want deleted", object, name, err)
			}
		}
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.JSONAuthSecretName}, secret); err != nil || string(secret.Data[alyvix.JSONAuthSecretKey]) != key {
		t.Errorf("JSON authentication key after disable: err = %v, changed = %v", err, string(secret.Data[alyvix.JSONAuthSecretKey]) != key)
	}
	if result := rdpResult(t, r, c, testTenant); result.Reason != "Disabled" {
		t.Errorf("alyvix-rdp component = %#v, want disabled", result)
	}
}

// The removal of a disabled RDP access does not wait for the namespace
// baseline: here the admission policy is missing.
func TestNetEyeTenantRemovesADisabledRDPAccessWithoutTheNamespacePolicy(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, plainNamespace(testTenant), alyvixTenant(testTenant, true), rdpNetEye())
	reconcileTenant(t, r)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.GuacamoleName}, &appsv1.Deployment{}); err != nil {
		t.Fatalf("guacamole Deployment before disable: %v", err)
	}

	for _, object := range tenantNamespacePolicyObjects() {
		if err := c.Delete(context.Background(), object); err != nil {
			t.Fatal(err)
		}
	}
	tenant := getTenant(t, c, testTenant, testTenant)
	tenant.Spec.Alyvix.Enabled = false
	if err := c.Update(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)

	// The namespace is not ready without the policy, and the disabled RDP
	// access is removed all the same: it is not among the components that the
	// tenant waits for.
	tenant = getTenant(t, c, testTenant, testTenant)
	assertTenantPhase(t, tenant, neteye.PhaseFailed, "namespace: ")
	if strings.Contains(tenant.Status.Message, string(tenantAlyvixRDPComponentID)) {
		t.Errorf("message = %q, want the disabled RDP access not reported", tenant.Status.Message)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.GuacamoleName}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("guacamole Deployment err = %v, want deleted", err)
	}
}

func TestNetEyeTenantRDPAccessUsesThePortsOfTheTenant(t *testing.T) {
	tenant := alyvixTenant(testTenant, true)
	tenant.Spec.Alyvix.RDP = &neteye.NetEyeAlyvixRDPSpec{Ports: []int32{3390}}
	r, c := newTenantReconcilerWithRDP(t, plainNamespace(testTenant), tenant, rdpNetEye())
	reconcileTenant(t, r)

	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(networkPolicyGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.GuacdEgressPolicyName}, policy); err != nil {
		t.Fatal(err)
	}
	egress, _, _ := unstructured.NestedSlice(policy.Object, "spec", "egress")
	if got := egress[len(egress)-1].(map[string]any)["ports"]; !reflect.DeepEqual(got, []any{map[string]any{"protocol": "TCP", "port": int64(3390)}}) {
		t.Errorf("guacd egress ports = %v, want only 3390", got)
	}
}

func TestNetEyeTenantRDPAccessWaitsForTheNetEyeResource(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, plainNamespace(testTenant), alyvixTenant(testTenant, true))
	reconcileTenant(t, r)

	assertTenantPhase(t, getTenant(t, c, testTenant, testTenant), neteye.PhaseInstalling, "alyvix-rdp: waiting for the NetEye resource")
	if result := rdpResult(t, r, c, testTenant); result.State != componentStateProgressing || result.Reason != "WaitingForNetEye" {
		t.Errorf("alyvix-rdp component = %#v, want waiting for the NetEye resource", result)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.JSONAuthSecretName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("Secret err = %v, want nothing created without the NetEye resource", err)
	}
}

func TestNetEyeTenantRDPAccessWaitsForTheNamespace(t *testing.T) {
	// Without the admission policy the namespace component is not ready.
	r, c := newTenantReconcilerWithoutPolicy(t, plainNamespace(testTenant), alyvixTenant(testTenant, true), rdpNetEye())
	r.RDPComponent = alyvix.NewRDPComponent(c)
	reconcileTenant(t, r)

	// The namespace fails without the policy, and the RDP access waits for it.
	assertTenantPhase(t, getTenant(t, c, testTenant, testTenant), neteye.PhaseFailed, "namespace: ")
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.JSONAuthSecretName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("Secret err = %v, want nothing created before the namespace is ready", err)
	}
}

func TestAPIServerValidatesAndDefaultsTheGatewayOfATenant(t *testing.T) {
	c, _ := startEnvtest(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testTenant}}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	newTenant := func(gateway *neteye.NetEyeTenantGatewaySpec) *neteye.NetEyeTenant {
		return &neteye.NetEyeTenant{
			ObjectMeta: metav1.ObjectMeta{Name: testTenant, Namespace: testTenant},
			Spec:       neteye.NetEyeTenantSpec{Version: neteye.CurrentNetEyeVersion, DisplayName: "Default", Gateway: gateway},
		}
	}
	for name, gateway := range map[string]*neteye.NetEyeTenantGatewaySpec{
		"upper case name": {Name: "Neteye"},
		"name with a dot": {Name: "neteye.tenant"},
	} {
		if err := c.Create(ctx, newTenant(gateway)); !apierrors.IsInvalid(err) {
			t.Errorf("%s: create err = %v, want invalid", name, err)
		}
	}
	tenant := newTenant(&neteye.NetEyeTenantGatewaySpec{Name: "tenant-gateway", ClassName: "cilium", Annotations: map[string]string{"lbipam.cilium.io/ips": "192.0.2.11"}})
	if err := c.Create(ctx, tenant); err != nil {
		t.Fatalf("create valid tenant: %v", err)
	}
	if tenant.Spec.Gateway.Managed == nil || !*tenant.Spec.Gateway.Managed {
		t.Errorf("managed = %v, want true by default", tenant.Spec.Gateway.Managed)
	}
}

func TestAPIServerValidatesTheAlyvixRDPPorts(t *testing.T) {
	c, _ := startEnvtest(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testTenant}}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}
	newTenant := func(ports []int32) *neteye.NetEyeTenant {
		return &neteye.NetEyeTenant{
			ObjectMeta: metav1.ObjectMeta{Name: testTenant, Namespace: testTenant},
			Spec:       neteye.NetEyeTenantSpec{Version: neteye.CurrentNetEyeVersion, DisplayName: "Default", Alyvix: &neteye.NetEyeAlyvixSpec{Enabled: true, RDP: &neteye.NetEyeAlyvixRDPSpec{Ports: ports}}},
		}
	}
	for name, ports := range map[string][]int32{"port 0": {0}, "port 65536": {65536}, "duplicate": {3389, 3389}} {
		if err := c.Create(ctx, newTenant(ports)); !apierrors.IsInvalid(err) {
			t.Errorf("%s: create err = %v, want invalid", name, err)
		}
	}
	tenant := newTenant(nil)
	tenant.Spec.Alyvix.RDP = nil
	if err := c.Create(ctx, tenant); err != nil {
		t.Fatalf("create valid tenant: %v", err)
	}
	if got := tenant.Spec.Alyvix.EffectiveRDPPorts(); len(got) != 1 || got[0] != neteye.DefaultAlyvixRDPPort {
		t.Errorf("effective ports = %v, want the default", got)
	}
}

func TestNetEyeTenantDeletionRemovesTheRDPAccessThatTheGarbageCollectorLeaves(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, append(readyRDPCA(testTenant), plainNamespace(testTenant), alyvixTenant(testTenant, true), rdpNetEye())...)
	reconcileTenant(t, r)
	requireExists(context.Background(), t, c, certificateGVK, neteye.NetEyeNamespace, tenantgateway.SharedCAName(testTenant))
	// cert-manager writes the Secret of the listener certificate without an owner.
	listenerSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: tenantgateway.ListenerSecretName(alyvix.ServiceName), Annotations: map[string]string{"cert-manager.io/certificate-name": tenantgateway.ListenerCertificateName(alyvix.ServiceName)}}, Type: corev1.SecretTypeTLS}
	if err := c.Create(context.Background(), listenerSecret); err != nil {
		t.Fatal(err)
	}

	if err := c.Delete(context.Background(), getTenant(t, c, testTenant, testTenant)); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)

	certificate := newUnstructured(certificateGVK, neteye.NetEyeNamespace, tenantgateway.SharedCAName(testTenant))
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(certificate), certificate); !apierrors.IsNotFound(err) {
		t.Errorf("CA Certificate err = %v, want deleted with the tenant", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: neteye.NetEyeNamespace, Name: tenantgateway.SharedCAName(testTenant)}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("CA Secret err = %v, want deleted with the tenant", err)
	}
	// The namespace stays: the private key of the listener must not.
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: tenantgateway.ListenerSecretName(alyvix.ServiceName)}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("listener Secret err = %v, want deleted with the tenant", err)
	}
}

// Every tenant has a Gateway, also without an optional module: it has the
// listener of the domain of the tenant, and the one of the Classis Server,
// which every tenant runs.
func TestNetEyeTenantWithoutAlyvixHasAGatewayWithTheListenersOfTheTenantAndTheServer(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, append(readyRDPCA(testTenant), plainNamespace(testTenant), alyvixTenant(testTenant, false), rdpNetEye())...)
	reconcileTenant(t, r)

	gateway := requireExists(context.Background(), t, c, gatewayGVK, testTenant, tenantgateway.GatewayName)
	listeners, _, _ := unstructured.NestedSlice(gateway.Object, "spec", "listeners")
	if len(listeners) != 2 || listeners[0].(map[string]any)["name"] != tenantgateway.TenantListenerName || listeners[0].(map[string]any)["hostname"] != tenantgateway.Domain(testTenant) || listeners[1].(map[string]any)["name"] != classisServerGatewayService {
		t.Errorf("listeners = %v, want the listener of the tenant on %s and the one of the server", listeners, tenantgateway.Domain(testTenant))
	}
}

func TestNetEyeTenantHasNoGatewayWhenTheNetEyeDoesNotManageTheGateways(t *testing.T) {
	ne := rdpNetEye()
	ne.Spec.Gateway.Managed = ptr.To(false)
	r, c := newTenantReconcilerWithRDP(t, append(readyRDPCA(testTenant), plainNamespace(testTenant), alyvixTenant(testTenant, true), ne)...)
	reconcileTenant(t, r)

	gateway := newUnstructured(gatewayGVK, testTenant, tenantgateway.GatewayName)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(gateway), gateway); !apierrors.IsNotFound(err) {
		t.Errorf("Gateway err = %v, want none with the Gateways managed outside the operator", err)
	}
	route := newUnstructured(httpRouteGVK, testTenant, alyvix.HTTPRouteName)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(route), route); !apierrors.IsNotFound(err) {
		t.Errorf("route err = %v, want none", err)
	}
	if services := getTenant(t, c, testTenant, testTenant).Status.ServicesStatus; services.Gateway == nil || services.Gateway.Status != neteye.ServiceStateDisabled || services.Gateway.Message != "The Gateways are managed outside the operator" {
		t.Errorf("gateway status = %#v, want disabled, with all the Gateways managed outside the operator", services.Gateway)
	}
}

// The tenant selects the name, the class and the annotations of its Gateway,
// and the route of the RDP access attaches to that Gateway. The annotations of
// the shared Gateway, which ask for its address, stay on the shared Gateway.
func TestNetEyeTenantConfiguresItsGateway(t *testing.T) {
	ne := rdpNetEye()
	ne.Spec.Gateway.Annotations = map[string]string{"lbipam.cilium.io/ips": "192.0.2.10", "lbipam.cilium.io/sharing-key": "shared"}
	tenant := alyvixTenant(testTenant, true)
	tenant.Spec.Gateway = &neteye.NetEyeTenantGatewaySpec{Name: "tenant-gateway", ClassName: "other-class", Annotations: map[string]string{"lbipam.cilium.io/ips": "192.0.2.11"}}
	r, c := newTenantReconcilerWithRDP(t, append(readyRDPCA(testTenant), plainNamespace(testTenant), tenant, ne)...)
	// The RDP access runs after the Gateway in a pass, so its route attaches
	// to the Gateway in the pass that creates the Gateway.
	reconcileTenant(t, r)

	gateway := requireExists(context.Background(), t, c, gatewayGVK, testTenant, "tenant-gateway")
	if class, _, _ := unstructured.NestedString(gateway.Object, "spec", "gatewayClassName"); class != "other-class" {
		t.Errorf("gatewayClassName = %q, want the class of the tenant", class)
	}
	if annotations, _, _ := unstructured.NestedStringMap(gateway.Object, "spec", "infrastructure", "annotations"); !reflect.DeepEqual(annotations, map[string]string{"lbipam.cilium.io/ips": "192.0.2.11"}) {
		t.Errorf("infrastructure annotations = %v, want only those of the tenant", annotations)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: tenantgateway.GatewayName}, newUnstructured(gatewayGVK, testTenant, tenantgateway.GatewayName)); !apierrors.IsNotFound(err) {
		t.Errorf("Gateway with the default name err = %v, want none", err)
	}
	route := requireExists(context.Background(), t, c, httpRouteGVK, testTenant, alyvix.HTTPRouteName)
	if parents, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs"); len(parents) != 1 || parents[0].(map[string]any)["name"] != "tenant-gateway" {
		t.Errorf("route parents = %v, want the Gateway of the tenant", parents)
	}
}

// A rename moves the route in the pass that creates the renamed Gateway and
// deletes the earlier one, so the route does not stay on a deleted Gateway.
func TestNetEyeTenantMovesTheRouteToTheRenamedGatewayInThePassOfTheRename(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, append(readyRDPCA(testTenant), plainNamespace(testTenant), alyvixTenant(testTenant, true), rdpNetEye())...)
	reconcileTenant(t, r)
	requireExists(context.Background(), t, c, gatewayGVK, testTenant, tenantgateway.GatewayName)

	tenant := getTenant(t, c, testTenant, testTenant)
	tenant.Spec.Gateway = &neteye.NetEyeTenantGatewaySpec{Name: "renamed"}
	if err := c.Update(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)

	requireExists(context.Background(), t, c, gatewayGVK, testTenant, "renamed")
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: tenantgateway.GatewayName}, newUnstructured(gatewayGVK, testTenant, tenantgateway.GatewayName)); !apierrors.IsNotFound(err) {
		t.Errorf("Gateway with the earlier name err = %v, want deleted", err)
	}
	route := requireExists(context.Background(), t, c, httpRouteGVK, testTenant, alyvix.HTTPRouteName)
	if parents, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs"); len(parents) != 1 || parents[0].(map[string]any)["name"] != "renamed" {
		t.Errorf("route parents = %v, want the renamed Gateway", parents)
	}
}

func TestNetEyeTenantHasNoGatewayWhenTheTenantDoesNotManageIt(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, append(readyRDPCA(testTenant), plainNamespace(testTenant), alyvixTenant(testTenant, true), rdpNetEye())...)
	reconcileTenant(t, r)
	reconcileTenant(t, r)
	requireExists(context.Background(), t, c, gatewayGVK, testTenant, tenantgateway.GatewayName)
	requireExists(context.Background(), t, c, httpRouteGVK, testTenant, alyvix.HTTPRouteName)

	tenant := getTenant(t, c, testTenant, testTenant)
	tenant.Spec.Gateway = &neteye.NetEyeTenantGatewaySpec{Managed: ptr.To(false)}
	if err := c.Update(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)

	for _, check := range []struct {
		object          *unstructured.Unstructured
		namespace, name string
	}{
		{newUnstructured(gatewayGVK, testTenant, tenantgateway.GatewayName), testTenant, tenantgateway.GatewayName},
		{newUnstructured(httpRouteGVK, testTenant, alyvix.HTTPRouteName), testTenant, alyvix.HTTPRouteName},
		{newUnstructured(certificateGVK, neteye.NetEyeNamespace, tenantgateway.SharedCAName(testTenant)), neteye.NetEyeNamespace, tenantgateway.SharedCAName(testTenant)},
	} {
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(check.object), check.object); !apierrors.IsNotFound(err) {
			t.Errorf("%s %s/%s err = %v, want deleted with the Gateway of the tenant managed outside the operator", check.object.GetKind(), check.namespace, check.name, err)
		}
	}
	// The shared Gateway stays.
	requireExists(context.Background(), t, c, gatewayGVK, neteye.NetEyeNamespace, "neteye")
	if services := getTenant(t, c, testTenant, testTenant).Status.ServicesStatus; services.Gateway == nil || services.Gateway.Status != neteye.ServiceStateDisabled || !strings.Contains(services.Gateway.Message, "tenant is managed outside") {
		t.Errorf("gateway status = %#v, want disabled, with the Gateway managed outside the operator", services.Gateway)
	}
}

func TestNetEyeTenantReportsTheStatusOfEachComponent(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, append(readyRDPCA(testTenant), plainNamespace(testTenant), alyvixTenant(testTenant, true), rdpNetEye())...)
	reconcileTenant(t, r)
	images, _ := neteye.ComponentsForVersion(neteye.CurrentNetEyeVersion)

	services := getTenant(t, c, testTenant, testTenant).Status.ServicesStatus
	// The certificates of the listeners are not ready yet.
	if services.Gateway == nil || services.Gateway.Status != neteye.ServiceStateNotReady || !strings.Contains(services.Gateway.Message, "Certificate") {
		t.Errorf("gateway status = %#v, want not ready while the certificates of the listeners are not ready", services.Gateway)
	}
	alyvixStatus := services.Alyvix
	if alyvixStatus == nil || alyvixStatus.Status != neteye.ServiceStateNotReady {
		t.Fatalf("alyvix status = %#v, want not ready", alyvixStatus)
	}
	if guacamole := alyvixStatus.Guacamole; guacamole == nil || guacamole.Status != neteye.ServiceStateNotReady || guacamole.ResolvedImage != images.GuacamoleImage || guacamole.Message == "" {
		t.Errorf("guacamole status = %#v, want not ready with image %q", guacamole, images.GuacamoleImage)
	}
	if guacd := alyvixStatus.Guacd; guacd == nil || guacd.Status != neteye.ServiceStateNotReady || guacd.ResolvedImage != images.GuacdImage {
		t.Errorf("guacd status = %#v, want not ready with image %q", guacd, images.GuacdImage)
	}

	// A workload that is ready reports it on its own.
	guacd := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: alyvix.GuacdName}, guacd); err != nil {
		t.Fatal(err)
	}
	guacd.Status.ObservedGeneration = guacd.Generation
	guacd.Status.Replicas = *guacd.Spec.Replicas
	guacd.Status.ReadyReplicas = *guacd.Spec.Replicas
	guacd.Status.UpdatedReplicas = *guacd.Spec.Replicas
	if err := c.Status().Update(context.Background(), guacd); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	alyvixStatus = getTenant(t, c, testTenant, testTenant).Status.ServicesStatus.Alyvix
	if alyvixStatus.Guacd.Status != neteye.ServiceStateReady || alyvixStatus.Guacamole.Status != neteye.ServiceStateNotReady {
		t.Errorf("workloads = guacd %q, guacamole %q, want guacd ready and guacamole not ready", alyvixStatus.Guacd.Status, alyvixStatus.Guacamole.Status)
	}
}

func TestNetEyeTenantReportsTheRDPAccessAsDisabledInItsServicesStatus(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, plainNamespace(testTenant), alyvixTenant(testTenant, false), rdpNetEye())
	reconcileTenant(t, r)

	alyvixStatus := getTenant(t, c, testTenant, testTenant).Status.ServicesStatus.Alyvix
	if alyvixStatus == nil || alyvixStatus.Status != neteye.ServiceStateDisabled {
		t.Fatalf("alyvix status = %#v, want disabled", alyvixStatus)
	}
	if alyvixStatus.Guacamole != nil || alyvixStatus.Guacd != nil {
		t.Errorf("workloads = %#v, want none while Alyvix is disabled", alyvixStatus)
	}
}

// A Gateway of the tenant that cannot be reconciled is reported as Failed,
// with the reason.
func TestNetEyeTenantReportsAGatewayThatFails(t *testing.T) {
	// A Gateway of someone else has the name of the Gateway of the tenant.
	foreign := newUnstructured(gatewayGVK, testTenant, tenantgateway.GatewayName)
	r, c := newTenantReconcilerWithRDP(t, append(readyRDPCA(testTenant), plainNamespace(testTenant), alyvixTenant(testTenant, false), rdpNetEye(), foreign)...)
	reconcileTenant(t, r)

	if services := getTenant(t, c, testTenant, testTenant).Status.ServicesStatus; services.Gateway == nil || services.Gateway.Status != neteye.ServiceStateFailed || !strings.Contains(services.Gateway.Message, "cannot be adopted") {
		t.Errorf("gateway status = %#v, want failed on the Gateway of someone else", services.Gateway)
	}
}

// The RDP access is Disabled only once it is removed. A removal that fails is
// reported as Failed, with the reason, as the NetEye resource does.
func TestNetEyeTenantReportsAnRDPAccessThatCannotBeRemoved(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, append(readyRDPCA(testTenant), plainNamespace(testTenant), alyvixTenant(testTenant, false), rdpNetEye())...)
	r.RDPComponent = alyvix.NewRDPComponent(interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		// The client of the RDP access cannot read what it would remove.
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("the API server is unavailable")
		},
	}))
	reconcileTenant(t, r)

	tenant := getTenant(t, c, testTenant, testTenant)
	if alyvixStatus := tenant.Status.ServicesStatus.Alyvix; alyvixStatus == nil || alyvixStatus.Status != neteye.ServiceStateFailed {
		t.Errorf("alyvix status = %#v, want failed", alyvixStatus)
	}
	if !strings.Contains(tenant.Status.Message, "failed to remove the RDP access") {
		t.Errorf("status message = %q, want the reason of the failure", tenant.Status.Message)
	}
}

// A pass that stops before the components does not keep the services as an
// earlier pass saw them.
func TestNetEyeTenantDoesNotKeepAStaleServicesStatus(t *testing.T) {
	tenant := alyvixTenant(testTenant, true)
	tenant.Spec.Version = neteye.PreviousNetEyeVersion
	tenant.Status.ServicesStatus = neteye.NetEyeTenantServicesStatus{
		Gateway: &neteye.NetEyeServiceStatus{Status: neteye.ServiceStateReady},
		Alyvix:  &neteye.NetEyeAlyvixStatus{Status: neteye.ServiceStateReady, Guacamole: &neteye.NetEyeServiceStatus{Status: neteye.ServiceStateReady}},
	}
	r, c := newTenantReconcilerWithRDP(t, append(readyRDPCA(testTenant), plainNamespace(testTenant), tenant, rdpNetEye())...)
	reconcileTenant(t, r)

	got := getTenant(t, c, testTenant, testTenant)
	assertTenantPhase(t, got, neteye.PhasePendingUpgrades, "")
	assertTenantServicesUnknown(t, got.Status.ServicesStatus)
}

// The pass that adds the finalizer reads back the stored status: it still
// reports the services as Unknown when it stops before the components.
func TestNetEyeTenantReportsUnknownServicesWhenThePassThatAddsTheFinalizerStops(t *testing.T) {
	second := tenantNamed(otherTenant, "other-uid", "DEFAULT")
	second.Status.ServicesStatus = neteye.NetEyeTenantServicesStatus{Gateway: &neteye.NetEyeServiceStatus{Status: neteye.ServiceStateReady}}
	r, c := newTenantReconciler(t, plainNamespace(testTenant), plainNamespace(otherTenant), tenantResource(), second)
	reconcileTenant(t, r)
	reconcileTenantRequest(t, r, otherTenant, otherTenant)

	got := getTenant(t, c, otherTenant, otherTenant)
	assertTenantPhase(t, got, neteye.PhaseFailed, "is already used by tenant "+testTenant)
	if !controllerutil.ContainsFinalizer(got, NetEyeTenantFinalizer) {
		t.Fatal("the pass did not add the finalizer")
	}
	assertTenantServicesUnknown(t, got.Status.ServicesStatus)
}

func assertTenantServicesUnknown(t *testing.T, services neteye.NetEyeTenantServicesStatus) {
	t.Helper()
	if services.Gateway == nil || services.Gateway.Status != neteye.ServiceStateUnknown {
		t.Errorf("gateway status = %#v, want Unknown", services.Gateway)
	}
	if services.Alyvix == nil || services.Alyvix.Status != neteye.ServiceStateUnknown || services.Alyvix.Guacamole != nil || services.Alyvix.Guacd != nil {
		t.Errorf("alyvix status = %#v, want Unknown without workloads", services.Alyvix)
	}
}

func TestNetEyeTenantReportsTheStateOfEachWorkload(t *testing.T) {
	for phase, want := range map[alyvix.Phase]neteye.ServiceState{
		alyvix.PhaseReady:       neteye.ServiceStateReady,
		alyvix.PhaseProgressing: neteye.ServiceStateNotReady,
		alyvix.PhaseDegraded:    neteye.ServiceStateFailed,
	} {
		got := workloadServiceStatus(alyvix.WorkloadStatus{Phase: phase, Message: "message"}, "image")
		if got.Status != want || got.Message != "message" || got.ResolvedImage != "image" {
			t.Errorf("workload %s = %#v, want %s", phase, got, want)
		}
	}
}

// An RDP access that waits for another component reports what it waits for,
// and no workloads: it did not reconcile them.
func TestNetEyeTenantReportsNoWorkloadsOfABlockedRDPAccess(t *testing.T) {
	// Without the admission policy the namespace component is not ready.
	r, c := newTenantReconcilerWithoutPolicy(t, plainNamespace(testTenant), alyvixTenant(testTenant, true), rdpNetEye())
	r.RDPComponent = alyvix.NewRDPComponent(c)
	// Deployments from an earlier pass, available with an older image.
	for _, name := range []string{alyvix.GuacamoleName, alyvix.GuacdName} {
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: name},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(1)), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: name, Image: "old-image"}}}}},
			Status:     appsv1.DeploymentStatus{Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1},
		}
		if err := c.Create(context.Background(), deployment); err != nil {
			t.Fatal(err)
		}
	}
	reconcileTenant(t, r)

	tenant := getTenant(t, c, testTenant, testTenant)
	alyvixStatus := tenant.Status.ServicesStatus.Alyvix
	if alyvixStatus == nil || alyvixStatus.Status != neteye.ServiceStateNotReady || !strings.Contains(tenant.Status.Message, string(tenantNamespaceComponentID)+": ") {
		t.Errorf("alyvix status = %#v, message = %q, want not ready, with the namespace among the components that fail", alyvixStatus, tenant.Status.Message)
	}
	if alyvixStatus != nil && (alyvixStatus.Guacamole != nil || alyvixStatus.Guacd != nil) {
		t.Errorf("workloads = %#v %#v, want none while the RDP access waits", alyvixStatus.Guacamole, alyvixStatus.Guacd)
	}
}

// A reconciliation that stops before it applies the Deployments, such as one
// with a configuration that the operator refuses, still reports the workloads:
// the Deployments that do not exist yet are not ready.
func TestNetEyeTenantReportsTheWorkloadsOfAnRDPAccessThatStopsBeforeApplyingThem(t *testing.T) {
	tenant := alyvixTenant(testTenant, true)
	// The API server refuses an invalid port, a tenant that bypassed it does not.
	tenant.Spec.Alyvix.RDP = &neteye.NetEyeAlyvixRDPSpec{Ports: []int32{70000}}
	r, c := newTenantReconcilerWithRDP(t, plainNamespace(testTenant), tenant, rdpNetEye())
	reconcileTenant(t, r)

	alyvixStatus := getTenant(t, c, testTenant, testTenant).Status.ServicesStatus.Alyvix
	if alyvixStatus == nil || alyvixStatus.Status != neteye.ServiceStateFailed {
		t.Fatalf("alyvix status = %#v, want failed by the invalid port", alyvixStatus)
	}
	for name, workload := range map[string]*neteye.NetEyeServiceStatus{"guacamole": alyvixStatus.Guacamole, "guacd": alyvixStatus.Guacd} {
		if workload == nil || workload.Status != neteye.ServiceStateNotReady || workload.ResolvedImage == "" {
			t.Errorf("%s = %#v, want not ready, with its image, as its Deployment does not exist", name, workload)
		}
	}
}

// The Gateway is Disabled only when the operator does not run it: a Gateway
// that works, waits or fails keeps the state of its component.
func TestSetServicesStatusReportsDisabledOnlyForAGatewayThatTheOperatorDoesNotRun(t *testing.T) {
	for name, test := range map[string]struct {
		result componentResult
		want   neteye.ServiceState
	}{
		"unmanaged":      {componentResult{State: componentStateReady, Reason: gatewayUnmanagedReason}, neteye.ServiceStateDisabled},
		"not configured": {componentResult{State: componentStateReady, Reason: gatewayNotConfiguredReason}, neteye.ServiceStateDisabled},
		"working":        {componentResult{State: componentStateReady, Reason: "Available"}, neteye.ServiceStateReady},
		"waiting":        {componentResult{State: componentStateProgressing, Reason: "ListenerNotProgrammed"}, neteye.ServiceStateNotReady},
		"not removed":    {componentResult{State: componentStateDegraded, Reason: "DeleteFailed"}, neteye.ServiceStateFailed},
	} {
		t.Run(name, func(t *testing.T) {
			tenant := alyvixTenant(testTenant, true)
			setServicesStatus(tenant, map[componentID]componentResult{tenantGatewayComponentID: test.result})
			if got := tenant.Status.ServicesStatus.Gateway.Status; got != test.want {
				t.Errorf("gateway status = %q, want %q", got, test.want)
			}
		})
	}
}

// The RDP access is Disabled only when it is removed: a working access, and
// one that waits or fails, keep the state of their component.
func TestSetServicesStatusReportsDisabledOnlyForARemovedRDPAccess(t *testing.T) {
	for name, test := range map[string]struct {
		result componentResult
		want   neteye.ServiceState
	}{
		"removed":     {componentResult{State: componentStateReady, Reason: alyvixDisabledReason, Message: "removed"}, neteye.ServiceStateDisabled},
		"working":     {componentResult{State: componentStateReady, Reason: alyvix.ReasonAvailable, Message: "ready"}, neteye.ServiceStateReady},
		"waiting":     {componentResult{State: componentStateProgressing, Reason: alyvix.ReasonDeploymentNotAvailable}, neteye.ServiceStateNotReady},
		"not removed": {componentResult{State: componentStateDegraded, Reason: "DeleteFailed"}, neteye.ServiceStateFailed},
	} {
		t.Run(name, func(t *testing.T) {
			tenant := alyvixTenant(testTenant, true)
			setServicesStatus(tenant, map[componentID]componentResult{tenantAlyvixRDPComponentID: test.result})
			if got := tenant.Status.ServicesStatus.Alyvix.Status; got != test.want {
				t.Errorf("alyvix status = %q, want %q", got, test.want)
			}
		})
	}
}
