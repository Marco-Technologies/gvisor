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

// Binary detvisor-compose translates a compose-style JSON spec into a single
// shared deterministic gVisor sandbox in which all services share one sentry
// kernel (one scheduler, one virtual clock, one netstack).
//
// Usage:
//
//	detvisor-compose up   -f <spec.json> [--seed N] [--runsc PATH] [--workdir DIR]
//	detvisor-compose down -f <spec.json> [--workdir DIR] [--runsc PATH]
//
// The spec format is documented in tools/detvisor-compose/spec/spec.go and a
// sample spec is provided in tools/detvisor-compose/sample.json.
package main

import (
	"flag"
	"fmt"
	"os"

	"gvisor.dev/gvisor/tools/detvisor-compose/lifecycle"
)

const usageText = `detvisor-compose — multi-container deterministic gVisor orchestrator

Usage:
  detvisor-compose up     -f <spec.json> [--seed N] [--runsc PATH] [--workdir DIR] [--privileged] [--abort-on-exit]
  detvisor-compose down   -f <spec.json> --workdir DIR [--runsc PATH]
  detvisor-compose verify -f <spec.json> [--runs N] [--seed S] [--runsc PATH] [--privileged]
  detvisor-compose ps     -f <spec.json> --workdir DIR [--runsc PATH]

Commands:
  up      Build OCI bundles from Docker images and launch all services in a
          single shared deterministic gVisor sandbox. Each service's stdout and
          stderr are streamed live, line-by-line, prefixed with the service
          name. Blocks until all services exit (or, with --abort-on-exit, until
          the FIRST service exits) or until SIGINT/SIGTERM is received.
          Ctrl-C triggers a clean teardown (all containers deleted in reverse
          order); a second Ctrl-C hard-exits immediately.
          Multi-container or networked specs require --privileged (root) runsc
          (see --privileged).

  down    Force-delete all containers and remove the work directory. Requires
          the same --workdir used during 'up'.

  ps      List each service's container ID and runsc status (running/stopped/
          not found) by querying the runsc state directory. Requires the same
          --workdir used during 'up'.

  verify  Run the spec N times (default 2) with runsc debug-logging enabled and
          assert determinism invariants: identical digest+steps and identical
          per-service stdout across all runs. Prints a PASS/FAIL report.
          Requires privileged (root) runsc for multi-container or networked
          specs (see --privileged).

Flags (shared):
  -f / --file     Path to the JSON spec file. Required.
  --runsc         Path to the runsc binary. Default: DETVISOR_RUNSC env var,
                  then bazel-bin/runsc/runsc_/runsc, then runsc on PATH.
  --workdir       Work directory for OCI bundles and runsc state. 'up' creates
                  a temp dir if omitted; 'down' requires it explicitly.
  --seed          Seed override (uint64). Overrides the spec's 'seed' field.

Flags (up and verify):
  --privileged    Use privileged (non-rootless) runsc with --network=none.
                  All containers in the sandbox share one loopback netstack and
                  reach each other on 127.0.0.1 with no host veth pair.
                  Required for multi-container specs. Must be run as root.
                  Without it, only single-service specs are supported
                  (rootless, --network=none).

Flags (up only):
  --abort-on-exit Return as soon as ANY service container exits, then
                  force-delete all remaining containers (like docker-compose
                  --abort-on-container-exit). The exit status reflects the
                  first-exiting service. Use this for a server+client spec
                  where the server runs forever in the foreground (e.g. a
                  database): the run terminates when the client job finishes
                  instead of hanging on the never-exiting server.

Flags (verify only):
  --runs          Number of runs to execute and compare. Default: 2.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(1)
	}

	cmd := os.Args[1]
	switch cmd {
	case "up":
		runUp(os.Args[2:])
	case "down":
		runDown(os.Args[2:])
	case "verify":
		runVerify(os.Args[2:])
	case "ps", "status":
		runPS(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Print(usageText)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usageText)
		os.Exit(1)
	}
}

func runUp(args []string) {
	fs := flag.NewFlagSet("up", flag.ExitOnError)
	specFile := fs.String("f", "", "path to the JSON spec file (required)")
	fs.StringVar(specFile, "file", "", "path to the JSON spec file (required)")
	seed := fs.Uint64("seed", 0, "determinism seed (overrides spec)")
	runscPath := fs.String("runsc", lifecycle.DefaultRunscPath(), "path to runsc binary")
	workDir := fs.String("workdir", "", "work directory (default: temp dir)")
	privileged := fs.Bool("privileged", false, "use privileged (non-rootless) runsc with --network=none; all containers share one loopback netstack, no host veth (required for multi-container/networked specs; must be root)")
	abortOnExit := fs.Bool("abort-on-exit", false, "return as soon as ANY service exits, then tear down the rest (like docker-compose --abort-on-container-exit); useful for server+client specs where the server never exits")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "up: %v\n", err)
		os.Exit(1)
	}
	if *specFile == "" {
		fmt.Fprintln(os.Stderr, "up: -f <spec.json> is required")
		fs.Usage()
		os.Exit(1)
	}

	opts := lifecycle.UpOptions{
		SpecPath:    *specFile,
		WorkDir:     *workDir,
		RunscPath:   *runscPath,
		Seed:        *seed,
		Privileged:  *privileged,
		AbortOnExit: *abortOnExit,
	}
	if err := lifecycle.Up(opts); err != nil {
		fmt.Fprintf(os.Stderr, "up: %v\n", err)
		os.Exit(1)
	}
}

func runVerify(args []string) {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	specFile := fs.String("f", "", "path to the JSON spec file (required)")
	fs.StringVar(specFile, "file", "", "path to the JSON spec file (required)")
	runs := fs.Int("runs", 2, "number of runs to execute and compare")
	seed := fs.Uint64("seed", 0, "determinism seed (overrides spec)")
	runscPath := fs.String("runsc", lifecycle.DefaultRunscPath(), "path to runsc binary")
	privileged := fs.Bool("privileged", false, "use privileged (non-rootless) runsc with --network=none; all containers share one loopback netstack, no host veth")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "verify: %v\n", err)
		os.Exit(1)
	}
	if *specFile == "" {
		fmt.Fprintln(os.Stderr, "verify: -f <spec.json> is required")
		fs.Usage()
		os.Exit(1)
	}

	opts := lifecycle.VerifyOptions{
		SpecPath:   *specFile,
		Runs:       *runs,
		Seed:       *seed,
		RunscPath:  *runscPath,
		Privileged: *privileged,
	}
	if err := lifecycle.Verify(opts); err != nil {
		fmt.Fprintf(os.Stderr, "verify: %v\n", err)
		os.Exit(1)
	}
}

func runPS(args []string) {
	fs := flag.NewFlagSet("ps", flag.ExitOnError)
	specFile := fs.String("f", "", "path to the JSON spec file (required)")
	fs.StringVar(specFile, "file", "", "path to the JSON spec file (required)")
	workDir := fs.String("workdir", "", "work directory used during 'up' (required)")
	runscPath := fs.String("runsc", lifecycle.DefaultRunscPath(), "path to runsc binary")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "ps: %v\n", err)
		os.Exit(1)
	}
	if *specFile == "" {
		fmt.Fprintln(os.Stderr, "ps: -f <spec.json> is required")
		fs.Usage()
		os.Exit(1)
	}

	opts := lifecycle.PSOptions{
		SpecPath:  *specFile,
		WorkDir:   *workDir,
		RunscPath: *runscPath,
	}
	if err := lifecycle.PS(opts); err != nil {
		fmt.Fprintf(os.Stderr, "ps: %v\n", err)
		os.Exit(1)
	}
}

func runDown(args []string) {
	fs := flag.NewFlagSet("down", flag.ExitOnError)
	specFile := fs.String("f", "", "path to the JSON spec file (required)")
	fs.StringVar(specFile, "file", "", "path to the JSON spec file (required)")
	workDir := fs.String("workdir", "", "work directory used during 'up' (required)")
	runscPath := fs.String("runsc", lifecycle.DefaultRunscPath(), "path to runsc binary")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "down: %v\n", err)
		os.Exit(1)
	}
	if *specFile == "" {
		fmt.Fprintln(os.Stderr, "down: -f <spec.json> is required")
		fs.Usage()
		os.Exit(1)
	}

	opts := lifecycle.DownOptions{
		SpecPath:  *specFile,
		WorkDir:   *workDir,
		RunscPath: *runscPath,
	}
	if err := lifecycle.Down(opts); err != nil {
		fmt.Fprintf(os.Stderr, "down: %v\n", err)
		os.Exit(1)
	}
}
