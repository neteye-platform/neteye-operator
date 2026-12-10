// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"strings"
	"testing"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
)

// The images of the tenant components follow the version of the tenant; the
// RELATED_IMAGE_* variables of the operator override them.
func TestTenantImagesFollowTheTenantVersion(t *testing.T) {
	// The defaults, whatever the environment of the developer overrides.
	for _, env := range []string{neteye.RelatedImageClassisServerEnv, neteye.RelatedImageClassisPackagesEnv} {
		t.Setenv(neteye.RelatedImageEnv(env, neteye.CurrentNetEyeVersion), "")
	}
	images, err := tenantImages(tenantResource())
	if err != nil {
		t.Fatal(err)
	}
	for name, image := range map[string]string{"classis-server": images.ClassisServerImage, "classis-packages": images.ClassisPackagesImage} {
		if image == "" {
			t.Errorf("no %s image for NetEye %s", name, neteye.CurrentNetEyeVersion)
		} else if !strings.Contains(image, "@sha256:") {
			t.Errorf("image %q is not pinned by digest", image)
		}
	}

	t.Setenv(neteye.RelatedImageEnv(neteye.RelatedImageClassisServerEnv, neteye.CurrentNetEyeVersion), "registry.example/classis-server:dev")
	images, err = tenantImages(tenantResource())
	if err != nil {
		t.Fatal(err)
	}
	if images.ClassisServerImage != "registry.example/classis-server:dev" {
		t.Errorf("overrides ignored: %#v", images)
	}
}

func TestTenantImagesNeedAKnownTenantVersion(t *testing.T) {
	tenant := tenantResource()
	tenant.Spec.Version = "9.99"
	if _, err := tenantImages(tenant); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("unknown version: %v", err)
	}
}

// The Server and its Packages are one release of Classis: the supervisor
// Packages of the image must be the ones that the Server of the same version
// expects, so both images name the same tag.
func TestClassisImagesNameTheSameVersion(t *testing.T) {
	for _, env := range []string{neteye.RelatedImageClassisServerEnv, neteye.RelatedImageClassisPackagesEnv} {
		for _, version := range neteye.SupportedVersions() {
			t.Setenv(neteye.RelatedImageEnv(env, version), "")
		}
	}
	tag := func(image string) string {
		name, _, _ := strings.Cut(image, "@")
		return name[strings.LastIndex(name, ":")+1:]
	}
	for _, version := range neteye.SupportedVersions() {
		images, _ := neteye.ComponentsForVersion(version)
		if (images.ClassisServerImage == "") != (images.ClassisPackagesImage == "") {
			t.Errorf("NetEye %s: server image %q, packages image %q: one is missing", version, images.ClassisServerImage, images.ClassisPackagesImage)
		}
		if server, packages := tag(images.ClassisServerImage), tag(images.ClassisPackagesImage); server != packages {
			t.Errorf("NetEye %s: server %q, packages %q: different versions", version, server, packages)
		}
	}
}
