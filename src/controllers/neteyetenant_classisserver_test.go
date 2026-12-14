// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"context"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/resources"
)

// netEyeResource is the NetEye resource of the cluster, whose spec lists the
// Package Signers that every Classis Server refuses.
func netEyeResource() *neteye.NetEye {
	return &neteye.NetEye{ObjectMeta: metav1.ObjectMeta{Namespace: "neteye-tenant-shared", Name: "neteye"}, Spec: neteye.NetEyeSpec{Version: neteye.CurrentNetEyeVersion}}
}

func currentImages(t *testing.T) neteye.NetEyeComponents {
	t.Helper()
	images, ok := neteye.ComponentsForVersion(neteye.CurrentNetEyeVersion)
	if !ok {
		t.Fatalf("no images for NetEye %s", neteye.CurrentNetEyeVersion)
	}
	return images
}

// classisServerTenant is a tenant with a Classis Server on an External
// database, which needs nothing in the cluster.
func classisServerTenant() *neteye.NetEyeTenant {
	tenant := tenantResource()
	tenant.Spec.Database = &neteye.TenantDatabaseSpec{Type: neteye.TenantDatabaseExternal, External: &neteye.TenantExternalDatabaseSpec{Host: "db.example.com", CASecret: neteye.NetEyeSecretKeySelector{Name: "db-ca", Key: "ca.crt"}}}
	tenant.Spec.ClassisServer = &neteye.NetEyeClassisServerSpec{
		AdminUsersSecretName: "admin",
		LogLevel:             "info",
		Network:              neteye.ClassisServerNetworkSpec{AdminIngressCIDRs: []string{"10.0.1.0/24"}},
		DBConnection: &neteye.ClassisServerDBConnectionSpec{
			UsernameSecret: &neteye.NetEyeSecretKeySelector{Name: "db", Key: "username"},
			PasswordSecret: &neteye.NetEyeSecretKeySelector{Name: "db", Key: "password"},
		},
	}
	return tenant
}

// externalSecrets are the Secrets a tenant on an external database provides:
// the admin users, the database credentials and the CA of the database.
func externalSecrets() []client.Object { return classisServerSecrets("admin", "db", "db-ca") }

func classisServerSecrets(names ...string) []client.Object {
	objects := make([]client.Object, 0, len(names))
	for _, name := range names {
		objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: name}})
	}
	return objects
}

func envNamed(container corev1.Container, name string) *corev1.EnvVar {
	for i := range container.Env {
		if container.Env[i].Name == name {
			return &container.Env[i]
		}
	}
	return nil
}

func volumeNamed(pod corev1.PodSpec, name string) *corev1.Volume {
	for i := range pod.Volumes {
		if pod.Volumes[i].Name == name {
			return &pod.Volumes[i]
		}
	}
	return nil
}

func TestClassisServerDeploymentIsHardenedAndKeepsNothing(t *testing.T) {
	d := classisServerDeployment(classisServerTenant(), "image", "packages", "sum", "secrets")
	if d.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType || *d.Spec.Replicas != 1 {
		t.Errorf("strategy = %v replicas = %d, want Recreate with one replica", d.Spec.Strategy.Type, *d.Spec.Replicas)
	}
	pod := d.Spec.Template.Spec
	if *pod.SecurityContext.RunAsUser != 65532 || !*pod.SecurityContext.RunAsNonRoot || *pod.SecurityContext.FSGroup != 65532 {
		t.Errorf("pod security context = %#v", pod.SecurityContext)
	}
	container := pod.Containers[0]
	if !*container.SecurityContext.ReadOnlyRootFilesystem || *container.SecurityContext.AllowPrivilegeEscalation {
		t.Errorf("container security context = %#v", container.SecurityContext)
	}
	for probe, path := range map[*corev1.Probe]string{container.LivenessProbe: "/livez", container.ReadinessProbe: "/readyz", container.StartupProbe: "/readyz"} {
		if probe.HTTPGet == nil || probe.HTTPGet.Path != path || probe.HTTPGet.Scheme != corev1.URISchemeHTTP || probe.HTTPGet.Port.StrVal != "admin" {
			t.Errorf("probe = %v, want HTTP %s on the admin port", probe.HTTPGet, path)
		}
	}
	for _, volume := range pod.Volumes {
		if volume.PersistentVolumeClaim != nil {
			t.Errorf("volume %q is a PVC, the server must keep nothing on disk", volume.Name)
		}
		if volume.Secret != nil && *volume.Secret.DefaultMode != 0o440 {
			t.Errorf("secret volume %q mode = %o, want 440", volume.Name, *volume.Secret.DefaultMode)
		}
	}
	// The data directory is a subdirectory of an emptyDir, which the server
	// creates owner-only: the root filesystem is read-only.
	if data := volumeNamed(pod, "data"); data == nil || data.EmptyDir == nil {
		t.Errorf("data volume = %#v, want an emptyDir", data)
	}
	mounted := false
	for _, mount := range container.VolumeMounts {
		mounted = mounted || (mount.Name == "data" && mount.MountPath == "/var/lib/classis" && !mount.ReadOnly)
	}
	if !mounted {
		t.Errorf("mounts = %v, want the data volume writable at /var/lib/classis", container.VolumeMounts)
	}
	// The operator socket lives at its default path, in an emptyDir too.
	if run := volumeNamed(pod, "run"); run == nil || run.EmptyDir == nil {
		t.Errorf("run volume = %#v, want an emptyDir", run)
	}
	socket := false
	for _, mount := range container.VolumeMounts {
		socket = socket || (mount.Name == "run" && mount.MountPath == "/run/classis" && !mount.ReadOnly)
	}
	if !socket {
		t.Errorf("mounts = %v, want the run volume writable at /run/classis", container.VolumeMounts)
	}
	if dataDir := envNamed(container, "CLASSIS_SERVER__DATA_DIR"); dataDir == nil || dataDir.Value != "/var/lib/classis/data" {
		t.Errorf("CLASSIS_SERVER__DATA_DIR = %v, want /var/lib/classis/data", dataDir)
	}
}

// The Server reads its environment under CLASSIS_SERVER__ since the product
// was renamed; the old FLEET_SERVER__ prefix is ignored by it.
func TestClassisServerDeploymentUsesTheClassisNames(t *testing.T) {
	d := classisServerDeployment(classisServerTenant(), "image", "packages", "sum", "secrets")
	container := d.Spec.Template.Spec.Containers[0]
	for _, env := range container.Env {
		if strings.HasPrefix(env.Name, "FLEET_SERVER") {
			t.Errorf("environment variable %q uses the old prefix", env.Name)
		}
	}
	for _, name := range []string{"CLASSIS_SERVER__DATA_DIR", "CLASSIS_SERVER__DATABASE__POSTGRES__USER"} {
		if envNamed(container, name) == nil {
			t.Errorf("no %s in %v", name, container.Env)
		}
	}
	if len(container.Args) != 2 || container.Args[0] != "--config" || container.Args[1] != "/etc/classis/config/server.toml" {
		t.Errorf("args = %v, want --config on the mounted server.toml", container.Args)
	}
	for _, name := range []string{string(classisServerComponentID), classisServerConfigVersionAnnotation, classisServerSecretsVersionsAnnotation} {
		if strings.Contains(name, "fleet") {
			t.Errorf("%q still carries the old product name", name)
		}
	}
}

// The server connects to the PostgreSQL of the spec and keeps the artifacts of
// the packages in its data directory: the file has no [blobs] section.
func TestClassisServerConfigUsesTheDatabaseOfTheTenant(t *testing.T) {
	config := mustClassisServerConfig(t, classisServerTenant())
	for _, want := range []string{
		`host = "db.example.com"`, "port = 5432", `dbname = "classis"`, `tls = true`, `ca_file = "/etc/classis/db-ca/ca.crt"`,
		`store = "postgres"`, `listen = "0.0.0.0:4321"`, "[log]\nformat = \"json\"",
	} {
		if !strings.Contains(config, want) {
			t.Errorf("config lacks %q:\n%s", want, config)
		}
	}
	// The user comes from the credentials Secret, not from the file.
	if strings.Contains(config, "user =") {
		t.Errorf("config names the database user:\n%s", config)
	}
	for _, unwanted := range []string{"blobs", "s3"} {
		if strings.Contains(config, unwanted) {
			t.Errorf("config names %q:\n%s", unwanted, config)
		}
	}

	other := classisServerTenant()
	other.Spec.Database.External.Port = 5433
	other.Spec.ClassisServer.DBConnection.DBName = "classis_prod"
	config = mustClassisServerConfig(t, other)
	for _, want := range []string{`host = "db.example.com"`, "port = 5433", `dbname = "classis_prod"`} {
		if !strings.Contains(config, want) {
			t.Errorf("config lacks %q:\n%s", want, config)
		}
	}
}

// base_path is written when the spec sets it and omitted when it is empty, so
// that a tenant without it keeps the file it had; changing it changes the file,
// and with it the configuration version that rolls the Deployment.
func TestClassisServerConfigRendersTheBasePathOnlyWhenSet(t *testing.T) {
	tenant := classisServerTenant()
	without := mustClassisServerConfig(t, tenant)
	if strings.Contains(without, "base_path") {
		t.Errorf("config names base_path while the spec leaves it empty:\n%s", without)
	}
	tenant.Spec.ClassisServer.BasePath = "/classis"
	with := mustClassisServerConfig(t, tenant)
	if !strings.Contains(with, `base_path = "/classis"`) {
		t.Errorf("config lacks base_path:\n%s", with)
	}
	if with == without {
		t.Error("a change of the base path leaves the configuration, and its version, unchanged")
	}
}

// mustClassisServerConfig renders the configuration of the server, refusing
// the revoked signers, and fails the test when it cannot.
func mustClassisServerConfig(t *testing.T, tenant *neteye.NetEyeTenant, revokedSigners ...string) string {
	t.Helper()
	config, err := classisServerConfig(tenant, revokedSigners)
	if err != nil {
		t.Fatalf("render the configuration: %v", err)
	}
	return config
}

// signerFingerprint is the SHA-256 fingerprint of a test Package Signer: 64
// times the hex digit.
func signerFingerprint(digit string) string { return strings.Repeat(digit, 64) }

// The rendered file is valid TOML and decodes to the settings it was built
// from, with no key the settings do not know.
func TestClassisServerConfigDecodesToItsSettings(t *testing.T) {
	for name, test := range map[string]struct {
		tenant  *neteye.NetEyeTenant
		signers []string
	}{
		"no revoked signer": {tenant: classisServerTenant()},
		"revoked signers":   {tenant: classisServerTenant(), signers: []string{signerFingerprint("a"), signerFingerprint("b")}},
	} {
		config := mustClassisServerConfig(t, test.tenant, test.signers...)
		var decoded classisServerFile
		metadata, err := toml.Decode(config, &decoded)
		if err != nil {
			t.Fatalf("%s: the configuration is not valid TOML: %v\n%s", name, err, config)
		}
		if undecoded := metadata.Undecoded(); len(undecoded) > 0 {
			t.Errorf("%s: the configuration holds unknown keys %v", name, undecoded)
		}
		if want := classisServerFileOf(test.tenant, test.signers); !reflect.DeepEqual(decoded, want) {
			t.Errorf("%s: the configuration decodes to %+v, want %+v", name, decoded, want)
		}
	}
}

// The configuration lists the revoked Package Signers in [packages], and has no
// list while none is revoked.
func TestClassisServerConfigListsTheRevokedPackageSigners(t *testing.T) {
	tenant := classisServerTenant()
	for _, signers := range [][]string{nil, {}} {
		if config := mustClassisServerConfig(t, tenant, signers...); strings.Contains(config, "revoked_signers") {
			t.Errorf("with no revoked signer the configuration lists signers:\n%s", config)
		}
	}

	config := mustClassisServerConfig(t, tenant, signerFingerprint("a"), signerFingerprint("b"))
	want := "revoked_signers = [\"" + signerFingerprint("a") + "\", \"" + signerFingerprint("b") + "\"]\n"
	if !strings.Contains(config, want) {
		t.Errorf("the configuration lacks %q:\n%s", want, config)
	}
}

// The server reads its Packages from the directory that the init container
// fills, and has no [blobs] section: with a repository it keeps no artifact of
// its own, and the two sections together stop it at start.
func TestClassisServerConfigReadsThePackagesFromTheRepository(t *testing.T) {
	config := mustClassisServerConfig(t, classisServerTenant())
	if want := "[packages.repository]\npath = \"/srv/classis/repository\"\n"; !strings.Contains(config, want) {
		t.Errorf("the configuration lacks %q:\n%s", want, config)
	}
	if strings.Contains(config, "blobs") {
		t.Errorf("the configuration has a [blobs] section:\n%s", config)
	}
}

// An init container copies the repository of the Packages image into an
// emptyDir, and the server mounts it read-only.
func TestClassisServerDeploymentCopiesThePackagesFromAnImage(t *testing.T) {
	pod := classisServerDeployment(classisServerTenant(), "server", "packages", "sum", "secrets").Spec.Template.Spec
	if len(pod.InitContainers) != 1 {
		t.Fatalf("init containers = %d, want 1", len(pod.InitContainers))
	}
	init := pod.InitContainers[0]
	if init.Name != "packages" || init.Image != "packages" || len(init.Command) != 3 || !reflect.DeepEqual(init.Command[:2], []string{"sh", "-c"}) {
		t.Fatalf("init container = %s %s %v", init.Name, init.Image, init.Command)
	}
	// make test-classis-server-image runs the script in the image, twice.
	if script := init.Command[2]; !strings.Contains(script, "cd /srv/classis/repository\n") || !strings.HasSuffix(script, "cp -R /repository/. .\n") {
		t.Errorf("init container script:\n%s", script)
	}
	if init.SecurityContext == nil || !*init.SecurityContext.ReadOnlyRootFilesystem || *init.SecurityContext.AllowPrivilegeEscalation || *pod.SecurityContext.RunAsUser != classisServerUID || !*pod.SecurityContext.RunAsNonRoot {
		t.Errorf("init container is not restricted and non-root: %#v", init.SecurityContext)
	}
	repository := volumeNamed(pod, "repository")
	if repository == nil || repository.EmptyDir == nil || repository.EmptyDir.SizeLimit == nil || repository.EmptyDir.SizeLimit.String() != "256Mi" {
		t.Fatalf("repository volume = %#v, want an emptyDir of 256Mi", repository)
	}
	mounts := func(container corev1.Container) []corev1.VolumeMount {
		var found []corev1.VolumeMount
		for _, mount := range container.VolumeMounts {
			if mount.Name == "repository" {
				found = append(found, mount)
			}
		}
		return found
	}
	if got := mounts(init); !reflect.DeepEqual(got, []corev1.VolumeMount{{Name: "repository", MountPath: "/srv/classis/repository"}}) {
		t.Errorf("init mounts = %v, want the repository writable", got)
	}
	if got := mounts(pod.Containers[0]); !reflect.DeepEqual(got, []corev1.VolumeMount{{Name: "repository", MountPath: "/srv/classis/repository", ReadOnly: true}}) {
		t.Errorf("server mounts = %v, want the repository read-only", got)
	}
}

// A value of the spec with quotes, newlines, table headers or control
// characters stays one string value: it cannot break the file or add keys and
// tables to it.
func TestClassisServerConfigEscapesTheValuesOfTheSpec(t *testing.T) {
	hostile := "x\"\n[agents]\nauth = \"none\"\n\x01\x7f\\"
	tenant := classisServerTenant()
	tenant.Spec.Database.External.Host = hostile
	tenant.Spec.ClassisServer.DBConnection.DBName = hostile
	config := mustClassisServerConfig(t, tenant)
	var tables map[string]any
	if _, err := toml.Decode(config, &tables); err != nil {
		t.Fatalf("the configuration is not valid TOML: %v\n%s", err, config)
	}
	if _, ok := tables["agents"]; ok {
		t.Errorf("a value of the spec added an [agents] table:\n%s", config)
	}
	var decoded classisServerFile
	if _, err := toml.Decode(config, &decoded); err != nil {
		t.Fatalf("decode the configuration: %v", err)
	}
	postgres := decoded.Database.Postgres
	for field, got := range map[string]string{"host": postgres.Host, "dbname": postgres.DBName} {
		if got != hostile {
			t.Errorf("%s decodes to %q, want %q", field, got, hostile)
		}
	}
}

// The credentials of the server are the Secret keys of dbConnection. Each
// volume projects one key, so the pod sees nothing else of the Secret.
func TestClassisServerTakesItsDatabaseCredentialsFromDBConnection(t *testing.T) {
	tenant := classisServerTenant()
	tenant.Spec.ClassisServer.DBConnection.PasswordSecret = &neteye.NetEyeSecretKeySelector{Name: "db-password", Key: "pw"}
	pod := classisServerDeployment(tenant, "image", "packages", "sum", "secrets").Spec.Template.Spec
	user := envNamed(pod.Containers[0], "CLASSIS_SERVER__DATABASE__POSTGRES__USER")
	if user == nil || user.ValueFrom.SecretKeyRef.Name != "db" || user.ValueFrom.SecretKeyRef.Key != "username" {
		t.Errorf("user = %#v, want db/username", user)
	}
	password := volumeNamed(pod, "db-password")
	if password == nil || password.Secret.SecretName != "db-password" || !reflect.DeepEqual(password.Secret.Items, []corev1.KeyToPath{{Key: "pw", Path: "password"}}) {
		t.Errorf("password volume = %#v, want the pw key of db-password alone", password)
	}
	ca := volumeNamed(pod, "db-ca")
	if ca == nil || ca.Secret.SecretName != "db-ca" || !reflect.DeepEqual(ca.Secret.Items, []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}) {
		t.Errorf("db-ca volume = %#v, want the ca.crt key of db-ca alone", ca)
	}
}

// The image of the server is the one of the tenant version, not of the NetEye
// resource, and the RELATED_IMAGE_CLASSIS_SERVER variable of that line
// overrides it. The NetEye resource is at the previous version, which has no
// image of the server, so an image taken from it would be empty.
func TestClassisServerImageFollowsTheTenantVersion(t *testing.T) {
	for _, override := range []string{"", "registry.example/classis-server:dev"} {
		t.Setenv(neteye.RelatedImageEnv(neteye.RelatedImageClassisServerEnv, neteye.CurrentNetEyeVersion), override)
		tenant := classisServerTenant()
		netEye := netEyeResource()
		netEye.Spec.Version = neteye.PreviousNetEyeVersion
		objects := append([]client.Object{plainNamespace(testTenant), tenant, netEye}, externalSecrets()...)
		r, c := newTenantReconciler(t, objects...)
		reconcileTenant(t, r)
		deployment := &appsv1.Deployment{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: classisServerName}, deployment); err != nil {
			t.Fatalf("Deployment: %v", err)
		}
		want := override
		if want == "" {
			want = currentImages(t).ClassisServerImage
		}
		if got := deployment.Spec.Template.Spec.Containers[0].Image; got != want {
			t.Errorf("image = %q, want %q", got, want)
		}
		if got, want := deployment.Spec.Template.Spec.InitContainers[0].Image, currentImages(t).ClassisPackagesImage; got != want {
			t.Errorf("packages image = %q, want %q", got, want)
		}
	}
}

// The Package Signers that the NetEye resource revokes reach the configuration
// of the server, and a change of the list restarts the server: the pod
// template follows the version of the ConfigMap. A list in another order is
// the same list and restarts nothing.
func TestClassisServerRefusesThePackageSignersTheNetEyeResourceRevokes(t *testing.T) {
	ctx := context.Background()
	netEye := netEyeResource()
	tenant := classisServerTenant()
	r, c := newTenantReconciler(t, append([]client.Object{plainNamespace(testTenant), tenant, netEye}, externalSecrets()...)...)
	observe := func() (config, version string) {
		t.Helper()
		reconcileTenant(t, r)
		configMap := &corev1.ConfigMap{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: testTenant, Name: classisServerName}, configMap); err != nil {
			t.Fatalf("ConfigMap: %v", err)
		}
		deployment := &appsv1.Deployment{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: testTenant, Name: classisServerName}, deployment); err != nil {
			t.Fatalf("Deployment: %v", err)
		}
		return configMap.Data[classisServerConfigFile], deployment.Spec.Template.Annotations[classisServerConfigVersionAnnotation]
	}
	revoke := func(signers ...string) {
		t.Helper()
		if err := c.Get(ctx, client.ObjectKeyFromObject(netEye), netEye); err != nil {
			t.Fatalf("NetEye: %v", err)
		}
		netEye.Spec.ClassisServer = &neteye.NetEyeClassisServersSpec{RevokedPackageSigners: signers}
		if err := c.Update(ctx, netEye); err != nil {
			t.Fatalf("update the NetEye resource: %v", err)
		}
	}

	config, unrevoked := observe()
	if strings.Contains(config, "revoked_signers") {
		t.Fatalf("no signer is revoked, yet the configuration lists signers:\n%s", config)
	}

	revoke(signerFingerprint("b"), signerFingerprint("a"))
	config, revoked := observe()
	if want := "revoked_signers = [\"" + signerFingerprint("a") + "\", \"" + signerFingerprint("b") + "\"]"; !strings.Contains(config, want) {
		t.Errorf("the configuration lacks %q:\n%s", want, config)
	}
	if revoked == unrevoked {
		t.Errorf("revoking a signer left the pod template at configuration version %q: the server keeps its old list", revoked)
	}

	revoke(signerFingerprint("a"), signerFingerprint("b"))
	if _, reordered := observe(); reordered != revoked {
		t.Errorf("reordering the list moved the configuration version from %q to %q: the server restarts for nothing", revoked, reordered)
	}

	revoke()
	config, cleared := observe()
	if strings.Contains(config, "revoked_signers") {
		t.Errorf("the list is empty again, yet the configuration lists signers:\n%s", config)
	}
	if cleared == revoked {
		t.Errorf("clearing the list left the pod template at configuration version %q", cleared)
	}
}

// The server refuses every signer that a NetEye resource revokes, once each and
// in a stable order.
func TestRevokedPackageSignersAreTheUnionOfTheNetEyeResources(t *testing.T) {
	first := netEyeResource()
	first.Spec.ClassisServer = &neteye.NetEyeClassisServersSpec{RevokedPackageSigners: []string{signerFingerprint("c"), signerFingerprint("a")}}
	second := netEyeResource()
	second.ObjectMeta = metav1.ObjectMeta{Namespace: "elsewhere", Name: "neteye"}
	second.Spec.ClassisServer = &neteye.NetEyeClassisServersSpec{RevokedPackageSigners: []string{signerFingerprint("b"), signerFingerprint("a")}}
	r, _ := newTenantReconciler(t, first, second)
	signers, err := r.revokedPackageSigners(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{signerFingerprint("a"), signerFingerprint("b"), signerFingerprint("c")}; !reflect.DeepEqual(signers, want) {
		t.Errorf("revoked signers = %v, want %v", signers, want)
	}

	r, _ = newTenantReconciler(t, netEyeResource())
	if signers, err := r.revokedPackageSigners(context.Background()); err != nil || len(signers) != 0 {
		t.Errorf("a NetEye resource without a list revokes %v (%v), want none", signers, err)
	}
}

// The image follows the version of the tenant, so the server does not wait for
// a NetEye resource: without one, no Package Signer is revoked.
func TestClassisServerDoesNotWaitForTheNetEyeResource(t *testing.T) {
	t.Setenv(neteye.RelatedImageEnv(neteye.RelatedImageClassisServerEnv, neteye.CurrentNetEyeVersion), "")
	tenant := classisServerTenant()
	objects := append([]client.Object{plainNamespace(testTenant), tenant}, externalSecrets()...)
	r, c := newTenantReconciler(t, objects...)
	reconcileTenant(t, r)
	deployment := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: classisServerName}, deployment); err != nil {
		t.Fatalf("Deployment: %v", err)
	}
	if got, want := deployment.Spec.Template.Spec.Containers[0].Image, currentImages(t).ClassisServerImage; got != want {
		t.Errorf("image = %q, want %q", got, want)
	}
	if got, want := deployment.Spec.Template.Spec.InitContainers[0].Image, currentImages(t).ClassisPackagesImage; got != want {
		t.Errorf("packages image = %q, want %q", got, want)
	}
}

// On an External database the server is deployed at once: nothing in the
// cluster has to become ready first.
func TestClassisServerOnAnExternalDatabaseIsDeployedAtOnce(t *testing.T) {
	tenant := classisServerTenant()
	objects := append([]client.Object{plainNamespace(testTenant), tenant, netEyeResource()}, externalSecrets()...)
	r, c := newTenantReconciler(t, objects...)
	reconcileTenant(t, r)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: classisServerName}, &appsv1.Deployment{}); err != nil {
		t.Errorf("Deployment: %v", err)
	}
}

func TestClassisServerWaitsForItsSecrets(t *testing.T) {
	r, c := newTenantReconciler(t, plainNamespace(testTenant), classisServerTenant(), netEyeResource())
	reconcileTenant(t, r)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: classisServerName}, &appsv1.Deployment{}); err == nil {
		t.Error("the Deployment exists without its Secrets")
	}
	state, message := tenantComponentState(t, c, classisServerComponentID)
	if state != "waiting" || !strings.Contains(message, "waiting for Secrets: ") {
		t.Errorf("server is %q: %q, want waiting for its Secrets", state, message)
	}
	for _, name := range []string{"admin", "db", "db-ca"} {
		if !strings.Contains(message, name) {
			t.Errorf("message %q does not name the Secret %q", message, name)
		}
	}
}

// On a database of type Internal the operator runs no server: the tenant
// gets no Deployment, Service, ConfigMap or Secret of the server, and the
// component is ready with the reason that says why.
func TestClassisServerOnInternalDatabaseDeploysNothing(t *testing.T) {
	for name, database := range map[string]*neteye.TenantDatabaseSpec{
		"database unset": nil,
		"type unset":     {},
		"type Internal":  {Type: neteye.TenantDatabaseInternal},
	} {
		t.Run(name, func(t *testing.T) {
			tenant := tenantResource()
			tenant.Spec.Database = database
			r, c := newTenantReconciler(t, plainNamespace(testTenant), tenant, netEyeResource())
			reconcileTenant(t, r)
			ctx := context.Background()
			key := types.NamespacedName{Namespace: testTenant, Name: classisServerName}
			for kind, object := range map[string]client.Object{"Deployment": &appsv1.Deployment{}, "Service": &corev1.Service{}, "ConfigMap": &corev1.ConfigMap{}} {
				if err := c.Get(ctx, key, object); err == nil {
					t.Errorf("the %s of the server exists on a database of type Internal", kind)
				}
			}
			for _, secret := range []string{classisServerAdminSecretName, classisServerAdminUsersSecretName} {
				if err := c.Get(ctx, types.NamespacedName{Namespace: testTenant, Name: secret}, &corev1.Secret{}); err == nil {
					t.Errorf("the Secret %s exists on a database of type Internal", secret)
				}
			}
			result, err := r.reconcileClassisServer(ctx, getTenant(t, c, testTenant, testTenant))
			if err != nil || result.State != componentStateReady || result.Reason != classisServerDatabaseNotDeployedReason {
				t.Errorf("server = %+v, %v; want ready with reason %s", result, err, classisServerDatabaseNotDeployedReason)
			}
		})
	}
}

// Every tenant has the node of the server, so that the server needs no new
// node when it runs on a database of type Internal too. On a database of type
// External it waits for the namespace alone: the database is External, so
// nothing else in the cluster has to become ready first. On a database of type
// Internal it waits for nothing, because it applies nothing.
func TestClassisServerNodeDependsOnTheDatabaseType(t *testing.T) {
	r := &NetEyeTenantReconciler{}
	internal := tenantResource()
	for name, tc := range map[string]struct {
		tenant *neteye.NetEyeTenant
		want   []componentID
	}{
		"External": {classisServerTenant(), []componentID{tenantNamespaceComponentID}},
		"Internal": {internal, nil},
	} {
		nodes, operations := r.classisServerComponents(context.Background(), tc.tenant)
		if len(nodes) != 1 || nodes[0].ID != classisServerComponentID || !reflect.DeepEqual(nodes[0].Dependencies, tc.want) {
			t.Errorf("%s: server nodes = %+v, want one node depending on %v", name, nodes, tc.want)
		}
		if _, ok := operations[classisServerComponentID]; !ok {
			t.Errorf("%s: no operation for the server", name)
		}
	}
}

// A tenant on an External database that bypassed the webhook without
// spec.classisServer is not served: the server reports the rule it breaks.
func TestClassisServerRefusesAnExternalTenantWithoutSettings(t *testing.T) {
	tenant := classisServerTenant()
	tenant.Spec.ClassisServer = nil
	objects := append([]client.Object{plainNamespace(testTenant), tenant, netEyeResource()}, externalSecrets()...)
	r, c := newTenantReconciler(t, objects...)
	reconcileTenantRequestAllowingError(t, r)
	if state, message := tenantComponentState(t, c, classisServerComponentID); state != "failed" || !strings.Contains(message, "spec.classisServer") {
		t.Errorf("server is %q: %q, want failed naming spec.classisServer", state, message)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: classisServerName}, &appsv1.Deployment{}); err == nil {
		t.Error("the Deployment exists without the settings of the server")
	}
}

// The server speaks plain HTTP behind a proxy and authenticates no agent: no
// Certificate is requested, and the Deployment is created
// once its Secrets exist, with no Secret for any key of the agents.
func TestClassisServerNeedsNoCertificateAndNoAgentKey(t *testing.T) {
	tenant := classisServerTenant()
	objects := append([]client.Object{plainNamespace(testTenant), tenant, netEyeResource()}, externalSecrets()...)
	r, c := newTenantReconciler(t, objects...)
	reconcileTenant(t, r)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: classisServerName}, &appsv1.Deployment{}); err != nil {
		t.Errorf("the Deployment does not exist although its Secrets do: %v", err)
	}
	certificates := &unstructured.UnstructuredList{}
	certificates.SetGroupVersionKind(schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "CertificateList"})
	if err := c.List(context.Background(), certificates, client.InNamespace(testTenant)); err == nil && len(certificates.Items) != 0 {
		t.Errorf("the server asked for %d Certificate(s), it holds no certificate", len(certificates.Items))
	}
}

// The configuration has no TLS section and no [agents] section: the Server refuses
// both, and it admits the agents without checking them.
func TestClassisServerConfigHasNoTLSAndNoAgentsSection(t *testing.T) {
	config := mustClassisServerConfig(t, classisServerTenant())
	for _, removed := range []string{"[tls]", "[rest.tls]", "[client_ca]", "[enrolment]", "[agents", "jwt", "client_ca_file", "tls.crt"} {
		if strings.Contains(config, removed) {
			t.Errorf("config holds %q, the server refuses it or it is gone:\n%s", removed, config)
		}
	}
	for _, want := range []string{"[rest]\nlisten = \"0.0.0.0:4321\"", "basic_users_file"} {
		if !strings.Contains(config, want) {
			t.Errorf("config lacks %q:\n%s", want, config)
		}
	}
}

// The probes ask over plain HTTP, and the startup probe outlasts the 180 s the
// server retries PostgreSQL at startup.
func TestClassisServerStartupProbeOutlastsTheServerRetries(t *testing.T) {
	probe := classisServerDeployment(classisServerTenant(), "image", "packages", "sum", "secrets").Spec.Template.Spec.Containers[0].StartupProbe
	if total := probe.PeriodSeconds * probe.FailureThreshold; total < 200 {
		t.Errorf("startup probe allows %d s, want at least 200", total)
	}
	if probe.HTTPGet == nil || probe.HTTPGet.Scheme != corev1.URISchemeHTTP || probe.HTTPGet.Path != "/readyz" {
		t.Errorf("startup probe = %#v, want HTTP /readyz", probe.HTTPGet)
	}
}

// No volume belongs to the agents, none is left over from the TLS days, and
// none from the object store: the CA bundle of the tenant is not mounted, since
// the server verifies the database with its own CA.
func TestClassisServerMountsNoAgentKeyNorTLSNorObjectStore(t *testing.T) {
	tenant := classisServerTenant()
	tenant.Spec.CABundle = &neteye.NetEyeConfigMapKeySelector{Name: "tenant-ca-bundle", Key: "ca.pem"}
	pod := classisServerDeployment(tenant, "image", "packages", "sum", "secrets").Spec.Template.Spec
	for _, volume := range pod.Volumes {
		switch volume.Name {
		case "agent-token-key", "tls", "client-ca", "s3-ca", "s3-credentials", "ca-bundle":
			t.Errorf("volume %q should not exist", volume.Name)
		}
	}
}

// A component that waits for another, here the Deployment, is looked at again as soon
// as NetEyeReconciler looks at its own waiting components, not after the interval of a failure.
func TestClassisServerWaitingComponentsAreRequeuedQuickly(t *testing.T) {
	tenant := classisServerTenant()
	objects := append([]client.Object{plainNamespace(testTenant), tenant, netEyeResource()}, externalSecrets()...)
	r, _ := newTenantReconciler(t, objects...)
	result, err := r.Reconcile(context.Background(), requestFor(&neteye.NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: testTenant}}))
	if err != nil {
		t.Fatalf("reconcile tenant: %v", err)
	}
	if result.RequeueAfter != DefaultWaitForProgressingRequeueAfter {
		t.Errorf("requeueAfter = %s, want %s", result.RequeueAfter, DefaultWaitForProgressingRequeueAfter)
	}
	if DefaultWaitForProgressingRequeueAfter >= DefaultFailureRequeueAfter {
		t.Errorf("a waiting component is looked at again after %s, not sooner than a failure (%s)", DefaultWaitForProgressingRequeueAfter, DefaultFailureRequeueAfter)
	}
}

// peerless counts the rules of a policy direction that name no peer, with the
// ports they open.
func peerless(rules []any, peerKey string) []any {
	var found []any
	for _, rule := range rules {
		rule := rule.(map[string]any)
		if _, named := rule[peerKey]; !named {
			found = append(found, rule["ports"])
		}
	}
	return found
}

func TestClassisServerNetworkPoliciesAreWidenedWherePeersCannotBeNamed(t *testing.T) {
	// The External database: its port alone is open to any destination.
	external := classisServerTenant()
	external.Spec.Database.External.Port = 5433
	server := classisServerNetworkPolicySpec(external)
	if got := peerless(server["egress"].([]any), "to"); !reflect.DeepEqual(got, []any{resources.NetworkPolicyPorts("TCP", 5433)}) {
		t.Errorf("egress to any destination = %v, want 5433 alone", got)
	}
	// 4320 is open to any source, and 4321 only to adminIngressCIDRs.
	ingress := server["ingress"].([]any)
	if got := peerless(ingress, "from"); len(got) != 1 {
		t.Fatalf("expected the agent plane alone without a peer, got %v", got)
	}
	if len(ingress) != 2 {
		t.Fatalf("expected the agent plane and the operator plane, got %v", ingress)
	}
	// Without adminIngressCIDRs the operator plane is closed.
	external.Spec.ClassisServer.Network.AdminIngressCIDRs = nil
	if got := classisServerNetworkPolicySpec(external)["ingress"].([]any); !reflect.DeepEqual(got, []any{anyPeerPorts(resources.NetworkPolicyPorts("TCP", classisServerAgentPort))}) {
		t.Fatalf("ingress without adminIngressCIDRs = %v, want the agent plane alone", got)
	}

}

// reconcileTenantRequestAllowingError reconciles the test tenant once and
// ignores the error a degraded component returns: the test reads the status.
func reconcileTenantRequestAllowingError(t *testing.T, r *NetEyeTenantReconciler) {
	t.Helper()
	_, _ = r.Reconcile(context.Background(), requestFor(&neteye.NetEyeTenant{ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: testTenant}}))
}

// tenantComponentState is what the status of the tenant says about one
// component. The tenant has no status for each component: its message names
// the components that failed or, when none failed, the ones that wait, each
// with its message, after what the tenant is installing or upgrading. state is "failed", "waiting", or "" when the message does
// not name the component.
func tenantComponentState(t *testing.T, c client.Client, id componentID) (state, message string) {
	t.Helper()
	status := getTenant(t, c, testTenant, testTenant).Status.Message
	for prefix, name := range map[string]string{"Failed components: ": "failed", "Waiting for components: ": "waiting"} {
		_, components, ok := strings.Cut(status, prefix)
		if !ok {
			continue
		}
		starts := tenantComponentEntry.FindAllStringSubmatchIndex(components, -1)
		for i, start := range starts {
			if components[start[2]:start[3]] != string(id) {
				continue
			}
			end := len(components)
			if i+1 < len(starts) {
				end = starts[i+1][0]
			}
			return name, components[start[1]:end]
		}
	}
	return "", ""
}

// tenantComponentEntry finds where each component starts in the status
// message of the tenant: at the beginning or after "; ", its ID and ": ".
var tenantComponentEntry = regexp.MustCompile(`(?:^|; )([a-z0-9-]+): `)
