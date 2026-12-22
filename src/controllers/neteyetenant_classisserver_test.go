// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"context"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
	"github.com/neteye-platform/neteye-operator/internal/resources"
	"github.com/neteye-platform/neteye-operator/internal/tenantgateway"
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

// classisServerSecrets are Secrets that each hold every key that the server
// reads from one of them: the users file, the credentials and the CA of the
// database.
func classisServerSecrets(names ...string) []client.Object {
	objects := make([]client.Object, 0, len(names))
	for _, name := range names {
		objects = append(objects, secretWithData(name, map[string]string{"basic-users": "admin = \"a\"\n", "username": "classis", "password": "p", "ca.crt": "ca"}))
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

// base_path is always written, /classis when the spec leaves it empty, because
// the proxy forwards the path as it is; another path changes the file, and with
// it the configuration version that rolls the Deployment.
func TestClassisServerConfigRendersTheBasePathWithItsDefault(t *testing.T) {
	tenant := classisServerTenant()
	byDefault := mustClassisServerConfig(t, tenant)
	if !strings.Contains(byDefault, `base_path = "/classis"`) {
		t.Errorf("config lacks the default base_path:\n%s", byDefault)
	}
	tenant.Spec.ClassisServer.BasePath = "/fleet"
	other := mustClassisServerConfig(t, tenant)
	if !strings.Contains(other, `base_path = "/fleet"`) {
		t.Errorf("config lacks base_path:\n%s", other)
	}
	if other == byDefault {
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

// A Secret that exists without a key that the pod reads is not enough: the
// pod would fail at its start, so the server waits and names the Secret and the
// key, without their values.
func TestClassisServerWaitsForTheKeysOfItsSecrets(t *testing.T) {
	objects := []client.Object{plainNamespace(testTenant), classisServerTenant(), netEyeResource(),
		secretWithData("admin", map[string]string{"other": "x"}),
		secretWithData("db", map[string]string{"password": "secret-value"}),
		secretWithData("db-ca", map[string]string{"ca.pem": "ca"})}
	r, c := newTenantReconciler(t, objects...)
	reconcileTenant(t, r)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: classisServerName}, &appsv1.Deployment{}); err == nil {
		t.Error("the Deployment exists although its Secrets miss keys")
	}
	state, message := tenantComponentState(t, c, classisServerComponentID)
	if state != "waiting" || !strings.Contains(message, "waiting for Secrets: admin/basic-users, db-ca/ca.crt, db/username") {
		t.Errorf("server is %q: %q, want waiting for the missing keys", state, message)
	}
	if strings.Contains(message, "secret-value") || strings.Contains(message, "db/password") {
		t.Errorf("message %q names a key that exists or a value", message)
	}
}

// A Secret deleted after the server runs leaves the Deployment as it is: the
// pass waits for the Secret, and no absent Secret reaches the pod template,
// which would replace a working pod with one that cannot start.
func TestClassisServerKeepsItsPodWhileASecretIsMissing(t *testing.T) {
	objects := append([]client.Object{plainNamespace(testTenant), classisServerTenant(), netEyeResource()}, externalSecrets()...)
	r, c := newTenantReconciler(t, objects...)
	reconcileTenant(t, r)
	before := secretsVersionsOf(t, c)

	if err := c.Delete(context.Background(), getSecret(t, c, "db")); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)
	if after := secretsVersionsOf(t, c); after != before || strings.Contains(after, "absent") {
		t.Errorf("the secrets versions went from %q to %q, want them kept while a Secret is missing", before, after)
	}
	if state, message := tenantComponentState(t, c, classisServerComponentID); state != "waiting" || !strings.Contains(message, "waiting for Secrets: db") {
		t.Errorf("server is %q: %q, want waiting for the Secret db", state, message)
	}
}

// On a database of type Internal the server waits for the database of the
// tenant, and then runs on it with the role that the operator made for it: the
// endpoint is the Service of the primary and the CA that CloudNativePG made,
// and the credentials are the Secret that the operator generated.
func TestClassisServerOnInternalDatabaseRunsOnTheOperatorDatabase(t *testing.T) {
	for name, database := range map[string]*neteye.TenantDatabaseSpec{
		"database unset": nil,
		"type unset":     {},
		"type Internal":  {Type: neteye.TenantDatabaseInternal},
	} {
		t.Run(name, func(t *testing.T) {
			tenant := tenantResource()
			tenant.Spec.Database = database
			r, c := newTenantReconcilerWithSlowDatabase(t, plainNamespace(testTenant), tenant, netEyeResource())
			reconcileTenant(t, r)
			ctx := context.Background()
			key := types.NamespacedName{Namespace: testTenant, Name: classisServerName}
			if err := c.Get(ctx, key, &appsv1.Deployment{}); err == nil {
				t.Fatal("the server runs before its database is ready")
			}
			if state, _ := tenantComponentState(t, c, tenantDatabaseComponentID); state != "waiting" {
				t.Fatalf("database is %q, want waiting for CloudNativePG", state)
			}
			makeInternalDatabaseReady(t, c)
			reconcileTenant(t, r)

			deployment := &appsv1.Deployment{}
			if err := c.Get(ctx, key, deployment); err != nil {
				t.Fatalf("the server does not run on the database of the operator: %v", err)
			}
			config := &corev1.ConfigMap{}
			if err := c.Get(ctx, key, config); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{`host = "neteye-database-rw.` + testTenant + `.svc"`, "port = 5432", `dbname = "classis"`} {
				if !strings.Contains(config.Data[classisServerConfigFile], want) {
					t.Errorf("configuration of the server lacks %q:\n%s", want, config.Data[classisServerConfigFile])
				}
			}
			container := deployment.Spec.Template.Spec.Containers[0]
			if env := envNamed(container, classisServerEnvPrefix+"DATABASE__POSTGRES__USER"); env == nil || env.ValueFrom.SecretKeyRef.Name != "classis-server-db" || env.ValueFrom.SecretKeyRef.Key != "username" {
				t.Errorf("database user = %+v, want the key username of the Secret classis-server-db", env)
			}
			for _, volume := range deployment.Spec.Template.Spec.Volumes {
				if volume.Name == "db-ca" && volume.Secret.SecretName != "neteye-database-ca" {
					t.Errorf("CA volume reads the Secret %q, want neteye-database-ca", volume.Secret.SecretName)
				}
				if volume.Name == "db-password" && volume.Secret.SecretName != "classis-server-db" {
					t.Errorf("password volume reads the Secret %q, want classis-server-db", volume.Secret.SecretName)
				}
			}
			for _, secret := range []string{classisServerAdminSecretName, classisServerAdminUsersSecretName} {
				if err := c.Get(ctx, types.NamespacedName{Namespace: testTenant, Name: secret}, &corev1.Secret{}); err != nil {
					t.Errorf("the Secret %s of the generated administrator is missing: %v", secret, err)
				}
			}
		})
	}
}

// The server comes after the namespace and the database of the tenant, on
// every type of database: an External database is ready at once. It runs after
// the Gateway, so its route moves in the pass that renames the Gateway.
func TestClassisServerNodeWaitsForTheDatabase(t *testing.T) {
	r := &NetEyeTenantReconciler{}
	for name, tenant := range map[string]*neteye.NetEyeTenant{"External": classisServerTenant(), "Internal": tenantResource()} {
		nodes, operations := r.classisServerComponents(context.Background(), tenant)
		want := []componentID{tenantNamespaceComponentID, tenantDatabaseComponentID}
		if len(nodes) != 1 || nodes[0].ID != classisServerComponentID || !reflect.DeepEqual(nodes[0].Dependencies, want) {
			t.Errorf("%s: server nodes = %+v, want one node depending on %v", name, nodes, want)
		}
		if len(nodes) == 1 && !reflect.DeepEqual(nodes[0].After, []componentID{tenantGatewayComponentID}) {
			t.Errorf("%s: server runs after %v, want after the Gateway of the tenant", name, nodes[0].After)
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
	r, _ := newTenantReconcilerWithSlowRollout(t, objects...)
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
	// DNS is open to any destination on 53 and 5353, as for the other
	// components, so that the resolver of every distribution answers.
	if got, want := peerless(server["egress"].([]any), "to"), []any{resources.DNSEgressRule()["ports"], resources.NetworkPolicyPorts("TCP", 5433)}; !reflect.DeepEqual(got, want) {
		t.Errorf("egress to any destination = %v, want DNS on 53 and 5353, and 5433", got)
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

// classisServerHostnameOfTestTenant is the hostname of the Agent plane of the
// test tenant on the Gateway of the tenant.
const classisServerHostnameOfTestTenant = "classis.tenant-2bh46bfv.neteyelocal"

// classisServerGatewayObjects are the tenant and what its Classis Server and its
// Gateway need: the Secrets of the server, the NetEye resource that manages the
// Gateways, the CA of the tenant and the address of the shared Gateway.
func classisServerGatewayObjects(tenant *neteye.NetEyeTenant) []client.Object {
	objects := append(readyRDPCA(testTenant), plainNamespace(testTenant), tenant, rdpNetEye())
	return append(objects, externalSecrets()...)
}

// classisServerResult runs the server component of the test tenant once more,
// as a reconciliation does, and returns its result.
func classisServerResult(t *testing.T, r *NetEyeTenantReconciler, c client.Client) componentResult {
	t.Helper()
	result, err := r.reconcileClassisServer(context.Background(), getTenant(t, c, testTenant, testTenant))
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// markClassisServerDeploymentReady writes the status of the Deployment of the
// server, with all its replicas ready and updated.
func markClassisServerDeploymentReady(t *testing.T, c client.Client) {
	t.Helper()
	deployment := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: classisServerName}, deployment); err != nil {
		t.Fatalf("Deployment: %v", err)
	}
	replicas := ptr.Deref(deployment.Spec.Replicas, 1)
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: replicas, ReadyReplicas: replicas, UpdatedReplicas: replicas}
	if err := c.Status().Update(context.Background(), deployment); err != nil {
		t.Fatal(err)
	}
}

// programClassisServerListener writes the status of the Gateway of the tenant,
// with the listener of the Agent plane programmed.
func programClassisServerListener(t *testing.T, c client.Client) {
	t.Helper()
	gateway := requireExists(context.Background(), t, c, gatewayGVK, testTenant, tenantgateway.GatewayName)
	gateway.Object["status"] = map[string]any{"listeners": []any{
		map[string]any{"name": "classis", "conditions": []any{map[string]any{"type": "Programmed", "status": "True"}}},
	}}
	if err := c.Update(context.Background(), gateway); err != nil {
		t.Fatal(err)
	}
}

// acceptClassisServerRoute writes the status of the route of the Agent plane, as
// the Gateway of the tenant does when it accepts the route on its listener.
func acceptClassisServerRoute(t *testing.T, c client.Client) {
	t.Helper()
	route := requireExists(context.Background(), t, c, httpRouteGVK, testTenant, classisServerName)
	route.Object["status"] = map[string]any{"parents": []any{map[string]any{
		"parentRef":  map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "namespace": testTenant, "name": tenantgateway.GatewayName, "sectionName": "classis"},
		"conditions": []any{map[string]any{"type": "Accepted", "status": "True"}, map[string]any{"type": "ResolvedRefs", "status": "True"}},
	}}}
	if err := c.Update(context.Background(), route); err != nil {
		t.Fatal(err)
	}
}

// The Gateway of the tenant has the listener of the Agent plane: the server
// runs on every type of database.
func TestClassisServerHasAListenerOnTheGatewayOfTheTenant(t *testing.T) {
	for name, tc := range map[string]struct {
		tenant *neteye.NetEyeTenant
		want   bool
	}{
		"External": {classisServerTenant(), true},
		"Internal": {tenantResource(), true},
	} {
		t.Run(name, func(t *testing.T) {
			r, c := newTenantReconcilerWithRDP(t, classisServerGatewayObjects(tc.tenant)...)
			reconcileTenant(t, r)

			gateway := requireExists(context.Background(), t, c, gatewayGVK, testTenant, tenantgateway.GatewayName)
			listeners, _, _ := unstructured.NestedSlice(gateway.Object, "spec", "listeners")
			var listener map[string]any
			for _, raw := range listeners {
				if candidate := raw.(map[string]any); candidate["name"] == "classis" {
					listener = candidate
				}
			}
			if got := listener != nil; got != tc.want {
				t.Fatalf("listener classis present = %t, want %t; listeners = %v", got, tc.want, listeners)
			}
			if tc.want && listener["hostname"] != classisServerHostnameOfTestTenant {
				t.Errorf("listener hostname = %v, want %s", listener["hostname"], classisServerHostnameOfTestTenant)
			}
		})
	}
}

// The route sends every request under the base path, /classis by default,
// without rewriting it, to the Agent plane.
func TestClassisServerRoutesItsBasePathToTheAgentPlane(t *testing.T) {
	for basePath, wantPath := range map[string]string{"": "/classis", "/fleet": "/fleet"} {
		t.Run("basePath="+basePath, func(t *testing.T) {
			tenant := classisServerTenant()
			tenant.Spec.ClassisServer.BasePath = basePath
			r, c := newTenantReconcilerWithRDP(t, classisServerGatewayObjects(tenant)...)
			reconcileTenant(t, r)

			route := requireExists(context.Background(), t, c, httpRouteGVK, testTenant, "classis-server")
			spec, _, _ := unstructured.NestedMap(route.Object, "spec")
			wantParents := []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "namespace": testTenant, "name": tenantgateway.GatewayName, "sectionName": "classis"}}
			if !reflect.DeepEqual(spec["parentRefs"], wantParents) {
				t.Errorf("parentRefs = %v, want the listener classis of the Gateway of the tenant", spec["parentRefs"])
			}
			if !reflect.DeepEqual(spec["hostnames"], []any{classisServerHostnameOfTestTenant}) {
				t.Errorf("hostnames = %v, want %s", spec["hostnames"], classisServerHostnameOfTestTenant)
			}
			wantRules := []any{map[string]any{
				"matches":     []any{map[string]any{"path": map[string]any{"type": "PathPrefix", "value": wantPath}}},
				"backendRefs": []any{map[string]any{"group": "", "kind": "Service", "name": "classis-server", "port": int64(4320), "weight": int64(1)}},
			}}
			if !reflect.DeepEqual(spec["rules"], wantRules) {
				t.Errorf("rules = %v, want %v", spec["rules"], wantRules)
			}
			if owners := route.GetOwnerReferences(); len(owners) != 1 || owners[0].Kind != "NetEyeTenant" {
				t.Errorf("route owners = %v, want the tenant", owners)
			}
		})
	}
}

// While the operator does not manage the Gateway of the tenant, because the
// NetEye resource or the tenant manages it outside the operator, the server has
// no route and no listener, and it is ready: the administrator routes the Agent
// plane.
func TestClassisServerHasNoRouteWhenTheGatewayOfTheTenantIsManagedOutsideTheOperator(t *testing.T) {
	for name, unmanage := range map[string]func(t *testing.T, c client.Client){
		"NetEye": func(t *testing.T, c client.Client) {
			ne := &neteye.NetEye{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: neteye.NetEyeNamespace, Name: "neteye"}, ne); err != nil {
				t.Fatal(err)
			}
			ne.Spec.Gateway.Managed = ptr.To(false)
			if err := c.Update(context.Background(), ne); err != nil {
				t.Fatal(err)
			}
		},
		"tenant": func(t *testing.T, c client.Client) {
			tenant := getTenant(t, c, testTenant, testTenant)
			tenant.Spec.Gateway = &neteye.NetEyeTenantGatewaySpec{Managed: ptr.To(false)}
			if err := c.Update(context.Background(), tenant); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, c := newTenantReconcilerWithRDP(t, classisServerGatewayObjects(classisServerTenant())...)
			reconcileTenant(t, r)
			requireExists(context.Background(), t, c, httpRouteGVK, testTenant, classisServerName)
			requireExists(context.Background(), t, c, certificateGVK, testTenant, tenantgateway.ListenerCertificateName("classis"))

			unmanage(t, c)
			reconcileTenant(t, r)

			for _, object := range []*unstructured.Unstructured{
				newUnstructured(httpRouteGVK, testTenant, classisServerName),
				newUnstructured(certificateGVK, testTenant, tenantgateway.ListenerCertificateName("classis")),
			} {
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(object), object); !apierrors.IsNotFound(err) {
					t.Errorf("%s %s err = %v, want deleted with the Gateway of the tenant managed outside the operator", object.GetKind(), object.GetName(), err)
				}
			}
			markClassisServerDeploymentReady(t, c)
			if result := classisServerResult(t, r, c); result.State != componentStateReady || !strings.Contains(result.Message, "route "+classisServerHostnameOfTestTenant+" to the Service classis-server on port 4320 yourself") {
				t.Errorf("server = %#v, want ready, telling the administrator to route the Agent plane", result)
			}
		})
	}
}

// A route that the operator cannot apply, such as an HTTPRoute classis-server
// that someone else created, does not stop the workload: the running server
// still gets the Package Signers that the NetEye resource revokes, and the
// component reports the route error.
func TestClassisServerAppliesTheRevokedSignersWhenItsRouteFails(t *testing.T) {
	ctx := context.Background()
	netEye := rdpNetEye()
	netEye.Spec.ClassisServer = &neteye.NetEyeClassisServersSpec{RevokedPackageSigners: []string{signerFingerprint("a")}}
	foreign := newUnstructured(httpRouteGVK, testTenant, classisServerName)
	if err := unstructured.SetNestedField(foreign.Object, map[string]any{"rules": []any{}}, "spec"); err != nil {
		t.Fatal(err)
	}
	objects := append(readyRDPCA(testTenant), plainNamespace(testTenant), classisServerTenant(), netEye, foreign)
	r, c := newTenantReconcilerWithRDP(t, append(objects, externalSecrets()...)...)
	reconcileTenantRequestAllowingError(t, r)

	configMap := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testTenant, Name: classisServerName}, configMap); err != nil {
		t.Fatalf("ConfigMap: %v", err)
	}
	if want := "revoked_signers = [\"" + signerFingerprint("a") + "\"]"; !strings.Contains(configMap.Data[classisServerConfigFile], want) {
		t.Errorf("the configuration lacks %q although only the route fails:\n%s", want, configMap.Data[classisServerConfigFile])
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: testTenant, Name: classisServerName}, &appsv1.Deployment{}); err != nil {
		t.Errorf("Deployment: %v, want it applied although only the route fails", err)
	}
	if state, message := tenantComponentState(t, c, classisServerComponentID); state != "failed" || !strings.Contains(message, "HTTPRoute") {
		t.Errorf("server is %q: %q, want failed with the route error", state, message)
	}
}

// A tenant that manages its Gateway outside the operator says so itself, so its
// route goes also while the NetEye resource is missing. Only a tenant that
// still wants a managed Gateway waits for the NetEye resource.
func TestClassisServerRemovesItsRouteWithoutTheNetEyeResourceWhenTheTenantManagesItsGateway(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, classisServerGatewayObjects(classisServerTenant())...)
	reconcileTenant(t, r)
	requireExists(context.Background(), t, c, httpRouteGVK, testTenant, classisServerName)

	ne := &neteye.NetEye{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: neteye.NetEyeNamespace, Name: "neteye"}, ne); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(context.Background(), ne); err != nil {
		t.Fatal(err)
	}
	tenant := getTenant(t, c, testTenant, testTenant)
	tenant.Spec.Gateway = &neteye.NetEyeTenantGatewaySpec{Managed: ptr.To(false)}
	if err := c.Update(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)

	route := newUnstructured(httpRouteGVK, testTenant, classisServerName)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(route), route); !apierrors.IsNotFound(err) {
		t.Errorf("route err = %v, want deleted although the NetEye resource is missing", err)
	}
	markClassisServerDeploymentReady(t, c)
	if result := classisServerResult(t, r, c); result.State != componentStateReady {
		t.Errorf("server = %#v, want ready without waiting for the NetEye resource", result)
	}
}

// The route goes from a Gateway that the operator no longer manages also in a
// pass that waits for a Secret of the server.
func TestClassisServerRemovesItsRouteWhileItWaitsForASecret(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, classisServerGatewayObjects(classisServerTenant())...)
	reconcileTenant(t, r)
	requireExists(context.Background(), t, c, httpRouteGVK, testTenant, classisServerName)

	if err := c.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: "db"}}); err != nil {
		t.Fatal(err)
	}
	tenant := getTenant(t, c, testTenant, testTenant)
	tenant.Spec.Gateway = &neteye.NetEyeTenantGatewaySpec{Managed: ptr.To(false)}
	if err := c.Update(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)

	route := newUnstructured(httpRouteGVK, testTenant, classisServerName)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(route), route); !apierrors.IsNotFound(err) {
		t.Errorf("route err = %v, want deleted while the server waits for its Secret", err)
	}
	if result := classisServerResult(t, r, c); result.State != componentStateProgressing || result.Reason != "WaitingForSecrets" {
		t.Errorf("server = %#v, want progressing until the Secret exists", result)
	}
}

// Without a NetEye resource the server runs, but its route waits: only the
// NetEye resource tells whether the operator manages the Gateway of the tenant.
func TestClassisServerRouteWaitsForTheNetEyeResource(t *testing.T) {
	objects := append([]client.Object{plainNamespace(testTenant), classisServerTenant()}, externalSecrets()...)
	r, c := newTenantReconcilerWithRDP(t, objects...)
	reconcileTenant(t, r)

	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenant, Name: classisServerName}, &appsv1.Deployment{}); err != nil {
		t.Fatalf("Deployment: %v", err)
	}
	route := newUnstructured(httpRouteGVK, testTenant, classisServerName)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(route), route); !apierrors.IsNotFound(err) {
		t.Errorf("route err = %v, want none without a NetEye resource", err)
	}
	markClassisServerDeploymentReady(t, c)
	if result := classisServerResult(t, r, c); result.State != componentStateProgressing || result.Reason != "WaitingForNetEye" {
		t.Errorf("server = %#v, want progressing until the NetEye resource exists", result)
	}
}

// A rename moves the route in the pass that creates the renamed Gateway and
// deletes the earlier one, so the route does not stay on a deleted Gateway.
func TestClassisServerMovesItsRouteToTheRenamedGatewayInThePassOfTheRename(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, classisServerGatewayObjects(classisServerTenant())...)
	reconcileTenant(t, r)
	requireExists(context.Background(), t, c, httpRouteGVK, testTenant, classisServerName)

	tenant := getTenant(t, c, testTenant, testTenant)
	tenant.Spec.Gateway = &neteye.NetEyeTenantGatewaySpec{Name: "renamed"}
	if err := c.Update(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)

	gateway := requireExists(context.Background(), t, c, gatewayGVK, testTenant, "renamed")
	listeners, _, _ := unstructured.NestedSlice(gateway.Object, "spec", "listeners")
	if !slices.ContainsFunc(listeners, func(raw any) bool { return raw.(map[string]any)["name"] == "classis" }) {
		t.Errorf("listeners of the renamed Gateway = %v, want the listener classis", listeners)
	}
	route := requireExists(context.Background(), t, c, httpRouteGVK, testTenant, classisServerName)
	if parents, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs"); len(parents) != 1 || parents[0].(map[string]any)["name"] != "renamed" || parents[0].(map[string]any)["sectionName"] != "classis" {
		t.Errorf("route parents = %v, want the listener classis of the renamed Gateway", parents)
	}
}

// The garbage collector removes the route with the tenant, but not the Secret
// of the listener certificate, which cert-manager writes without an owner: the
// namespace stays, so the deletion of the tenant removes it with the Gateway.
func TestClassisServerListenerCertificateGoesWithTheTenant(t *testing.T) {
	r, c := newTenantReconcilerWithRDP(t, classisServerGatewayObjects(classisServerTenant())...)
	reconcileTenant(t, r)
	requireExists(context.Background(), t, c, certificateGVK, testTenant, tenantgateway.ListenerCertificateName("classis"))
	listenerSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testTenant, Name: tenantgateway.ListenerSecretName("classis"), Annotations: map[string]string{"cert-manager.io/certificate-name": tenantgateway.ListenerCertificateName("classis")}}, Type: corev1.SecretTypeTLS}
	if err := c.Create(context.Background(), listenerSecret); err != nil {
		t.Fatal(err)
	}

	if err := c.Delete(context.Background(), getTenant(t, c, testTenant, testTenant)); err != nil {
		t.Fatal(err)
	}
	reconcileTenant(t, r)

	certificate := newUnstructured(certificateGVK, testTenant, tenantgateway.ListenerCertificateName("classis"))
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(certificate), certificate); !apierrors.IsNotFound(err) {
		t.Errorf("listener Certificate err = %v, want deleted with the tenant", err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(listenerSecret), &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("listener Secret err = %v, want deleted with the tenant", err)
	}
}

// The server is ready only once the Gateway of the tenant serves its route: the
// listener of the Agent plane is programmed and the route is accepted.
func TestClassisServerIsReadyOnceTheGatewayOfTheTenantServesItsRoute(t *testing.T) {
	tenant := classisServerTenant()
	tenant.Spec.ClassisServer.BasePath = "/classis"
	r, c := newTenantReconcilerWithRDP(t, classisServerGatewayObjects(tenant)...)
	reconcileTenant(t, r)
	markClassisServerDeploymentReady(t, c)

	if result := classisServerResult(t, r, c); result.State != componentStateProgressing || result.Reason != "ListenerNotProgrammed" {
		t.Fatalf("server = %#v, want progressing until the listener is programmed", result)
	}
	programClassisServerListener(t, c)
	if result := classisServerResult(t, r, c); result.State != componentStateProgressing || result.Reason != "RouteNotReady" {
		t.Fatalf("server = %#v, want progressing until the route is accepted", result)
	}
	acceptClassisServerRoute(t, c)
	if result := classisServerResult(t, r, c); result.State != componentStateReady || result.Message != "The Classis Server is ready on https://"+classisServerHostnameOfTestTenant+"/classis" {
		t.Errorf("server = %#v, want ready on its URL", result)
	}
}
