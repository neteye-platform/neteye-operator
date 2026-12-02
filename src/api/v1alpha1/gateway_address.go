// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package v1alpha1

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation/field"
)

// GatewayAddressAnnotation is the annotation with which a Gateway asks Cilium
// LB IPAM for its addresses: a comma-separated list.
const GatewayAddressAnnotation = "lbipam.cilium.io/ips"

// gatewayAddressPath is the field of a Gateway spec that asks for addresses.
var gatewayAddressPath = field.NewPath("spec", "gateway", "annotations").Key(GatewayAddressAnnotation)

// requestedGatewayAddresses returns the addresses that the annotations of a
// Gateway ask for. An IP address is in its canonical form, so two spellings of
// the same IPv6 address are the same address.
func requestedGatewayAddresses(annotations map[string]string) map[string]struct{} {
	addresses := map[string]struct{}{}
	for _, address := range strings.Split(annotations[GatewayAddressAnnotation], ",") {
		address = strings.TrimSpace(address)
		if address == "" {
			continue
		}
		if ip := net.ParseIP(address); ip != nil {
			address = ip.String()
		}
		addresses[address] = struct{}{}
	}
	return addresses
}

// netEyeGatewayAddresses returns the addresses that the shared Gateway of a
// NetEye resource asks for. A Gateway managed outside the operator asks for
// none: the operator does not create it.
func netEyeGatewayAddresses(neteye *NetEye) map[string]struct{} {
	if !neteye.Spec.Gateway.EffectiveManaged() {
		return nil
	}
	return requestedGatewayAddresses(neteye.Spec.Gateway.Annotations)
}

// tenantGatewayAddresses returns the addresses that the Gateway of a tenant
// asks for. A Gateway managed outside the operator asks for none.
func tenantGatewayAddresses(tenant *NetEyeTenant) map[string]struct{} {
	if !tenant.Spec.Gateway.EffectiveManaged() {
		return nil
	}
	return requestedGatewayAddresses(tenant.Spec.Gateway.EffectiveAnnotations())
}

// addedGatewayAddresses returns the addresses of updated that earlier does
// not have, sorted. An update that asks for no new address is not checked
// again, so a conflict that two concurrent writes left does not block the
// updates that do not change the addresses.
func addedGatewayAddresses(earlier, updated map[string]struct{}) []string {
	var added []string
	for address := range updated {
		if _, ok := earlier[address]; !ok {
			added = append(added, address)
		}
	}
	sort.Strings(added)
	return added
}

// gatewayAddressConflicts refuses each address of added that another Gateway,
// described by holder, already asks for.
func gatewayAddressConflicts(added []string, taken map[string]struct{}, holder string) field.ErrorList {
	var errors field.ErrorList
	for _, address := range added {
		if _, ok := taken[address]; ok {
			errors = append(errors, field.Forbidden(gatewayAddressPath, fmt.Sprintf("the address %s is already asked for by %s; each Gateway needs an address of its own", address, holder)))
		}
	}
	return errors
}
