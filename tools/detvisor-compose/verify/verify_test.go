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

package verify

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// ParseDigestLine tests
// ---------------------------------------------------------------------------

func TestParseDigestLine_BareFormat(t *testing.T) {
	text := "DetVisor: determinism digest=0x9c2e0a8fbe7144b8 steps=735"
	got, err := ParseDigestLine(text)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Digest != "0x9c2e0a8fbe7144b8" {
		t.Errorf("Digest = %q, want 0x9c2e0a8fbe7144b8", got.Digest)
	}
	if got.Steps != 735 {
		t.Errorf("Steps = %d, want 735", got.Steps)
	}
}

func TestParseDigestLine_WithTimestampPrefix(t *testing.T) {
	// runsc debug-log format includes a timestamp + log level prefix.
	text := "I0101 00:00:01.234567    42 boot.go:1767] DetVisor: determinism digest=0x58b0aabbccddeeff steps=765"
	got, err := ParseDigestLine(text)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Digest != "0x58b0aabbccddeeff" {
		t.Errorf("Digest = %q, want 0x58b0aabbccddeeff", got.Digest)
	}
	if got.Steps != 765 {
		t.Errorf("Steps = %d, want 765", got.Steps)
	}
}

func TestParseDigestLine_MultiLineText(t *testing.T) {
	// Realistic debug-log snippet with many lines; digest line is not first.
	text := strings.Join([]string{
		"I0101 00:00:00.000001    1 loader.go:100] starting sandbox",
		"I0101 00:00:00.001000    1 task_run.go:42] task started",
		"I0101 00:00:01.000000    1 loader.go:1767] DetVisor: determinism digest=0xdeadbeefcafe0000 steps=1000",
		"I0101 00:00:01.001000    1 loader.go:200] sandbox exiting",
	}, "\n")

	got, err := ParseDigestLine(text)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Digest != "0xdeadbeefcafe0000" {
		t.Errorf("Digest = %q, want 0xdeadbeefcafe0000", got.Digest)
	}
	if got.Steps != 1000 {
		t.Errorf("Steps = %d, want 1000", got.Steps)
	}
}

func TestParseDigestLine_NoDigestLine(t *testing.T) {
	text := "I0101 00:00:00.000001    1 loader.go:100] starting sandbox\nsome other log line\n"
	_, err := ParseDigestLine(text)
	if err == nil {
		t.Fatal("expected error for missing digest line, got nil")
	}
	if !strings.Contains(err.Error(), "no 'DetVisor: determinism digest' line") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestParseDigestLine_EmptyText(t *testing.T) {
	_, err := ParseDigestLine("")
	if err == nil {
		t.Fatal("expected error for empty text, got nil")
	}
}

func TestParseDigestLine_OnlyFirstMatch(t *testing.T) {
	// Two digest lines: only the first should be returned.
	text := strings.Join([]string{
		"DetVisor: determinism digest=0x1111111111111111 steps=100",
		"DetVisor: determinism digest=0x2222222222222222 steps=200",
	}, "\n")
	got, err := ParseDigestLine(text)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Digest != "0x1111111111111111" {
		t.Errorf("Digest = %q, want first match 0x1111111111111111", got.Digest)
	}
	if got.Steps != 100 {
		t.Errorf("Steps = %d, want 100", got.Steps)
	}
}

// ---------------------------------------------------------------------------
// CompareRuns tests
// ---------------------------------------------------------------------------

func makeRun(idx int, digest string, steps uint64, svcOut map[string]string) RunResult {
	return RunResult{
		RunIndex:      idx,
		WorkDir:       "/tmp/run" + strings.ReplaceAll(digest, "0x", ""),
		Digest:        DigestResult{Digest: digest, Steps: steps},
		ServiceStdout: svcOut,
	}
}

func TestCompareRuns_AllIdentical(t *testing.T) {
	runs := []RunResult{
		makeRun(1, "0xaaaa", 10, map[string]string{"svc": "hello\n"}),
		makeRun(2, "0xaaaa", 10, map[string]string{"svc": "hello\n"}),
		makeRun(3, "0xaaaa", 10, map[string]string{"svc": "hello\n"}),
	}
	if err := CompareRuns(runs); err != nil {
		t.Errorf("unexpected mismatch: %v", err)
	}
}

func TestCompareRuns_DigestMismatch(t *testing.T) {
	runs := []RunResult{
		makeRun(1, "0xaaaa", 10, map[string]string{"svc": "hello\n"}),
		makeRun(2, "0xbbbb", 10, map[string]string{"svc": "hello\n"}),
	}
	err := CompareRuns(runs)
	if err == nil {
		t.Fatal("expected mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), "digest") {
		t.Errorf("error should mention 'digest': %v", err)
	}
}

func TestCompareRuns_StepsMismatch(t *testing.T) {
	runs := []RunResult{
		makeRun(1, "0xaaaa", 10, map[string]string{"svc": "hello\n"}),
		makeRun(2, "0xaaaa", 99, map[string]string{"svc": "hello\n"}),
	}
	err := CompareRuns(runs)
	if err == nil {
		t.Fatal("expected mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), "steps") {
		t.Errorf("error should mention 'steps': %v", err)
	}
}

func TestCompareRuns_ServiceStdoutMismatch(t *testing.T) {
	runs := []RunResult{
		makeRun(1, "0xaaaa", 10, map[string]string{"client": "response: FOO\n"}),
		makeRun(2, "0xaaaa", 10, map[string]string{"client": "response: BAR\n"}),
	}
	err := CompareRuns(runs)
	if err == nil {
		t.Fatal("expected mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), "client") {
		t.Errorf("error should mention service 'client': %v", err)
	}
}

func TestCompareRuns_MissingService(t *testing.T) {
	runs := []RunResult{
		makeRun(1, "0xaaaa", 10, map[string]string{"client": "hi\n", "server": "ok\n"}),
		makeRun(2, "0xaaaa", 10, map[string]string{"client": "hi\n"}), // server missing
	}
	err := CompareRuns(runs)
	if err == nil {
		t.Fatal("expected mismatch error for missing service, got nil")
	}
}

func TestCompareRuns_SingleRun(t *testing.T) {
	// A single run always trivially passes.
	runs := []RunResult{
		makeRun(1, "0xaaaa", 10, map[string]string{"svc": "hello\n"}),
	}
	if err := CompareRuns(runs); err != nil {
		t.Errorf("single run should always pass: %v", err)
	}
}

func TestCompareRuns_Empty(t *testing.T) {
	err := CompareRuns(nil)
	if err == nil {
		t.Fatal("expected error for empty runs slice, got nil")
	}
}

// ---------------------------------------------------------------------------
// ScanDebugLogDir tests
// ---------------------------------------------------------------------------

func TestScanDebugLogDir_FindsFiles(t *testing.T) {
	dir := t.TempDir()

	// Write two log files.
	if err := os.WriteFile(filepath.Join(dir, "runsc.log.20240101-000000.000000.boot.txt"),
		[]byte("line1\nDetVisor: determinism digest=0xabcdef1234567890 steps=42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runsc.log.20240101-000000.000001.start.txt"),
		[]byte("line2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	text, err := ScanDebugLogDir(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(text, "DetVisor: determinism digest") {
		t.Error("expected digest line in concatenated output")
	}
	if !strings.Contains(text, "line1") || !strings.Contains(text, "line2") {
		t.Error("expected both log files' content to appear")
	}
}

func TestScanDebugLogDir_EmptyDir(t *testing.T) {
	dir := t.TempDir()
	_, err := ScanDebugLogDir(dir)
	if err == nil {
		t.Fatal("expected error for empty dir, got nil")
	}
	if !strings.Contains(err.Error(), "no log files") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestScanDebugLogDir_NonexistentDir(t *testing.T) {
	_, err := ScanDebugLogDir("/tmp/does-not-exist-detvisor-test-xyz")
	if err == nil {
		t.Fatal("expected error for nonexistent dir, got nil")
	}
}
