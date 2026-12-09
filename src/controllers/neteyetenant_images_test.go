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
	t.Setenv(neteye.RelatedImageEnv(neteye.RelatedImageClassisServerEnv, neteye.CurrentNetEyeVersion), "")
	images, err := tenantImages(tenantResource())
	if err != nil {
		t.Fatal(err)
	}
	if image := images.ClassisServerImage; image == "" {
		t.Errorf("no classis-server image for NetEye %s", neteye.CurrentNetEyeVersion)
	} else if !strings.Contains(image, "@sha256:") {
		t.Errorf("image %q is not pinned by digest", image)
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
