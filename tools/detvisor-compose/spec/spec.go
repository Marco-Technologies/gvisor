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

// Package spec defines and parses the detvisor-compose spec format.
//
// The spec is a JSON file with the following structure:
//
//	{
//	  "seed": 12345,
//	  "services": [
//	    {
//	      "name": "db",
//	      "image": "postgres:17-alpine",
//	      "command": ["postgres", "-c", "listen_addresses="],
//	      "env": {"POSTGRES_PASSWORD": "secret"},
//	      "user": "70:70",
//	      "depends_on": []
//	    },
//	    {
//	      "name": "app",
//	      "image": "busybox:latest",
//	      "command": ["sh", "-c", "sleep 5 && echo done"],
//	      "depends_on": ["db"]
//	    }
//	  ]
//	}
//
// All services share ONE gVisor sandbox (one sentry kernel, one virtual clock,
// one netstack). The seed controls all deterministic behaviour for the sandbox.
package spec

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Spec is the top-level detvisor-compose configuration.
type Spec struct {
	// Seed is the determinism seed passed to runsc --seed. Zero means "use 0".
	Seed uint64 `json:"seed"`

	// Services lists all services to run in the shared sandbox. Order in the
	// slice is used as a tiebreaker when topologically sorting by depends_on.
	Services []Service `json:"services"`
}

// Service describes one container within the shared sandbox.
type Service struct {
	// Name is a unique identifier for the service; used as the container ID.
	Name string `json:"name"`

	// Image is a Docker image reference (pulled / exported via docker CLI).
	Image string `json:"image"`

	// Command overrides the image's default entrypoint+cmd. If empty, the
	// image's CMD/ENTRYPOINT is used (extracted from docker inspect).
	Command []string `json:"command,omitempty"`

	// Env supplies additional environment variables (merged with the image
	// defaults from docker inspect).
	Env map[string]string `json:"env,omitempty"`

	// User is an optional "uid" or "uid:gid" string. Overrides the image's
	// default user when non-empty.
	User string `json:"user,omitempty"`

	// DependsOn lists names of services that must be started before this one.
	DependsOn []string `json:"depends_on,omitempty"`

	// Volumes is an optional list of "hostpath:containerpath" bind-mounts.
	// Host paths are bind-mounted read-write into the container.
	Volumes []string `json:"volumes,omitempty"`
}

// Load reads and validates a spec file at path.
func Load(path string) (*Spec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading spec file %q: %w", path, err)
	}
	return Parse(data)
}

// Parse unmarshals and validates a JSON spec.
func Parse(data []byte) (*Spec, error) {
	var s Spec
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parsing spec JSON: %w", err)
	}
	if err := validate(&s); err != nil {
		return nil, fmt.Errorf("invalid spec: %w", err)
	}
	return &s, nil
}

// validate performs structural validation of the spec.
func validate(s *Spec) error {
	if len(s.Services) == 0 {
		return fmt.Errorf("spec must define at least one service")
	}

	names := make(map[string]struct{}, len(s.Services))
	for i, svc := range s.Services {
		if svc.Name == "" {
			return fmt.Errorf("service[%d]: name is required", i)
		}
		if svc.Image == "" {
			return fmt.Errorf("service %q: image is required", svc.Name)
		}
		if _, dup := names[svc.Name]; dup {
			return fmt.Errorf("duplicate service name %q", svc.Name)
		}
		names[svc.Name] = struct{}{}

		for _, v := range svc.Volumes {
			if !strings.Contains(v, ":") {
				return fmt.Errorf("service %q: volume %q must be in host:container format", svc.Name, v)
			}
		}
	}

	// Verify all depends_on references resolve to known service names.
	for _, svc := range s.Services {
		for _, dep := range svc.DependsOn {
			if _, ok := names[dep]; !ok {
				return fmt.Errorf("service %q depends_on unknown service %q", svc.Name, dep)
			}
			if dep == svc.Name {
				return fmt.Errorf("service %q depends on itself", svc.Name)
			}
		}
	}

	return nil
}
