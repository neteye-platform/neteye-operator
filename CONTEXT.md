# NetEye Operator

The NetEye Operator reconciles a singleton `NetEye` custom resource and its
delegated component resources (including the Keycloak identity service) into
a running NetEye installation on Kubernetes.

## Language

### Tenants

**Tenant**:
A NetEye tenant: one namespace that contains one `NetEyeTenant` custom
resource with the same name, `neteye-tenant-<id>`. Its dedicated resources
live in that namespace.
_Avoid_: Realm (the Keycloak mechanism a tenant maps to)

**Display name**:
The `spec.displayName` of a tenant, the name that people see and can change,
except while the tenant waits for its upgrade. Only one tenant holds a display
name: admission refuses a name that another tenant uses, and when two writes
pass admission at the same time, the operator gives the name to one tenant
and reports the other one as `Failed`. Derived names use `metadata.name`,
which never changes.
_Avoid_: Tenant name, when the stable `metadata.name` is meant

**Alyvix RDP access**:
The Apache Guacamole web application and proxy daemon (guacd) that a tenant
runs in its namespace while its `spec.alyvix.enabled` is true. The Alyvix
module opens RDP sessions to the Alyvix nodes through them, with the JSON
authentication key of the tenant.
_Avoid_: RDP gateway (the Gateway is the Gateway API resource)

**Tenant database**:
The PostgreSQL of a tenant, `spec.database`, shared by the
services of the tenant that need one: each has a database and a role of its own
on it. Its type says who runs it: `Internal`, the default, is a CloudNativePG
`Cluster` named `neteye-database` that the operator runs in the namespace of the
tenant, with one instance, the PostgreSQL image of the release (pinned by
digest, a standard image of major 19) and a volume of
`spec.database.internal.storageSize` (default `10Gi`, it can grow and never
shrink) of the StorageClass `storageClassName` (the default one of the cluster
when unset; another class must exist). When `volumeGroup` is set, the operator
creates the StorageClass (named `storageClassName`, or
`<tenant>-database` when unset; OpenEBS LVM, XFS, expandable), labeled
as its own and with the tenant in a label, no owner, and it stays when the
tenant goes; a class of that name that it did not make, or that has other
parameters, is an error and is left alone. `storageClassName` and `volumeGroup`
cannot change once the database exists. The operator makes a managed role and a
`Database` for the Classis Server and, while it is enabled, for vulnerability
management, with the name of the database as the role, and a Secret
`<service>-db` with a generated password that is never rotated. `pg_hba`
admits each role to its own database only, over TLS. The services reach the
Service `neteye-database-rw` and trust the CA that CloudNativePG made. `dbName`
of a service cannot change once its role exists, because the Secret is made for
that role. `External` is run by someone else, and its databases and roles must
exist.

The Internal database has one instance by default (`instances`, 1 to 5, which
can change at any time) and no backup. With more than one, the instances never
share a node (required pod anti-affinity), each has a volume of its own on the
same StorageClass, and the volume group must exist on every node that hosts
one; a pod that no node can take, or a volume that stays Pending, makes the
database Degraded after two minutes, unless the cluster has the nodes and one
is down or cordoned: then the database waits for it (`WaitingForNode`). The
anti-affinity is required whatever the number of instances, so that changing the
number does not change the pod template and CloudNativePG does not roll the
pods. The state of the database is not the condition Ready of the Cluster alone:
the operator reads the primary and its pod, the endpoints of the Service of the
primary and the ready instances. With the primary serving and fewer instances
ready than asked, the database is not Ready (`RedundancyDegraded`) but does not
hold back the services; while the primary changes it waits (`FailoverInProgress`);
with no primary it waits (`PrimaryUnavailable`) and fails only after two minutes,
with the words of CloudNativePG. The operator never chooses the primary, never
scales the database to the nodes and never deletes a pod or a volume. See
`docs/internal-database-ha.md`. On a StorageClass that is local to a node,
such as `neteye-lvm`, the records of a single instance are lost with its node or
disk; a replica keeps them, but replicas are no backup against a mistake.

The Cluster, the `Database` resources and the Secrets have no owner reference to
the tenant: CloudNativePG makes the Cluster the owner of its volumes, so a
Cluster that the garbage collector deletes takes the records with it. They
survive the deletion of the `NetEyeTenant`, in the namespace that stays, and a
tenant created again with the same name takes them over; whoever wants the data
gone deletes them. What the tenant owns goes with it, the default-deny policy of
the namespace and the network policy of the database among them, so the
PostgreSQL that stays on is reachable from the whole cluster on port 5432,
protected only by `pg_hba` and the passwords, until someone deletes it. The type
changes only from `Internal` to `External`, with a warning of the webhook: the
records are not migrated, the Internal database stays running, and the operator
stops managing it.

CloudNativePG, with its CRDs, is installed by the installer before the operator,
in the namespace `cnpg-system`: this is a contract with neteye-setup, since the
network policy of the database admits that namespace, whose operator calls the
instances. The installer also decides the release of CloudNativePG, 1.31 today,
which must support the PostgreSQL image of the operator. Without the CRDs the
database of the tenant is `Failed`, and the operator watches the CloudNativePG
resources only if the CRDs exist when it starts.
_Avoid_: Database cluster (the tenant may not run it)

**Classis Server**:
The server of a tenant that enrolls the hosts of the tenant and serves them
their Classis Packages. The operator runs it for every tenant, on the database
of the tenant, which it waits for. `spec.classisServer` holds its settings and
does not turn it on; it names the credentials of the server on an `External`
database, and none on an `Internal` one, where the operator creates them.
_Avoid_: Fleet Server (its former name)

### Vulnerability management

**Space**:
A customer area whose vulnerability findings are kept apart from every other
space's. Today a space is a NetEye tenant of the old model, and its id is that
tenant id as it is, with its case.
_Avoid_: Tenant (a `NetEyeTenant` holds spaces; a space is where the data is
separated)

**Collector client**:
The Keycloak client of one space, `vulnerability-management-collector-<space>`,
applied by `neteye satellite config create` in `neteye-tenant-shared`.
Its tokens carry the ingest role and that one space, fixed by mappers on the
client, so a collector cannot send reports for another space.
_Avoid_: Scanner account (that is the account in the scanner itself)

**GLPI client**:
The Keycloak client of the GLPI plugin, `vulnerability-management-glpi`. Its
tokens carry the read role and the spaces that GLPI maps. The operator does not
create it: GLPI runs outside Kubernetes, so the tenant setup of the asset module
does, where GLPI is present.

### Keycloak identity

**Realm**:
An isolated Keycloak tenant boundary that owns its own users, clients, and
authentication configuration. Declared by the `KeycloakRealm` custom
resource.
_Avoid_: Tenant (a NetEye-level concept; a realm is the Keycloak-level
mechanism a tenant may map to)

**Events**:
The realm's login and admin action event logging configuration (whether
logging is enabled, and how long entries are retained). Always enforced by
the operator with ansible-parity defaults; not opt-in.
_Avoid_: Audit log, auditing

**Brute Force Protection**:
The realm's account-lockout defense against repeated failed logins (failure
threshold, wait times, lockout duration). Always enforced by the operator
with ansible-parity defaults; not opt-in. Permanent lockout is never enabled.
_Avoid_: Security defenses, lockout policy

**Theme**:
The set of Keycloak themes (login, admin console, account console, email)
applied to a realm's pages and emails. Optional and opt-in: unlike Events and
Brute Force Protection, theme names are installation-specific branding, not
a Keycloak-side default worth enforcing.

### Install and upgrade

**Procedure Gate**:
A record that one side of a NetEye install or upgrade (the operator or the
NetEye Ansible procedure) has completed a step the other side waits for.
Declared by the `NetEyeProcedureGate` custom resource; its existence is the
signal. Each release lists, per component, the gates its install and its
upgrade require and produce. The gates of a tenant live in the tenant
namespace. Disabled with `spec.useProcedureGates: false` where no Ansible
procedure runs.
_Avoid_: Upgrade gate (gates apply to installs too), lock, flag

**Current Version**:
The NetEye release whose install or upgrade has completed, reported in
`status.currentVersion` of the `NetEye` resource and of every tenant. Empty
means the operator is installing; a value different from `spec.version` means
it is upgrading. The `NetEye` resource upgrades first, and only when every
tenant that completed a version is at the version that it leaves. A tenant
upgrade then waits until the `NetEye` resource has completed the new
version.
_Avoid_: Installed version (it is set only once every component is ready)
