// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss10

import (
	"crypto/rand"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
)

// parallelFor assigns disjoint index ranges dynamically to a bounded set of
// workers so heterogeneous cores never stall on straggler chunks.
// Returning is a barrier before any parent level reads the completed children.
func parallelFor(count, workers int, fn func(int)) {
	if count == 0 {
		return
	}
	if workers <= 0 {
		workers = runtime.NumCPU()
	}
	if workers > count {
		workers = count
	}
	if workers == 1 {
		for i := range count {
			fn(i)
		}
		return
	}
	chunk := count / (workers * 8)
	if chunk < 1 {
		chunk = 1
	} else if chunk > 64 {
		chunk = 64
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				start := int(next.Add(int64(chunk))) - chunk
				if start >= count {
					return
				}
				end := start + chunk
				if end > count {
					end = count
				}
				for i := start; i < end; i++ {
					fn(i)
				}
			}
		})
	}
	wg.Wait()
}

// GenerateTreeParallel builds a complete tree in RAM. Each seed must be N bytes.
// Seeds must never have been used by another signer, including a closed signer.
// Nonpositive workers selects runtime.NumCPU(). Only heights 10 and 16 are valid.
func GenerateTreeParallel(skSeed, skPRF, pubSeed []byte, height uint32, workers int) (*RAMTreeSigner, error) {
	oid := oidForHeight(height)
	if oid == 0 || len(skSeed) != N || len(skPRF) != N || len(pubSeed) != N {
		return nil, ErrInvalidParameters
	}
	s := &RAMTreeSigner{oid: oid, height: height, lastSignedIdx: -1}
	copy(s.skSeed[:], skSeed)
	copy(s.skPRF[:], skPRF)
	copy(s.pubSeed[:], pubSeed)
	leaves := 1 << height
	// Heap indexing: root is node 1, leaves start at node 2^height.
	s.tree = make([]byte, 2*leaves*N)
	parallelFor(leaves, workers, func(i int) {
		pk := wotsPK(s.skSeed, s.pubSeed, uint32(i))
		leaf := lTree(&pk, s.pubSeed, uint32(i))
		copy(s.tree[(leaves+i)*N:], leaf[:])
	})
	for level, count := uint32(0), leaves/2; count > 0; level, count = level+1, count/2 {
		parallelFor(count, workers, func(i int) {
			pos := count + i
			var a address
			a.set(3, 2)
			a.set(5, level)
			a.set(6, uint32(i))
			parent := randHash(node(s.tree[2*pos*N:(2*pos+1)*N]), node(s.tree[(2*pos+1)*N:(2*pos+2)*N]), s.pubSeed, a)
			copy(s.tree[pos*N:], parent[:])
		})
	}
	copy(s.root[:], s.tree[N:2*N])
	return s, nil
}

// GenerateRandomTreeParallel generates independent seeds using crypto/rand and
// builds a fresh RAM-only signer. No key material is persisted.
func GenerateRandomTreeParallel(height uint32, workers int) (*RAMTreeSigner, error) {
	if oidForHeight(height) == 0 {
		return nil, ErrInvalidParameters
	}
	var seeds [3 * N]byte
	defer clear(seeds[:])
	// Read the random source directly so reader failures can be returned.
	// crypto/rand.Read terminates the process on failure in Go 1.26.
	if _, err := io.ReadFull(rand.Reader, seeds[:]); err != nil {
		return nil, err
	}
	return GenerateTreeParallel(seeds[:N], seeds[N:2*N], seeds[2*N:], height, workers)
}
