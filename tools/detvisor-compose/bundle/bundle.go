// Copyright 2024 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package bundle builds OCI bundles (rootfs + config.json) from Docker images.
//
// It shells out to the `docker` CLI to:
//  1. Create a stopped container from the image to inspect metadata.
//  2. Export the container filesystem as a tar archive.
//  3. Unpack the tar into a rootfs/ directory.
//  4. Remove the stopped container.
//
// It then writes a config.json with:
//   - CRI annotations that make the first service the sandbox root and all
//     subsequent services join it as sub-containers.
//   - The service's command, env, user, and cwd from the spec + image defaults.
package bundle

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"gvisor.dev/gvisor/tools/detvisor-compose/spec"
)

// CRI annotation keys and values from runsc/specutils/cri.go.
const (
	annotationContainerType = "io.kubernetes.cri.container-type"
	annotationSandboxID     = "io.kubernetes.cri.sandbox-id"
	annotationContainerName = "io.kubernetes.cri.container-name"

	containerTypeSandbox    = "sandbox"
	containerTypeContainer  = "container"
)

// imageMetadata holds the subset of `docker inspect` output we need.
type imageMetadata struct {
	// Entrypoint from the image config (may be nil).
	Entrypoint []string
	// Cmd from the image config (may be nil).
	Cmd []string
	// Env from the image config.
	Env []string
	// User from the image config (may be empty).
	User string
	// WorkingDir from the image config (may be empty).
	WorkingDir string
}

// BuildOptions controls how bundles are built.
type BuildOptions struct {
	// WorkDir is the base directory under which per-service bundle dirs are
	// created. The bundle for service "foo" lives at <WorkDir>/foo/.
	WorkDir string

	// RootID is the container ID of the first (root/sandbox) service.
	// Passed as sandbox-id in sub-container annotations.
	RootID string
}

// Build creates an OCI bundle directory for svc at opts.WorkDir/<svc.Name>/.
// isRoot must be true for the first service (sandbox root) and false for all
// sub-containers.
//
// The returned path is the bundle directory (where config.json lives).
func Build(svc spec.Service, isRoot bool, opts BuildOptions) (bundleDir string, err error) {
	bundleDir = filepath.Join(opts.WorkDir, svc.Name)
	rootfsDir := filepath.Join(bundleDir, "rootfs")

	if err := os.MkdirAll(rootfsDir, 0o755); err != nil {
		return "", fmt.Errorf("service %q: creating rootfs dir: %w", svc.Name, err)
	}

	// Step 1: extract image filesystem via docker create + docker export.
	if err := extractRootfs(svc.Image, rootfsDir); err != nil {
		return "", fmt.Errorf("service %q: extracting rootfs from image %q: %w", svc.Name, svc.Image, err)
	}

	// Step 2: collect image metadata (entrypoint, cmd, env, user, cwd).
	meta, err := inspectImage(svc.Image)
	if err != nil {
		return "", fmt.Errorf("service %q: inspecting image %q: %w", svc.Name, svc.Image, err)
	}

	// Step 3: generate config.json.
	cfgPath := filepath.Join(bundleDir, "config.json")
	if err := writeConfig(cfgPath, svc, isRoot, opts.RootID, meta, rootfsDir); err != nil {
		return "", fmt.Errorf("service %q: writing config.json: %w", svc.Name, err)
	}

	return bundleDir, nil
}

// extractRootfs runs `docker create <image>`, exports the container to a tar
// stream, unpacks it into destDir, then removes the temp container.
func extractRootfs(image, destDir string) error {
	// docker create returns the container ID on stdout.
	createOut, err := runCommand("docker", "create", image)
	if err != nil {
		return fmt.Errorf("docker create: %w", err)
	}
	cid := strings.TrimSpace(createOut)
	if cid == "" {
		return fmt.Errorf("docker create returned empty container ID")
	}

	// Always remove the temp container, even on failure.
	defer func() {
		// Best-effort; ignore errors.
		_, _ = runCommand("docker", "rm", "-f", cid)
	}()

	// docker export <cid> | tar -x -C <destDir>
	exportCmd := exec.Command("docker", "export", cid)
	tarCmd := exec.Command("tar", "-x", "--no-same-owner", "-C", destDir)

	// Pipe export stdout → tar stdin.
	tarCmd.Stdin, err = exportCmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("creating export pipe: %w", err)
	}
	var exportErr, tarErr bytes.Buffer
	exportCmd.Stderr = &exportErr
	tarCmd.Stderr = &tarErr

	if err := exportCmd.Start(); err != nil {
		return fmt.Errorf("starting docker export: %w", err)
	}
	if err := tarCmd.Start(); err != nil {
		_ = exportCmd.Wait()
		return fmt.Errorf("starting tar: %w", err)
	}

	// Wait for both processes. Collect errors from each.
	var errs []string
	if err := exportCmd.Wait(); err != nil {
		errs = append(errs, fmt.Sprintf("docker export: %v (stderr: %s)", err, exportErr.String()))
	}
	if err := tarCmd.Wait(); err != nil {
		errs = append(errs, fmt.Sprintf("tar: %v (stderr: %s)", err, tarErr.String()))
	}
	if len(errs) > 0 {
		return fmt.Errorf("docker export pipeline: %s", strings.Join(errs, "; "))
	}
	return nil
}

// inspectImage returns image metadata from `docker inspect --type=image`.
//
// It prefers a locally-present image and only falls back to `docker pull` when
// the image is not available locally. This lets local-only images (e.g. an
// app image built locally with no registry, like insights-platform-agent:latest)
// work offline: pulling them would fail with "pull access denied / repository
// does not exist". Public base images that are absent are still pulled once.
func inspectImage(image string) (*imageMetadata, error) {
	out, err := runCommand("docker", "inspect", "--type=image", image)
	if err != nil {
		// Not present locally; try to pull once, then inspect again.
		if _, perr := runCommand("docker", "pull", image); perr != nil {
			return nil, fmt.Errorf("image %q not present locally and pull failed "+
				"(local-only images must be built/loaded before running): %w", image, perr)
		}
		out, err = runCommand("docker", "inspect", "--type=image", image)
		if err != nil {
			return nil, fmt.Errorf("docker inspect after pull: %w", err)
		}
	}

	// docker inspect returns a JSON array.
	var inspectResult []struct {
		Config struct {
			Entrypoint []string          `json:"Entrypoint"`
			Cmd        []string          `json:"Cmd"`
			Env        []string          `json:"Env"`
			User       string            `json:"User"`
			WorkingDir string            `json:"WorkingDir"`
		} `json:"Config"`
	}
	if err := json.Unmarshal([]byte(out), &inspectResult); err != nil {
		return nil, fmt.Errorf("parsing docker inspect output: %w", err)
	}
	if len(inspectResult) == 0 {
		return nil, fmt.Errorf("docker inspect returned empty result for %q", image)
	}
	cfg := inspectResult[0].Config
	return &imageMetadata{
		Entrypoint: cfg.Entrypoint,
		Cmd:        cfg.Cmd,
		Env:        cfg.Env,
		User:       cfg.User,
		WorkingDir: cfg.WorkingDir,
	}, nil
}

// writeConfig generates a minimal but valid OCI runtime config.json.
// We emit the spec directly rather than shelling out to `runsc spec` because
// (a) it avoids an extra subprocess and (b) we need precise control over the
// annotations. The generated spec is intentionally minimal: process, mounts,
// linux namespaces, and annotations. runsc fills in the rest.
func writeConfig(path string, svc spec.Service, isRoot bool, rootID string, meta *imageMetadata, rootfsDir string) error {
	// Resolve the process arguments.
	args := resolveArgs(svc.Command, meta)

	// Resolve environment: image defaults overridden by spec.
	env := mergeEnv(meta.Env, svc.Env)

	// Resolve user.
	user, err := resolveUser(svc.User, meta.User)
	if err != nil {
		return fmt.Errorf("resolving user: %w", err)
	}

	// Resolve working directory.
	cwd := meta.WorkingDir
	if cwd == "" {
		cwd = "/"
	}

	// Build CRI annotations.
	annotations := map[string]string{
		annotationContainerName: svc.Name,
	}
	if isRoot {
		annotations[annotationContainerType] = containerTypeSandbox
	} else {
		annotations[annotationContainerType] = containerTypeContainer
		annotations[annotationSandboxID] = rootID
	}

	// Build the mounts list: standard OCI mounts + optional volume bind-mounts.
	mounts := standardMounts()
	for _, vol := range svc.Volumes {
		parts := strings.SplitN(vol, ":", 2)
		if len(parts) != 2 {
			return fmt.Errorf("invalid volume %q: expected host:container", vol)
		}
		mounts = append(mounts, ociMount{
			Destination: parts[1],
			Source:      parts[0],
			Type:        "bind",
			Options:     []string{"rbind", "rw"},
		})
	}

	cfg := ociSpec{
		Version: "1.0.0",
		Process: ociProcess{
			Terminal: false,
			User:     user,
			Args:     args,
			Env:      env,
			Cwd:      cwd,
			Capabilities: &ociCapabilities{
				Bounding:  defaultCaps(),
				Effective: defaultCaps(),
				Permitted: defaultCaps(),
			},
			NoNewPrivileges: true,
		},
		Root: ociRoot{
			Path:     rootfsDir,
			Readonly: false,
		},
		Hostname: svc.Name,
		Mounts:   mounts,
		Linux: ociLinux{
			Namespaces: defaultNamespaces(),
		},
		Annotations: annotations,
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshalling config.json: %w", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("writing config.json: %w", err)
	}
	return nil
}

// resolveArgs determines the process arguments for the container.
// If the spec provides a non-empty command, it is used as-is. Otherwise the
// image's entrypoint + cmd are concatenated.
func resolveArgs(svcCommand []string, meta *imageMetadata) []string {
	if len(svcCommand) > 0 {
		return svcCommand
	}
	var args []string
	args = append(args, meta.Entrypoint...)
	args = append(args, meta.Cmd...)
	if len(args) == 0 {
		// Fallback: run a shell. This will likely fail but is better than an
		// empty args slice which is invalid.
		args = []string{"/bin/sh"}
	}
	return args
}

// mergeEnv merges image-default environment variables with service-level
// overrides. Service-level values win. Returns a KEY=VALUE slice.
func mergeEnv(imageEnv []string, overrides map[string]string) []string {
	env := make(map[string]string, len(imageEnv)+len(overrides))
	for _, kv := range imageEnv {
		parts := strings.SplitN(kv, "=", 2)
		if len(parts) == 2 {
			env[parts[0]] = parts[1]
		} else {
			env[parts[0]] = ""
		}
	}
	for k, v := range overrides {
		env[k] = v
	}
	// Re-serialise in a stable order (sorted keys).
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	// Sort manually using a simple insertion sort to avoid importing "sort".
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	result := make([]string, 0, len(keys))
	for _, k := range keys {
		result = append(result, k+"="+env[k])
	}
	return result
}

// ociUser represents the process.user field in config.json.
type ociUser struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

// resolveUser parses a "uid" or "uid:gid" string from the spec (or falls back
// to the image default which may also be "uid:gid" or a username).
// Numeric IDs are parsed directly; non-numeric (username) image defaults
// result in uid/gid 0 for simplicity — a named-user lookup would require
// /etc/passwd which is inside the rootfs.
func resolveUser(svcUser, imageUser string) (ociUser, error) {
	s := svcUser
	if s == "" {
		s = imageUser
	}
	if s == "" {
		return ociUser{0, 0}, nil
	}
	parts := strings.SplitN(s, ":", 2)
	uid, err := strconv.ParseUint(parts[0], 10, 32)
	if err != nil {
		// Non-numeric username — use uid/gid 0 and let the runtime handle it.
		// Judgment call: a full /etc/passwd lookup inside the rootfs is
		// out-of-scope for v1; document the limitation.
		return ociUser{0, 0}, nil
	}
	gid := uid // default gid == uid
	if len(parts) == 2 {
		g, err := strconv.ParseUint(parts[1], 10, 32)
		if err != nil {
			return ociUser{}, fmt.Errorf("parsing gid from %q: %w", s, err)
		}
		gid = g
	}
	return ociUser{uint32(uid), uint32(gid)}, nil
}

// oci* types represent the subset of the OCI spec we generate. We define our
// own structs rather than importing the opencontainers package to keep this
// tool dependency-free (encoding/json is stdlib).

type ociSpec struct {
	Version     string            `json:"ociVersion"`
	Process     ociProcess        `json:"process"`
	Root        ociRoot           `json:"root"`
	Hostname    string            `json:"hostname"`
	Mounts      []ociMount        `json:"mounts"`
	Linux       ociLinux          `json:"linux"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type ociProcess struct {
	Terminal        bool             `json:"terminal"`
	User            ociUser          `json:"user"`
	Args            []string         `json:"args"`
	Env             []string         `json:"env,omitempty"`
	Cwd             string           `json:"cwd"`
	Capabilities    *ociCapabilities `json:"capabilities,omitempty"`
	NoNewPrivileges bool             `json:"noNewPrivileges"`
}

type ociRoot struct {
	Path     string `json:"path"`
	Readonly bool   `json:"readonly"`
}

type ociMount struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type"`
	Source      string   `json:"source"`
	Options     []string `json:"options,omitempty"`
}

type ociLinux struct {
	Namespaces []ociNamespace `json:"namespaces"`
}

type ociNamespace struct {
	Type string `json:"type"`
}

type ociCapabilities struct {
	Bounding  []string `json:"bounding"`
	Effective []string `json:"effective"`
	Permitted []string `json:"permitted"`
}

// standardMounts returns the minimal set of mounts needed by most Linux
// processes (proc, dev, sys, tmpfs /tmp). runsc also adds its own internal
// mounts; these are hints.
func standardMounts() []ociMount {
	return []ociMount{
		{Destination: "/proc", Type: "proc", Source: "proc"},
		{Destination: "/dev", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "strictatime", "mode=755", "size=65536k"}},
		{Destination: "/dev/pts", Type: "devpts", Source: "devpts", Options: []string{"nosuid", "noexec", "newinstance", "ptmxmode=0666", "mode=0620"}},
		{Destination: "/dev/shm", Type: "tmpfs", Source: "shm", Options: []string{"nosuid", "noexec", "nodev", "mode=1777", "size=65536k"}},
		{Destination: "/dev/mqueue", Type: "mqueue", Source: "mqueue", Options: []string{"nosuid", "noexec", "nodev"}},
		{Destination: "/sys", Type: "sysfs", Source: "sysfs", Options: []string{"nosuid", "noexec", "nodev", "ro"}},
		{Destination: "/tmp", Type: "tmpfs", Source: "tmpfs"},
		{Destination: "/run", Type: "tmpfs", Source: "tmpfs"},
	}
}

// defaultNamespaces returns the standard set of Linux namespaces for a
// container. runsc manages these; we declare them in the spec for conformance.
func defaultNamespaces() []ociNamespace {
	return []ociNamespace{
		{Type: "pid"},
		{Type: "ipc"},
		{Type: "uts"},
		{Type: "mount"},
		{Type: "network"},
	}
}

// defaultCaps returns a minimal but functional capability set suitable for
// most services. Privileged containers are out of scope for v1.
func defaultCaps() []string {
	return []string{
		"CAP_CHOWN",
		"CAP_DAC_OVERRIDE",
		"CAP_FSETID",
		"CAP_FOWNER",
		"CAP_MKNOD",
		"CAP_NET_RAW",
		"CAP_SETGID",
		"CAP_SETUID",
		"CAP_SETFCAP",
		"CAP_SETPCAP",
		"CAP_NET_BIND_SERVICE",
		"CAP_SYS_CHROOT",
		"CAP_KILL",
		"CAP_AUDIT_WRITE",
	}
}

// runCommand runs a command and returns its combined stdout as a string.
// stderr is captured and included in any error message.
func runCommand(name string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w\nstderr: %s", name, strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), nil
}
