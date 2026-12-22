# NetEye Operator

A Kubernetes operator that deploys and manages **NetEye** — an IT systems
and network monitoring platform — on Kubernetes.

> **Status: early development.** The API group `neteye.cloud/v1alpha1` is
> experimental.

## Overview

The operator reconciles a namespaced `NetEye` custom resource (short name
`ne`) that describes a NetEye deployment. From that single resource it
provisions and continuously reconciles the shared platform services the
deployment depends on.

Reconciliation is version-aware — a validating webhook guards the declared
product `version` and its allowed upgrade transitions — and reports progress
through the resource `status`.

### Gateway exposure

By default the operator creates a Gateway API `Gateway` from `spec.gateway`,
an HTTP-to-HTTPS redirect route, and the routes and cert-manager TLS
certificates that expose Keycloak and, when enabled, the OpenTelemetry
Collector. Where exposure is handled outside the operator, for example on EKS,
set `spec.gateway.managed: false`:

```yaml
spec:
  gateway:
    managed: false
```

The operator then creates none of these and deletes the ones it created
earlier; Gateways and routes it does not control are left untouched.
`gateway.name`, `gateway.className`, and `internalCertificateIssuerRef` are
only required while the Gateway is managed. Route traffic yourself to the
`neteye-kc-service` Service (port 8080) and the `otel-collector-service` Service
(4317 for gRPC, 4318 for HTTP) in the `neteye-tenant-shared` namespace.

### Gateway of a tenant

Each `NetEyeTenant` has its own Gateway, in its namespace, so the listeners
and their limits are not shared between the tenants. The services of a tenant
have the hostname `<service>.tenant-<tenant>.neteyelocal`, where `<tenant>` is
the name of the tenant namespace without the prefix `neteye-tenant-`.

`spec.gateway` of the `NetEyeTenant` has the fields of `spec.gateway` of the
`NetEye` resource. Each of them is optional:

```yaml
spec:
  gateway:
    # Default true. The operator creates the Gateway of the tenant only while
    # it also manages the Gateway of the NetEye resource.
    managed: true
    # Default neteye.
    name: neteye
    # Default spec.gateway.className of the NetEye resource.
    className: cilium
    # Default none: the annotations of the NetEye resource are for the shared
    # Gateway only.
    annotations:
      lbipam.cilium.io/ips: 192.0.2.11
```

The certificates of the Gateway of the tenant are always signed through
`spec.internalCertificateIssuerRef` of the `NetEye` resource: the tenant does
not select the Issuer.

- The Gateway always has the HTTPS listener `tenant`, on the domain of the
  tenant `tenant-<tenant>.neteyelocal`, and one HTTPS listener for each service
  that the tenant enables, on the hostname of the service: `guacamole` while
  the tenant enables Alyvix, and `classis` while the Classis Server runs. Each
  listener accepts only the routes of the tenant namespace. The Gateway has no
  HTTP listener.
- Each listener has its own certificate (`neteye-gateway-<listener>`, Secret
  `neteye-gateway-<listener>-tls`), signed by the Issuer `neteye-tenant-ca`
  of the tenant namespace. That Issuer signs with the CA of the tenant: the
  Certificate `neteye-tenant-ca-<tenant>` of the shared namespace, an
  intermediate CA signed by `spec.internalCertificateIssuerRef`. A critical
  name constraint limits the CA to `tenant-<tenant>.neteyelocal` and its
  subdomains, so the clients refuse a certificate that it signs for the
  hostname of another tenant.
- The operator copies the certificate and the key of the CA, with the
  certificate of the root CA, into the Secret `neteye-tenant-ca` of the tenant
  namespace, also after a renewal. The tenant namespace never holds the key of
  the root CA. Clients that trust the root CA trust the certificates of the
  listeners, through the chain of the CA of the tenant, which the Gateway
  sends: a client that limits the depth of the chain must allow 2, as the web
  server of NetEye does.
- Without annotations of its own, the Gateway gets its address from the load
  balancer pool: the annotations of `spec.gateway` of the `NetEye` resource
  are for the shared Gateway only. It is created only after the shared Gateway
  has its address, so the pool cannot give that address to a tenant. The
  admission webhooks refuse an address that the annotations of a Gateway ask
  for when the annotations of another Gateway, of the `NetEye` resource or of
  another tenant, already ask for it. They compare only the annotations: an
  address that the pool gave to a Gateway without annotations is not checked,
  so do not ask for it either.
- The operator publishes no DNS record. The Gateway reports its address in
  `status.addresses`, and each listener names its hostname. Resolve the
  hostnames to that address on the clients of the services, for example in
  `/etc/hosts`:

  ```sh
  kubectl -n <namespace> get gateway <gateway name> \
    -o jsonpath='{.spec.listeners[?(@.name=="guacamole")].hostname} {.status.addresses[0].value}'
  ```

  On NetEye, the setup of the Alyvix module does it for Guacamole on every
  node. It reads the Gateway from the route `alyvix-guacamole` of the tenant,
  so it also finds a renamed Gateway.
- Disabling a service removes its listener and its certificate. Renaming the
  Gateway creates the Gateway with the new name and removes the one with the
  earlier name. The renamed Gateway gets a new address from the load balancer
  pool, unless its annotations ask for one, and the clients keep resolving the
  hostnames to the earlier address: resolve them again. On NetEye, run
  `neteye install` again, so the setup of the Alyvix module resolves the
  hostname of Guacamole to the new address; an annotation that asks for
  another address needs the same. Deleting the tenant removes the Gateway, the
  certificates with their Secrets, the Issuer and the CA of the tenant in both
  namespaces.

With `spec.gateway.managed: false`, in the `NetEye` resource for every tenant
or in a `NetEyeTenant` for that tenant only, the operator creates neither the
Gateway of a tenant nor its CA nor the routes of the services, and deletes the
ones it created: route traffic to the Services of the tenant namespace
yourself.

### Vulnerability management

The vulnerability management feature module is enabled per tenant. It stores
the findings that vulnerability scanners report, separated by space, and serves
them to GLPI and other consumers. A `NetEyeTenant` with
`spec.vulnerabilityManagement.enabled: true` gets the service in its
namespace, exposed on `vulnerability-management.tenant-<tenant>.neteyelocal`
(the listener `vulnerability-management` of the Gateway of the tenant). It is
off by default.

```yaml
spec:
  displayName: Default
  vulnerabilityManagement:
    enabled: true
    dbConnection:
      usernameSecret: {name: vm-db, key: username}
      passwordSecret: {name: vm-db, key: password}
  # With the default database, of type Internal, drop dbConnection above: the
  # operator creates the database and the role. This is an External one.
  database:
    type: External
    external:
      host: postgres.example.com
      caSecret: {name: vm-db-ca, key: ca.crt}
  # Required on a database of type External: see Classis Server of a tenant.
  classisServer:
    dbConnection:
      usernameSecret: {name: classis-db, key: username}
      passwordSecret: {name: classis-db, key: password}
```

- **No Keycloak clients.** The operator creates none. The service accepts the
  tokens of the `master` realm (the realm is not configurable yet) whose
  audience is `vulnerability-management`, and checks the `spaces` and `roles`
  claims that mappers fix on each client. The clients are created outside the
  operator: the collector client of a space by `neteye satellite config create`
  for a satellite that enables the collector, and the client of the GLPI plugin
  by the tenant setup where GLPI is present. Keycloak generates their secrets.
- **The database is the one of the tenant.** The module needs
  `spec.database`. With type `Internal` the operator creates the database
  `dbName` and its role, and the module uses the CA that CloudNativePG made.
  With type `External` it needs the host, the port and the Secret key with the CA
  that signs the server certificate, and the operator provisions nothing.
  The service always connects with TLS and verifies the certificate and the
  host name (`verify-full`). `spec.vulnerabilityManagement.dbConnection` names
  the database (`dbName`, default `vulnerability_management`) and the Secret
  keys that hold the user name and the password (`usernameSecret`,
  `passwordSecret`, both required while the module is enabled on an `External`
  database, and refused on an `Internal` one), so they may
  contain any character and are never written to the pod spec: the pod reads
  them from the Secrets. The role must not be a superuser, because row-level
  security does not apply to superusers. The pods restart when one of the
  Secrets changes.
- **Network policies.** The ingress policy opens TCP port 8080 of the service
  to every source, as for Guacamole, because a NetworkPolicy cannot select the
  proxy of the Gateway. The egress policy allows DNS (TCP and UDP ports 53 and
  5353) to any address, Keycloak on TCP port 8080 in the namespace of the
  `NetEye` resource, and the port of `spec.database`: only to that address when
  the host is an IP address, and to any address when it is a DNS name, because
  a NetworkPolicy cannot select a DNS name.
- **NetEye 4.52 and later.** The 4.51 line ships no image of the module, and
  the operator refuses a tenant on 4.51 that enables it.
- **Image.** From the release data of the NetEye line, like the other operands;
  `RELATED_IMAGE_VULNERABILITY_MANAGEMENT_<line>` (for example `_4_52`)
  overrides it.
- **Status.** `status.servicesStatus.vulnerabilityManagement` of the tenant
  reports `Ready`, `NotReady` (the Deployment or the route is not ready yet),
  `Failed` (a Secret of `dbConnection` or `spec.database` is missing or invalid,
  or the removal failed), `Disabled` (the module is off and the service is gone)
  or `Unknown` (the reconciliation stopped before it). It carries a message and
  the resolved image, and a module that is not ready also shows in the phase and
  message of the tenant.
- **Disabling** removes what the operator created and leaves your Secrets. The
  proxy that publishes `/neteye/vulnerability/api` on the frontend is part of
  the NetEye installation, not of the operator.

### Alyvix RDP access

The Alyvix feature module is enabled per tenant. A `NetEyeTenant` with
`spec.alyvix.enabled: true` gets an Apache Guacamole web application and
proxy daemon (guacd) in its namespace. The Alyvix module opens RDP sessions
to the Alyvix nodes through them:

```yaml
spec:
  displayName: Default
  alyvix:
    enabled: true
    rdp:
      # TCP ports of RDP on the Alyvix nodes; the default is 3389.
      ports: [3389]
```

The images come from the release data of the `NetEye` resource. The RDP
access is on `guacamole.tenant-<tenant>.neteyelocal`, on the listener
`guacamole` of the Gateway of the tenant.

- The Guacamole JSON authentication key of a tenant is generated once, in the
  Secret `alyvix-rdp-json-auth` (key `json-secret-key`, 32 hexadecimal
  characters) of the tenant namespace. The Alyvix module needs the same key.
  The web application restarts when the Secret changes, so it reads a new
  key: the operator generates one when the Secret is deleted, and an
  administrator can also edit the key in the Secret.
  The key stays when the access is disabled; delete the Secret to get a new
  one.
- The route `alyvix-guacamole` matches only the paths that the module and the
  browser use: `POST /guacamole/api/tokens`, `DELETE /guacamole/api/session`,
  `GET /guacamole/websocket-tunnel` and
  `GET /guacamole/guacamole-common-js/all.min.js`.
- guacd trusts the CAs of the optional ConfigMap that `spec.caBundle` of the
  tenant selects (default `neteye-ca-bundle`, key `ca-bundle.pem`, in the
  tenant namespace) for the RDP certificates of the Alyvix nodes, in addition
  to the system CAs. A changed bundle applies to the next RDP sessions once
  the kubelet refreshes the volume; guacd is not restarted, so the open
  sessions stay. The certificates are verified only for connections that do
  not ignore them (the Guacamole parameter `ignore-cert`).
- The egress policies are not a destination allowlist: both workloads may
  send DNS queries (TCP and UDP ports 53 and 5353) to any address, and guacd
  may connect to the RDP ports on any address. Apart from DNS, the web
  application reaches only guacd on TCP port 4822.

With `spec.gateway.managed: false`, in the `NetEye` resource or in the
`NetEyeTenant`, no route is created: route traffic to the
`alyvix-guacamole` Service (port 8080) of the tenant namespace yourself.

### Database of a tenant

`spec.database` is the PostgreSQL of a tenant, shared by the services of the
tenant that need one; each service has a database and a role of its own on
it. The type says who runs it:

- `Internal`, the default: a PostgreSQL that the operator runs in the
  namespace of the tenant with [CloudNativePG](https://cloudnative-pg.io): one
  instance, with one volume of the default StorageClass of the cluster. Each
  service gets a database and a role of its own, with a password that the
  operator generates once, in the Secret `<service>-db` (`classis-server-db`,
  `vulnerability-management-db`) of the namespace.
- `External`: a PostgreSQL that someone else runs.

The PostgreSQL image comes from the release data of the NetEye line, pinned by
digest, like the other operands (`RELATED_IMAGE_POSTGRESQL_<line>`, for example
`_4_52`, overrides it): it is a standard image (the system ones carry the Barman
Cloud binaries of the in-core backup, which CloudNativePG deprecates) of the
major 19, and a new major is a migration, not an update. The release of
CloudNativePG that the installer installs must support it.

CloudNativePG, with its CRDs, must be installed before the operator, in the
namespace `cnpg-system` (the installer does it). Without it the tenant is
`Failed`, and `status.servicesStatus.database` says that CloudNativePG is not
installed. The operator watches the CloudNativePG resources only if the CRDs
exist when it starts, so restart it after you install CloudNativePG.

Every tenant has `spec.database`; when you do not set it, it is
`{type: Internal}`. The size of the volume of an `Internal` database is set
like this, and the default is `10Gi`:

```yaml
spec:
  database:
    type: Internal
    internal:
      # It can grow, if the StorageClass allows it, and never shrink.
      storageSize: 20Gi
      # Optional, 1 to 5, default 1. With 1 there is no failover. With more,
      # the instances run on different nodes (the cluster needs one node for
      # each, else the database is Degraded) and each has a volume of
      # storageSize. It can grow and shrink after the creation.
      instances: 2
      # Optional. Empty means the default StorageClass of the cluster. A
      # name is another StorageClass, which must exist: if it does not, the
      # database is Degraded. It cannot change later.
      # storageClassName: longhorn
      # Optional. When set, the operator creates a StorageClass of NetEye
      # (OpenEBS LVM, on this volume group, XFS, expandable), named
      # storageClassName or, when that is empty, <tenant>-database,
      # and keeps it when the tenant is deleted. Use it for the default
      # StorageClass of NetEye on another volume group.
      volumeGroup: vg_data
```

An `External` database is set like this:

```yaml
spec:
  database:
    type: External
    external:
      # A DNS name or an IP address, without a scheme or a port.
      host: pg.example.com
      # The default is 5432.
      port: 5432
      # PEM of the CA that signs the server certificate, in a Secret of the
      # tenant namespace.
      caSecret:
        name: tenant-db-ca
        key: ca.crt
```

The services connect with TLS and verify the server certificate. The operator
creates nothing on the PostgreSQL: the databases and the roles of the services
must exist.

The type can change only from `Internal` to `External`: a normal
`kubectl apply` of the tenant with `type: External`, `external` and
`classisServer` (see the next section) is enough. The webhook warns that the
operator does not move the records: it stops managing the `Internal` database
and leaves its Cluster, its volume and its Secrets in the namespace, running,
with the records, for you to migrate and then delete. The services start on the
`External` database as it is. The type cannot change from `External` back to
`Internal`, and an `External` database cannot be removed.

The `Internal` database has one instance by default, which has no failover, and
no backup. With `instances` above 1 the instances run on different nodes, so the
cluster needs a node for each, and each has a volume on the same StorageClass;
with `volumeGroup`, the volume group must exist on every one of those nodes. A
pod that no node can take, or a volume that stays Pending, makes the database
`Degraded` after two minutes, with the reason. On a StorageClass that is local
to a node, such as `neteye-lvm`, the records of a single instance are lost with
its node or disk; a replica keeps them, but replicas are no backup against a
mistake.

The Cluster, the databases and the Secrets of the roles have no owner reference
to the tenant. When you delete the `NetEyeTenant`, the namespace stays, and so
do they, with the volume: CloudNativePG makes the Cluster the owner of its
volume, so the garbage collector would delete the records with the Cluster if
the tenant owned it. A tenant created again with the same name takes them over.
What the tenant owns goes with it, the default-deny policy of the namespace and
the network policy of the database among them, so the PostgreSQL that stays on
is reachable from the whole cluster on port 5432, protected only by `pg_hba` and
the passwords, until you delete it. To remove the data, delete the Cluster
`neteye-database`, the Secrets `<service>-db` and the namespace.

The `dbName` of a service on an `Internal` database cannot change once the role
exists: the role has the name of the database, and its Secret is made for that
role. A `usernameSecret` or a `passwordSecret` that an object already holds on
an `Internal` database is accepted on update with a warning, and ignored.

`kubectl get neteyetenant` shows the type in the `Database` column.

### Classis Server of a tenant

The operator runs the Classis Server of every tenant. `spec.classisServer`
holds the settings of the server and does not turn it on. What it needs
depends on the type of the database:

- `External`: `spec.classisServer` is required, with the credentials of the
  server on the PostgreSQL, because only you know them. The database (by
  default `classis`) and the role must exist.
- `Internal`: `spec.classisServer` is optional, and `dbConnection` names no
  credentials (admission refuses them): the operator creates the role and its
  password, and the database, `dbName` (default `classis`). The server waits
  until the database is ready.

```yaml
spec:
  database:
    type: External
    external:
      host: pg.example.com
      caSecret:
        name: tenant-db-ca
        key: ca.crt
  classisServer:
    # The default is /classis. It cannot change once the server runs.
    basePath: /classis
    dbConnection:
      # The default is classis.
      dbName: classis
      usernameSecret:
        name: classis-db
        key: username
      passwordSecret:
        name: classis-db
        key: password
```

The Agent plane of the server is on `classis.tenant-<tenant>.neteyelocal`, on
the listener `classis` of the Gateway of the tenant. The route
`classis-server` sends every request under `spec.classisServer.basePath`
(default `/classis`) to the Service `classis-server` on port 4320, without
rewriting the path. With `spec.gateway.managed: false`, in the `NetEye`
resource or in the tenant, the operator creates no route: route the hostname
to the Service yourself.

The proxy of the PCS nodes publishes the Agent plane on 443 under the base
path and forwards it, with the path as it is, to the hostname:

- The operator publishes no DNS record. The proxy resolves the hostname to the
  address of the Gateway that the route `classis-server` attaches to: the
  Gateway in its `spec.parentRefs`, and the address in `status.addresses` of
  that Gateway. Resolve it again after a rename of the Gateway, which gets a
  new address unless its annotations ask for one.

  ```sh
  gateway=$(kubectl -n <namespace> get httproute classis-server \
    -o jsonpath='{.spec.parentRefs[0].name}')
  kubectl -n <namespace> get gateway "$gateway" \
    -o jsonpath='{.spec.listeners[?(@.name=="classis")].hostname} {.status.addresses[0].value}'
  ```

- The proxy trusts the root CA of `spec.internalCertificateIssuerRef` of the
  `NetEye` resource, with a chain depth of 2, as for the other listeners of
  the Gateway of the tenant.
- The proxy appends the address of the agent to `X-Forwarded-For`, and the
  Gateway appends the address of the PCS node after it. The server counts a
  peer under the right-most entry, so it counts every agent behind one PCS
  node as one peer, for its admission failures and its rate.

### Procedure gates

Parts of NetEye still run on the legacy infrastructure and are installed and
upgraded by the NetEye Ansible procedure. The two sides synchronize through
`NetEyeProcedureGate` resources (short name `nepg`) in the namespace of the
`NetEye` resource. A gate records that a step for a NetEye `version` is done;
its existence is the signal:

```yaml
apiVersion: neteye.cloud/v1alpha1
kind: NetEyeProcedureGate
metadata:
  name: 4.52-keycloak-db-configured
  namespace: neteye-tenant-shared
spec:
  version: "4.52"
  gate: keycloak-db-configured
  producer: Ansible
```

While installing (`status.currentVersion` empty, phase `Installing`) or
upgrading (`status.currentVersion` is the previous release, phase
`Upgrading`), each component waits for the gates its release plan requires and
the operator creates the gates it produces once that component is ready. The
other components keep reconciling. A disabled component, such as the Elastic
Stack when `elasticStack.enabled` is false, neither waits for nor creates
gates, since its feature module is disabled on the legacy side too.
`status.currentVersion` is set once every component is ready, after which
gates are no longer checked. An administrator can create a missing gate by
hand to unblock a procedure. Set
`spec.useProcedureGates: false` where no Ansible procedure runs; the operator
then neither waits for nor creates gates.

## Documentation and support

This repository contains the operator only. NetEye itself is a commercial
product and requires a valid license to run. For the product, its
documentation, licensing, and support, see Würth IT Italy:

- Documentation: <https://neteye.guide/current/>
- Product page: <https://www.wuerth-it.it/en/it-system-management/>
- Email: <info.italy@wuerth-it.com>

## Install

The operator is packaged for OLM. To install it, first create a `ClusterCatalog`
that references the `neteye-catalog:latest` image from the separate
catalog repository (`neteye-platform/neteye-catalog`), the
`neteye-operator` `ClusterExtension`, and required namespaces. An example
`install.yaml` is provided in `examples/` for convenience. Apply it with:

```sh
kubectl apply -f ./examples/install.yaml
```

Once the operator is running, create a `NetEye` resource to
describe your deployment — see the API types in `src/api/v1alpha1/` and the
generated CRD under `src/bundle/manifests/`.

## Development

The Go module lives in `src/` ([controller-runtime](https://github.com/kubernetes-sigs/controller-runtime)).
Run make targets from that directory, e.g. `make -C src build`:

- `build` — build the manager binary
- `generate` / `manifests` — regenerate deepcopy code and CRDs
  (controller-gen)
- `fmt` / `vet` / `lint` — format and static analysis (golangci-lint)
- `test` — run unit tests
- `docker-build` — build the container image
- `kustomize-manifests` — regenerate the Operator SDK CSV base and render the
  release manifest source
- `bundle` — generate `src/bundle/` from `config/manifests/` and the API CRD
- `bundle-validate` — validate the generated OLM bundle
- `bundle-build` — build the bundle image with the maintained
  `src/Dockerfile.bundle`

### OLM bundle generation

`src/bundle/` is generated release output; do not edit its CSV, CRD, or
metadata by hand. The maintainable inputs are the API types and RBAC markers,
the intentional legacy RBAC additions, and the CSV patches and sample in
`src/config/manifests/` and `src/config/samples/`.

Generate it from the repository root:

```sh
make bundle
make bundle-validate

# Example release override
make bundle VERSION=0.1.1-alpha.1 \
  IMG=ghcr.io/neteye-platform/neteye-operator:0.1.1-alpha.1 \
  PACKAGE_NAME=neteye-operator
make bundle-build BUNDLE_IMG=ghcr.io/neteye-platform/neteye-operator-bundle:0.1.1-alpha.1
```

The Makefile pins and downloads Operator SDK `v1.42.3` and kustomize `v5.7.1`
to `src/bin/`. `operator-sdk generate kustomize manifests` refreshes the source
CSV scaffold only. `bundle` creates an untracked temporary release overlay,
renders it directly with kustomize into `bundle/manifests/`, and renders bundle
metadata from `config/bundle/annotations.yaml.tmpl`. The release overlay does
not mutate tracked `config/manifests/`. `verify-generated` regenerates and
validates the code and bundle output. The bundle remains AllNamespaces-only
and preserves the validating webhook at `/validate-neteye-cloud-v1alpha1-neteye`.
Bundle channel membership is defined only by the file-based catalog in the
separate `neteye-catalog` repository. OLM requires bundle-format
channel metadata, so every bundle declares the `preview` channel metadata.
This is not a release input and does not assign catalog membership.

OLM refuses to upgrade a bundle whose CRDs change in ways it can't prove safe,
such as an added CEL validation rule, a removed field, or a newly required
field. `make crd-upgrade-check` runs [crdify](https://github.com/kubernetes-sigs/crdify)
with OLM's rules (`src/hack/crdify.yaml`) against the CRDs at `CRD_BASE_REF`
(default `origin/main`); CI runs it on every pull request against its base.
Put cross-field rules in the validating webhook instead of CEL.

### OLM catalog

The file-based OLM catalog and its catalog image build are maintained in the
separate `neteye-catalog` repository. This repository builds the
operator and its OLM bundle image; release automation publishes that bundle
before the catalog repository references it. The catalog repository publishes
its `:latest` image from `main`.

### Releases

Releases are prepared in a pull request and published from an annotated SemVer
tag. The tagged commit must be reachable from `main` or from the matching
`release/<major>.<minor>` branch derived from the tag. For example, `v1.2.4`
may be published from `main` or `release/1.2`, but not from another release
train. Update `VERSION` in `src/Makefile` then regenerate the bundle:

```sh
make bundle bundle-validate
./hack/check-version-consistency.sh
```

Use the `alpha` catalog channel for prerelease versions and `stable` for GA
versions. In every channel the new release replaces the previous head and
skips all earlier entries, so installations can upgrade straight to it from any
older version. The release workflow rejects tags that do not exactly match the
checked-in version or do not come from an allowed release source.

To publish a bugfix release of an older line, backport the fixes to its
`release/<major>.<minor>` branch and run the Release workflow by hand with
`release-branch` set to that branch. The workflow bumps the patch version from
the line's last tag and commits the bump to the branch. It adds the release to
every channel whose head is on that line, and adds it to the skips of the next
NetEye line's head. The default channel doesn't change, and the GitHub release
isn't marked as latest.

After validation, the workflow builds and publishes the operator and bundle
images with SBOM and provenance attestations. It passes the release version to
both image builds and records the resulting bundle digest. It then opens a
version-specific pull request in `neteye-platform/neteye-catalog` that
references the immutable bundle digest. Rerunning the workflow updates or
reports the same pull request instead of opening a duplicate.

Cross-repository pull requests use a GitHub App installed on
`neteye-platform/neteye-catalog` with repository `Contents: Read and
write` and `Pull requests: Read and write`. Configure its client ID as the
organization variable `NETEYE_APP_CLIENT_ID` and its private key as the
organization secret `NETEYE_APP_PRIVATE_KEY`, granting this repository access
to both. The source repository's standard `GITHUB_TOKEN` cannot write to the
catalog repository.

Protect the `v*` tag namespace so only release maintainers can create tags and
tags cannot be updated or deleted. Protect `main` and `release/*` in this
repository as release sources. In the catalog repository, protect `main` from
direct App pushes and reserve `release/neteye-operator-v*` branches for the
App. The workflow itself requires an annotated tag and creates catalog changes
from a fresh trusted `main`; repository rules establish who may trigger that
workflow and prevent branch-name preemption.

Once the catalog pull request passes validation and is merged, the catalog
repository publishes `neteye-catalog:latest`. Never move a release tag
or overwrite an existing catalog release with another digest; publish a new
SemVer version for corrections.

Pre-commit hooks are configured in `.pre-commit-config.yaml` (run via
[`prek`](https://github.com/j178/prek) or `pre-commit`). Set `LOG_LEVEL`
(`debug`, `info`, `warn`, `error`, or `v<n>`) to control log verbosity.

## Repository layout

```text
src/
  api/*/             # NetEye CRD types + validating webhook
  controllers/       # NetEye reconcilers
  internal/
    resources/       # generic apply / ownership / readiness helpers
    ...              # other internal packages / operator components
  bundle/            # OLM bundle built from this operator's API
examples/            # example of operator installation
```

## License

Dual-licensed under either the [Apache License 2.0](LICENSE-APACHE) or the
[MIT license](LICENSE-MIT), at your option.
Copyright © Würth IT Italy S.r.l.
