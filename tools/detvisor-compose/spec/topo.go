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
	"fmt"
	"strings"
)

// TopoSort returns the services in a valid launch order: every service appears
// after all of its depends_on entries. The input slice order is used as a
// stable tiebreaker (lower-index services sort earlier among equals). Returns
// an error if a cycle is detected.
func TopoSort(services []Service) ([]Service, error) {
	// Build an index: name → position in original slice.
	index := make(map[string]int, len(services))
	for i, svc := range services {
		index[svc.Name] = i
	}

	// Kahn's algorithm with original-index as tiebreaker.
	// inDegree counts the number of unresolved dependencies per service.
	inDegree := make([]int, len(services))
	// adjOut maps service index → list of service indices that depend on it.
	adjOut := make([][]int, len(services))

	for i, svc := range services {
		for _, dep := range svc.DependsOn {
			depIdx := index[dep]
			adjOut[depIdx] = append(adjOut[depIdx], i)
			inDegree[i]++
		}
	}

	// Initialise queue with all nodes that have no dependencies. We preserve
	// original order by scanning left-to-right.
	var queue []int
	for i := range services {
		if inDegree[i] == 0 {
			queue = append(queue, i)
		}
	}

	result := make([]Service, 0, len(services))
	for len(queue) > 0 {
		// Pop front (lowest original index among ready nodes).
		cur := queue[0]
		queue = queue[1:]
		result = append(result, services[cur])

		// Reduce in-degree for dependents. Collect newly ready nodes, sort
		// them by original index to maintain determinism.
		var newReady []int
		for _, next := range adjOut[cur] {
			inDegree[next]--
			if inDegree[next] == 0 {
				newReady = append(newReady, next)
			}
		}
		// Stable-insert newReady into queue in sorted order.
		for _, nr := range newReady {
			inserted := false
			for j, q := range queue {
				if nr < q {
					queue = append(queue[:j], append([]int{nr}, queue[j:]...)...)
					inserted = true
					break
				}
			}
			if !inserted {
				queue = append(queue, nr)
			}
		}
	}

	if len(result) != len(services) {
		// Cycle detected. Report which services are involved.
		visited := make(map[string]struct{}, len(result))
		for _, svc := range result {
			visited[svc.Name] = struct{}{}
		}
		var cyclic []string
		for _, svc := range services {
			if _, ok := visited[svc.Name]; !ok {
				cyclic = append(cyclic, svc.Name)
			}
		}
		return nil, fmt.Errorf("cycle detected among services: %s", strings.Join(cyclic, ", "))
	}

	return result, nil
}
