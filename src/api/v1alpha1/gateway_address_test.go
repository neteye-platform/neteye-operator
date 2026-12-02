// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package v1alpha1

import (
	"context"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// sharedNetEye is the NetEye resource whose shared Gateway asks for address.
func sharedNetEye(address string) *NetEye {
	neteye := netEyeWithVersion(CurrentNetEyeVersion)
	neteye.Name = "neteye"
	if address != "" {
		neteye.Spec.Gateway.Annotations = map[string]string{GatewayAddressAnnotation: address}
	}
	return neteye
}

// tenantAsking is a tenant whose Gateway asks for address.
func tenantAsking(id, address string) *NetEyeTenant {
	tenant := testTenant("neteye-tenant-"+id, "neteye-tenant-"+id, "Tenant "+id)
	if address != "" {
		tenant.Spec.Gateway = &NetEyeTenantGatewaySpec{Annotations: map[string]string{GatewayAddressAnnotation: address}}
	}
	return tenant
}

func netEyeValidator(t *testing.T, objects ...client.Object) *NetEyeValidator {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return &NetEyeValidator{reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()}
}

func TestRequestedGatewayAddressesSplitsTheListAndUsesTheCanonicalForm(t *testing.T) {
	got := requestedGatewayAddresses(map[string]string{GatewayAddressAnnotation: " 192.0.2.10, 2001:DB8:0:0::1 ,,192.0.2.10"})
	want := map[string]struct{}{"192.0.2.10": {}, "2001:db8::1": {}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("addresses = %v, want %v", got, want)
	}
	if got := requestedGatewayAddresses(map[string]string{"other": "192.0.2.10"}); len(got) != 0 {
		t.Errorf("addresses = %v, want none without the annotation", got)
	}
}

func TestNetEyeTenantValidatorRefusesTheAddressOfAnotherGatewayOnCreate(t *testing.T) {
	v := tenantValidator(t, sharedNetEye("192.0.2.10"), tenantAsking("aaaaaaaa", "192.0.2.11"))
	for name, address := range map[string]string{
		"shared Gateway":        "192.0.2.10",
		"another tenant":        "192.0.2.11",
		"in a list":             "192.0.2.20, 192.0.2.11",
		"another IPv4 spelling": " 192.0.2.10 ",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := v.ValidateCreate(context.Background(), tenantAsking("bbbbbbbb", address))
			if err == nil || !strings.Contains(err.Error(), GatewayAddressAnnotation) || !strings.Contains(err.Error(), "already asked for by") {
				t.Errorf("address %q accepted: %v", address, err)
			}
		})
	}
	if _, err := v.ValidateCreate(context.Background(), tenantAsking("bbbbbbbb", "192.0.2.12")); err != nil {
		t.Errorf("free address rejected: %v", err)
	}
	if _, err := v.ValidateCreate(context.Background(), tenantAsking("bbbbbbbb", "")); err != nil {
		t.Errorf("tenant without annotations rejected: %v", err)
	}
}

// A Gateway managed outside the operator asks the operator for no address, on
// the side of the tenant that is validated as on the side of the others.
func TestNetEyeTenantValidatorIgnoresTheAddressesOfAnUnmanagedGateway(t *testing.T) {
	unmanagedShared := sharedNetEye("192.0.2.10")
	unmanagedShared.Spec.Gateway.Managed = ptr.To(false)
	unmanagedTenant := tenantAsking("aaaaaaaa", "192.0.2.11")
	unmanagedTenant.Spec.Gateway.Managed = ptr.To(false)
	v := tenantValidator(t, unmanagedShared, unmanagedTenant)
	for _, address := range []string{"192.0.2.10", "192.0.2.11"} {
		if _, err := v.ValidateCreate(context.Background(), tenantAsking("bbbbbbbb", address)); err != nil {
			t.Errorf("address %s of an unmanaged Gateway rejected: %v", address, err)
		}
	}
	unmanaged := tenantAsking("bbbbbbbb", "192.0.2.11")
	unmanaged.Spec.Gateway.Managed = ptr.To(false)
	if _, err := tenantValidator(t, tenantAsking("aaaaaaaa", "192.0.2.11")).ValidateCreate(context.Background(), unmanaged); err != nil {
		t.Errorf("unmanaged Gateway of the tenant rejected: %v", err)
	}
}

// An update is checked only for the addresses that it adds: a conflict that
// two concurrent writes left does not block the updates that keep the
// addresses, such as the removal of a finalizer.
func TestNetEyeTenantValidatorChecksOnlyTheAddressesThatAnUpdateAdds(t *testing.T) {
	first := tenantAsking("aaaaaaaa", "192.0.2.11")
	second := tenantAsking("bbbbbbbb", "192.0.2.11")
	v := tenantValidator(t, sharedNetEye("192.0.2.10"), first, second)

	if _, err := v.ValidateUpdate(context.Background(), second, second); err != nil {
		t.Errorf("update that keeps the addresses rejected: %v", err)
	}
	moved := tenantAsking("bbbbbbbb", "192.0.2.12")
	if _, err := v.ValidateUpdate(context.Background(), second, moved); err != nil {
		t.Errorf("update to a free address rejected: %v", err)
	}
	taken := tenantAsking("bbbbbbbb", "192.0.2.11, 192.0.2.10")
	_, err := v.ValidateUpdate(context.Background(), second, taken)
	if err == nil || !strings.Contains(err.Error(), "192.0.2.10") || strings.Contains(err.Error(), "the address 192.0.2.11") {
		t.Errorf("update that adds the address of the shared Gateway: error = %v, want only the added address refused", err)
	}
	// A Gateway that the operator starts to manage asks for its addresses then.
	unmanaged := tenantAsking("bbbbbbbb", "192.0.2.10")
	unmanaged.Spec.Gateway.Managed = ptr.To(false)
	if _, err := v.ValidateUpdate(context.Background(), unmanaged, tenantAsking("bbbbbbbb", "192.0.2.10")); err == nil {
		t.Errorf("Gateway that becomes managed with the address of the shared Gateway accepted")
	}
	deleting := taken.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	if _, err := v.ValidateUpdate(context.Background(), second, deleting); err != nil {
		t.Errorf("update of a tenant being deleted rejected: %v", err)
	}
}

// A tenant that is being deleted keeps its addresses until it is gone.
func TestNetEyeTenantValidatorKeepsTheAddressesOfATenantBeingDeleted(t *testing.T) {
	deleting := tenantAsking("aaaaaaaa", "192.0.2.11")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"neteye.cloud/neteye-tenant"}
	if _, err := tenantValidator(t, deleting).ValidateCreate(context.Background(), tenantAsking("bbbbbbbb", "192.0.2.11")); err == nil {
		t.Errorf("address of a tenant being deleted accepted")
	}
}

func TestNetEyeValidatorRefusesTheAddressOfTheGatewayOfATenant(t *testing.T) {
	v := netEyeValidator(t, tenantAsking("aaaaaaaa", "192.0.2.11"))
	_, err := v.ValidateCreate(context.Background(), sharedNetEye("192.0.2.11"))
	if err == nil || !strings.Contains(err.Error(), "the Gateway of the NetEyeTenant neteye-tenant-aaaaaaaa") {
		t.Errorf("address of a tenant accepted on create: %v", err)
	}
	if _, err := v.ValidateCreate(context.Background(), sharedNetEye("192.0.2.10")); err != nil {
		t.Errorf("free address rejected: %v", err)
	}
	if _, err := v.ValidateUpdate(context.Background(), sharedNetEye("192.0.2.10"), sharedNetEye("192.0.2.11")); err == nil {
		t.Errorf("update to the address of a tenant accepted")
	}
	// An update that keeps the address is not checked again.
	if _, err := v.ValidateUpdate(context.Background(), sharedNetEye("192.0.2.11"), sharedNetEye("192.0.2.11")); err != nil {
		t.Errorf("update that keeps the address rejected: %v", err)
	}
}
