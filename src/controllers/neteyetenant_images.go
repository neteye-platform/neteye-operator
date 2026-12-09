// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"fmt"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
)

// tenantImages resolves the images of the tenant components for the version of
// the tenant, the version its install and upgrade follow: from the release data
// of the operator, overridden by the RELATED_IMAGE_* variables of its pod.
func tenantImages(tenant *neteye.NetEyeTenant) (neteye.NetEyeComponents, error) {
	components, ok := neteye.ComponentsForVersion(tenant.Spec.Version)
	if !ok {
		return neteye.NetEyeComponents{}, fmt.Errorf("tenant version %q is not supported; supported versions: %v", tenant.Spec.Version, neteye.SupportedVersions())
	}
	return components, nil
}
