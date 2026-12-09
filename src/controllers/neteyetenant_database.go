// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
)

// tenantDatabaseEndpoint is where the services reach the PostgreSQL of the
// tenant, and the Secret key of the CA that signs its certificate.
type tenantDatabaseEndpoint struct {
	Host     string
	Port     int32
	CASecret neteye.NetEyeSecretKeySelector
}

// tenantDatabaseEndpointOf returns the endpoint of the database of the tenant,
// empty when the tenant has none. The operator runs no database: an External
// one is the business of whoever runs it.
func tenantDatabaseEndpointOf(tenant *neteye.NetEyeTenant) tenantDatabaseEndpoint {
	database := tenant.Spec.Database
	if database == nil || database.External == nil {
		return tenantDatabaseEndpoint{}
	}
	external := database.External
	return tenantDatabaseEndpoint{Host: external.Host, Port: external.EffectivePort(), CASecret: external.CASecret}
}
