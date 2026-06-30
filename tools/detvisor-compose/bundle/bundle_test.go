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

package bundle

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gvisor.dev/gvisor/tools/detvisor-compose/spec"
)

// writeConfigForTest calls the internal writeConfig function with test data and
// returns the parsed config.json as a map for assertion.
func writeConfigForTest(t *testing.T, svc spec.Service, isRoot bool, rootID string, meta *imageMetadata) map[string]any {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := writeConfig(cfgPath, svc, isRoot, rootID, meta, filepath.Join(dir, "rootfs")); err != nil {
		t.Fatalf("writeConfig: %v", err)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("reading config.json: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("parsing config.json: %v", err)
	}
	return m
}

func getAnnotations(t *testing.T, cfg map[string]any) map[string]any {
	t.Helper()
	ann, ok := cfg["annotations"].(map[string]any)
	if !ok {
		t.Fatalf("annotations field missing or wrong type; cfg=%v", cfg)
	}
	return ann
}

func TestAnnotations_RootContainer(t *testing.T) {
	svc := spec.Service{Name: "db", Image: "postgres:17-alpine", Command: []string{"postgres"}}
	meta := &imageMetadata{Env: []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}}
	cfg := writeConfigForTest(t, svc, true, "db", meta)

	ann := getAnnotations(t, cfg)

	// Root: container-type must be "sandbox"; no sandbox-id.
	if got, want := ann[annotationContainerType].(string), containerTypeSandbox; got != want {
		t.Errorf("%s = %q, want %q", annotationContainerType, got, want)
	}
	if _, has := ann[annotationSandboxID]; has {
		t.Errorf("root container must NOT have %s annotation", annotationSandboxID)
	}
	// container-name must equal service name.
	if got := ann[annotationContainerName].(string); got != svc.Name {
		t.Errorf("%s = %q, want %q", annotationContainerName, got, svc.Name)
	}
}

func TestAnnotations_SubContainer(t *testing.T) {
	svc := spec.Service{Name: "app", Image: "busybox:latest", Command: []string{"sh"}}
	meta := &imageMetadata{}
	rootID := "db"
	cfg := writeConfigForTest(t, svc, false, rootID, meta)

	ann := getAnnotations(t, cfg)

	// Sub-container: container-type must be "container"; sandbox-id must be rootID.
	if got, want := ann[annotationContainerType].(string), containerTypeContainer; got != want {
		t.Errorf("%s = %q, want %q", annotationContainerType, got, want)
	}
	if got, want := ann[annotationSandboxID].(string), rootID; got != want {
		t.Errorf("%s = %q, want %q", annotationSandboxID, got, want)
	}
}

func TestProcess_ArgsFromSpec(t *testing.T) {
	svc := spec.Service{
		Name:    "svc",
		Image:   "img",
		Command: []string{"my-cmd", "--flag"},
	}
	meta := &imageMetadata{
		Entrypoint: []string{"/entrypoint.sh"},
		Cmd:        []string{"default"},
	}
	cfg := writeConfigForTest(t, svc, true, "svc", meta)

	process := cfg["process"].(map[string]any)
	argsRaw := process["args"].([]any)
	args := make([]string, len(argsRaw))
	for i, a := range argsRaw {
		args[i] = a.(string)
	}
	want := []string{"my-cmd", "--flag"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %v, want %v", args, want)
	}
}

func TestProcess_ArgsFallbackToImageDefault(t *testing.T) {
	svc := spec.Service{Name: "svc", Image: "img"} // no Command
	meta := &imageMetadata{
		Entrypoint: []string{"/entrypoint.sh"},
		Cmd:        []string{"serve"},
	}
	cfg := writeConfigForTest(t, svc, true, "svc", meta)

	process := cfg["process"].(map[string]any)
	argsRaw := process["args"].([]any)
	args := make([]string, len(argsRaw))
	for i, a := range argsRaw {
		args[i] = a.(string)
	}
	want := []string{"/entrypoint.sh", "serve"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %v, want %v", args, want)
	}
}

func TestProcess_EnvMerge(t *testing.T) {
	svc := spec.Service{
		Name:  "svc",
		Image: "img",
		Env:   map[string]string{"MY_VAR": "override", "NEW_VAR": "new"},
	}
	meta := &imageMetadata{
		Env: []string{"MY_VAR=original", "PATH=/usr/bin"},
	}
	cfg := writeConfigForTest(t, svc, true, "svc", meta)

	process := cfg["process"].(map[string]any)
	envRaw, _ := process["env"].([]any)
	envMap := make(map[string]string)
	for _, e := range envRaw {
		kv := e.(string)
		idx := strings.Index(kv, "=")
		if idx < 0 {
			continue
		}
		envMap[kv[:idx]] = kv[idx+1:]
	}

	if envMap["MY_VAR"] != "override" {
		t.Errorf("MY_VAR = %q, want 'override' (spec override should win)", envMap["MY_VAR"])
	}
	if envMap["NEW_VAR"] != "new" {
		t.Errorf("NEW_VAR = %q, want 'new'", envMap["NEW_VAR"])
	}
	if envMap["PATH"] != "/usr/bin" {
		t.Errorf("PATH = %q, want '/usr/bin' (image default preserved)", envMap["PATH"])
	}
}

func TestProcess_UserNumeric(t *testing.T) {
	svc := spec.Service{Name: "svc", Image: "img", User: "70:70"}
	meta := &imageMetadata{}
	cfg := writeConfigForTest(t, svc, true, "svc", meta)

	process := cfg["process"].(map[string]any)
	user := process["user"].(map[string]any)
	uid := user["uid"].(float64) // JSON numbers decode as float64
	gid := user["gid"].(float64)
	if uid != 70 || gid != 70 {
		t.Errorf("user uid=%v gid=%v, want 70 70", uid, gid)
	}
}

func TestProcess_UserFallbackToImage(t *testing.T) {
	svc := spec.Service{Name: "svc", Image: "img"} // no User in spec
	meta := &imageMetadata{User: "1000:1000"}
	cfg := writeConfigForTest(t, svc, true, "svc", meta)

	process := cfg["process"].(map[string]any)
	user := process["user"].(map[string]any)
	uid := user["uid"].(float64)
	gid := user["gid"].(float64)
	if uid != 1000 || gid != 1000 {
		t.Errorf("user uid=%v gid=%v, want 1000 1000", uid, gid)
	}
}

func TestProcess_UserNonNumericFallsToZero(t *testing.T) {
	// Non-numeric username — we can't do /etc/passwd lookup at bundle-build
	// time, so we expect uid/gid 0.
	svc := spec.Service{Name: "svc", Image: "img"}
	meta := &imageMetadata{User: "postgres"}
	cfg := writeConfigForTest(t, svc, true, "svc", meta)

	process := cfg["process"].(map[string]any)
	user := process["user"].(map[string]any)
	uid := user["uid"].(float64)
	gid := user["gid"].(float64)
	if uid != 0 || gid != 0 {
		t.Errorf("expected uid=gid=0 for non-numeric username, got uid=%v gid=%v", uid, gid)
	}
}

func TestCwdDefault(t *testing.T) {
	svc := spec.Service{Name: "svc", Image: "img"}
	meta := &imageMetadata{} // no WorkingDir
	cfg := writeConfigForTest(t, svc, true, "svc", meta)

	process := cfg["process"].(map[string]any)
	cwd := process["cwd"].(string)
	if cwd != "/" {
		t.Errorf("cwd = %q, want / when image has no WorkingDir", cwd)
	}
}

func TestCwdFromImage(t *testing.T) {
	svc := spec.Service{Name: "svc", Image: "img"}
	meta := &imageMetadata{WorkingDir: "/app"}
	cfg := writeConfigForTest(t, svc, true, "svc", meta)

	process := cfg["process"].(map[string]any)
	cwd := process["cwd"].(string)
	if cwd != "/app" {
		t.Errorf("cwd = %q, want /app", cwd)
	}
}

func TestOCIVersion(t *testing.T) {
	svc := spec.Service{Name: "svc", Image: "img"}
	meta := &imageMetadata{}
	cfg := writeConfigForTest(t, svc, true, "svc", meta)
	if v, ok := cfg["ociVersion"].(string); !ok || v == "" {
		t.Errorf("ociVersion missing or empty")
	}
}

func TestHostnameEqualsServiceName(t *testing.T) {
	svc := spec.Service{Name: "my-service", Image: "img"}
	meta := &imageMetadata{}
	cfg := writeConfigForTest(t, svc, true, "my-service", meta)
	if h := cfg["hostname"].(string); h != svc.Name {
		t.Errorf("hostname = %q, want %q", h, svc.Name)
	}
}

func TestTerminalFalse(t *testing.T) {
	svc := spec.Service{Name: "svc", Image: "img"}
	meta := &imageMetadata{}
	cfg := writeConfigForTest(t, svc, true, "svc", meta)
	process := cfg["process"].(map[string]any)
	if terminal := process["terminal"].(bool); terminal {
		t.Error("terminal must be false for non-interactive containers")
	}
}

func TestMergeEnv_StableOrder(t *testing.T) {
	// The output env slice must be sorted by key for determinism.
	imageEnv := []string{"Z=last", "A=first", "M=middle"}
	overrides := map[string]string{"B": "between"}
	got := mergeEnv(imageEnv, overrides)
	// Expect sorted: A, B, M, Z.
	keys := make([]string, len(got))
	for i, kv := range got {
		keys[i] = strings.SplitN(kv, "=", 2)[0]
	}
	want := []string{"A", "B", "M", "Z"}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("env keys = %v, want %v (sorted)", keys, want)
	}
}

func TestResolveArgs_EmptyFallback(t *testing.T) {
	// When both spec command and image entrypoint/cmd are empty, we fall back
	// to /bin/sh.
	meta := &imageMetadata{}
	args := resolveArgs(nil, meta)
	if len(args) == 0 {
		t.Fatal("expected non-empty args fallback")
	}
	if args[0] != "/bin/sh" {
		t.Errorf("fallback arg = %q, want /bin/sh", args[0])
	}
}
