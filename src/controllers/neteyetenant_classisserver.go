// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/resources"
	"github.com/neteye-platform/neteye-operator/internal/tenantgateway"
)

const (
	classisServerComponentID componentID = "classis-server"

	// classisServerDatabaseNotDeployedReason is the reason of the server on a
	// database of type Internal, which the operator does not deploy yet.
	classisServerDatabaseNotDeployedReason = "DatabaseNotDeployed"

	// classisServerName names the Deployment, the Service, the ConfigMap and the
	// policy of the server, and is the host label of its DNS name.
	classisServerName = "classis-server"

	// classisServerGatewayService is the service of the Agent plane on the
	// Gateway of the tenant: the name of its listener and the host label of its
	// hostname, classis.tenant-<tenant>.neteyelocal. The route of the Agent plane
	// has the name classisServerName.
	classisServerGatewayService = "classis"

	classisServerAgentPort = 4320
	classisServerAdminPort = 4321
	// classisServerRepositoryPath is where the init container puts the Package
	// repository and the server reads it. The image keeps it in /repository.
	classisServerRepositoryPath = "/srv/classis/repository"
	// classisServerCopyPackages is the script of the init container. The kubelet
	// runs an init container again on the same emptyDir when the pod restarts,
	// after a reboot of the node for example. The image keeps the files and the
	// directories of the repository read-only, and cp keeps their mode, so a
	// second copy cannot replace a file. The script empties the volume first:
	// the directories become writable, since nothing in a read-only directory
	// can be removed, even by its owner. A run that stopped halfway leaves
	// nothing behind either.
	classisServerCopyPackages = "set -e\n" +
		"cd " + classisServerRepositoryPath + "\n" +
		"find . -mindepth 1 -type d -exec chmod u+w {} +\n" +
		"find . -mindepth 1 -delete\n" +
		"cp -R /repository/. .\n"
	// classisServerRepositoryLimit bounds the volume of the repository: the
	// supervisor Packages of two releases take about 82 MB.
	classisServerRepositoryLimit = "256Mi"
	// classisServerUID is the UID of the non-root user of the distroless image.
	classisServerUID int64 = 65532

	// classisServerEnvPrefix prefixes the environment variables that override the
	// configuration file.
	classisServerEnvPrefix = "CLASSIS_SERVER__"

	// classisServerSecretMode makes mounted Secrets readable by the group of the
	// pod only (fsGroup): the server refuses a secret file readable by others.
	classisServerSecretMode int32 = 0o440

	classisServerConfigVersionAnnotation = "neteye.cloud/classis-server-config-resource-version"
	classisServerConfigFile              = "server.toml"

	// classisServerDataMount is where the emptyDir of the server is mounted, the
	// data directory of the image. The server keeps there the artifacts of the
	// uploaded packages, under classisServerDataDir, which it creates owner-only.
	classisServerDataMount = "/var/lib/classis"
	classisServerDataDir   = classisServerDataMount + "/data"
	// classisServerRunMount holds the operator Unix socket, which the server
	// always opens at its default path, /run/classis/admin.sock.
	classisServerRunMount = "/run/classis"
)

// classisServerSelector selects the pods of the server.
func classisServerSelector() map[string]string {
	return map[string]string{"app.kubernetes.io/name": classisServerName}
}

// classisServerDBCredentials are the Secret keys of the user name and of the
// password of the server on the PostgreSQL of the tenant, which dbConnection
// names.
func classisServerDBCredentials(tenant *neteye.NetEyeTenant) (username, password neteye.NetEyeSecretKeySelector) {
	if connection := tenant.Spec.ClassisServer.DBConnection; connection != nil && connection.UsernameSecret != nil && connection.PasswordSecret != nil {
		return *connection.UsernameSecret, *connection.PasswordSecret
	}
	return neteye.NetEyeSecretKeySelector{}, neteye.NetEyeSecretKeySelector{}
}

// classisServerFile is the TOML configuration file of the server. The order of
// the fields is the order of the rendered keys and tables.
type classisServerFile struct {
	Listen   string                `toml:"listen"`
	BasePath string                `toml:"base_path,omitempty"`
	Log      classisServerLog      `toml:"log"`
	REST     classisServerREST     `toml:"rest"`
	Database classisServerDatabase `toml:"database"`
	Packages classisServerPackages `toml:"packages"`
}

type classisServerPackages struct {
	RevokedSigners []string                   `toml:"revoked_signers,omitempty"`
	Repository     classisServerPackageSource `toml:"repository"`
}

type classisServerPackageSource struct {
	Path string `toml:"path"`
}

type classisServerLog struct {
	Format string `toml:"format"`
}

type classisServerREST struct {
	Listen string                `toml:"listen"`
	Auth   classisServerRESTAuth `toml:"auth"`
}

type classisServerRESTAuth struct {
	BasicUsersFile string `toml:"basic_users_file"`
}

type classisServerDatabase struct {
	Store    string                `toml:"store"`
	Postgres classisServerPostgres `toml:"postgres"`
}

type classisServerPostgres struct {
	Host         string `toml:"host"`
	Port         int32  `toml:"port"`
	DBName       string `toml:"dbname"`
	PasswordFile string `toml:"password_file"`
	CAFile       string `toml:"ca_file"`
	TLS          bool   `toml:"tls"`
}

// classisServerFileOf builds the configuration of the server. Secrets are
// paths of the files the Deployment mounts; the database user is the value that
// comes from the environment.
//
// The file has no [blobs] section: with [packages.repository] the server keeps
// no artifacts of its own.
//
// The server speaks plain HTTP: a reverse proxy in front of it ends TLS. The
// server admits an agent only by the bearer token it issued when the host
// enrolled with the key of its Space, and refuses an [agents] section, so the
// file has none.
//
// revokedSigners are the Package Signers the server refuses. The server reads
// its Packages from the repository directory that the init container fills.
func classisServerFileOf(tenant *neteye.NetEyeTenant, revokedSigners []string) classisServerFile {
	spec := tenant.Spec.ClassisServer
	database := tenantDatabaseEndpointOf(tenant)
	logFormat := spec.LogFormat
	if logFormat == "" {
		logFormat = "json"
	}
	return classisServerFile{
		Listen:   fmt.Sprintf("0.0.0.0:%d", classisServerAgentPort),
		BasePath: spec.EffectiveBasePath(),
		Log:      classisServerLog{Format: logFormat},
		REST: classisServerREST{
			Listen: fmt.Sprintf("0.0.0.0:%d", classisServerAdminPort),
			Auth:   classisServerRESTAuth{BasicUsersFile: classisServerMount("admin-users") + "/basic-users"},
		},
		Database: classisServerDatabase{Store: "postgres", Postgres: classisServerPostgres{
			Host:         database.Host,
			Port:         database.Port,
			DBName:       spec.EffectiveDBName(),
			PasswordFile: classisServerMount("db-password") + "/password",
			CAFile:       classisServerMount("db-ca") + "/ca.crt",
			TLS:          true,
		}},
		Packages: classisServerPackages{RevokedSigners: revokedSigners, Repository: classisServerPackageSource{Path: classisServerRepositoryPath}},
	}
}

// classisServerConfig renders the configuration of the server as TOML. The
// encoder quotes and escapes every value, so no value of the spec can change
// the structure of the file.
func classisServerConfig(tenant *neteye.NetEyeTenant, revokedSigners []string) (string, error) {
	var b strings.Builder
	encoder := toml.NewEncoder(&b)
	encoder.Indent = ""
	if err := encoder.Encode(classisServerFileOf(tenant, revokedSigners)); err != nil {
		return "", fmt.Errorf("render the Classis Server configuration: %w", err)
	}
	return b.String(), nil
}

// revokedPackageSigners returns the Package Signers that the Classis Server of
// every tenant refuses: the union of the lists of the NetEye resources, sorted,
// so that an order change does not restart the servers.
//
// A Package Signer signs for the whole product, so when its key is exposed the
// server of every tenant must refuse it. The list therefore lives on the NetEye
// resource and not on each tenant, where an emergency would mean patching every
// tenant, nor in the release data, where a revocation would wait for an
// operator release. One change of the NetEye resource reaches every tenant at
// once: the operator renders the list into the configuration of each server,
// and the changed ConfigMap restarts it (the server reads the list at start).
func (r *NetEyeTenantReconciler) revokedPackageSigners(ctx context.Context) ([]string, error) {
	list := &neteye.NetEyeList{}
	if err := r.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list NetEye resources: %w", err)
	}
	var signers []string
	for i := range list.Items {
		signers = append(signers, list.Items[i].Spec.EffectiveRevokedPackageSigners()...)
	}
	slices.Sort(signers)
	return slices.Compact(signers), nil
}

func secretEnv(name, secret, key string) corev1.EnvVar {
	return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: key}}}
}

func restrictedContainerSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		ReadOnlyRootFilesystem:   ptr.To(true),
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

func nonRootPodSecurityContext(uid int64) *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:   ptr.To(true),
		RunAsUser:      ptr.To(uid),
		RunAsGroup:     ptr.To(uid),
		FSGroup:        ptr.To(uid),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func classisServerMount(volume string) string { return "/etc/classis/" + volume }

func secretVolume(name, secretName string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secretName, DefaultMode: ptr.To(classisServerSecretMode)}}}
}

// secretKeyVolume projects one key of a Secret as the file path, so that the
// pod sees nothing else of the Secret.
func secretKeyVolume(name string, key neteye.NetEyeSecretKeySelector, path string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: key.Name, DefaultMode: ptr.To(classisServerSecretMode), Items: []corev1.KeyToPath{{Key: key.Key, Path: path}}}}}
}

// classisServerDeployment builds the Deployment of the server. One replica and
// the Recreate strategy: the database lock lets only one server run, so the old
// pod stops before the new one starts. The root filesystem is read-only and the
// only writable volumes are emptyDirs, for /tmp, for the operator socket, for
// the data directory and for the repository of Packages that the init container
// copies from its image and the server reads. The server keeps its records in
// PostgreSQL and writes nothing into the repository.
func classisServerDeployment(tenant *neteye.NetEyeTenant, image, packagesImage, configVersion, secretsVersions string) *appsv1.Deployment {
	spec := tenant.Spec.ClassisServer
	database := tenantDatabaseEndpointOf(tenant)
	username, password := classisServerDBCredentials(tenant)
	labels := classisServerSelector()

	volumes := []corev1.Volume{
		{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: classisServerName}}}},
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "run", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "repository", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse(classisServerRepositoryLimit))}}},
		secretVolume("admin-users", classisServerAdminUsersSecret(spec)),
		secretKeyVolume("db-password", password, "password"),
		secretKeyVolume("db-ca", database.CASecret, "ca.crt"),
	}
	env := []corev1.EnvVar{
		{Name: "RUST_LOG", Value: spec.LogLevel},
		{Name: classisServerEnvPrefix + "DATA_DIR", Value: classisServerDataDir},
		secretEnv(classisServerEnvPrefix+"DATABASE__POSTGRES__USER", username.Name, username.Key),
	}
	mounts := []corev1.VolumeMount{
		{Name: "config", MountPath: "/etc/classis/config", ReadOnly: true},
		{Name: "tmp", MountPath: "/tmp"},
		{Name: "data", MountPath: classisServerDataMount},
		{Name: "run", MountPath: classisServerRunMount},
		{Name: "repository", MountPath: classisServerRepositoryPath, ReadOnly: true},
	}
	for _, volume := range volumes[5:] {
		mounts = append(mounts, corev1.VolumeMount{Name: volume.Name, MountPath: classisServerMount(volume.Name), ReadOnly: true})
	}

	// /livez and /readyz are served on the operator plane, outside its Basic
	// authentication, over plain HTTP. The startup probe allows 300 s (60 times
	// 5 s): at startup the server retries PostgreSQL for up to 180 s, and
	// the kubelet must not kill it while it does.
	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Scheme: corev1.URISchemeHTTP, Port: intstr.FromString("admin")}}, PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3}
	}
	startup := probe("/readyz")
	startup.PeriodSeconds, startup.FailureThreshold = 5, 60

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: classisServerName, Namespace: tenant.Namespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: classisServerSelector(), Annotations: map[string]string{classisServerConfigVersionAnnotation: configVersion, classisServerSecretsVersionsAnnotation: secretsVersions}},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken:  ptr.To(false),
					TerminationGracePeriodSeconds: ptr.To(int64(30)),
					SecurityContext:               nonRootPodSecurityContext(classisServerUID),
					InitContainers: []corev1.Container{{
						Name:            "packages",
						Image:           packagesImage,
						Command:         []string{"sh", "-c", classisServerCopyPackages},
						VolumeMounts:    []corev1.VolumeMount{{Name: "repository", MountPath: classisServerRepositoryPath}},
						SecurityContext: restrictedContainerSecurityContext(),
					}},
					Containers: []corev1.Container{{
						Name:  classisServerName,
						Image: image,
						Args:  []string{"--config", "/etc/classis/config/" + classisServerConfigFile},
						Ports: []corev1.ContainerPort{
							{Name: "agent", ContainerPort: classisServerAgentPort},
							{Name: "admin", ContainerPort: classisServerAdminPort},
						},
						Env:             env,
						VolumeMounts:    mounts,
						LivenessProbe:   probe("/livez"),
						ReadinessProbe:  probe("/readyz"),
						StartupProbe:    startup,
						SecurityContext: restrictedContainerSecurityContext(),
					}},
					Volumes: volumes,
				},
			},
		},
	}
}

// classisServerService exposes the two planes inside the cluster. The proxies of
// the PCS nodes publish the Agent plane through the Gateway of the tenant; the
// operator plane stays internal, and the network policy decides who reaches it.
func classisServerService(tenant *neteye.NetEyeTenant) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: classisServerName, Namespace: tenant.Namespace, Labels: classisServerSelector()},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: classisServerSelector(),
			Ports: []corev1.ServicePort{
				{Name: "agent", Port: classisServerAgentPort, TargetPort: intstr.FromString("agent"), Protocol: corev1.ProtocolTCP},
				{Name: "admin", Port: classisServerAdminPort, TargetPort: intstr.FromString("admin"), Protocol: corev1.ProtocolTCP},
			},
		},
	}
}

func cidrPeers(cidrs []string) []any {
	peers := make([]any, 0, len(cidrs))
	for _, cidr := range cidrs {
		peers = append(peers, map[string]any{"ipBlock": map[string]any{"cidr": cidr}})
	}
	return peers
}

func podSelector(labels map[string]string) map[string]any {
	match := map[string]any{}
	for k, v := range labels {
		match[k] = v
	}
	return map[string]any{"matchLabels": match}
}

// anyPeerPorts is a rule that names no peer: the ports are open to any source
// or destination. A native policy cannot name the Kubernetes API, the nodes or
// a service outside the cluster, so these rules are widened to the ports, as in
// the policies of the other components.
func anyPeerPorts(ports []any) map[string]any {
	return map[string]any{"ports": ports}
}

// classisServerNetworkPolicySpec opens, over the default deny of the tenant, the
// planes of the server, its way to PostgreSQL and to DNS.
//
// The Agent plane (4320) admits the Gateway of the tenant, which the PCS proxy
// sends the agents to. A native policy cannot select the proxy of the Gateway,
// so the port is open to any source, as for Keycloak and Guacamole, and the
// server admits an agent only by the bearer token it issued, on /v1/opamp and on
// the package download alike.
//
// The server counts the admission failures and the rate of a peer under the
// right-most X-Forwarded-For entry, which it trusts from any source. The PCS
// proxy appends the address of the agent, then the Gateway appends the address
// it saw, that of the PCS node: the server counts every agent behind one PCS
// node as one peer, so a few agents with a bad token put all of them in
// back-off. NEAG-55 makes the server count the entry of the first proxy. A peer
// that bypasses the Gateway can choose the address it is counted under: it can
// evade the throttle, not present itself as another host.
//
// The operator plane (4321) is open only to adminIngressCIDRs, and closed when
// they are empty. The policy lists no rule for the kubelet: the kubelet probes
// 4321 from the node, and Cilium admits the traffic of the local node to its
// pods whatever the policies say, so the probes pass with the plane closed.
// The egress to the database is open to any destination on its port, because
// a native policy cannot name a service outside the cluster. DNS is open to any
// destination on 53 and 5353, as for the other components: the namespace, the
// labels and the port of the resolver differ between distributions, and the
// server resolves the host of the database before it connects.
func classisServerNetworkPolicySpec(tenant *neteye.NetEyeTenant) map[string]any {
	network := tenant.Spec.ClassisServer.Network
	ingress := []any{anyPeerPorts(resources.NetworkPolicyPorts("TCP", classisServerAgentPort))}
	if len(network.AdminIngressCIDRs) > 0 {
		ingress = append(ingress, map[string]any{"from": cidrPeers(network.AdminIngressCIDRs), "ports": resources.NetworkPolicyPorts("TCP", classisServerAdminPort)})
	}
	database := tenantDatabaseEndpointOf(tenant)
	egress := []any{resources.DNSEgressRule(), anyPeerPorts(resources.NetworkPolicyPorts("TCP", int64(database.Port)))}
	return map[string]any{
		"podSelector": podSelector(classisServerSelector()),
		"policyTypes": []any{"Ingress", "Egress"},
		"ingress":     ingress,
		"egress":      egress,
	}
}

// classisServerComponents returns the lifecycle node and the operation of the
// server. Every tenant has them, so that the server needs no new node when it
// runs on a database of type Internal too. On a database of type External the
// server comes after the namespace alone: the database is External, so there
// is nothing else to wait for. The server does not wait for the Gateway of the
// tenant, so its workload starts while the Gateway gets ready, but it runs
// after it, so its route moves in the same pass to a Gateway that the pass
// creates or renames, as the route of the RDP access does.
func (r *NetEyeTenantReconciler) classisServerComponents(ctx context.Context, tenant *neteye.NetEyeTenant) ([]lifecycleNode, map[componentID]componentOperation) {
	node := lifecycleNode{ID: classisServerComponentID, After: []componentID{tenantGatewayComponentID}}
	if classisServerRuns(tenant) {
		node.Dependencies = []componentID{tenantNamespaceComponentID}
	}
	return []lifecycleNode{node},
		map[componentID]componentOperation{classisServerComponentID: func() (componentResult, error) { return r.reconcileClassisServer(ctx, tenant) }}
}

// classisServerRuns reports whether the operator runs the server of the
// tenant: only on a database of type External, because the operator does not
// deploy the database of type Internal yet. The type changes only from
// Internal to External, so a server never has to stop.
func classisServerRuns(tenant *neteye.NetEyeTenant) bool {
	return tenant.Spec.EffectiveDatabaseType() == neteye.TenantDatabaseExternal
}

// reconcileClassisServer applies the route, the configuration, the Service, the
// network policy and the Deployment of the server, then reports the state of
// the Deployment and of the route. On a database of type Internal it applies
// nothing. A route that fails does not stop the workload, so that a running
// server still gets a new list of revoked Package Signers: the pass applies the
// workload, then reports the route error.
func (r *NetEyeTenantReconciler) reconcileClassisServer(ctx context.Context, tenant *neteye.NetEyeTenant) (componentResult, error) {
	if !classisServerRuns(tenant) {
		return readyResult(classisServerComponentID, classisServerDatabaseNotDeployedReason, "The Classis Server runs only on a database of type External: the operator does not deploy the database of type Internal yet")
	}
	if errors := neteye.ValidateClassisServer(tenant); len(errors) > 0 {
		err := errors.ToAggregate()
		return degradedResult(classisServerComponentID, "InvalidSpec", err.Error(), r.failureRequeue(), err)
	}
	owner := resources.OwnerReference(neteye.GroupVersion.String(), "NetEyeTenant", tenant)
	// The route comes before the prerequisites of the workload, so that a pass
	// that waits for them still removes the route from a Gateway that the
	// operator no longer manages, and moves it to a renamed Gateway.
	route, routeReason, routeErr := r.ensureClassisServerRoute(ctx, tenant, owner)
	workload, err := r.reconcileClassisServerWorkload(ctx, tenant, owner)
	if err != nil {
		return workload, err
	}
	if routeErr != nil {
		// The route error replaces the state of the workload, and joins its
		// failure when both fail, so that the status names both.
		if workload.State == componentStateDegraded {
			return degradedResult(classisServerComponentID, workload.Reason, workload.Message+"; "+routeErr.Error(), r.failureRequeue(), fmt.Errorf("%w; %w", workload.Err, routeErr))
		}
		return degradedResult(classisServerComponentID, routeReason, routeErr.Error(), r.failureRequeue(), routeErr)
	}
	if workload.State != componentStateReady {
		return workload, nil
	}
	return r.classisServerRouteResult(ctx, tenant, route)
}

// reconcileClassisServerWorkload applies the configuration, the Service, the
// network policy and the Deployment of the server. It is ready once the
// Deployment is ready.
func (r *NetEyeTenantReconciler) reconcileClassisServerWorkload(ctx context.Context, tenant *neteye.NetEyeTenant, owner metav1.OwnerReference) (componentResult, error) {
	images, err := tenantImages(tenant)
	if err != nil {
		return degradedResult(classisServerComponentID, "ImagesUnresolved", err.Error(), r.failureRequeue(), err)
	}
	if err := r.ensureGeneratedAdminSecrets(ctx, tenant); err != nil {
		return degradedResult(classisServerComponentID, "AdminSecretFailed", err.Error(), r.failureRequeue(), err)
	}
	// One read of each Secret gives both what is missing and the versions that
	// the pod template records, so that a Secret deleted during the pass
	// cannot reach the template as a version: the pass waits instead.
	secretsVersions, missing, err := r.classisServerSecrets(ctx, tenant.Namespace, classisServerSecretKeys(tenant))
	if err != nil {
		return degradedResult(classisServerComponentID, "SecretCheckFailed", err.Error(), r.failureRequeue(), err)
	} else if len(missing) > 0 {
		return progressingResult(classisServerComponentID, "WaitingForSecrets", "waiting for Secrets: "+strings.Join(missing, ", "), r.progressingRequeue())
	}

	revokedSigners, err := r.revokedPackageSigners(ctx)
	if err != nil {
		return degradedResult(classisServerComponentID, "ConfigFailed", err.Error(), r.failureRequeue(), err)
	}
	config, err := classisServerConfig(tenant, revokedSigners)
	if err != nil {
		return degradedResult(classisServerComponentID, "ConfigFailed", err.Error(), r.failureRequeue(), err)
	}
	configVersion, err := resources.EnsureConfigMap(ctx, r.Client, tenant.Namespace, classisServerName, map[string]string{classisServerConfigFile: config}, owner)
	if err != nil {
		return degradedResult(classisServerComponentID, "ConfigFailed", err.Error(), r.failureRequeue(), err)
	}
	if err := resources.EnsureService(ctx, r.Client, classisServerService(tenant), owner); err != nil {
		return degradedResult(classisServerComponentID, "ServiceFailed", err.Error(), r.failureRequeue(), err)
	}
	if err := resources.EnsureNetworkPolicy(ctx, r.Client, tenant.Namespace, classisServerName, classisServerNetworkPolicySpec(tenant), owner); err != nil {
		return degradedResult(classisServerComponentID, "NetworkPolicyFailed", err.Error(), r.failureRequeue(), err)
	}
	if err := resources.EnsureDeployment(ctx, r.Client, classisServerDeployment(tenant, images.ClassisServerImage, images.ClassisPackagesImage, configVersion, secretsVersions), owner); err != nil {
		return degradedResult(classisServerComponentID, "DeploymentFailed", err.Error(), r.failureRequeue(), err)
	}
	ready, message, err := resources.IsDeploymentReady(ctx, r.Client, tenant.Namespace, classisServerName)
	if err != nil {
		return degradedResult(classisServerComponentID, "DeploymentFailed", err.Error(), r.failureRequeue(), err)
	}
	if !ready {
		return progressingResult(classisServerComponentID, "WaitingForDeployment", message, r.progressingRequeue())
	}
	return readyResult(classisServerComponentID, "DeploymentReady", "The Deployment of the Classis Server is ready")
}

// classisServerRoute is where the route of the Agent plane stands after a pass.
type classisServerRoute struct {
	// gateway is the Gateway of the tenant that the route attaches to, nil while
	// the operator does not manage it or while the route waits.
	gateway *resources.GatewayRef
	// waitingReason and waitingMessage tell why the route is not applied yet.
	waitingReason, waitingMessage string
}

// ensureClassisServerRoute keeps the route of the Agent plane on the listener
// "classis" of the Gateway of the tenant, as the RDP access does. The route
// moves to the Gateway of the tenant only once the tenant controls it, so it
// never leaves a Gateway that serves it for one that the tenant could not
// create. While the operator does not manage the Gateway of the tenant, the
// route is removed. A tenant that manages its Gateway outside the operator
// needs no NetEye resource to say so, so its route is removed also while the
// NetEye resource is missing. On an error it returns the reason of the failure
// too.
func (r *NetEyeTenantReconciler) ensureClassisServerRoute(ctx context.Context, tenant *neteye.NetEyeTenant, owner metav1.OwnerReference) (classisServerRoute, string, error) {
	managed := r.GatewayComponent != nil && tenant.Spec.Gateway.EffectiveManaged()
	if managed {
		ne, err := r.netEye(ctx)
		if err != nil {
			return classisServerRoute{}, "NetEyeUnavailable", fmt.Errorf("failed to read the NetEye resource: %w", err)
		}
		if ne == nil {
			return classisServerRoute{waitingReason: "WaitingForNetEye", waitingMessage: fmt.Sprintf("waiting for the NetEye resource in namespace %q, which tells whether the operator manages the Gateway of the tenant", neteye.NetEyeNamespace)}, "", nil
		}
		managed = tenantGatewayManaged(ne, tenant)
	}
	if !managed {
		if err := resources.DeleteHTTPRoute(ctx, r.Client, tenant.Namespace, classisServerName, owner); err != nil {
			return classisServerRoute{}, "RouteFailed", fmt.Errorf("delete HTTPRoute %s: %w", classisServerName, err)
		}
		return classisServerRoute{}, "", nil
	}
	gateway := resources.GatewayRef{Namespace: tenant.Namespace, Name: tenant.Spec.Gateway.EffectiveName()}
	controlled, err := resources.GatewayControlledBy(ctx, r.Client, gateway, owner)
	if err != nil {
		return classisServerRoute{}, "RouteFailed", fmt.Errorf("read Gateway %s: %w", gateway.Name, err)
	}
	if !controlled {
		return classisServerRoute{waitingReason: "GatewayNotReady", waitingMessage: fmt.Sprintf("waiting for the Gateway %s/%s of the tenant before the route %s attaches to it", gateway.Namespace, gateway.Name, classisServerName)}, "", nil
	}
	if err := resources.EnsureHTTPRouteRules(ctx, r.Client, tenant.Namespace, classisServerName, gateway, classisServerGatewayService, []string{classisServerHostname(tenant)}, classisServerRouteRules(tenant), &owner); err != nil {
		return classisServerRoute{}, "RouteFailed", fmt.Errorf("apply HTTPRoute %s: %w", classisServerName, err)
	}
	return classisServerRoute{gateway: &gateway}, "", nil
}

// classisServerHostname is the hostname of the Agent plane on the Gateway of the
// tenant: classis.tenant-<tenant>.neteyelocal.
func classisServerHostname(tenant *neteye.NetEyeTenant) string {
	return tenantgateway.ServiceHostname(tenant.Namespace, classisServerGatewayService)
}

// classisServerRouteRules send every request under the base path to the Agent
// plane. The server knows the base path, so the route does not rewrite it.
func classisServerRouteRules(tenant *neteye.NetEyeTenant) []any {
	return []any{map[string]any{
		"matches":     []any{map[string]any{"path": map[string]any{"type": "PathPrefix", "value": tenant.Spec.ClassisServer.EffectiveBasePath()}}},
		"backendRefs": []any{resources.HTTPRouteServiceBackend(classisServerName, classisServerAgentPort)},
	}}
}

// classisServerRouteResult is the result of a server whose Deployment is ready:
// it waits for the Gateway of the tenant to program the listener of the Agent
// plane and to accept the route. The Gateway can accept the route before the
// listener is programmed.
func (r *NetEyeTenantReconciler) classisServerRouteResult(ctx context.Context, tenant *neteye.NetEyeTenant, route classisServerRoute) (componentResult, error) {
	if route.waitingReason != "" {
		return progressingResult(classisServerComponentID, route.waitingReason, route.waitingMessage, r.progressingRequeue())
	}
	if route.gateway == nil {
		return readyResult(classisServerComponentID, "Available", fmt.Sprintf("The Classis Server is ready; the Gateway of the tenant is managed outside the operator, so route %s to the Service %s on port %d yourself", classisServerHostname(tenant), classisServerName, classisServerAgentPort))
	}
	gateway := *route.gateway
	ready, message, err := resources.GatewayListenerProgrammed(ctx, r.Client, gateway, classisServerGatewayService)
	if err != nil {
		return degradedResult(classisServerComponentID, "RouteFailed", err.Error(), r.failureRequeue(), err)
	}
	if !ready {
		return progressingResult(classisServerComponentID, "ListenerNotProgrammed", message, r.progressingRequeue())
	}
	parent := resources.RouteParent{Group: "gateway.networking.k8s.io", Kind: "Gateway", Namespace: gateway.Namespace, Name: gateway.Name, Section: classisServerGatewayService}
	ready, message, err = resources.RouteReady(ctx, r.Client, tenant.Namespace, classisServerName, resources.RouteKindHTTP, parent)
	if err != nil {
		return degradedResult(classisServerComponentID, "RouteFailed", err.Error(), r.failureRequeue(), err)
	}
	if !ready {
		return progressingResult(classisServerComponentID, "RouteNotReady", message, r.progressingRequeue())
	}
	return readyResult(classisServerComponentID, "Available", fmt.Sprintf("The Classis Server is ready on https://%s%s", classisServerHostname(tenant), tenant.Spec.ClassisServer.EffectiveBasePath()))
}

// classisServerSecretKeys names every Secret key the pod of the server mounts
// or reads its environment from: the users file of the operator plane, the
// credentials of the database and the CA of the database.
func classisServerSecretKeys(tenant *neteye.NetEyeTenant) []neteye.NetEyeSecretKeySelector {
	username, password := classisServerDBCredentials(tenant)
	return []neteye.NetEyeSecretKeySelector{
		{Name: classisServerAdminUsersSecret(tenant.Spec.ClassisServer), Key: classisServerAdminUsersKey},
		username,
		password,
		tenantDatabaseEndpointOf(tenant).CASecret,
	}
}
