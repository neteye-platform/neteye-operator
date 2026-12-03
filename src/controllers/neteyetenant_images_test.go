// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
)

// The images of the tenant components follow the NetEye version of the
// cluster, as the images of Keycloak do; the RELATED_IMAGE_* variables of the
// operator override them.
func TestTenantImagesFollowTheNetEyeVersion(t *testing.T) {
	// The defaults, whatever the environment of the developer overrides.
	for _, env := range []string{neteye.RelatedImageClassisServerEnv, neteye.RelatedImageClassisPackagesEnv} {
		t.Setenv(neteye.RelatedImageEnv(env, neteye.CurrentNetEyeVersion), "")
	}
	r, _ := newTenantReconciler(t, netEyeResource())
	images, err := r.tenantImages(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name, image := range map[string]string{"classis-server": images.ClassisServerImage, "classis-packages": images.ClassisPackagesImage} {
		if image == "" {
			t.Errorf("no %s image for NetEye %s", name, neteye.CurrentNetEyeVersion)
		}
	}
	for _, image := range []string{images.ClassisServerImage, images.ClassisPackagesImage} {
		if !strings.Contains(image, "@sha256:") {
			t.Errorf("image %q is not pinned by digest", image)
		}
	}

	t.Setenv(neteye.RelatedImageEnv(neteye.RelatedImageClassisServerEnv, neteye.CurrentNetEyeVersion), "registry.example/classis-server:dev")
	images, err = r.tenantImages(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if images.ClassisServerImage != "registry.example/classis-server:dev" {
		t.Errorf("overrides ignored: %#v", images)
	}
}

// The Server and its Packages are one release of Classis: the supervisor
// Packages of the image must be the ones that the Server of the same version
// expects, so both images name the same tag.
func TestClassisImagesNameTheSameVersion(t *testing.T) {
	for _, env := range []string{neteye.RelatedImageClassisServerEnv, neteye.RelatedImageClassisPackagesEnv} {
		t.Setenv(env, "")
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

func TestTenantImagesNeedOneKnownNetEyeVersion(t *testing.T) {
	r, _ := newTenantReconciler(t)
	if _, err := r.tenantImages(context.Background()); !errors.Is(err, errNoNetEye) {
		t.Errorf("without a NetEye resource: %v, want errNoNetEye", err)
	}

	unknown := netEyeResource()
	unknown.Spec.Version = "9.99"
	r, _ = newTenantReconciler(t, unknown)
	if _, err := r.tenantImages(context.Background()); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("unknown version: %v", err)
	}

	other := netEyeResource()
	other.ObjectMeta = metav1.ObjectMeta{Namespace: "elsewhere", Name: "neteye"}
	other.Spec.Version = neteye.PreviousNetEyeVersion
	r, _ = newTenantReconciler(t, netEyeResource(), other)
	if _, err := r.tenantImages(context.Background()); err == nil || !strings.Contains(err.Error(), "different versions") {
		t.Errorf("disagreeing versions: %v", err)
	}
}
