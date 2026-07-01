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

// Package driver wraps the runsc CLI for container lifecycle management.
//
// The driver creates and starts containers in an existing OCI-compatible
// sandbox managed by runsc. It does not import any gVisor packages; it shells
// out to the runsc binary to keep the tool dependency-free.
//
// Launch sequence for a multi-container sandbox:
//
//	Create(root, bundle)   // runsc create --bundle <dir> <rootID>
//	Start(root)            // runsc start <rootID>
//	Create(svc1, bundle)   // runsc create --bundle <dir> <svc1ID>
//	Start(svc1)            // runsc start <svc1ID>
//	...
//	Delete(svc1)           // runsc delete --force <svc1ID>
//	Delete(root)           // delete root last
package driver

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// Config holds runsc invocation parameters.
type Config struct {
	// RunscPath is the path to the runsc binary.
	RunscPath string

	// RootDir is the runsc root directory (--root flag). If empty, a default
	// under the workdir is used by the caller.
	RootDir string

	// Seed is the determinism seed (--seed flag).
	Seed uint64

	// Deterministic enables --deterministic mode when true.
	Deterministic bool

	// Debug enables runsc's --debug flag so that Infof log lines (including the
	// determinism digest line) are emitted to the debug-log destination.
	Debug bool

	// DebugLog is the path passed to runsc --debug-log. If it ends with '/'
	// runsc treats it as a directory and creates timestamped log files inside.
	// Leave empty to suppress debug logging.
	DebugLog string

	// Privileged controls whether --rootless is omitted. Multi-container
	// sandboxes (create/start) require non-rootless (root) runsc. The network is
	// --network=none in BOTH modes: all containers in one sandbox share that
	// single loopback netstack, so they reach each other on 127.0.0.1 without any
	// host-bridge veth. (--network=sandbox additionally creates a host veth pair,
	// which is unnecessary here and fails/hangs during setup.)
	Privileged bool
}

// globalFlags returns the runsc global flags that must precede any subcommand.
// These flags are identical for every invocation in the session.
func (c *Config) globalFlags() []string {
	var flags []string
	// --network=none gives the sandbox a loopback-only netstack with no host
	// veth. All containers in one sandbox share this single netstack, so a client
	// reaches a server on 127.0.0.1 deterministically. (--network=sandbox would
	// also wire a host veth pair — unneeded for intra-sandbox traffic and the
	// cause of a create-time hang.)
	flags = append(flags, "--network=none")
	if !c.Privileged {
		// Rootless mode supports only single-container specs (runsc --rootless
		// cannot create/start subcontainers). Multi-container specs must run
		// non-rootless (root) — see lifecycle's privileged guard.
		flags = append(flags, "--rootless")
	}
	flags = append(flags, "--ignore-cgroups")
	if c.RootDir != "" {
		flags = append(flags, "--root="+c.RootDir)
	}
	if c.Deterministic {
		flags = append(flags, "--deterministic")
		flags = append(flags, fmt.Sprintf("--seed=%d", c.Seed))
	}
	if c.Debug {
		flags = append(flags, "--debug")
	}
	if c.DebugLog != "" {
		flags = append(flags, "--debug-log="+c.DebugLog)
	}
	return flags
}

// Create creates (but does not start) a container from the given bundle.
// containerID is the OCI container ID; bundleDir is the directory containing
// config.json.
func (c *Config) Create(containerID, bundleDir string) error {
	args := append(c.globalFlags(), "create", "--bundle="+bundleDir, containerID)
	if err := runCmd(c.RunscPath, args...); err != nil {
		return fmt.Errorf("runsc create %q: %w", containerID, err)
	}
	return nil
}

// Start starts a previously created container.
func (c *Config) Start(containerID string) error {
	args := append(c.globalFlags(), "start", containerID)
	if err := runCmd(c.RunscPath, args...); err != nil {
		return fmt.Errorf("runsc start %q: %w", containerID, err)
	}
	return nil
}

// waitResult is the JSON emitted by `runsc wait <cid>`.
type waitResult struct {
	ID         string `json:"id"`
	ExitStatus int    `json:"exitStatus"`
}

// Wait blocks until the container's init process exits and returns its exit
// status. It shells out to `runsc wait <cid>`, which connects to the sandbox
// and blocks until the container's init terminates.
//
// This is essential for SUBCONTAINERS: `runsc start <subcontainer>` returns as
// soon as the container is launched (it does NOT block until exit), so relying
// on `start` returning to mean "the service exited" causes the orchestrator to
// tear down a still-running stack. `runsc wait` reflects the ACTUAL lifetime.
// For a never-exiting service (a server) Wait blocks until the container is
// killed (e.g. by teardown), which is the desired behavior.
func (c *Config) Wait(containerID string) (int, error) {
	tmpFile, err := os.CreateTemp("", "detvisor-runsc-wait-*")
	if err != nil {
		return -1, fmt.Errorf("creating temp wait file: %w", err)
	}
	tmpName := tmpFile.Name()
	defer os.Remove(tmpName)
	defer tmpFile.Close()

	args := append(c.globalFlags(), "wait", containerID)
	cmd := exec.Command(c.RunscPath, args...)
	cmd.Stdout = tmpFile // *os.File → fd passed directly, no pipe (see runCmd)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return -1, fmt.Errorf("runsc wait %q: %w", containerID, err)
	}

	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return -1, fmt.Errorf("seeking wait output: %w", err)
	}
	data, err := io.ReadAll(tmpFile)
	if err != nil {
		return -1, fmt.Errorf("reading wait output: %w", err)
	}
	var wr waitResult
	if err := json.Unmarshal(bytes.TrimSpace(data), &wr); err != nil {
		return -1, fmt.Errorf("parsing runsc wait output %q: %w", string(data), err)
	}
	return wr.ExitStatus, nil
}

// StartArgs returns the full argv slice (without the binary name) that would
// be passed to runsc to start containerID. This lets callers construct their
// own exec.Cmd when they need to redirect stdout (e.g. for verify's stdout
// capture). The binary path is available via c.RunscPath.
func (c *Config) StartArgs(containerID string) []string {
	return append(c.globalFlags(), "start", containerID)
}

// StartStreaming runs `runsc start <containerID>` and streams the container's
// stdout and stderr LINE-BY-LINE to os.Stdout / os.Stderr as they arrive, each
// line prefixed with "[<serviceName>/stdout] " or "[<serviceName>/stderr] ".
// Output is NOT buffered until exit, so the operator sees the workload's lines
// (e.g. BEFORE=/AFTER= time-warp lines, or a connect failure) live.
//
// If captureStdout is true, every stdout line is ALSO accumulated and returned
// as a single string (newline-terminated per line) so callers can parse it
// after the container exits. When false, the returned string is empty.
//
// StartStreaming blocks until the container exits and returns the process exit
// error (nil on success, *exec.ExitError on a non-zero exit).
func (c *Config) StartStreaming(serviceName, containerID string, captureStdout bool) (string, error) {
	args := append(c.globalFlags(), "start", containerID)
	cmd := exec.Command(c.RunscPath, args...)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("stdout pipe for %q: %w", serviceName, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", fmt.Errorf("stderr pipe for %q: %w", serviceName, err)
	}

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("starting runsc for %q: %w", serviceName, err)
	}

	// Stream both pipes concurrently. stdout is optionally captured.
	var capture bytes.Buffer
	var streamWG sync.WaitGroup
	streamWG.Add(2)
	go func() {
		defer streamWG.Done()
		var capW io.Writer
		if captureStdout {
			capW = &capture
		}
		streamLines(stdout, os.Stdout, fmt.Sprintf("[%s/stdout] ", serviceName), capW)
	}()
	go func() {
		defer streamWG.Done()
		streamLines(stderr, os.Stderr, fmt.Sprintf("[%s/stderr] ", serviceName), nil)
	}()
	streamWG.Wait()

	waitErr := cmd.Wait()
	return capture.String(), waitErr
}

// streamLines reads r line-by-line and writes each line to w prefixed with
// prefix (followed by a newline). If capture is non-nil, the raw line (with a
// trailing newline, without the prefix) is also written to it. Reading happens
// incrementally so output is flushed as it arrives, never buffered until EOF.
func streamLines(r io.Reader, w io.Writer, prefix string, capture io.Writer) {
	scanner := bufio.NewScanner(r)
	// Allow long lines (default cap is 64KiB; raise to 1MiB for safety).
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		fmt.Fprintf(w, "%s%s\n", prefix, line)
		if capture != nil {
			fmt.Fprintf(capture, "%s\n", line)
		}
	}
}

// ContainerState is an entry returned by `runsc list --format=json`.
// Only the fields we need are decoded; additional fields are silently ignored.
type ContainerState struct {
	// ID is the OCI container ID (e.g. "dvc1a2b3c4d").
	ID string `json:"id"`
	// Status is the OCI container status string, e.g. "running", "stopped",
	// "created", "paused".
	Status string `json:"status"`
}

// List returns the state of all containers known to the runsc root directory.
// It shells out to `runsc list --format=json` and decodes the JSON array.
// Returns an empty slice (not an error) when no containers are running.
func (c *Config) List() ([]ContainerState, error) {
	tmpFile, err := os.CreateTemp("", "detvisor-runsc-list-*")
	if err != nil {
		return nil, fmt.Errorf("creating temp list file: %w", err)
	}
	tmpName := tmpFile.Name()
	defer os.Remove(tmpName)
	defer tmpFile.Close()

	args := append(c.globalFlags(), "list", "--format=json")
	cmd := exec.Command(c.RunscPath, args...)
	cmd.Stdout = tmpFile // *os.File → no pipe, no daemon-inherited write-end
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("runsc list: %w", err)
	}

	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seeking list output: %w", err)
	}
	data, err := io.ReadAll(tmpFile)
	if err != nil {
		return nil, fmt.Errorf("reading list output: %w", err)
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || string(data) == "null" {
		return nil, nil
	}
	var states []ContainerState
	if err := json.Unmarshal(data, &states); err != nil {
		return nil, fmt.Errorf("parsing runsc list output %q: %w", string(data), err)
	}
	return states, nil
}

// Kill sends a signal (e.g. "TERM") to a container's init process via the
// runsc control RPC. Unlike Delete, this does NOT SIGKILL the sandbox process:
// it signals the application inside, allowing it to shut down gracefully. This
// matters for determinism reporting: when the root (sandbox) container runs a
// never-exiting service (e.g. a database), a graceful TERM lets the sentry
// reach its clean-exit path (Loader.WaitExit) and emit the
// "DetVisor: determinism digest" log line before teardown. A subsequent
// Delete (SIGKILL) would skip that emit point entirely.
//
// It is best-effort: errors (e.g. container already gone) are returned but
// callers typically log-and-continue.
func (c *Config) Kill(containerID, signal string) error {
	args := append(c.globalFlags(), "kill", containerID, signal)
	if err := runCmd(c.RunscPath, args...); err != nil {
		return fmt.Errorf("runsc kill %q %s: %w", containerID, signal, err)
	}
	return nil
}

// Delete force-deletes a container. It is safe to call even if the container
// is not running or does not exist (best-effort cleanup).
func (c *Config) Delete(containerID string) error {
	args := append(c.globalFlags(), "delete", "--force", containerID)
	if err := runCmd(c.RunscPath, args...); err != nil {
		return fmt.Errorf("runsc delete %q: %w", containerID, err)
	}
	return nil
}

// Logs starts streaming the logs for a container, labelling each line with the
// given service name. It returns immediately; streaming happens in a goroutine.
// When the container exits the goroutine stops. Use the returned done channel
// to wait for log streaming to finish.
//
// Judgment call: runsc does not expose a `logs` subcommand in all versions.
// We instead use `runsc debug --delay=0 <id>` which streams the container's
// stdout/stderr on some versions, or we fall back to attaching pipes to the
// create/start subprocess. The actual log streaming here is a best-effort
// prefix-label forwarding from the container's stdio which the caller wired up
// at process creation time (see lifecycle.go). This function is provided as a
// helper for future use.
func Logs(serviceName string, r io.Reader, w io.Writer) (done <-chan struct{}) {
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			fmt.Fprintf(w, "[%s] %s\n", serviceName, scanner.Text())
		}
	}()
	return ch
}

// RunAttached runs runsc with the given arguments and streams its combined
// stdout+stderr, labelling each line with the service name. It returns when
// the process exits. Use this for the root container so we can see its output.
func (c *Config) RunAttached(serviceName string, extraArgs ...string) error {
	args := append(c.globalFlags(), extraArgs...)
	cmd := exec.Command(c.RunscPath, args...)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe for %q: %w", serviceName, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("stderr pipe for %q: %w", serviceName, err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting runsc for %q: %w", serviceName, err)
	}

	outDone := Logs(serviceName+"/stdout", stdout, os.Stdout)
	errDone := Logs(serviceName+"/stderr", stderr, os.Stderr)
	<-outDone
	<-errDone

	return cmd.Wait()
}

// runCmd runs a runsc subcommand, streaming stderr to the caller's stderr and
// capturing stdout. Returns an error if the command fails.
//
// IMPORTANT: cmd.Stdout must be an *os.File, NOT a *bytes.Buffer or any other
// non-file io.Writer. When cmd.Stdout is not an *os.File, os/exec creates an
// os.Pipe and a copy goroutine; cmd.Run()/Wait() then blocks until ALL write
// ends of that pipe are closed. `runsc create` forks long-lived sandbox and
// gofer daemons that inherit the pipe's write-fd and never close it, causing
// runCmd to hang indefinitely. Using a real *os.File passes the fd directly to
// the child without any pipe, so inherited daemons do not block Wait().
func runCmd(runscPath string, args ...string) error {
	// Use a temp file for stdout so the fd is passed directly to the child
	// process (no os.Pipe, no copy goroutine). Long-lived daemons forked by
	// `runsc create` inherit the fd but closing it on their side has no effect
	// on the orchestrator — Wait() returns as soon as the runsc process itself
	// exits.
	tmpFile, err := os.CreateTemp("", "detvisor-runsc-stdout-*")
	if err != nil {
		return fmt.Errorf("creating temp stdout file: %w", err)
	}
	tmpName := tmpFile.Name()
	defer os.Remove(tmpName)
	defer tmpFile.Close()

	cmd := exec.Command(runscPath, args...)
	cmd.Stdout = tmpFile // *os.File → fd passed directly, no pipe
	cmd.Stderr = os.Stderr
	runErr := cmd.Run()

	// Recover captured stdout for inclusion in any error message.
	var captured string
	if _, seekErr := tmpFile.Seek(0, io.SeekStart); seekErr == nil {
		var buf strings.Builder
		io.Copy(&buf, tmpFile) //nolint:errcheck // best-effort for error message
		captured = strings.TrimSpace(buf.String())
	}

	if runErr != nil {
		return fmt.Errorf("%v (stdout: %s)", runErr, captured)
	}
	return nil
}
