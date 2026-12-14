// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	corev1 "k8s.io/api/core/v1"

	neteye "github.com/neteye-platform/neteye-operator/api/v1alpha1"
)

// classisServerImageEnv turns on the tests that start the pinned Classis
// images. They need a container runtime and the images, which they pull, so
// `make test` leaves them out; `make test-classis-server-image` and the CI run
// them.
const classisServerImageEnv = "CLASSIS_SERVER_IMAGE_TEST"

// classisServerConfigMarker ends the message of every error the Server finds in
// its configuration, before it opens a store.
const classisServerConfigMarker = " and the environment: "

// The image refuses an unknown key, so a rendered section that it does not
// know stops every tenant's server at start. This starts the pinned image on
// the configuration the operator renders, with and without revoked signers,
// and checks that it reads the configuration.
//
// The server cannot reach a database from here, so a good configuration ends
// in an error about the database, after the configuration check. What the
// test looks for is the absence of an error about the configuration. Two runs
// show that the absence means something: the image names `revoked_signers`
// when an item is not a fingerprint, so it does read the key, and it refuses
// a section that it does not know.
func TestPinnedClassisServerImageAcceptsTheRenderedConfiguration(t *testing.T) {
	image := pinnedImage(t, currentImages(t).ClassisServerImage, neteye.RelatedImageClassisServerEnv)
	tenant := classisServerTenant()
	signers := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}

	t.Run("without revoked signers", func(t *testing.T) {
		config := renderedClassisServerConfig(t, tenant, nil)
		if strings.Contains(config, "revoked_signers") {
			t.Fatalf("a configuration without revoked signers lists revoked signers:\n%s", config)
		}
		assertConfigurationAccepted(t, image, tenant, config)
	})

	t.Run("with revoked signers", func(t *testing.T) {
		config := renderedClassisServerConfig(t, tenant, signers)
		if !strings.Contains(config, "revoked_signers") {
			t.Fatalf("a configuration with revoked signers lists no revoked signers:\n%s", config)
		}
		assertConfigurationAccepted(t, image, tenant, config)
	})

	t.Run("reads revoked_signers", func(t *testing.T) {
		config := renderedClassisServerConfig(t, tenant, []string{"not-a-fingerprint"})
		output := runClassisServerImage(t, image, tenant, config)
		if !strings.Contains(output, "revoked_signers") {
			t.Errorf("the image does not name [packages] revoked_signers for an item that is no fingerprint, so it does not read the key:\n%s", output)
		}
	})

	t.Run("refuses an unknown section", func(t *testing.T) {
		config := renderedClassisServerConfig(t, tenant, nil) + "\n[unknown_section]\nkey = 1\n"
		output := runClassisServerImage(t, image, tenant, config)
		if !strings.Contains(output, "unknown") {
			t.Errorf("the image accepted a section that it does not know, so this test cannot tell a section it refuses:\n%s", output)
		}
	})
}

// The kubelet runs the init container again on the same emptyDir when the pod
// restarts, after a reboot of the node for example, and the image keeps the
// repository read-only. This runs the init container of the Deployment, with
// the pinned Packages image, three times on one volume: on an empty volume, on
// the repository of the run before, and on the repository of a run that
// stopped halfway. Each time the volume must hold the repository of the image.
// Then the pinned Server must read it, mounted read-only as in the Deployment.
func TestPinnedClassisPackagesImageFillsTheRepositoryOfTheServer(t *testing.T) {
	packagesImage := pinnedImage(t, currentImages(t).ClassisPackagesImage, neteye.RelatedImageClassisPackagesEnv)
	serverImage := pinnedImage(t, currentImages(t).ClassisServerImage, neteye.RelatedImageClassisServerEnv)
	tenant := classisServerTenant()
	pod := classisServerDeployment(tenant, serverImage, packagesImage, "config", "secrets").Spec.Template.Spec
	init := pod.InitContainers[0]
	repository := init.VolumeMounts[0].MountPath

	// sh runs script in the Packages image, as the user of the image unless
	// options name another, with dir as $1.
	sh := func(dir, script string, options ...string) string {
		t.Helper()
		args := append([]string{"run", "--rm", "--network", "none"}, options...)
		args = append(args, "--entrypoint", "sh", packagesImage, "-c", script, "sh", dir)
		stdout, output, exit := dockerRun(t, "", args...)
		if exit != 0 {
			t.Fatalf("docker %s exited with %d:\n%s", strings.Join(args, " "), exit, output)
		}
		return stdout
	}
	// The directories under $1 and the digest of each file.
	const list = `cd "$1" && find . -type d | sort && find . -type f -exec sha256sum {} + | sort`
	// The image holds the repository in /repository.
	want := sh("/repository", list)
	if !strings.Contains(want, " ./packages/") {
		t.Fatalf("the Packages image holds no Packages in /repository:\n%s", want)
	}

	volume := dockerVolume(t)
	// The kubelet makes an emptyDir writable by everyone, and fsGroup gives its
	// root the group of the pod, with the setgid bit.
	sh(repository, fmt.Sprintf(`chown 0:%d "$1" && chmod 2777 "$1"`, *pod.SecurityContext.FSGroup), "--user", "0:0", "-v", volume+":"+repository)
	// The user and the security context of the init container.
	initArgs := []string{
		"run", "--rm", "--network", "none",
		"--user", fmt.Sprintf("%d:%d", *pod.SecurityContext.RunAsUser, *pod.SecurityContext.RunAsGroup),
		"--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"-v", volume + ":" + repository, "--entrypoint", init.Command[0], init.Image,
	}
	initArgs = append(initArgs, init.Command[1:]...)
	for _, run := range []struct{ name, before string }{
		{name: "on an empty volume"},
		{name: "on the repository of the run before"},
		{name: "on a run that stopped halfway", before: `cd "$1/packages" && chmod u+w . && rm "$(ls | head -n 1)" && touch stale.json && chmod u-w .`},
	} {
		if run.before != "" {
			sh(repository, run.before, "-v", volume+":"+repository)
		}
		if _, output, exit := dockerRun(t, "", initArgs...); exit != 0 {
			t.Fatalf("%s, the init container exited with %d:\n%s", run.name, exit, output)
		}
		if got := sh(repository, list, "-v", volume+":"+repository+":ro"); got != want {
			t.Fatalf("%s, the volume holds:\n%s\nwant the repository of the image:\n%s", run.name, got, want)
		}
	}

	// The server reads the repository only after it opens its records, and
	// the test has no PostgreSQL: the records go to the data directory. The
	// variable of the database user goes too, or it would set
	// [database.postgres] again.
	config := renderedClassisServerConfig(t, tenant, nil)
	var decoded map[string]any
	if _, err := toml.Decode(config, &decoded); err != nil {
		t.Fatal(err)
	}
	decoded["database"] = map[string]any{"store": "fs"}
	var encoded strings.Builder
	if err := toml.NewEncoder(&encoded).Encode(decoded); err != nil {
		t.Fatal(err)
	}
	container := pod.Containers[0]
	container.Env = slices.DeleteFunc(slices.Clone(container.Env), func(env corev1.EnvVar) bool {
		return strings.HasPrefix(env.Name, classisServerEnvPrefix+"DATABASE__")
	})
	stdout, output, exit := dockerRun(t, "", classisServerRunArgs(t, container, encoded.String(), "-d", "-v", volume+":"+repository+":ro")...)
	if exit != 0 {
		t.Fatalf("the server did not start:\n%s", output)
	}
	id := strings.TrimSpace(stdout)
	// --volumes: the image declares a volume for its data directory.
	dockerCleanup(t, "rm", "--force", "--volumes", id)

	packages := strings.Count(want, " ./packages/")
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		// The state before the logs: a server that stopped wrote them all.
		state, _, _ := dockerRun(t, "", "inspect", "--format", "{{.State.Running}}", id)
		_, logs, _ := dockerRun(t, "", "logs", id)
		if read, ok := packagesRead(logs, repository); ok {
			if read != packages {
				t.Errorf("the server read %d Packages from the repository, want %d:\n%s", read, packages, logs)
			}
			return
		}
		if strings.TrimSpace(state) != "true" {
			t.Fatalf("the server stopped before it read the repository:\n%s", logs)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server did not read the repository in a minute:\n%s", logs)
		}
	}
}

// packagesRead finds the line of the server's JSON logs that counts the
// Packages it read from the repository at path.
func packagesRead(logs, path string) (int, bool) {
	for line := range strings.Lines(logs) {
		var entry struct {
			Fields struct {
				Repository string `json:"repository"`
				Packages   *int   `json:"packages"`
			} `json:"fields"`
		}
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Fields.Repository == path && entry.Fields.Packages != nil {
			return *entry.Fields.Packages, true
		}
	}
	return 0, false
}

// pinnedImage returns the image that the operator pins, or the one that the
// variable env of the current line names, to try an image before it is
// pinned. It pulls the image once, so that no run prints the progress of a
// pull, and skips the test unless classisServerImageEnv turns it on.
func pinnedImage(t *testing.T, image, env string) string {
	t.Helper()
	if os.Getenv(classisServerImageEnv) != "1" {
		t.Skipf("set %s=1 to start the Classis images", classisServerImageEnv)
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("%s=1 needs docker: %v", classisServerImageEnv, err)
	}
	if override := strings.TrimSpace(os.Getenv(neteye.RelatedImageEnv(env, neteye.CurrentNetEyeVersion))); override != "" {
		image = override
	}
	pull, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if output, err := exec.CommandContext(pull, "docker", "pull", "--quiet", image).CombinedOutput(); err != nil { //nolint:gosec // the image is the one the operator pins
		t.Fatalf("docker pull %s: %v\n%s", image, err, output)
	}
	return image
}

// dockerVolume creates a volume, which the cleanup of the test removes. The
// files that a container writes there need not belong to the user of the
// test, as a temporary directory of the test would.
func dockerVolume(t *testing.T) string {
	t.Helper()
	stdout, output, exit := dockerRun(t, "", "volume", "create")
	if exit != 0 {
		t.Fatalf("docker volume create:\n%s", output)
	}
	volume := strings.TrimSpace(stdout)
	dockerCleanup(t, "volume", "rm", "--force", volume)
	return volume
}

// dockerCleanup runs docker with args in the cleanup of the test, which runs
// after the context of the test ends.
func dockerCleanup(t *testing.T, args ...string) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = exec.CommandContext(ctx, "docker", args...).Run() //nolint:gosec // the arguments are made by this test
	})
}

func renderedClassisServerConfig(t *testing.T, tenant *neteye.NetEyeTenant, revokedSigners []string) string {
	t.Helper()
	config, err := classisServerConfig(tenant, revokedSigners)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

// assertConfigurationAccepted checks that the server read the configuration,
// whatever it did next.
func assertConfigurationAccepted(t *testing.T, image string, tenant *neteye.NetEyeTenant, config string) {
	t.Helper()
	output := runClassisServerImage(t, image, tenant, config)
	t.Logf("the image said:\n%s", output)
	if strings.Contains(output, classisServerConfigMarker) {
		t.Errorf("the image refused the configuration the operator renders:\n%s\n--- configuration ---\n%s", output, config)
	}
}

// runClassisServerImage starts the image as the Deployment of the tenant does,
// and returns what the server wrote before it stopped.
func runClassisServerImage(t *testing.T, image string, tenant *neteye.NetEyeTenant, config string) string {
	t.Helper()
	container := classisServerDeployment(tenant, image, "packages", "config", "secrets").Spec.Template.Spec.Containers[0]
	_, output, _ := dockerRun(t, "", classisServerRunArgs(t, container, config, "--rm")...)
	return output
}

// classisServerRunArgs are the arguments of docker run that start container
// as the Deployment does: its image, its arguments, its environment, and the
// files that the volumes put under /etc/classis. The Secrets hold made-up
// values, and the container has no network. options come before the image.
func classisServerRunArgs(t *testing.T, container corev1.Container, config string, options ...string) []string {
	t.Helper()
	root := t.TempDir()
	writeClassisServerFile(t, root, "/etc/classis/config/"+classisServerConfigFile, config)
	for _, path := range configuredFiles(t, config) {
		content := "made-up\n"
		if strings.HasSuffix(path, "/basic-users") {
			content = "smoke = " + strconv.Quote(classisServerImageCredential(t, container.Image)) + "\n"
		}
		writeClassisServerFile(t, root, path, content)
	}

	// The server demands that its secrets are not readable by others, so the
	// files are 0600 and only root of the container reads them whoever runs
	// docker: the user of the test with a rootless runtime, any file with the
	// daemon of docker.
	args := []string{"run", "--network", "none", "--user", "0:0", "-v", root + ":/etc/classis:ro,z"}
	args = append(args, options...)
	for _, env := range container.Env {
		args = append(args, "-e", env.Name+"="+envValue(env))
	}
	args = append(args, container.Image)
	return append(args, container.Args...)
}

// configuredFiles lists the files that the configuration names under
// /etc/classis, in the keys that end in `_file`.
func configuredFiles(t *testing.T, config string) []string {
	t.Helper()
	var decoded map[string]any
	if _, err := toml.Decode(config, &decoded); err != nil {
		t.Fatalf("the rendered configuration is not TOML: %v", err)
	}
	var files []string
	var walk func(map[string]any)
	walk = func(table map[string]any) {
		for key, value := range table {
			switch v := value.(type) {
			case map[string]any:
				walk(v)
			case string:
				if strings.HasSuffix(key, "_file") && strings.HasPrefix(v, "/etc/classis/") {
					files = append(files, v)
				}
			}
		}
	}
	walk(decoded)
	return files
}

func envValue(env corev1.EnvVar) string {
	if env.ValueFrom != nil {
		return "made-up"
	}
	return env.Value
}

func writeClassisServerFile(t *testing.T, root, path, content string) {
	t.Helper()
	target := filepath.Join(root, strings.TrimPrefix(path, "/etc/classis/"))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// classisServerImageCredential asks the image for the entry of a Basic user,
// so that the test holds no hash of its own.
func classisServerImageCredential(t *testing.T, image string) string {
	t.Helper()
	stdout, _, _ := dockerRun(t, "smoke-test", "run", "--rm", "-i", "--network", "none", image, "hash-credential", "--basic")
	return strings.TrimSpace(stdout)
}

// dockerRun runs docker and returns what it wrote on the standard output, on
// both outputs together, and its exit code. A non-zero exit is no error here:
// the tests read what the server said.
func dockerRun(t *testing.T, stdin string, args ...string) (stdout, output string, exit int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // the arguments are made by this test
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, both bytes.Buffer
	cmd.Stdout, cmd.Stderr = io.MultiWriter(&out, &both), &both
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), ctx.Err(), both.String())
		}
		var exited *exec.ExitError
		if !errors.As(err, &exited) {
			t.Fatalf("docker %s: %v", strings.Join(args, " "), err)
		}
		exit = exited.ExitCode()
	}
	return out.String(), both.String(), exit
}
