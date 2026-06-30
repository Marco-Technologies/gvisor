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

import (
	"bytes"
	"sync"
	"testing"
)

// TestDetReaderReproducible verifies that two detReaders constructed with the
// same seed produce an identical byte stream.
func TestDetReaderReproducible(t *testing.T) {
	const seed = uint64(0xdeadbeefcafe1234)
	const size = 4096

	r1 := newDetReader(seed)
	r2 := newDetReader(seed)

	buf1 := make([]byte, size)
	buf2 := make([]byte, size)

	if n, err := r1.Read(buf1); n != size || err != nil {
		t.Fatalf("r1.Read: got (%d, %v), want (%d, nil)", n, err, size)
	}
	if n, err := r2.Read(buf2); n != size || err != nil {
		t.Fatalf("r2.Read: got (%d, %v), want (%d, nil)", n, err, size)
	}

	if !bytes.Equal(buf1, buf2) {
		t.Error("same seed produced different byte streams")
	}
}

// TestDetReaderDifferentSeeds verifies that two detReaders with different
// seeds produce distinct byte streams.
func TestDetReaderDifferentSeeds(t *testing.T) {
	const size = 64

	r1 := newDetReader(0x1111111111111111)
	r2 := newDetReader(0x2222222222222222)

	buf1 := make([]byte, size)
	buf2 := make([]byte, size)

	if _, err := r1.Read(buf1); err != nil {
		t.Fatalf("r1.Read: %v", err)
	}
	if _, err := r2.Read(buf2); err != nil {
		t.Fatalf("r2.Read: %v", err)
	}

	if bytes.Equal(buf1, buf2) {
		t.Error("different seeds produced identical byte streams")
	}
}

// TestDetReaderSequential verifies that sequential Read calls on a single
// detReader produce a consistent, concatenated stream — i.e., the stream
// does not reset between calls.
func TestDetReaderSequential(t *testing.T) {
	const seed = uint64(0xabcdef0123456789)
	const half = 512

	// Read 1024 bytes in one shot.
	rOne := newDetReader(seed)
	full := make([]byte, half*2)
	if _, err := rOne.Read(full); err != nil {
		t.Fatalf("single Read: %v", err)
	}

	// Read the same 1024 bytes as two consecutive 512-byte reads.
	rTwo := newDetReader(seed)
	p1 := make([]byte, half)
	p2 := make([]byte, half)
	if _, err := rTwo.Read(p1); err != nil {
		t.Fatalf("first Read: %v", err)
	}
	if _, err := rTwo.Read(p2); err != nil {
		t.Fatalf("second Read: %v", err)
	}
	split := append(p1, p2...)

	if !bytes.Equal(full, split) {
		t.Error("sequential reads do not match single large read")
	}
}

// TestDetReaderConcurrent verifies that concurrent reads from a single
// detReader do not panic or race (use -race to detect data races).
// It also verifies that the total bytes read equals the requested amount.
func TestDetReaderConcurrent(t *testing.T) {
	const seed = uint64(0x0102030405060708)
	const goroutines = 16
	const readSize = 256

	r := newDetReader(seed)
	var wg sync.WaitGroup
	errs := make(chan string, goroutines)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, readSize)
			n, err := r.Read(buf)
			if err != nil {
				errs <- err.Error()
				return
			}
			if n != readSize {
				errs <- "short read"
			}
		}()
	}

	wg.Wait()
	close(errs)

	for msg := range errs {
		t.Errorf("concurrent Read error: %s", msg)
	}
}

// TestExpandSeed verifies that expandSeed is injective for a few spot-checked
// seeds: distinct uint64 inputs produce distinct 32-byte keys.
func TestExpandSeed(t *testing.T) {
	seeds := []uint64{0, 1, 2, 0xffffffffffffffff, 0xdeadbeef, 0x0102030405060708}
	keys := make(map[[32]byte]uint64)
	for _, s := range seeds {
		k := expandSeed(s)
		if prev, ok := keys[k]; ok {
			t.Errorf("expandSeed collision: seeds %d and %d produced identical keys", prev, s)
		}
		keys[k] = s
	}
}

// TestDetReaderSeedZero verifies that the zero seed still produces a
// non-zero byte stream (guards against degenerate all-zero output).
func TestDetReaderSeedZero(t *testing.T) {
	r := newDetReader(0)
	buf := make([]byte, 32)
	if _, err := r.Read(buf); err != nil {
		t.Fatalf("Read: %v", err)
	}
	allZero := true
	for _, b := range buf {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		t.Error("seed=0 produced all-zero output")
	}
}
