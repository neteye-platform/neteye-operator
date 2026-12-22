// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package v1alpha1

import (
	"context"
	"fmt"
	"net"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// NetEyeTenantValidationWebhookPath is the path the NetEyeTenant validating
// webhook is served on.
const NetEyeTenantValidationWebhookPath = "/validate-neteye-cloud-v1alpha1-neteyetenant"

// SetupNetEyeTenantWebhookWithManager registers the NetEyeTenant validating
// webhook.
func SetupNetEyeTenantWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &NetEyeTenant{}).
		WithValidatorCustomPath(NetEyeTenantValidationWebhookPath).
		WithValidator(&NetEyeTenantValidator{reader: mgr.GetAPIReader()}).
		Complete()
}

// +kubebuilder:object:generate=false

// NetEyeTenantValidator validates the NetEyeTenant rules that the CRD schema
// cannot express: the version transitions, the namespace of a tenant, a
// display name that is unique among tenants, the addresses that the
// Gateway of the tenant asks for, which no other Gateway asks for, the rules
// of spec.database, and the rules of the Classis Server, which depend on the
// type of the database. The CRD validates everything that depends on one
// field only.
type NetEyeTenantValidator struct {
	reader client.Reader
}

// ValidateCreate validates NetEyeTenant resources on creation.
func (v *NetEyeTenantValidator) ValidateCreate(ctx context.Context, obj *NetEyeTenant) (admission.Warnings, error) {
	errors := ValidateTenantNamespace(obj)
	if err := validateVersionOnCreate(obj.Spec.Version); err != nil {
		errors = append(errors, err)
	}
	errors = append(errors, validateDatabase(nil, obj)...)
	errors = append(errors, ValidateClassisServer(obj)...)
	errors = append(errors, ValidateVulnerabilityManagement(obj)...)
	errors = append(errors, validateInternalDatabaseNames(nil, obj)...)
	if len(errors) == 0 {
		checks, err := v.validateNotNewerThanNetEye(ctx, obj)
		if err != nil {
			return nil, err
		}
		errors = append(errors, checks...)
		if checks, err = v.validateUniqueDisplayName(ctx, obj); err != nil {
			return nil, err
		}
		errors = append(errors, checks...)
		if checks, err = v.validateFreeGatewayAddresses(ctx, obj, addedGatewayAddresses(nil, tenantGatewayAddresses(obj))); err != nil {
			return nil, err
		}
		errors = append(errors, checks...)
	}
	return nil, tenantInvalid(obj, errors)
}

// ValidateUpdate validates NetEyeTenant resources on update. The name and the
// namespace of a resource never change. The version follows the rules of the
// NetEye resource, the type of the database changes only from Internal to
// External, the Classis Server is checked again and keeps its base path, and
// a new display name, or a new address that the Gateway asks for, must be
// unique. An update of a tenant that is being deleted, such as the removal of
// its finalizer, is always accepted.
func (v *NetEyeTenantValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *NetEyeTenant) (admission.Warnings, error) {
	if !newObj.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	var warnings admission.Warnings
	errors := validateDatabase(oldObj, newObj)
	warnings = append(warnings, databaseTypeWarnings(oldObj, newObj)...)
	checks, notes := validateClassisServer(oldObj, newObj)
	errors, warnings = append(errors, checks...), append(warnings, notes...)
	errors = append(errors, validateClassisServerBasePathImmutable(oldObj, newObj)...)
	checks, notes = validateVulnerabilityManagement(oldObj, newObj)
	errors, warnings = append(errors, checks...), append(warnings, notes...)
	errors = append(errors, validateInternalDatabaseNames(oldObj, newObj)...)
	errors = append(errors, validateInternalDatabaseNamesImmutable(oldObj, newObj)...)
	if err := validateVersionOnUpdate(oldObj.Spec.Version, newObj.Spec.Version); err != nil {
		errors = append(errors, err)
	} else if oldObj.Spec.Version != newObj.Spec.Version {
		checks, err := v.validateNotNewerThanNetEye(ctx, newObj)
		if err != nil {
			return nil, err
		}
		errors = append(errors, checks...)
	}
	if !sameDisplayName(oldObj.Spec.DisplayName, newObj.Spec.DisplayName) {
		checks, err := v.validateUniqueDisplayName(ctx, newObj)
		if err != nil {
			return nil, err
		}
		errors = append(errors, checks...)
	}
	if added := addedGatewayAddresses(tenantGatewayAddresses(oldObj), tenantGatewayAddresses(newObj)); len(added) > 0 {
		checks, err := v.validateFreeGatewayAddresses(ctx, newObj, added)
		if err != nil {
			return nil, err
		}
		errors = append(errors, checks...)
	}
	return warnings, tenantInvalid(newObj, errors)
}

// ValidateClassisServer enforces the rules of spec.classisServer that depend
// on the type of the database, on a tenant that is created. On a database of
// type External dbConnection names the credentials of the server, which only
// the user knows, so spec.classisServer is required. On a database of type
// Internal the operator creates the role of the server and its password, so
// spec.classisServer is optional and must not name credentials.
func ValidateClassisServer(tenant *NetEyeTenant) field.ErrorList {
	errors, _ := validateClassisServer(nil, tenant)
	return errors
}

// validateClassisServer is ValidateClassisServer for an update, when oldObj is
// not nil. The credentials that the Internal database refuses are refused only
// where they change: an object that already holds them is accepted, so that
// the tenant can still be updated, and the warning says that they are ignored.
func validateClassisServer(oldObj, tenant *NetEyeTenant) (field.ErrorList, admission.Warnings) {
	server := tenant.Spec.ClassisServer
	path := field.NewPath("spec", "classisServer")
	databaseType := tenant.Spec.EffectiveDatabaseType()
	if server == nil {
		if databaseType == TenantDatabaseExternal {
			return field.ErrorList{field.Required(path, fmt.Sprintf("required when spec.database.type is %s: set dbConnection.usernameSecret and dbConnection.passwordSecret", TenantDatabaseExternal))}, nil
		}
		return nil, nil
	}
	var errors field.ErrorList
	if err := ValidateClassisServerBasePath(server.BasePath); err != "" {
		errors = append(errors, field.Invalid(path.Child("basePath"), server.BasePath, err))
	}
	connection := server.DBConnection
	if databaseType == TenantDatabaseInternal {
		var oldConnection *ClassisServerDBConnectionSpec
		if oldObj != nil && oldObj.Spec.ClassisServer != nil && oldObj.Spec.EffectiveDatabaseType() == TenantDatabaseInternal {
			oldConnection = oldObj.Spec.ClassisServer.DBConnection
		}
		var oldUsername, oldPassword, username, password *NetEyeSecretKeySelector
		if oldConnection != nil {
			oldUsername, oldPassword = oldConnection.UsernameSecret, oldConnection.PasswordSecret
		}
		if connection != nil {
			username, password = connection.UsernameSecret, connection.PasswordSecret
		}
		checks, warnings := internalCredentials(path.Child("dbConnection"), oldUsername, oldPassword, username, password)
		return append(errors, checks...), warnings
	}
	if connection == nil || connection.UsernameSecret == nil {
		errors = append(errors, field.Required(path.Child("dbConnection", "usernameSecret"), "required when spec.database.type is External"))
	}
	if connection == nil || connection.PasswordSecret == nil {
		errors = append(errors, field.Required(path.Child("dbConnection", "passwordSecret"), "required when spec.database.type is External"))
	}
	return errors, nil
}

// internalCredentials refuses the Secrets of a service on a database of type
// Internal, where the operator generates the role and its password and ignores
// them. A Secret that an earlier version accepted, and that the update leaves
// as it was, is accepted again with a warning: refusing it would make every
// update of the tenant fail, the upgrade of its version included.
func internalCredentials(path *field.Path, oldUsername, oldPassword, username, password *NetEyeSecretKeySelector) (field.ErrorList, admission.Warnings) {
	const reason = "must not be set when spec.database.type is Internal: the operator creates the role of the service and its password"
	var errors field.ErrorList
	var warnings admission.Warnings
	for _, secret := range []struct {
		name         string
		old, current *NetEyeSecretKeySelector
	}{{"usernameSecret", oldUsername, username}, {"passwordSecret", oldPassword, password}} {
		switch {
		case secret.current == nil:
		case secret.old != nil && *secret.old == *secret.current:
			warnings = append(warnings, fmt.Sprintf("%s is ignored: the database is of type Internal, and the operator creates the role of the service and its password", path.Child(secret.name)))
		default:
			errors = append(errors, field.Forbidden(path.Child(secret.name), reason))
		}
	}
	return errors, warnings
}

// ValidateClassisServerBasePath applies the rule of the Classis Server to its
// base_path, so that a value the server would refuse fails at admission and
// not at its startup: empty, or a path that starts with a slash, has no empty
// segment and no trailing slash, and whose segments hold only the unreserved
// characters of RFC 3986. A segment is not `.` or `..` either: the Gateway API
// refuses such a path in the route of the tenant, and clients remove these
// segments from a URL. It returns the reason, or an empty string.
func ValidateClassisServerBasePath(path string) string {
	if path == "" {
		return ""
	}
	unreserved := func(c rune) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~", c)
	}
	rest, found := strings.CutPrefix(path, "/")
	if found {
		for _, segment := range strings.Split(rest, "/") {
			if segment == "" || segment == "." || segment == ".." || strings.IndexFunc(segment, func(c rune) bool { return !unreserved(c) }) >= 0 {
				return invalidClassisBasePath
			}
		}
		return ""
	}
	return invalidClassisBasePath
}

const invalidClassisBasePath = "must be empty, or start with `/`, have no empty segment, no `.` or `..` segment and no trailing `/`, and hold only letters, digits, `-`, `.`, `_` and `~` in its segments"

// validateClassisServerBasePathImmutable refuses a change or the removal of
// the base path of a Classis Server, the default /classis included: the hosts
// that enrolled keep the base URL they were given, so a new value would cut
// them all off. An empty value and the default are the same path. Like the
// rules of spec.database, it is not a CEL rule because OLM refuses a CRD
// upgrade that changes one. A value that ValidateClassisServerBasePath now
// refuses can change: no host enrolled under it, because the route of the
// tenant cannot serve it, and otherwise the tenant could never be updated again.
func validateClassisServerBasePathImmutable(oldObj, newObj *NetEyeTenant) field.ErrorList {
	old := oldObj.Spec.EffectiveClassisServer().EffectiveBasePath()
	if ValidateClassisServerBasePath(old) != "" {
		return nil
	}
	current := newObj.Spec.EffectiveClassisServer().EffectiveBasePath()
	return apivalidation.ValidateImmutableField(current, old, field.NewPath("spec", "classisServer", "basePath"))
}

// ValidateVulnerabilityManagement enforces, on a tenant that is created, that
// an enabled vulnerability management module runs on a NetEye line that ships
// it, and has the Secrets with its credentials on a database of type External.
// On a database of type Internal the operator creates the credentials, so the
// Secrets must not be set.
func ValidateVulnerabilityManagement(tenant *NetEyeTenant) field.ErrorList {
	errors, _ := validateVulnerabilityManagement(nil, tenant)
	return errors
}

// validateVulnerabilityManagement is ValidateVulnerabilityManagement for an
// update, when oldObj is not nil: see internalCredentials for what stays
// accepted.
func validateVulnerabilityManagement(oldObj, tenant *NetEyeTenant) (field.ErrorList, admission.Warnings) {
	if !tenant.Spec.VulnerabilityManagementEnabled() {
		return nil, nil
	}
	var errors field.ErrorList
	if images, ok := ComponentsForVersion(tenant.Spec.Version); ok && images.VulnerabilityManagementImage == "" {
		errors = append(errors, field.Forbidden(field.NewPath("spec", "vulnerabilityManagement", "enabled"),
			fmt.Sprintf("NetEye %s does not ship the vulnerability management module", tenant.Spec.Version)))
	}
	connection := tenant.Spec.VulnerabilityManagement.DBConnection
	path := field.NewPath("spec", "vulnerabilityManagement", "dbConnection")
	if tenant.Spec.EffectiveDatabaseType() == TenantDatabaseInternal {
		var oldUsername, oldPassword, username, password *NetEyeSecretKeySelector
		if oldObj != nil && oldObj.Spec.VulnerabilityManagement != nil && oldObj.Spec.VulnerabilityManagement.DBConnection != nil && oldObj.Spec.EffectiveDatabaseType() == TenantDatabaseInternal {
			oldUsername, oldPassword = oldObj.Spec.VulnerabilityManagement.DBConnection.UsernameSecret, oldObj.Spec.VulnerabilityManagement.DBConnection.PasswordSecret
		}
		if connection != nil {
			username, password = connection.UsernameSecret, connection.PasswordSecret
		}
		checks, warnings := internalCredentials(path, oldUsername, oldPassword, username, password)
		return append(errors, checks...), warnings
	}
	if connection == nil || connection.UsernameSecret == nil {
		errors = append(errors, field.Required(path.Child("usernameSecret"), "required while the module is enabled"))
	}
	if connection == nil || connection.PasswordSecret == nil {
		errors = append(errors, field.Required(path.Child("passwordSecret"), "required while the module is enabled"))
	}
	return errors, nil
}

// validateDatabase enforces the rules of spec.database that span its fields:
// the member of its type is set, and only that member, the host of an
// external database is a DNS name or an IP address, the type changes only
// from Internal to External, the volume of the Internal database does not
// shrink, and on an Internal database the services have databases of their
// own. A database that is unset, or has no type, is of type Internal, so the
// removal of an External database is a change of its type. oldObj is nil on
// create. These are not CEL rules because OLM refuses a CRD upgrade that
// changes one; a later version of the API can move them to CEL.
//
// The change from Internal to External is allowed: the operator does not move
// the records, and leaves the Internal database as it is.
func validateDatabase(oldObj, newObj *NetEyeTenant) field.ErrorList {
	path := field.NewPath("spec", "database")
	var errors field.ErrorList
	newType := newObj.Spec.EffectiveDatabaseType()
	if oldObj != nil {
		oldType := oldObj.Spec.EffectiveDatabaseType()
		allowed := oldType == newType || oldType == TenantDatabaseInternal && newType == TenantDatabaseExternal
		if !allowed {
			errors = append(errors, field.Invalid(path.Child("type"), newType, fmt.Sprintf("cannot change from %s to %s: only a change from %s to %s is allowed", oldType, newType, TenantDatabaseInternal, TenantDatabaseExternal)))
		}
		if oldType == TenantDatabaseInternal && newType == TenantDatabaseInternal {
			old, current := oldObj.Spec.EffectiveInternalDatabase().EffectiveStorageSize(), newObj.Spec.EffectiveInternalDatabase().EffectiveStorageSize()
			if current.Cmp(old) < 0 {
				errors = append(errors, field.Invalid(path.Child("internal", "storageSize"), current.String(), fmt.Sprintf("cannot shrink from %s: a volume can grow, not shrink", old.String())))
			}
			oldInternal, newInternal := oldObj.Spec.EffectiveInternalDatabase(), newObj.Spec.EffectiveInternalDatabase()
			if newInternal.EffectiveStorageClassName(newObj.Name) != oldInternal.EffectiveStorageClassName(oldObj.Name) {
				errors = append(errors, field.Invalid(path.Child("internal", "storageClassName"), newInternal.EffectiveStorageClassName(newObj.Name), fmt.Sprintf("cannot change from %q: the volume of the database does not change its StorageClass", oldInternal.EffectiveStorageClassName(oldObj.Name))))
			}
			if newInternal.EffectiveVolumeGroup() != oldInternal.EffectiveVolumeGroup() {
				errors = append(errors, field.Invalid(path.Child("internal", "volumeGroup"), newInternal.EffectiveVolumeGroup(), fmt.Sprintf("cannot change from %q: the volume of the database does not change its StorageClass", oldInternal.EffectiveVolumeGroup())))
			}
		}
	}
	database := newObj.Spec.Database
	if database != nil && database.Internal != nil {
		if size := database.Internal.StorageSize; size.Sign() < 0 {
			errors = append(errors, field.Invalid(path.Child("internal", "storageSize"), size.String(), "must be positive"))
		}
	}
	if database == nil {
		return errors
	}
	switch newType {
	case TenantDatabaseExternal:
		if database.External == nil {
			errors = append(errors, field.Required(path.Child("external"), "required when type is External"))
		}
		if database.Internal != nil {
			errors = append(errors, field.Forbidden(path.Child("internal"), fmt.Sprintf("must not be set when type is %s", TenantDatabaseExternal)))
		}
	case TenantDatabaseInternal:
		if database.External != nil {
			errors = append(errors, field.Forbidden(path.Child("external"), fmt.Sprintf("must not be set when type is %s, the default: set type to %s to use an external database", TenantDatabaseInternal, TenantDatabaseExternal)))
		}
	}
	if external := database.External; external != nil && newType == TenantDatabaseExternal && !isHost(external.Host) {
		errors = append(errors, field.Invalid(path.Child("external", "host"), external.Host, "must be a DNS name or an IP address, without a scheme, a port or a path"))
	}
	return errors
}

// internalDatabaseName is the database of one service on an Internal database,
// which is also the name of its role, and whether it is a name that the update
// did not have before.
type internalDatabaseName struct {
	path    *field.Path
	name    string
	changed bool
}

func internalDatabaseNames(oldObj, tenant *NetEyeTenant) []internalDatabaseName {
	classisOld, vulnerabilityOld := "", ""
	oldInternal := oldObj != nil && oldObj.Spec.EffectiveDatabaseType() == TenantDatabaseInternal
	if oldInternal {
		classisOld = oldObj.Spec.EffectiveClassisServer().EffectiveDBName()
		if oldObj.Spec.VulnerabilityManagementEnabled() {
			vulnerabilityOld = oldObj.Spec.VulnerabilityManagement.EffectiveDBName()
		}
	}
	classis := tenant.Spec.EffectiveClassisServer().EffectiveDBName()
	names := []internalDatabaseName{{field.NewPath("spec", "classisServer", "dbConnection", "dbName"), classis, classis != classisOld}}
	if tenant.Spec.VulnerabilityManagementEnabled() {
		vulnerability := tenant.Spec.VulnerabilityManagement.EffectiveDBName()
		names = append(names, internalDatabaseName{field.NewPath("spec", "vulnerabilityManagement", "dbConnection", "dbName"), vulnerability, vulnerability != vulnerabilityOld})
	}
	return names
}

// validateInternalDatabaseNames refuses the names that cannot be the database
// and the role of a service on an Internal database: the role has the name of
// the database, so two services cannot share one, and the names that
// PostgreSQL reserves (postgres, template0, template1, and the pg_ prefix of
// the roles) and the ones of CloudNativePG (app, streaming_replica) are taken.
// On an update it refuses only a name that the update sets, or that clashes
// with one it sets: an object that an earlier version accepted stays
// updatable, and the version of its tenant can still change.
func validateInternalDatabaseNames(oldObj, tenant *NetEyeTenant) field.ErrorList {
	if tenant.Spec.EffectiveDatabaseType() != TenantDatabaseInternal {
		return nil
	}
	var errors field.ErrorList
	names := internalDatabaseNames(oldObj, tenant)
	for i, entry := range names {
		reserved := entry.name == "postgres" || entry.name == "template0" || entry.name == "template1" || entry.name == "app" || entry.name == "streaming_replica" || pgHBAKeywords[entry.name] || strings.HasPrefix(entry.name, "pg_")
		if reserved && entry.changed {
			errors = append(errors, field.Invalid(entry.path, entry.name, "is reserved by PostgreSQL or CloudNativePG, so it cannot be the database and the role of a service"))
		}
		for _, other := range names[:i] {
			if other.name == entry.name && (entry.changed || other.changed) {
				errors = append(errors, field.Duplicate(entry.path, entry.name))
			}
		}
	}
	return errors
}

// pgHBAKeywords are the words that pg_hba.conf reads as more than a name when
// they are not quoted. The rules of the operator quote the names, but a database
// or a role of these names is a trap for whoever reads the rules.
var pgHBAKeywords = map[string]bool{"all": true, "replication": true, "sameuser": true, "samerole": true, "samegroup": true}

// validateInternalDatabaseNamesImmutable keeps the database of a service on an
// Internal database. The role has its name, and the Secret with its password
// is made once for that role: CloudNativePG refuses a Secret whose user name is
// not the role, so a new name would leave the service without a database. Like
// the rules of spec.database, it is not a CEL rule because OLM refuses a CRD
// upgrade that changes one. The module of vulnerability management is checked
// only while it was enabled: a module that never ran has made no role.
func validateInternalDatabaseNamesImmutable(oldObj, newObj *NetEyeTenant) field.ErrorList {
	if oldObj.Spec.EffectiveDatabaseType() != TenantDatabaseInternal || newObj.Spec.EffectiveDatabaseType() != TenantDatabaseInternal {
		return nil
	}
	var errors field.ErrorList
	path := field.NewPath("spec", "classisServer", "dbConnection", "dbName")
	errors = append(errors, apivalidation.ValidateImmutableField(newObj.Spec.EffectiveClassisServer().EffectiveDBName(), oldObj.Spec.EffectiveClassisServer().EffectiveDBName(), path)...)
	if oldObj.Spec.VulnerabilityManagementEnabled() {
		path = field.NewPath("spec", "vulnerabilityManagement", "dbConnection", "dbName")
		var current string
		if newObj.Spec.VulnerabilityManagement != nil {
			current = newObj.Spec.VulnerabilityManagement.EffectiveDBName()
		} else {
			current = DefaultVulnerabilityManagementDBName
		}
		errors = append(errors, apivalidation.ValidateImmutableField(current, oldObj.Spec.VulnerabilityManagement.EffectiveDBName(), path)...)
	}
	return errors
}

// databaseTypeWarnings warns about the change from Internal to External: the
// operator does not move the records, and leaves the Internal database where it
// is.
func databaseTypeWarnings(oldObj, newObj *NetEyeTenant) admission.Warnings {
	if oldObj.Spec.EffectiveDatabaseType() == TenantDatabaseInternal && newObj.Spec.EffectiveDatabaseType() == TenantDatabaseExternal {
		return admission.Warnings{"spec.database.type changes from Internal to External: the records of the Internal database are not migrated, the services start on the External database as it is, and the Internal database stays running in the namespace of the tenant until you delete it"}
	}
	return nil
}

// isHost tells whether host is a lowercase DNS name or an IP address.
func isHost(host string) bool {
	return net.ParseIP(host) != nil || len(utilvalidation.IsDNS1123Subdomain(host)) == 0
}

// ValidateDelete allows NetEyeTenant deletion.
func (v *NetEyeTenantValidator) ValidateDelete(_ context.Context, _ *NetEyeTenant) (admission.Warnings, error) {
	return nil, nil
}

// ValidateTenantNamespace enforces that a tenant lives in its own namespace,
// which has the same name. This also allows only one tenant in each namespace.
// The controller checks it too, so a tenant that bypassed admission never
// changes another namespace.
func ValidateTenantNamespace(tenant *NetEyeTenant) field.ErrorList {
	if tenant.Namespace == tenant.Name {
		return nil
	}
	return field.ErrorList{field.Invalid(field.NewPath("metadata", "namespace"), tenant.Namespace, "must equal metadata.name: a tenant lives in its own namespace, which has the same name")}
}

// validateNotNewerThanNetEye refuses a tenant version that is newer than the
// version of the NetEye resource: the NetEye resource upgrades first, then its
// tenants. Without a NetEye resource there is nothing to compare.
func (v *NetEyeTenantValidator) validateNotNewerThanNetEye(ctx context.Context, tenant *NetEyeTenant) (field.ErrorList, error) {
	if v.reader == nil {
		return nil, nil
	}
	resources := &NetEyeList{}
	if err := v.reader.List(ctx, resources); err != nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("list NetEye resources: %w", err))
	}
	for i := range resources.Items {
		if version := resources.Items[i].Spec.Version; version == PreviousNetEyeVersion && tenant.Spec.Version == CurrentNetEyeVersion {
			return field.ErrorList{field.Forbidden(field.NewPath("spec", "version"), fmt.Sprintf("the NetEye resource is at version %s: upgrade it to %s before the tenant", version, tenant.Spec.Version))}, nil
		}
	}
	return nil, nil
}

// validateUniqueDisplayName refuses a display name that another tenant already
// uses. Names that differ only in case, in Unicode normalization or
// compatibility forms (for example ligatures and full-width letters), or in
// the spaces between words are the same name. Characters of different scripts
// that look alike are not detected. A tenant that is being deleted keeps its
// name until it is gone, because its namespace still shows the name. The check
// reads the existing tenants before the write, so two concurrent writes can
// both pass it. The controller then gives the name to only one of them: see
// TenantDisplayNameKey.
func (v *NetEyeTenantValidator) validateUniqueDisplayName(ctx context.Context, tenant *NetEyeTenant) (field.ErrorList, error) {
	if v.reader == nil {
		return nil, nil
	}
	tenants := &NetEyeTenantList{}
	if err := v.reader.List(ctx, tenants); err != nil {
		// A failed read is a server error, not a refusal of the tenant, so the
		// client can retry.
		return nil, apierrors.NewInternalError(fmt.Errorf("list NetEyeTenant resources: %w", err))
	}
	for i := range tenants.Items {
		other := &tenants.Items[i]
		if other.Namespace == tenant.Namespace && other.Name == tenant.Name {
			continue
		}
		if sameDisplayName(other.Spec.DisplayName, tenant.Spec.DisplayName) {
			return field.ErrorList{field.Duplicate(field.NewPath("spec", "displayName"), tenant.Spec.DisplayName)}, nil
		}
	}
	return nil, nil
}

// validateFreeGatewayAddresses refuses an address in added that the annotations
// of the Gateway of the NetEye resource, or of another tenant, already ask
// for: two Gateways that ask for the same address compete for it, and one of
// them gets none. A tenant that is being deleted keeps its addresses until it
// is gone, because its Gateway still has them. Only the annotations count: the
// check does not know the addresses that the load balancer pool gave to the
// Gateways without them. It reads the other resources before the write, so two
// concurrent writes can both pass it.
func (v *NetEyeTenantValidator) validateFreeGatewayAddresses(ctx context.Context, tenant *NetEyeTenant, added []string) (field.ErrorList, error) {
	if v.reader == nil || len(added) == 0 {
		return nil, nil
	}
	resources := &NetEyeList{}
	if err := v.reader.List(ctx, resources); err != nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("list NetEye resources: %w", err))
	}
	var errors field.ErrorList
	for i := range resources.Items {
		neteye := &resources.Items[i]
		errors = append(errors, gatewayAddressConflicts(added, netEyeGatewayAddresses(neteye), fmt.Sprintf("the Gateway of the NetEye resource %s/%s", neteye.Namespace, neteye.Name))...)
	}
	tenants := &NetEyeTenantList{}
	if err := v.reader.List(ctx, tenants); err != nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("list NetEyeTenant resources: %w", err))
	}
	for i := range tenants.Items {
		other := &tenants.Items[i]
		if other.Namespace == tenant.Namespace && other.Name == tenant.Name {
			continue
		}
		errors = append(errors, gatewayAddressConflicts(added, tenantGatewayAddresses(other), fmt.Sprintf("the Gateway of the NetEyeTenant %s", other.Name))...)
	}
	return errors, nil
}

func sameDisplayName(a, b string) bool {
	return TenantDisplayNameKey(a) == TenantDisplayNameKey(b)
}

// TenantDisplayNameKey is the form of a display name that the uniqueness
// check compares: compatibility normalization, full Unicode case folding, and
// one space between words. The controller claims this key with a Lease in the
// shared NetEye namespace before it reconciles a tenant, so only one tenant
// can hold a display name even when two writes pass the admission check at
// the same time.
func TenantDisplayNameKey(name string) string {
	folded := norm.NFKC.String(cases.Fold().String(norm.NFKC.String(name)))
	return strings.Join(strings.Fields(folded), " ")
}

func tenantInvalid(tenant *NetEyeTenant, errors field.ErrorList) error {
	if len(errors) == 0 {
		return nil
	}
	return apierrors.NewInvalid(GroupVersion.WithKind("NetEyeTenant").GroupKind(), tenant.Name, errors)
}
