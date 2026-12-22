// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package v1alpha1

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

// TestGeneratedCRDUsesTheTenantNamePattern keeps the name rule of the CRD and
// TenantNamePattern in agreement. A kubebuilder marker cannot read a Go
// constant, so the pattern is written twice; the API server enforces the CRD
// copy and the controller enforces the constant.
func TestGeneratedCRDUsesTheTenantNamePattern(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/neteye.cloud_neteyetenants.yaml")
	if err != nil {
		t.Fatalf("read generated NetEyeTenant CRD: %v", err)
	}
	crd := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(data, crd); err != nil {
		t.Fatalf("decode generated NetEyeTenant CRD: %v", err)
	}
	versions, found, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil || !found || len(versions) == 0 {
		t.Fatalf("find versions in generated CRD: found=%t err=%v", found, err)
	}
	version, ok := versions[0].(map[string]interface{})
	if !ok {
		t.Fatalf("generated CRD version has unexpected type %T", versions[0])
	}
	rules, found, err := unstructured.NestedSlice(version, "schema", "openAPIV3Schema", "x-kubernetes-validations")
	if err != nil || !found {
		t.Fatalf("find validation rules in generated CRD: found=%t err=%v", found, err)
	}
	want := "self.metadata.name.matches('" + TenantNamePattern + "')"
	for _, rule := range rules {
		if entry, ok := rule.(map[string]interface{}); ok && entry["rule"] == want {
			return
		}
	}
	t.Errorf("generated CRD has no rule %q; validation rules: %v", want, rules)
}

func TestTenantNamePatternAcceptsOnlyTheInstallerFormat(t *testing.T) {
	pattern := regexp.MustCompile(TenantNamePattern)
	for name, valid := range map[string]bool{
		"neteye-tenant-2bh46bfv":  true,
		"neteye-tenant-abcdefgh":  true,
		"neteye-tenant-23456789":  true,
		"neteye-tenant-shared":    false,
		"neteye-tenant-2bh46bf":   false,
		"neteye-tenant-2bh46bfvx": false,
		"neteye-tenant-2bh46bf0":  false,
		"neteye-tenant-2bh46bfo":  false,
		"neteye-tenant-2bh46bf1":  false,
		"neteye-tenant-2bh46bfl":  false,
		"neteye-tenant-2bh46bfi":  false,
		"neteye-tenant-2BH46BFV":  false,
		"other-prefix-2bh46bfv":   false,
	} {
		if got := pattern.MatchString(name); got != valid {
			t.Errorf("%q: match = %t, want %t", name, got, valid)
		}
	}
}

func TestNetEyeTenantAlyvixEnabledAndEffectiveRDPPorts(t *testing.T) {
	var spec *NetEyeTenantSpec
	if spec.AlyvixEnabled() {
		t.Error("a nil spec enables Alyvix")
	}
	for name, alyvix := range map[string]*NetEyeAlyvixSpec{"no alyvix": nil, "disabled": {}, "disabled with RDP ports": {RDP: &NetEyeAlyvixRDPSpec{Ports: []int32{3390}}}} {
		if (&NetEyeTenantSpec{Alyvix: alyvix}).AlyvixEnabled() {
			t.Errorf("%s: Alyvix enabled", name)
		}
	}
	enabled := &NetEyeTenantSpec{Alyvix: &NetEyeAlyvixSpec{Enabled: true}}
	if !enabled.AlyvixEnabled() {
		t.Error("Alyvix not enabled")
	}
	if got := enabled.Alyvix.EffectiveRDPPorts(); len(got) != 1 || got[0] != DefaultAlyvixRDPPort {
		t.Errorf("default ports = %v, want [3389]", got)
	}
	configured := &NetEyeAlyvixSpec{Enabled: true, RDP: &NetEyeAlyvixRDPSpec{Ports: []int32{3390}}}
	ports := configured.EffectiveRDPPorts()
	ports[0] = 1
	if configured.RDP.Ports[0] != 3390 {
		t.Error("EffectiveRDPPorts returns the spec slice")
	}
}

// TestGeneratedCRDHasNoImageNorObjectStore keeps out of the spec the images,
// which come from the operator for the NetEye version, and an object store: the
// Classis Server keeps its artifacts in its pod. The number of instances of the
// Internal database is a field of the spec on purpose: spec.database.internal.instances.
func TestGeneratedCRDHasNoImageNorObjectStore(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/neteye.cloud_neteyetenants.yaml")
	if err != nil {
		t.Fatalf("read generated NetEyeTenant CRD: %v", err)
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parse generated NetEyeTenant CRD: %v", err)
	}
	properties := map[string]bool{}
	var walk func(node any)
	walk = func(node any) {
		switch node := node.(type) {
		case map[string]any:
			if props, ok := node["properties"].(map[string]any); ok {
				for name := range props {
					properties[name] = true
				}
			}
			for _, child := range node {
				walk(child)
			}
		case []any:
			for _, child := range node {
				walk(child)
			}
		}
	}
	versions, _ := parsed["spec"].(map[string]any)["versions"].([]any)
	if len(versions) != 1 {
		t.Fatalf("generated CRD has %d versions, want 1", len(versions))
	}
	schema := versions[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
	walk(schema["properties"].(map[string]any)["spec"])
	for _, field := range []string{"image", "imageName", "hostname", "blobs", "objectStorage", "provider"} {
		if properties[field] {
			t.Errorf("generated CRD still has the field %q", field)
		}
	}
	for _, field := range []string{"database", "dbConnection"} {
		if !properties[field] {
			t.Errorf("generated CRD has no field %q", field)
		}
	}
}

func TestTheGatewayOfATenantHasItsDefaultsWhenUnset(t *testing.T) {
	for name, gateway := range map[string]*NetEyeTenantGatewaySpec{"no gateway": nil, "empty gateway": {}} {
		if !gateway.EffectiveManaged() {
			t.Errorf("%s: not managed, want managed by default", name)
		}
		// The literal, not the constant: a new default would make every
		// upgraded tenant rename its Gateway.
		if got := gateway.EffectiveName(); got != "neteye" {
			t.Errorf("%s: name = %q, want neteye", name, got)
		}
		if got := gateway.EffectiveClassName("cilium"); got != "cilium" {
			t.Errorf("%s: class = %q, want the class of the NetEye resource", name, got)
		}
		if got := gateway.EffectiveAnnotations(); got != nil {
			t.Errorf("%s: annotations = %v, want none", name, got)
		}
	}
}

func TestTheGatewayOfATenantTakesItsOwnFields(t *testing.T) {
	gateway := &NetEyeTenantGatewaySpec{Managed: ptr.To(false), Name: "tenant-gateway", ClassName: "other-class", Annotations: map[string]string{"lbipam.cilium.io/ips": "192.0.2.11"}}
	if gateway.EffectiveManaged() {
		t.Error("managed, want unmanaged")
	}
	if got := gateway.EffectiveName(); got != "tenant-gateway" {
		t.Errorf("name = %q", got)
	}
	if got := gateway.EffectiveClassName("cilium"); got != "other-class" {
		t.Errorf("class = %q, want the class of the tenant", got)
	}
	annotations := gateway.EffectiveAnnotations()
	annotations["changed"] = "true"
	if _, changed := gateway.Annotations["changed"]; changed {
		t.Error("the annotations are not a copy")
	}
}

func TestNetEyeTenantSpecEffectiveDatabaseType(t *testing.T) {
	var unset *NetEyeTenantSpec
	for name, spec := range map[string]*NetEyeTenantSpec{
		"nil spec":     unset,
		"no database":  {},
		"no type":      {Database: &TenantDatabaseSpec{}},
		"internal set": {Database: &TenantDatabaseSpec{Type: TenantDatabaseInternal}},
	} {
		if got := spec.EffectiveDatabaseType(); got != TenantDatabaseInternal {
			t.Errorf("%s: type = %q, want %q", name, got, TenantDatabaseInternal)
		}
	}
	if got := (&NetEyeTenantSpec{Database: &TenantDatabaseSpec{Type: TenantDatabaseExternal}}).EffectiveDatabaseType(); got != TenantDatabaseExternal {
		t.Errorf("external set: type = %q, want %q", got, TenantDatabaseExternal)
	}
}

func TestTenantExternalDatabaseEffectivePort(t *testing.T) {
	var unset *TenantExternalDatabaseSpec
	if got := unset.EffectivePort(); got != DefaultTenantExternalDatabasePort {
		t.Errorf("nil spec port = %d, want %d", got, DefaultTenantExternalDatabasePort)
	}
	if got := (&TenantExternalDatabaseSpec{}).EffectivePort(); got != DefaultTenantExternalDatabasePort {
		t.Errorf("unset port = %d, want %d", got, DefaultTenantExternalDatabasePort)
	}
	if got := (&TenantExternalDatabaseSpec{Port: 6432}).EffectivePort(); got != 6432 {
		t.Errorf("set port = %d, want 6432", got)
	}
}

// The defaults that EffectiveClassisServer gives a tenant without
// spec.classisServer are those of the CRD, which the API server applies to one
// with it.
func TestEffectiveClassisServerHasTheDefaultsOfTheCRD(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", "neteye.cloud_neteyetenants.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									ClassisServer struct {
										Properties map[string]struct {
											Default any `json:"default"`
										} `json:"properties"`
									} `json:"classisServer"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatal(err)
	}
	properties := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Spec.Properties.ClassisServer.Properties
	server := (&NetEyeTenantSpec{}).EffectiveClassisServer()
	for field, got := range map[string]string{"basePath": server.BasePath, "logLevel": server.LogLevel, "logFormat": server.LogFormat} {
		if want := properties[field].Default; want != got {
			t.Errorf("%s: EffectiveClassisServer gives %q, the CRD defaults to %v", field, got, want)
		}
	}
}
