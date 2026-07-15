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

// Package verify implements the determinism-verification harness for
// detvisor-compose.
//
// The harness runs the full compose lifecycle N times (each in its own fresh
// work directory with runsc debug-logging enabled), captures the
// determinism-digest line that runsc emits at sandbox exit, captures each
// service's stdout, then asserts that every run produced an identical digest
// and identical per-service output.
//
// The pure-logic functions (ParseDigestLine, CompareRuns) do not touch the
// filesystem or subprocesses and can be unit-tested without docker/runsc.
package verify

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// DigestResult holds the determinism digest and step count extracted from a
// single sandbox run.
type DigestResult struct {
	// Digest is the 64-bit FNV-1a rolling hash over all scheduler grant
	// decisions in the run, formatted as "0x<16 hex digits>".
	Digest string

	// Steps is the number of scheduler grant decisions (i.e. task-switch steps)
	// in the run.
	Steps uint64
}

// digestLineRE matches the log line emitted by runsc at sandbox exit:
//
//	DetVisor: determinism digest=0x9c2e0a8fbe7144b8 steps=735
//
// The pattern is anchored at "DetVisor: determinism digest=" so it works
// whether the log line has a timestamp prefix (runsc debug-log format) or not.
var digestLineRE = regexp.MustCompile(`DetVisor: determinism digest=(0x[0-9a-fA-F]+) steps=(\d+)`)

// ParseDigestLine scans text line-by-line and returns the DigestResult from
// the first matching "DetVisor: determinism digest=…" line. It returns an
// error if no such line is found.
//
// This function is pure (no I/O) so it can be tested without docker/runsc.
func ParseDigestLine(text string) (DigestResult, error) {
	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := scanner.Text()
		m := digestLineRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		steps, err := strconv.ParseUint(m[2], 10, 64)
		if err != nil {
			return DigestResult{}, fmt.Errorf("parsing steps from %q: %w", line, err)
		}
		return DigestResult{Digest: m[1], Steps: steps}, nil
	}
	if err := scanner.Err(); err != nil {
		return DigestResult{}, fmt.Errorf("scanning log text: %w", err)
	}
	return DigestResult{}, fmt.Errorf("no 'DetVisor: determinism digest' line found in log output")
}

// RunResult holds all captured outputs from a single verify run.
type RunResult struct {
	// RunIndex is the 1-based run number (for display).
	RunIndex int

	// WorkDir is the temporary work directory used for this run.
	WorkDir string

	// Digest is the determinism digest parsed from the runsc debug log.
	// If DigestAbsent is true, this field is zero-valued and must not be
	// used for comparison.
	Digest DigestResult

	// DigestAbsent is true when the "DetVisor: determinism digest" line was
	// not found in the debug log (e.g. a never-exiting root service that was
	// force-deleted before the sentry reached its clean-exit path). When true,
	// the digest comparison is skipped and determinism is asserted solely via
	// per-service stdout byte-equality.
	DigestAbsent bool

	// ServiceStdout maps service name → captured stdout text.
	ServiceStdout map[string]string
}

// MismatchError is returned by CompareRuns when the N runs are not identical.
type MismatchError struct {
	// Detail describes what differed.
	Detail string
}

func (e *MismatchError) Error() string { return "determinism mismatch: " + e.Detail }

// CompareRuns asserts that all RunResults have identical digests (when present)
// and identical per-service stdout. It returns nil if all runs are identical.
// If any run has DigestAbsent set, the digest comparison is skipped for that
// run and determinism is asserted solely via per-service stdout byte-equality.
// If any mismatch is found it returns a *MismatchError describing the first
// discrepancy.
//
// This function is pure (no I/O) so it can be tested without docker/runsc.
func CompareRuns(runs []RunResult) error {
	if len(runs) == 0 {
		return fmt.Errorf("no runs to compare")
	}
	ref := runs[0]

	for _, r := range runs[1:] {
		// Only compare digests when both runs have a digest present.
		if !ref.DigestAbsent && !r.DigestAbsent {
			if r.Digest.Digest != ref.Digest.Digest {
				return &MismatchError{
					Detail: fmt.Sprintf("run %d digest %s != run %d digest %s",
						r.RunIndex, r.Digest.Digest,
						ref.RunIndex, ref.Digest.Digest),
				}
			}
			if r.Digest.Steps != ref.Digest.Steps {
				return &MismatchError{
					Detail: fmt.Sprintf("run %d steps %d != run %d steps %d",
						r.RunIndex, r.Digest.Steps,
						ref.RunIndex, ref.Digest.Steps),
				}
			}
		}
		// Compare per-service stdout.
		for svc, refOut := range ref.ServiceStdout {
			rOut, ok := r.ServiceStdout[svc]
			if !ok {
				return &MismatchError{
					Detail: fmt.Sprintf("run %d missing stdout for service %q (run %d had it)",
						r.RunIndex, svc, ref.RunIndex),
				}
			}
			if rOut != refOut {
				return &MismatchError{
					Detail: fmt.Sprintf("service %q stdout differs between run %d and run %d",
						svc, ref.RunIndex, r.RunIndex),
				}
			}
		}
		// Check for services present in r but not in ref (shouldn't happen, but
		// be defensive).
		for svc := range r.ServiceStdout {
			if _, ok := ref.ServiceStdout[svc]; !ok {
				return &MismatchError{
					Detail: fmt.Sprintf("run %d has stdout for service %q but run %d does not",
						r.RunIndex, svc, ref.RunIndex),
				}
			}
		}
	}
	return nil
}

// ScanDebugLogDir scans a directory for runsc debug log files and returns
// the text of all log files concatenated. The debug-log dir typically
// contains files named runsc.log.<timestamp>.<command>.txt. We read all
// files ending in ".txt" (or all files if none end in .txt).
//
// Returns an error if the directory cannot be read or is empty.
func ScanDebugLogDir(logDir string) (string, error) {
	var sb strings.Builder
	found := false

	err := filepath.WalkDir(logDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			// Non-fatal: skip unreadable files.
			return nil
		}
		found = true
		sb.Write(data)
		sb.WriteByte('\n')
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("walking debug log dir %q: %w", logDir, err)
	}
	if !found {
		return "", fmt.Errorf("no log files found in debug log dir %q", logDir)
	}
	return sb.String(), nil
}

// PrintReport prints a human-readable verification report to stdout.
// It always prints each run's digest and step count. On failure it also
// prints service stdout diffs.
func PrintReport(runs []RunResult, err error) {
	fmt.Println("detvisor-compose verify — determinism report")
	fmt.Println(strings.Repeat("-", 60))

	for _, r := range runs {
		if r.DigestAbsent {
			fmt.Printf("  run %d: digest=<absent>  workdir=%s\n",
				r.RunIndex, r.WorkDir)
		} else {
			fmt.Printf("  run %d: digest=%s steps=%d  workdir=%s\n",
				r.RunIndex, r.Digest.Digest, r.Digest.Steps, r.WorkDir)
		}
	}
	fmt.Println(strings.Repeat("-", 60))

	if err == nil {
		fmt.Println("PASS — all runs are deterministically identical")
	} else {
		fmt.Printf("FAIL — %v\n", err)
		// Print per-service stdout for each run to aid debugging.
		fmt.Println("\nPer-service stdout per run:")
		for _, r := range runs {
			fmt.Printf("\n  === run %d ===\n", r.RunIndex)
			for svc, out := range r.ServiceStdout {
				fmt.Printf("    [%s]:\n", svc)
				for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
					fmt.Printf("      %s\n", line)
				}
			}
		}
	}
}
