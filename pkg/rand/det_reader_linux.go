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

package rand

// det_reader_linux.go — deterministic entropy source for DetVisor.
//
// WARNING: this is NOT a cryptographically secure random number generator.
// It is designed exclusively for deterministic simulation / testing (DetVisor)
// where reproducibility across runs with the same seed is required.
// It MUST NOT be used in production sandboxes; it is gated by the
// --deterministic boot flag, which must never be set in production.

import (
	"encoding/binary"
	"math/rand/v2"

	"gvisor.dev/gvisor/pkg/sync"
)

// detReader is a deterministic, concurrency-safe io.Reader whose byte stream
// is a pure function of the seed supplied at construction time.
//
// Internally it uses math/rand/v2.ChaCha8 (Go 1.23+), which implements the
// ChaCha8 stream cipher. The 256-bit ChaCha8 key is derived from the 64-bit
// seed by a simple, documented expansion described in expandSeed.
//
// The reader is safe for concurrent use: all state mutations are protected by
// a mutex. Because the intended call pattern (getrandom / /dev/urandom reads)
// issues one large read per call rather than many tiny reads, mutex contention
// is expected to be negligible.
type detReader struct {
	mu  sync.Mutex
	rng *rand.ChaCha8
}

// expandSeed derives a deterministic 32-byte key from a 64-bit seed.
//
// The key is constructed by filling four 64-bit lanes with values derived
// from the seed using the SplitMix64 finaliser, each lane mixed with a
// distinct domain index so that the 32-byte key depends on the seed in a
// non-trivially invertible way. The specific mixing constants are chosen to
// match the existing DetVisor PRNG convention (same finaliser used in
// pkg/sentry/detsched/prng.go).
//
// Lane i is computed as SplitMix64(seed + 0x9e3779b97f4a7c15 * uint64(i+1)).
func expandSeed(seed uint64) [32]byte {
	var key [32]byte
	const phi = uint64(0x9e3779b97f4a7c15)
	for i := 0; i < 4; i++ {
		v := seed + phi*uint64(i+1)
		// SplitMix64 finaliser.
		v = (v ^ (v >> 30)) * 0xbf58476d1ce4e5b9
		v = (v ^ (v >> 27)) * 0x94d049bb133111eb
		v = v ^ (v >> 31)
		binary.LittleEndian.PutUint64(key[i*8:], v)
	}
	return key
}

// newDetReader returns a detReader seeded from seed.
func newDetReader(seed uint64) *detReader {
	key := expandSeed(seed)
	return &detReader{rng: rand.NewChaCha8(key)}
}

// Read implements io.Reader.
//
// Read always fills p completely and never returns an error, matching the
// contract expected by callers of the pkg/rand Reader.
func (d *detReader) Read(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// Fill p in 8-byte chunks via ChaCha8.Uint64, then handle the tail.
	i := 0
	for ; i+8 <= len(p); i += 8 {
		binary.LittleEndian.PutUint64(p[i:], d.rng.Uint64())
	}
	if i < len(p) {
		var tail [8]byte
		binary.LittleEndian.PutUint64(tail[:], d.rng.Uint64())
		copy(p[i:], tail[:])
	}
	return len(p), nil
}

// UseDeterministic replaces the package-level Reader with a deterministic
// keystream reader seeded from seed.
//
// Precondition: UseDeterministic must be called during early boot, before any
// other goroutine or subsystem draws randomness from this package. The caller
// is responsible for ensuring this ordering; a concurrent call to Read while
// UseDeterministic is executing is a data race.
//
// WARNING: See the file-level note in det_reader_linux.go — the resulting
// Reader is NOT cryptographically secure. Only call this when
// --deterministic is set.
func UseDeterministic(seed uint64) {
	Reader = newDetReader(seed)
}

// NewDetReaderForNetstack returns a fresh detReader for use as the netstack
// SecureRNG. It is intentionally separate from the shared package Reader so
// that the netstack RNG stream advances independently and does not consume
// bytes from — or interfere with — the central entropy drawn by getrandom(2),
// ASLR, UUIDs, and other kernel subsystems.
//
// Callers should pass a domain-separated sub-seed (e.g. DetSeed XOR a
// per-subsystem constant) to guarantee the two streams are distinct even when
// DetSeed == 0.
//
// WARNING: NOT cryptographically secure. Only use in deterministic simulation
// mode.
func NewDetReaderForNetstack(subSeed uint64) *detReader {
	return newDetReader(subSeed)
}
