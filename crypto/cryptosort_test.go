// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package crypto

import (
	"bytes"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-core/v2/pkg/enc"
	"github.com/stretchr/testify/assert"
)

func TestCryptoSort(t *testing.T) {
	var hashes [][]byte
	var hashescp [][]byte
	for i := 100000; i < 100100; i++ {
		ii := make([]byte, 8)
		enc.MachineEndian.PutUint64(ii, uint64(i))
		h := hash.Hash256b(ii)
		hashes = append(hashes, h[:])
		hashescp = append(hashescp, h[:])
	}

	Sort(hashes, 481)

	same := true
	for i, s := range hashes {
		if !bytes.Equal(s, hashescp[i]) {
			same = false
			break
		}
	}
	assert.False(t, same)
}

func TestCryptoSortPreservesBackingBytes(t *testing.T) {
	backing := bytes.Repeat([]byte{0x5a}, 128)
	first, second := backing[:32], backing[32:64]
	first[0], second[0] = 1, 2
	want := bytes.Clone(backing)
	hashes := [][]byte{first, second}
	Sort(hashes, 481)
	assert.Equal(t, want, backing)

	independent := [][]byte{bytes.Clone(first), bytes.Clone(second)}
	Sort(independent, 481)
	assert.Equal(t, independent, hashes)
}

func TestCryptoSortCandidates(t *testing.T) {
	var candidates []string
	var candidatesCp []string
	for i := 100000; i < 100100; i++ {
		ii := make([]byte, 8)
		enc.MachineEndian.PutUint64(ii, uint64(i))
		h := hash.Hash256b(ii)
		candidates = append(candidates, string(h[:]))
		candidatesCp = append(candidatesCp, string(h[:]))
	}

	SortCandidates(candidates, 481, CryptoSeed)

	same := true
	for i, s := range candidates {
		if s != candidatesCp[i] {
			same = false
			break
		}
	}
	assert.False(t, same)
}
