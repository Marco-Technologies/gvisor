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

package detsched

// prng is a deterministic pseudo-random number generator based on the
// SplitMix64 algorithm by Sebastiano Vigna (2015).
//
// SplitMix64 is chosen for the following reasons:
//
//   - It is a single-file, dependency-free, 64-bit PRNG with no external
//     tables or state beyond one uint64. This keeps the Scheduler small and
//     makes the state trivially serialisable for record/replay.
//   - Its output passes BigCrush and PractRand; quality is more than
//     sufficient for interleaving selection.
//   - The update is a bijection on uint64, so it has the full period 2^64 with
//     no degenerate fixed-points.
//   - It is trivially seeded from a single uint64, matching the DetVisor
//     seed model.
//
// Unlike math/rand/v2's ChaCha8 or PCG, SplitMix64 does not require
// importing the standard library's crypto/subtle or 256 bytes of key state.
// That keeps this package's footprint minimal, which is important for a
// low-level primitive that must not import pkg/sentry/kernel.
//
// SplitMix64 reference: https://prng.di.unimi.it/splitmix64.c
type prng struct {
	state uint64
}

// newPRNG returns a new prng seeded with the given value.
func newPRNG(seed uint64) prng {
	return prng{state: seed}
}

// Uint64 advances the generator and returns the next pseudo-random uint64.
// It is a pure function of the receiver's state — no host entropy is consumed.
func (p *prng) Uint64() uint64 {
	p.state += 0x9e3779b97f4a7c15
	z := p.state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// Intn returns a pseudo-random int in the half-open interval [0, n).
// n must be positive; the caller is responsible for enforcing this.
func (p *prng) Intn(n int) int {
	if n <= 0 {
		panic("detsched: Intn called with non-positive n")
	}
	// Use rejection sampling to avoid modulo bias.
	threshold := (1 << 63) - (1<<63)%uint64(n)
	for {
		v := p.Uint64() >> 1 // keep sign bit clear
		if v < threshold {
			return int(v % uint64(n))
		}
	}
}
