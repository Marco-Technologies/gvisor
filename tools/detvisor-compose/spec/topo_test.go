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

package spec

import (
	"strings"
	"testing"
)

func names(svcs []Service) []string {
	out := make([]string, len(svcs))
	for i, s := range svcs {
		out[i] = s.Name
	}
	return out
}

func joinNames(svcs []Service) string {
	return strings.Join(names(svcs), " ")
}

func TestTopoSort_NoDeps(t *testing.T) {
	svcs := []Service{
		{Name: "a", Image: "img"},
		{Name: "b", Image: "img"},
		{Name: "c", Image: "img"},
	}
	got, err := TopoSort(svcs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// With no deps, original order must be preserved (stable tiebreaker).
	want := "a b c"
	if joinNames(got) != want {
		t.Errorf("got order %q, want %q", joinNames(got), want)
	}
}

func TestTopoSort_LinearChain(t *testing.T) {
	// c depends on b; b depends on a => order must be a, b, c.
	svcs := []Service{
		{Name: "c", Image: "img", DependsOn: []string{"b"}},
		{Name: "a", Image: "img"},
		{Name: "b", Image: "img", DependsOn: []string{"a"}},
	}
	got, err := TopoSort(svcs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	result := names(got)
	// a must come before b; b must come before c.
	pos := func(name string) int {
		for i, n := range result {
			if n == name {
				return i
			}
		}
		return -1
	}
	if pos("a") > pos("b") {
		t.Errorf("a must come before b; got order %v", result)
	}
	if pos("b") > pos("c") {
		t.Errorf("b must come before c; got order %v", result)
	}
}

func TestTopoSort_DiamondDep(t *testing.T) {
	//   a
	//  / \
	// b   c
	//  \ /
	//   d
	// d depends on b and c; b and c depend on a.
	svcs := []Service{
		{Name: "d", Image: "img", DependsOn: []string{"b", "c"}},
		{Name: "b", Image: "img", DependsOn: []string{"a"}},
		{Name: "c", Image: "img", DependsOn: []string{"a"}},
		{Name: "a", Image: "img"},
	}
	got, err := TopoSort(svcs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	result := names(got)
	pos := func(name string) int {
		for i, n := range result {
			if n == name {
				return i
			}
		}
		return -1
	}
	if pos("a") > pos("b") {
		t.Errorf("a must come before b; got %v", result)
	}
	if pos("a") > pos("c") {
		t.Errorf("a must come before c; got %v", result)
	}
	if pos("b") > pos("d") {
		t.Errorf("b must come before d; got %v", result)
	}
	if pos("c") > pos("d") {
		t.Errorf("c must come before d; got %v", result)
	}
}

func TestTopoSort_CycleDetected(t *testing.T) {
	// a → b → c → a (cycle)
	svcs := []Service{
		{Name: "a", Image: "img", DependsOn: []string{"c"}},
		{Name: "b", Image: "img", DependsOn: []string{"a"}},
		{Name: "c", Image: "img", DependsOn: []string{"b"}},
	}
	_, err := TopoSort(svcs)
	if err == nil {
		t.Fatal("expected cycle error, got nil")
	}
	if !strings.Contains(err.Error(), "cycle") {
		t.Errorf("expected error containing 'cycle', got: %v", err)
	}
}

func TestTopoSort_SelfDep_ReportedByCycle(t *testing.T) {
	// validate() catches self-dep before TopoSort, but TopoSort should also
	// handle it gracefully (treating it as a cycle).
	svcs := []Service{
		{Name: "a", Image: "img", DependsOn: []string{"a"}},
	}
	_, err := TopoSort(svcs)
	if err == nil {
		t.Fatal("expected error for self-dependency cycle, got nil")
	}
}

func TestTopoSort_StableOrder(t *testing.T) {
	// Two independent services: original index order must be preserved.
	svcs := []Service{
		{Name: "z", Image: "img"},
		{Name: "a", Image: "img"},
	}
	got, err := TopoSort(svcs)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// z comes first (index 0 in input) even though 'a' < 'z' lexicographically.
	if got[0].Name != "z" || got[1].Name != "a" {
		t.Errorf("expected original order z,a; got %v", names(got))
	}
}

func TestValidate_DuplicateName(t *testing.T) {
	data := []byte(`{"services":[{"name":"a","image":"img"},{"name":"a","image":"img2"}]}`)
	_, err := Parse(data)
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("expected duplicate name error, got: %v", err)
	}
}

func TestValidate_UnknownDep(t *testing.T) {
	data := []byte(`{"services":[{"name":"a","image":"img","depends_on":["missing"]}]}`)
	_, err := Parse(data)
	if err == nil || !strings.Contains(err.Error(), "unknown service") {
		t.Errorf("expected unknown service error, got: %v", err)
	}
}

func TestValidate_EmptyServices(t *testing.T) {
	data := []byte(`{"services":[]}`)
	_, err := Parse(data)
	if err == nil {
		t.Error("expected error for empty services, got nil")
	}
}

func TestValidate_MissingImage(t *testing.T) {
	data := []byte(`{"services":[{"name":"a"}]}`)
	_, err := Parse(data)
	if err == nil || !strings.Contains(err.Error(), "image is required") {
		t.Errorf("expected image required error, got: %v", err)
	}
}
