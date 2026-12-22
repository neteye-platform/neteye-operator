// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package v1alpha1

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testTenant(name, namespace, displayName string) *NetEyeTenant {
	return &NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: NetEyeTenantSpec{Version: CurrentNetEyeVersion, DisplayName: displayName}}
}

func tenantWithVersion(version string) *NetEyeTenant {
	tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
	tenant.Spec.Version = version
	return tenant
}

func tenantValidator(t *testing.T, existing ...client.Object) *NetEyeTenantValidator {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, other := range existing {
		builder = builder.WithObjects(other)
	}
	return &NetEyeTenantValidator{reader: builder.Build()}
}

func TestNetEyeTenantValidatorAcceptsATenantInItsOwnNamespace(t *testing.T) {
	if _, err := tenantValidator(t).ValidateCreate(context.Background(), testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")); err != nil {
		t.Fatalf("valid tenant rejected: %v", err)
	}
}

func TestNetEyeTenantValidatorRejectsATenantInAnotherNamespace(t *testing.T) {
	_, err := tenantValidator(t).ValidateCreate(context.Background(), testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-aaaaaaaa", "Default"))
	if err == nil || !strings.Contains(err.Error(), "must equal metadata.name") {
		t.Fatalf("error = %v", err)
	}
}

func TestNetEyeTenantValidatorRequiresAUniqueDisplayNameOnCreate(t *testing.T) {
	existing := testTenant("neteye-tenant-aaaaaaaa", "neteye-tenant-aaaaaaaa", "Café")
	v := tenantValidator(t, existing)
	for name, displayName := range map[string]string{
		"other case":          "CAFÉ",
		"other normalization": "Café",
		"full-width letters":  "Ｃａｆé",
		"more inner spaces":   "Café ",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := v.ValidateCreate(context.Background(), testTenant("neteye-tenant-bbbbbbbb", "neteye-tenant-bbbbbbbb", displayName))
			if err == nil || !strings.Contains(err.Error(), "Duplicate") {
				t.Fatalf("display name %q that looks like %q accepted: %v", displayName, existing.Spec.DisplayName, err)
			}
		})
	}
	if _, err := v.ValidateCreate(context.Background(), testTenant("neteye-tenant-bbbbbbbb", "neteye-tenant-bbbbbbbb", "Second")); err != nil {
		t.Fatalf("distinct display name rejected: %v", err)
	}
}

func TestNetEyeTenantDisplayNameKeyFoldsCaseAndCompatibilityForms(t *testing.T) {
	for _, pair := range [][2]string{
		{"Straße", "STRASSE"},
		{"\ufb01nance", "finance"},
		{"Acme\u00a0Corp", "acme corp"},
		{"Acme  Corp", "Acme Corp"},
	} {
		if !sameDisplayName(pair[0], pair[1]) {
			t.Errorf("%q and %q are different display names, want the same", pair[0], pair[1])
		}
	}
	if sameDisplayName("Acme", "Acne") {
		t.Error("different display names compare as the same")
	}
}

func TestNetEyeTenantValidatorKeepsTheNameOfATenantBeingDeleted(t *testing.T) {
	deleting := testTenant("neteye-tenant-aaaaaaaa", "neteye-tenant-aaaaaaaa", "Acme")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"neteye.cloud/neteye-tenant"}
	_, err := tenantValidator(t, deleting).ValidateCreate(context.Background(), testTenant("neteye-tenant-bbbbbbbb", "neteye-tenant-bbbbbbbb", "Acme"))
	if err == nil || !strings.Contains(err.Error(), "Duplicate") {
		t.Fatalf("display name of a tenant being deleted accepted: %v", err)
	}
}

func TestNetEyeTenantValidatorReportsAReadFailureAsAServerError(t *testing.T) {
	v := &NetEyeTenantValidator{reader: failingReader{}}
	_, err := v.ValidateCreate(context.Background(), testTenant("neteye-tenant-bbbbbbbb", "neteye-tenant-bbbbbbbb", "Acme"))
	if !apierrors.IsInternalError(err) {
		t.Fatalf("error = %v, want an internal server error that the client can retry", err)
	}
}

type failingReader struct{ client.Reader }

func (failingReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("connection refused")
}

func TestNetEyeTenantValidatorChecksUniquenessOnlyForANewDisplayName(t *testing.T) {
	// Two tenants with the same display name can exist after two concurrent
	// creates. Updates that keep the name, such as the removal of a finalizer,
	// must still pass; a rename to another taken name must not.
	first := testTenant("neteye-tenant-aaaaaaaa", "neteye-tenant-aaaaaaaa", "Default")
	second := testTenant("neteye-tenant-bbbbbbbb", "neteye-tenant-bbbbbbbb", "Default")
	third := testTenant("neteye-tenant-cccccccc", "neteye-tenant-cccccccc", "Third")
	v := tenantValidator(t, first, second, third)

	if _, err := v.ValidateUpdate(context.Background(), second, second); err != nil {
		t.Errorf("update that keeps the display name rejected: %v", err)
	}
	recased := testTenant(second.Name, second.Namespace, "default")
	if _, err := v.ValidateUpdate(context.Background(), second, recased); err != nil {
		t.Errorf("change of case only rejected: %v", err)
	}
	renamed := testTenant(third.Name, third.Namespace, "DEFAULT")
	if _, err := v.ValidateUpdate(context.Background(), third, renamed); err == nil || !strings.Contains(err.Error(), "Duplicate") {
		t.Errorf("rename to a taken display name accepted: %v", err)
	}
	deleting := renamed.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	if _, err := v.ValidateUpdate(context.Background(), third, deleting); err != nil {
		t.Errorf("update of a tenant being deleted rejected: %v", err)
	}
}

func TestNetEyeTenantValidatorUsesTheVersionRulesOfNetEye(t *testing.T) {
	v := tenantValidator(t)
	for version, wantErr := range map[string]bool{CurrentNetEyeVersion: false, PreviousNetEyeVersion: true, "99.99": true} {
		if _, err := v.ValidateCreate(context.Background(), tenantWithVersion(version)); (err != nil) != wantErr {
			t.Errorf("create with version %q: error = %v, wantErr %t", version, err, wantErr)
		}
	}
	for _, tt := range []struct {
		oldVersion, newVersion string
		wantErr                bool
	}{
		{CurrentNetEyeVersion, CurrentNetEyeVersion, false},
		{PreviousNetEyeVersion, CurrentNetEyeVersion, false},
		{PreviousNetEyeVersion, PreviousNetEyeVersion, true},
		{CurrentNetEyeVersion, PreviousNetEyeVersion, true},
		{"4.48", CurrentNetEyeVersion, true},
	} {
		if _, err := v.ValidateUpdate(context.Background(), tenantWithVersion(tt.oldVersion), tenantWithVersion(tt.newVersion)); (err != nil) != tt.wantErr {
			t.Errorf("update from %q to %q: error = %v, wantErr %t", tt.oldVersion, tt.newVersion, err, tt.wantErr)
		}
	}
	// The finalizer of a tenant at the previous version can still go.
	deleting := tenantWithVersion(PreviousNetEyeVersion)
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	if _, err := v.ValidateUpdate(context.Background(), tenantWithVersion(PreviousNetEyeVersion), deleting); err != nil {
		t.Errorf("update of a tenant being deleted rejected: %v", err)
	}
}

func TestNetEyeTenantValidatorRefusesAVersionNewerThanNetEye(t *testing.T) {
	previous := netEyeWithVersion(PreviousNetEyeVersion)
	previous.Name = "neteye"
	v := tenantValidator(t, previous)
	if _, err := v.ValidateCreate(context.Background(), tenantWithVersion(CurrentNetEyeVersion)); err == nil || !strings.Contains(err.Error(), "upgrade it to") {
		t.Errorf("create of a tenant newer than NetEye: error = %v", err)
	}
	if _, err := v.ValidateUpdate(context.Background(), tenantWithVersion(PreviousNetEyeVersion), tenantWithVersion(CurrentNetEyeVersion)); err == nil || !strings.Contains(err.Error(), "upgrade it to") {
		t.Errorf("upgrade of a tenant before NetEye: error = %v", err)
	}
	// An update that keeps the version is not an upgrade.
	if _, err := v.ValidateUpdate(context.Background(), tenantWithVersion(CurrentNetEyeVersion), tenantWithVersion(CurrentNetEyeVersion)); err != nil {
		t.Errorf("update that keeps the version rejected: %v", err)
	}

	current := netEyeWithVersion(CurrentNetEyeVersion)
	current.Name = "neteye"
	if _, err := tenantValidator(t, current).ValidateUpdate(context.Background(), tenantWithVersion(PreviousNetEyeVersion), tenantWithVersion(CurrentNetEyeVersion)); err != nil {
		t.Errorf("upgrade of a tenant after NetEye rejected: %v", err)
	}
}

func TestNetEyeValidatorRefusesAnUpgradeWhileATenantIsAtAnotherVersion(t *testing.T) {
	done := testTenant("neteye-tenant-aaaaaaaa", "neteye-tenant-aaaaaaaa", "Done")
	done.Spec.Version = PreviousNetEyeVersion
	done.Status.CurrentVersion = PreviousNetEyeVersion
	behind := testTenant("neteye-tenant-bbbbbbbb", "neteye-tenant-bbbbbbbb", "Behind")
	behind.Spec.Version = PreviousNetEyeVersion
	behind.Status.CurrentVersion = "4.49"
	// A tenant that never completed a version installs the version that it is
	// set to, so it does not hold the upgrade back.
	neverInstalled := testTenant("neteye-tenant-cccccccc", "neteye-tenant-cccccccc", "Never installed")
	neverInstalled.Spec.Version = PreviousNetEyeVersion
	deleting := testTenant("neteye-tenant-dddddddd", "neteye-tenant-dddddddd", "Deleting")
	deleting.Status.CurrentVersion = "4.49"
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"neteye.cloud/neteye-tenant"}

	validator := func(objects ...client.Object) *NetEyeValidator {
		scheme := runtime.NewScheme()
		if err := AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		return &NetEyeValidator{reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()}
	}
	upgrade := func(objects ...client.Object) error {
		_, err := validator(objects...).ValidateUpdate(context.Background(), netEyeWithVersion(PreviousNetEyeVersion), netEyeWithVersion(CurrentNetEyeVersion))
		return err
	}
	err := upgrade(done, behind, neverInstalled, deleting)
	if err == nil || !strings.Contains(err.Error(), `neteye-tenant-bbbbbbbb (current version "4.49")`) || strings.Contains(err.Error(), "neteye-tenant-cccccccc") || strings.Contains(err.Error(), "neteye-tenant-dddddddd") {
		t.Errorf("upgrade with a tenant at another version: error = %v", err)
	}
	if err := upgrade(done, neverInstalled, deleting); err != nil {
		t.Errorf("upgrade with every installed tenant at NetEye %s rejected: %v", PreviousNetEyeVersion, err)
	}
	// An update that keeps the version is not an upgrade.
	if _, err := validator(behind).ValidateUpdate(context.Background(), netEyeWithVersion(CurrentNetEyeVersion), netEyeWithVersion(CurrentNetEyeVersion)); err != nil {
		t.Errorf("update that keeps the version rejected: %v", err)
	}
}

func TestNetEyeTenantSpecDefaults(t *testing.T) {
	spec := &NetEyeTenantSpec{}
	if !spec.EffectiveUseProcedureGates() {
		t.Error("procedure gates are off without useProcedureGates, want on")
	}
	if got := spec.EffectiveCABundle(); got != (NetEyeConfigMapKeySelector{Name: DefaultCABundleConfigMapName, Key: DefaultCABundleKey}) {
		t.Errorf("CA bundle = %#v, want the default", got)
	}
	spec.UseProcedureGates = new(bool)
	spec.CABundle = &NetEyeConfigMapKeySelector{Name: "tenant-ca"}
	if spec.EffectiveUseProcedureGates() {
		t.Error("procedure gates are on with useProcedureGates false")
	}
	if got := spec.EffectiveCABundle(); got != (NetEyeConfigMapKeySelector{Name: "tenant-ca", Key: DefaultCABundleKey}) {
		t.Errorf("CA bundle = %#v, want the name that was set and the default key", got)
	}
}

// The rules that tie the Classis Server to the database of the tenant live in
// the webhook: OLM refuses a CRD upgrade that adds them to spec as CEL. On a
// database of type External, spec.classisServer is required with the
// credentials of the server; on a database of type Internal it is optional and
// names none.
func TestNetEyeTenantValidatorChecksTheDatabaseOfTheClassisServer(t *testing.T) {
	secret := &NetEyeSecretKeySelector{Name: "classis-db", Key: "password"}
	credentials := &ClassisServerDBConnectionSpec{UsernameSecret: secret, PasswordSecret: secret}
	external := externalTestDatabase()
	cases := []struct {
		name     string
		database *TenantDatabaseSpec
		server   *NetEyeClassisServerSpec
		want     []string
		// createOnly checks the create alone: an update that keeps what it has
		// is accepted.
		createOnly bool
	}{
		{name: "database unset, no server", database: nil},
		{name: "internal, no server", database: &TenantDatabaseSpec{Type: TenantDatabaseInternal}},
		{name: "database unset, with a server", server: &NetEyeClassisServerSpec{LogLevel: "debug"}},
		{name: "internal, with its database name", database: &TenantDatabaseSpec{Type: TenantDatabaseInternal}, server: &NetEyeClassisServerSpec{DBConnection: &ClassisServerDBConnectionSpec{DBName: "classis_lab"}}},
		{name: "internal, with credentials", database: &TenantDatabaseSpec{Type: TenantDatabaseInternal}, server: &NetEyeClassisServerSpec{DBConnection: credentials}, want: []string{"spec.classisServer.dbConnection.usernameSecret", "spec.classisServer.dbConnection.passwordSecret", "the operator creates the role"}, createOnly: true},
		{name: "internal, with a bad base path", server: &NetEyeClassisServerSpec{BasePath: "classis"}, want: []string{"spec.classisServer.basePath"}},
		{name: "external, no server", database: external, want: []string{"spec.classisServer: Required value", "dbConnection.usernameSecret"}},
		{name: "external without credentials", database: external, server: &NetEyeClassisServerSpec{}, want: []string{"usernameSecret", "passwordSecret"}},
		{name: "external without a password", database: external, server: &NetEyeClassisServerSpec{DBConnection: &ClassisServerDBConnectionSpec{UsernameSecret: secret}}, want: []string{"passwordSecret"}},
		{name: "external with credentials", database: external, server: &NetEyeClassisServerSpec{DBConnection: credentials}},
		{name: "external with its database name", database: external, server: &NetEyeClassisServerSpec{DBConnection: &ClassisServerDBConnectionSpec{DBName: "classis_lab", UsernameSecret: secret, PasswordSecret: secret}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
			tenant.Spec.Database = tc.database
			tenant.Spec.ClassisServer = tc.server
			_, created := tenantValidator(t).ValidateCreate(context.Background(), tenant)
			_, updated := tenantValidator(t).ValidateUpdate(context.Background(), tenant.DeepCopy(), tenant)
			results := map[string]error{"create": created, "update": updated}
			if tc.createOnly {
				// An update that leaves the credentials as they were is accepted
				// with a warning: see TestNetEyeTenantValidatorKeepsAnOlderInternalObjectUpdatable.
				delete(results, "update")
			}
			for verb, err := range results {
				if len(tc.want) == 0 && err != nil {
					t.Errorf("%s: valid tenant rejected: %v", verb, err)
				}
				for _, want := range tc.want {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("%s: error = %v, want %q", verb, err, want)
					}
				}
			}
		})
	}
}

// A tenant that is being deleted is accepted whatever its spec, so that its
// finalizer can be removed.
func TestNetEyeTenantValidatorAcceptsAnInvalidTenantBeingDeleted(t *testing.T) {
	tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
	tenant.Spec.ClassisServer = &NetEyeClassisServerSpec{}
	now := metav1.Now()
	tenant.DeletionTimestamp = &now
	if _, err := tenantValidator(t).ValidateUpdate(context.Background(), tenant.DeepCopy(), tenant); err != nil {
		t.Fatalf("tenant being deleted rejected: %v", err)
	}
}

// testClassisServer is a Classis Server with the credentials that a database
// of type External needs.
func testClassisServer() *NetEyeClassisServerSpec {
	secret := &NetEyeSecretKeySelector{Name: "classis-db", Key: "password"}
	return &NetEyeClassisServerSpec{DBConnection: &ClassisServerDBConnectionSpec{UsernameSecret: secret, PasswordSecret: secret}}
}

func externalTestDatabase() *TenantDatabaseSpec {
	return &TenantDatabaseSpec{Type: TenantDatabaseExternal, External: &TenantExternalDatabaseSpec{Host: "pg.example.com", CASecret: NetEyeSecretKeySelector{Name: "pg-ca", Key: "ca.crt"}}}
}

// The member of the type of the database is set, and only that member: an
// External database needs its member, with a host that is a DNS name or an IP
// address, and an Internal database has none, on create and on update.
func TestNetEyeTenantValidatorChecksTheMemberOfTheDatabase(t *testing.T) {
	on := func(host string) *TenantDatabaseSpec {
		database := externalTestDatabase()
		database.External.Host = host
		return database
	}
	const badHost = "spec.database.external.host: Invalid value"
	cases := []struct {
		name     string
		database *TenantDatabaseSpec
		want     string
	}{
		{name: "no database"},
		{name: "database without a type", database: &TenantDatabaseSpec{}},
		{name: "internal", database: &TenantDatabaseSpec{Type: TenantDatabaseInternal}},
		{name: "internal with an external member", database: &TenantDatabaseSpec{Type: TenantDatabaseInternal, External: externalTestDatabase().External}, want: "spec.database.external: Forbidden: must not be set when type is Internal, the default: set type to External"},
		{name: "external member without a type", database: &TenantDatabaseSpec{External: externalTestDatabase().External}, want: "set type to External to use an external database"},
		{name: "external", database: externalTestDatabase()},
		{name: "external without its member", database: &TenantDatabaseSpec{Type: TenantDatabaseExternal}, want: "spec.database.external: Required value"},
		{name: "service of the namespace", database: on("postgres")},
		{name: "IPv4 address", database: on("10.0.0.5")},
		{name: "IPv6 address", database: on("2001:db8::1")},
		{name: "host with a port", database: on("pg:5432"), want: badHost},
		{name: "URL", database: on("postgres://pg"), want: badHost},
		{name: "host with a path", database: on("pg.example.com/db"), want: badHost},
		{name: "bracketed IPv6 address", database: on("[2001:db8::1]"), want: badHost},
		{name: "uppercase", database: on("PG.example.com"), want: badHost},
		{name: "surrounding whitespace", database: on(" pg.example.com"), want: badHost},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
			tenant.Spec.Database = tc.database
			if tenant.Spec.EffectiveDatabaseType() == TenantDatabaseExternal {
				tenant.Spec.ClassisServer = testClassisServer()
			}
			_, created := tenantValidator(t).ValidateCreate(context.Background(), tenant)
			_, updated := tenantValidator(t).ValidateUpdate(context.Background(), tenant.DeepCopy(), tenant)
			for verb, err := range map[string]error{"create": created, "update": updated} {
				if tc.want == "" && err != nil {
					t.Errorf("%s: valid tenant rejected: %v", verb, err)
				}
				if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
					t.Errorf("%s: error = %v, want %q", verb, err, tc.want)
				}
			}
		})
	}
}

// The database of a tenant can be edited, and its type changes from Internal,
// the default, to External, but never back: the removal of an External
// database is a change back to Internal. A tenant that is being deleted is
// exempt.
func TestNetEyeTenantValidatorKeepsTheDatabaseOfTheTenant(t *testing.T) {
	bare := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
	internal := bare.DeepCopy()
	internal.Spec.Database = &TenantDatabaseSpec{Type: TenantDatabaseInternal}
	untyped := bare.DeepCopy()
	untyped.Spec.Database = &TenantDatabaseSpec{}
	withDatabase := bare.DeepCopy()
	withDatabase.Spec.Database = externalTestDatabase()
	withDatabase.Spec.ClassisServer = testClassisServer()
	moved := withDatabase.DeepCopy()
	moved.Spec.Database.External.Host = "pg2.example.com"
	moved.Spec.Database.External.Port = 6432
	deleting := bare.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now

	v := tenantValidator(t)
	for name, update := range map[string]struct{ old, new *NetEyeTenant }{
		"adding an external database":        {bare, withDatabase},
		"changing internal to external":      {internal, withDatabase},
		"changing an unset type to external": {untyped, withDatabase},
		"setting the default type":           {bare, internal},
		"editing the database":               {withDatabase, moved},
		"removing it while deleting":         {withDatabase, deleting},
		"keeping a tenant without one":       {bare, bare.DeepCopy()},
		"keeping an internal database":       {internal, internal.DeepCopy()},
		"keeping an external database":       {withDatabase, withDatabase.DeepCopy()},
	} {
		if _, err := v.ValidateUpdate(context.Background(), update.old, update.new); err != nil {
			t.Errorf("%s rejected: %v", name, err)
		}
	}
	for name, update := range map[string]struct {
		old, new *NetEyeTenant
		want     string
	}{
		"removing an external database":  {withDatabase, bare, "spec.database.type: Invalid value"},
		"changing external to internal":  {withDatabase, internal, "spec.database.type: Invalid value"},
		"unsetting the type of external": {withDatabase, untyped, "spec.database.type: Invalid value"},
	} {
		if _, err := v.ValidateUpdate(context.Background(), update.old, update.new); err == nil || !strings.Contains(err.Error(), update.want) {
			t.Errorf("%s: error = %v, want %q", name, err, update.want)
		}
	}
}

// The base path cannot change or be removed, the default /classis included,
// because the hosts that enrolled keep their base URL. An empty value is the
// default, so writing or leaving out the default changes nothing.
func TestNetEyeTenantValidatorKeepsTheBasePathOfTheClassisServer(t *testing.T) {
	tenantWith := func(server *NetEyeClassisServerSpec) *NetEyeTenant {
		tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
		tenant.Spec.Database = externalTestDatabase()
		if server != nil {
			secret := &NetEyeSecretKeySelector{Name: "classis-db", Key: "password"}
			server.DBConnection = &ClassisServerDBConnectionSpec{UsernameSecret: secret, PasswordSecret: secret}
		}
		tenant.Spec.ClassisServer = server
		return tenant
	}
	v := tenantValidator(t)
	empty := func() *NetEyeTenant { return tenantWith(&NetEyeClassisServerSpec{}) }
	path := func(basePath string) *NetEyeTenant { return tenantWith(&NetEyeClassisServerSpec{BasePath: basePath}) }
	for name, update := range map[string]struct{ old, new *NetEyeTenant }{
		"writing the default":     {empty(), path("/classis")},
		"leaving out the default": {path("/classis"), empty()},
		"keeping the default":     {empty(), empty()},
		"keeping another path":    {path("/fleet"), path("/fleet")},
		// A value that the rule now refuses was never served, so it can be fixed.
		"fixing a refused value": {path("/classis/.."), path("/fleet")},
	} {
		if _, err := v.ValidateUpdate(context.Background(), update.old, update.new); err != nil {
			t.Errorf("%s rejected: %v", name, err)
		}
	}
	for name, update := range map[string]struct{ old, new *NetEyeTenant }{
		"moving from the default":     {empty(), path("/fleet")},
		"changing it":                 {path("/fleet"), path("/agents")},
		"going back to the default":   {path("/fleet"), empty()},
		"removing the Classis Server": {path("/fleet"), tenantWith(nil)},
	} {
		_, err := v.ValidateUpdate(context.Background(), update.old, update.new)
		if err == nil || !strings.Contains(err.Error(), "spec.classisServer.basePath") {
			t.Errorf("%s: error = %v, want one naming spec.classisServer.basePath", name, err)
		}
	}
}

// The webhook refuses a basePath the Classis Server would refuse at startup,
// and names the field.
func TestNetEyeTenantValidatorChecksTheBasePathOfTheClassisServer(t *testing.T) {
	for _, ok := range []string{"", "/classis", "/fleet/classis", "/a-b_c.d~e", "/.well-known", "/...", "/classis/..x"} {
		if reason := ValidateClassisServerBasePath(ok); reason != "" {
			t.Errorf("%q should be valid: %s", ok, reason)
		}
	}
	// The Gateway API refuses a `.` or `..` segment in the path of a route.
	for _, bad := range []string{"classis", "/", "/classis/", "//classis", "/classis//agents", "/classis?x=1", "/classis#top", "/with space", "/{id}", "/*", "/.", "/..", "/classis/.", "/classis/..", "/a/./b", "/a/../b"} {
		tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
		tenant.Spec.Database = externalTestDatabase()
		tenant.Spec.ClassisServer = &NetEyeClassisServerSpec{BasePath: bad}
		_, err := tenantValidator(t).ValidateCreate(context.Background(), tenant)
		if err == nil || !strings.Contains(err.Error(), "spec.classisServer.basePath") {
			t.Errorf("%q: error = %v, want one naming spec.classisServer.basePath", bad, err)
		}
	}
}

func TestNetEyeTenantValidatorChecksTheDatabaseOfTheVulnerabilityManagement(t *testing.T) {
	secret := &NetEyeSecretKeySelector{Name: "vm-db", Key: "value"}
	external := &TenantDatabaseSpec{Type: TenantDatabaseExternal, External: &TenantExternalDatabaseSpec{Host: "db.example.com", CASecret: NetEyeSecretKeySelector{Name: "db-ca", Key: "ca.crt"}}}
	for _, test := range []struct {
		name       string
		enabled    bool
		database   *TenantDatabaseSpec
		connection *VulnerabilityManagementDBConnectionSpec
		want       []string
	}{
		{name: "disabled needs nothing"},
		{name: "internal, no connection", enabled: true},
		{name: "internal, its database name", enabled: true, connection: &VulnerabilityManagementDBConnectionSpec{DBName: "vm_lab"}},
		{name: "internal, with credentials", enabled: true, connection: &VulnerabilityManagementDBConnectionSpec{UsernameSecret: secret, PasswordSecret: secret}, want: []string{"spec.vulnerabilityManagement.dbConnection.usernameSecret", "spec.vulnerabilityManagement.dbConnection.passwordSecret", "the operator creates the role"}},
		{name: "no connection", enabled: true, database: external, want: []string{"usernameSecret", "passwordSecret"}},
		{name: "no password", enabled: true, database: external, connection: &VulnerabilityManagementDBConnectionSpec{UsernameSecret: secret}, want: []string{"passwordSecret"}},
		{name: "complete", enabled: true, database: external, connection: &VulnerabilityManagementDBConnectionSpec{UsernameSecret: secret, PasswordSecret: secret}},
	} {
		t.Run(test.name, func(t *testing.T) {
			tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
			tenant.Spec.Database = test.database
			if tenant.Spec.EffectiveDatabaseType() == TenantDatabaseExternal {
				tenant.Spec.ClassisServer = testClassisServer()
			}
			tenant.Spec.VulnerabilityManagement = &NetEyeVulnerabilityManagementSpec{Enabled: test.enabled, DBConnection: test.connection}
			_, err := tenantValidator(t).ValidateCreate(context.Background(), tenant)
			if len(test.want) == 0 {
				if err != nil {
					t.Fatalf("rejected: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted")
			}
			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q should mention %q", err, want)
				}
			}
		})
	}
}

func TestNetEyeTenantValidatorRefusesTheVulnerabilityManagementOnALineWithoutIt(t *testing.T) {
	secret := &NetEyeSecretKeySelector{Name: "vm-db", Key: "value"}
	for version, wantRefused := range map[string]bool{PreviousNetEyeVersion: true, CurrentNetEyeVersion: false} {
		tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
		tenant.Spec.Version = version
		tenant.Spec.Database = &TenantDatabaseSpec{Type: TenantDatabaseExternal, External: &TenantExternalDatabaseSpec{Host: "db.example.com", CASecret: NetEyeSecretKeySelector{Name: "db-ca", Key: "ca.crt"}}}
		tenant.Spec.VulnerabilityManagement = &NetEyeVulnerabilityManagementSpec{Enabled: true, DBConnection: &VulnerabilityManagementDBConnectionSpec{UsernameSecret: secret, PasswordSecret: secret}}
		errors := ValidateVulnerabilityManagement(tenant)
		if refused := len(errors) > 0; refused != wantRefused {
			t.Errorf("NetEye %s: errors = %v, want refused = %v", version, errors, wantRefused)
		}
		if wantRefused && !strings.Contains(errors.ToAggregate().Error(), "does not ship") {
			t.Errorf("NetEye %s: error %v should say the line does not ship the module", version, errors)
		}
	}
}

func internalTenantWithSize(size string) *NetEyeTenant {
	tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
	if size != "" {
		tenant.Spec.Database = &TenantDatabaseSpec{Type: TenantDatabaseInternal, Internal: &TenantInternalDatabaseSpec{StorageSize: resource.MustParse(size)}}
	}
	return tenant
}

// The volume of the Internal database grows and never shrinks. An unset size is
// the default, 10Gi, so removing a size that is smaller than it is a shrink
// only when the default is smaller than the old size.
func TestNetEyeTenantValidatorDoesNotShrinkTheInternalDatabase(t *testing.T) {
	v := tenantValidator(t)
	for name, update := range map[string]struct{ old, new *NetEyeTenant }{
		"growing":                   {internalTenantWithSize("10Gi"), internalTenantWithSize("20Gi")},
		"keeping":                   {internalTenantWithSize("20Gi"), internalTenantWithSize("20Gi")},
		"the same size in a unit":   {internalTenantWithSize("1024Mi"), internalTenantWithSize("1Gi")},
		"setting the default":       {internalTenantWithSize(""), internalTenantWithSize("10Gi")},
		"growing from the default":  {internalTenantWithSize(""), internalTenantWithSize("11Gi")},
		"removing the default size": {internalTenantWithSize("10Gi"), internalTenantWithSize("")},
	} {
		if _, err := v.ValidateUpdate(context.Background(), update.old, update.new); err != nil {
			t.Errorf("%s rejected: %v", name, err)
		}
	}
	for name, update := range map[string]struct{ old, new *NetEyeTenant }{
		"shrinking":                  {internalTenantWithSize("20Gi"), internalTenantWithSize("10Gi")},
		"shrinking by a byte":        {internalTenantWithSize("20Gi"), internalTenantWithSize("21474836479")},
		"going back to the default":  {internalTenantWithSize("20Gi"), internalTenantWithSize("")},
		"shrinking from the default": {internalTenantWithSize(""), internalTenantWithSize("5Gi")},
	} {
		if _, err := v.ValidateUpdate(context.Background(), update.old, update.new); err == nil || !strings.Contains(err.Error(), "spec.database.internal.storageSize") || !strings.Contains(err.Error(), "shrink") {
			t.Errorf("%s: error = %v, want a refusal to shrink spec.database.internal.storageSize", name, err)
		}
	}
	// The change to External is not a shrink, and the size is gone with it.
	external := internalTenantWithSize("")
	external.Spec.Database = externalTestDatabase()
	external.Spec.ClassisServer = testClassisServer()
	if _, err := v.ValidateUpdate(context.Background(), internalTenantWithSize("20Gi"), external); err != nil {
		t.Errorf("changing to External rejected: %v", err)
	}
}

func TestNetEyeTenantValidatorRefusesTheInternalMemberOnAnExternalDatabase(t *testing.T) {
	tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
	tenant.Spec.Database = externalTestDatabase()
	tenant.Spec.Database.Internal = &TenantInternalDatabaseSpec{StorageSize: resource.MustParse("20Gi")}
	tenant.Spec.ClassisServer = testClassisServer()
	if _, err := tenantValidator(t).ValidateCreate(context.Background(), tenant); err == nil || !strings.Contains(err.Error(), "spec.database.internal: Forbidden") {
		t.Errorf("error = %v, want spec.database.internal forbidden on an External database", err)
	}
}

// The role of a service has the name of its database, so the names are the
// ones of PostgreSQL roles, and two services cannot share one.
func TestNetEyeTenantValidatorChecksTheNamesOfTheInternalDatabases(t *testing.T) {
	for name, test := range map[string]struct {
		classis, vulnerability string
		want                   string
	}{
		"the defaults":           {"", "", ""},
		"their own names":        {"classis_lab", "vm_lab", ""},
		"the same name":          {"shared", "shared", "Duplicate value"},
		"a default of the other": {"", "classis", "Duplicate value"},
		"postgres":               {"postgres", "", "reserved"},
		"app":                    {"app", "", "reserved"},
		"a pg_ role":             {"", "pg_monitor", "reserved"},
		"all":                    {"all", "", "reserved"},
		"replication":            {"", "replication", "reserved"},
	} {
		tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
		tenant.Spec.ClassisServer = &NetEyeClassisServerSpec{DBConnection: &ClassisServerDBConnectionSpec{DBName: test.classis}}
		tenant.Spec.VulnerabilityManagement = &NetEyeVulnerabilityManagementSpec{Enabled: true, DBConnection: &VulnerabilityManagementDBConnectionSpec{DBName: test.vulnerability}}
		_, err := tenantValidator(t).ValidateCreate(context.Background(), tenant)
		switch {
		case test.want == "" && err != nil:
			t.Errorf("%s: rejected: %v", name, err)
		case test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)):
			t.Errorf("%s: error = %v, want %q", name, err, test.want)
		}
	}
}

func internalTenantWithServices(classis, vulnerability string, enabled bool) *NetEyeTenant {
	tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
	tenant.Spec.ClassisServer = &NetEyeClassisServerSpec{DBConnection: &ClassisServerDBConnectionSpec{DBName: classis}}
	tenant.Spec.VulnerabilityManagement = &NetEyeVulnerabilityManagementSpec{Enabled: enabled, DBConnection: &VulnerabilityManagementDBConnectionSpec{DBName: vulnerability}}
	return tenant
}

// The role of a service has the name of its database and a Secret that is made
// once for that name, so the name does not change while the role exists.
func TestNetEyeTenantValidatorKeepsTheDatabaseNamesOfAnInternalDatabase(t *testing.T) {
	v := tenantValidator(t)
	for name, update := range map[string]struct{ old, new *NetEyeTenant }{
		"keeping the names":              {internalTenantWithServices("", "", true), internalTenantWithServices("", "", true)},
		"writing the default":            {internalTenantWithServices("", "", true), internalTenantWithServices("classis", "vulnerability_management", true)},
		"a module that never ran":        {internalTenantWithServices("", "a_name", false), internalTenantWithServices("", "another_name", true)},
		"a module that is being enabled": {internalTenantWithServices("", "", false), internalTenantWithServices("", "vm_lab", true)},
		"leaving the Internal database": {internalTenantWithServices("classis", "", true), func() *NetEyeTenant {
			t := internalTenantWithServices("classis_lab", "", true)
			t.Spec.Database = externalTestDatabase()
			t.Spec.ClassisServer.DBConnection.UsernameSecret = &NetEyeSecretKeySelector{Name: "a", Key: "b"}
			t.Spec.ClassisServer.DBConnection.PasswordSecret = &NetEyeSecretKeySelector{Name: "a", Key: "c"}
			t.Spec.VulnerabilityManagement.DBConnection.UsernameSecret = &NetEyeSecretKeySelector{Name: "a", Key: "b"}
			t.Spec.VulnerabilityManagement.DBConnection.PasswordSecret = &NetEyeSecretKeySelector{Name: "a", Key: "c"}
			return t
		}()},
	} {
		if _, err := v.ValidateUpdate(context.Background(), update.old, update.new); err != nil {
			t.Errorf("%s rejected: %v", name, err)
		}
	}
	for name, test := range map[string]struct {
		old, new *NetEyeTenant
		want     string
	}{
		"renaming the database of the server":        {internalTenantWithServices("", "", true), internalTenantWithServices("classis_lab", "", true), "spec.classisServer.dbConnection.dbName"},
		"renaming it back to the default":            {internalTenantWithServices("classis_lab", "", true), internalTenantWithServices("", "", true), "spec.classisServer.dbConnection.dbName"},
		"renaming the database of a module that ran": {internalTenantWithServices("", "", true), internalTenantWithServices("", "vm_lab", true), "spec.vulnerabilityManagement.dbConnection.dbName"},
		"renaming it while the module is off":        {internalTenantWithServices("", "", true), internalTenantWithServices("", "vm_lab", false), "spec.vulnerabilityManagement.dbConnection.dbName"},
	} {
		if _, err := v.ValidateUpdate(context.Background(), test.old, test.new); err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "immutable") {
			t.Errorf("%s: error = %v, want %q immutable", name, err, test.want)
		}
	}
}

// An object that an earlier version accepted must still be updatable: its
// version changes when the installer upgrades it. Before the operator ran the
// Internal database, vulnerability management on it was ignored, so the object
// can hold Secrets and a reserved name that the webhook now refuses to set.
func TestNetEyeTenantValidatorKeepsAnOlderInternalObjectUpdatable(t *testing.T) {
	secret := func(key string) *NetEyeSecretKeySelector { return &NetEyeSecretKeySelector{Name: "vm-db", Key: key} }
	older := func() *NetEyeTenant {
		tenant := internalTenantWithServices("", "postgres", true)
		tenant.Spec.ClassisServer = nil
		tenant.Spec.Version = PreviousNetEyeVersion
		tenant.Spec.VulnerabilityManagement.DBConnection.UsernameSecret = secret("username")
		tenant.Spec.VulnerabilityManagement.DBConnection.PasswordSecret = secret("password")
		return tenant
	}
	v := tenantValidator(t, &NetEye{ObjectMeta: metav1.ObjectMeta{Namespace: NetEyeNamespace, Name: "neteye"}, Spec: NetEyeSpec{Version: CurrentNetEyeVersion}})

	upgraded := older()
	upgraded.Spec.Version = CurrentNetEyeVersion
	warnings, err := v.ValidateUpdate(context.Background(), older(), upgraded)
	if err != nil {
		t.Fatalf("the upgrade of the version is rejected: %v", err)
	}
	if text := strings.Join(warnings, "\n"); !strings.Contains(text, "usernameSecret is ignored") || !strings.Contains(text, "passwordSecret is ignored") {
		t.Errorf("warnings = %q, want the Secrets named as ignored", text)
	}

	for name, change := range map[string]struct {
		edit func(*NetEyeTenant)
		want string
	}{
		"a new Secret":          {func(t *NetEyeTenant) { t.Spec.VulnerabilityManagement.DBConnection.UsernameSecret = secret("other") }, "spec.vulnerabilityManagement.dbConnection.usernameSecret"},
		"another reserved name": {func(t *NetEyeTenant) { t.Spec.VulnerabilityManagement.DBConnection.DBName = "pg_lab" }, "reserved"},
		"a name that clashes":   {func(t *NetEyeTenant) { t.Spec.VulnerabilityManagement.DBConnection.DBName = "classis" }, "Duplicate"},
	} {
		changed := upgraded.DeepCopy()
		change.edit(changed)
		if _, err := v.ValidateUpdate(context.Background(), older(), changed); err == nil || !strings.Contains(err.Error(), change.want) {
			t.Errorf("%s: error = %v, want %q", name, err, change.want)
		}
	}
	// A new object never gets what an old one kept.
	if _, err := v.ValidateCreate(context.Background(), upgraded); err == nil {
		t.Error("a new object with the Secrets and the reserved name is accepted")
	}
}

func TestNetEyeTenantValidatorWarnsThatTheRecordsDoNotMoveToAnExternalDatabase(t *testing.T) {
	external := internalTenantWithSize("")
	external.Spec.Database = externalTestDatabase()
	external.Spec.ClassisServer = testClassisServer()
	warnings, err := tenantValidator(t).ValidateUpdate(context.Background(), internalTenantWithSize(""), external)
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "not migrated") {
		t.Errorf("warnings = %v, err = %v; want one warning that the records are not migrated", warnings, err)
	}
	if warnings, _ := tenantValidator(t).ValidateUpdate(context.Background(), external, external.DeepCopy()); len(warnings) != 0 {
		t.Errorf("warnings = %v on an update that changes no type", warnings)
	}
}

func internalTenantWithStorage(class, group string) *NetEyeTenant {
	tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
	tenant.Spec.Database = &TenantDatabaseSpec{Type: TenantDatabaseInternal, Internal: &TenantInternalDatabaseSpec{StorageClassName: class, VolumeGroup: group}}
	return tenant
}

func TestNetEyeTenantValidatorChecksTheStorageClassOfTheInternalDatabase(t *testing.T) {
	v := tenantValidator(t)
	for name, tenant := range map[string]*NetEyeTenant{
		"a class":              internalTenantWithStorage("fast", ""),
		"a class with a group": internalTenantWithStorage("neteye-db", "vg_data"),
		"neither":              internalTenantWithStorage("", ""),
	} {
		if _, err := v.ValidateCreate(context.Background(), tenant); err != nil {
			t.Errorf("%s rejected: %v", name, err)
		}
	}
	// A volume group alone makes the operator derive the name of the class.
	if _, err := v.ValidateCreate(context.Background(), internalTenantWithStorage("", "vg_data")); err != nil {
		t.Errorf("a volume group without a class rejected: %v", err)
	}
	if _, err := v.ValidateUpdate(context.Background(), internalTenantWithStorage("neteye-db", "vg_data"), internalTenantWithStorage("neteye-db", "vg_data")); err != nil {
		t.Errorf("an unchanged class rejected: %v", err)
	}
	for name, update := range map[string]struct {
		old, new *NetEyeTenant
		field    string
	}{
		"another class":                {internalTenantWithStorage("a", ""), internalTenantWithStorage("b", ""), "storageClassName"},
		"a class once unset":           {internalTenantWithStorage("", ""), internalTenantWithStorage("b", ""), "storageClassName"},
		"a group once unset, no class": {internalTenantWithStorage("", "vg1"), internalTenantWithStorage("", ""), "storageClassName"},
		"another group, no class":      {internalTenantWithStorage("", "vg1"), internalTenantWithStorage("", "vg2"), "volumeGroup"},
		"another group":                {internalTenantWithStorage("c", "vg1"), internalTenantWithStorage("c", "vg2"), "volumeGroup"},
		"a group once unset":           {internalTenantWithStorage("c", ""), internalTenantWithStorage("c", "vg2"), "volumeGroup"},
	} {
		if _, err := v.ValidateUpdate(context.Background(), update.old, update.new); err == nil || !strings.Contains(err.Error(), "spec.database.internal."+update.field) || !strings.Contains(err.Error(), "cannot change") {
			t.Errorf("%s: error = %v, want a refusal to change %s", name, err, update.field)
		}
	}
}

func TestStorageClassNameOfAVolumeGroupIsOfTheTenant(t *testing.T) {
	if got := (&TenantInternalDatabaseSpec{VolumeGroup: "vg00"}).EffectiveStorageClassName("neteye-tenant-2bh46bfv"); got != "neteye-tenant-2bh46bfv-database" {
		t.Errorf("class = %q, want the class of the tenant", got)
	}
	if got := (&TenantInternalDatabaseSpec{StorageClassName: "mine", VolumeGroup: "vg00"}).EffectiveStorageClassName("t"); got != "mine" {
		t.Errorf("class = %q, want the name of the spec", got)
	}
	if got := (&TenantInternalDatabaseSpec{}).EffectiveStorageClassName("t"); got != "" {
		t.Errorf("class = %q, want empty", got)
	}
}

// An Internal tenant without spec.classisServer serves at /classis, so the
// path cannot change by adding the block either.
func TestNetEyeTenantValidatorKeepsTheDefaultBasePathOfAnOmittedClassisServer(t *testing.T) {
	omitted := func() *NetEyeTenant { return testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default") }
	with := func(basePath string) *NetEyeTenant {
		tenant := omitted()
		tenant.Spec.ClassisServer = &NetEyeClassisServerSpec{BasePath: basePath}
		return tenant
	}
	v := tenantValidator(t)
	for name, update := range map[string]struct{ old, new *NetEyeTenant }{
		"keeping it omitted":   {omitted(), omitted()},
		"writing the default":  {omitted(), with("/classis")},
		"omitting the default": {with("/classis"), omitted()},
	} {
		if _, err := v.ValidateUpdate(context.Background(), update.old, update.new); err != nil {
			t.Errorf("%s rejected: %v", name, err)
		}
	}
	if _, err := v.ValidateUpdate(context.Background(), omitted(), with("/fleet")); err == nil || !strings.Contains(err.Error(), "spec.classisServer.basePath") {
		t.Errorf("error = %v, want a refusal to move the omitted block off /classis", err)
	}
}

// The number of instances can change after the creation, in both directions,
// unlike the StorageClass.
func TestNetEyeTenantValidatorLetsTheInstancesChange(t *testing.T) {
	withInstances := func(n int32) *NetEyeTenant {
		tenant := testTenant("neteye-tenant-2bh46bfv", "neteye-tenant-2bh46bfv", "Default")
		tenant.Spec.Database = &TenantDatabaseSpec{Type: TenantDatabaseInternal, Internal: &TenantInternalDatabaseSpec{Instances: n}}
		return tenant
	}
	v := tenantValidator(t)
	for name, update := range map[string]struct{ old, new int32 }{"growing": {1, 2}, "shrinking": {3, 1}, "from unset": {0, 2}, "to unset": {2, 0}} {
		if _, err := v.ValidateUpdate(context.Background(), withInstances(update.old), withInstances(update.new)); err != nil {
			t.Errorf("%s rejected: %v", name, err)
		}
	}
	if got := (&TenantInternalDatabaseSpec{}).EffectiveInstances(); got != 1 {
		t.Errorf("instances = %d, want the default 1", got)
	}
}
