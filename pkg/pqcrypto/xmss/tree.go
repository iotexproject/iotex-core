// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

import (
	"context"
	"sync"
	"sync/atomic"
)

// The full Merkle tree is stored flat, layer by layer from the leaves up:
// layer j (0 = leaves, h = root) holds 2^(h-j) nodes of n bytes and starts
// at node offset 2^(h+1) - 2^(h-j+1). For h = 16 that is 2^17-1 nodes,
// 3,145,704 bytes. Signing reads its authentication path straight from it.

// treeNodes is the number of nodes in a tree of height h.
func (p *params) treeNodes() int { return 1<<uint(p.h+1) - 1 }

// node returns the node at (layer, index) of the flat tree.
func (p *params) node(tree []byte, layer int, index uint64) *[n]byte {
	off := (uint64(1)<<uint(p.h+1) - uint64(1)<<uint(p.h-layer+1) + index) * n
	return (*[n]byte)(tree[off : off+n])
}

// hashNode computes node (layer, index) from its two children on layer-1.
func (p *params) hashNode(tree []byte, pubSeed *[n]byte, layer int, index uint64) {
	a := address{3: addrTypeHashTree, 5: uint32(layer - 1), 6: uint32(index)}
	*p.node(tree, layer, index) = p.thashH(p.node(tree, layer-1, 2*index), p.node(tree, layer-1, 2*index+1), pubSeed, &a)
}

// buildTree fills tree (treeNodes()*n bytes) from SK_SEED and PUB_SEED.
//
// The leaves are split into 2^split equal subtrees, which up to parallelism
// goroutines build independently, each writing only its own nodes; the top
// split layers (at most 255 nodes) are then hashed serially. buildTree
// returns ctx.Err() if ctx is cancelled at any point before it returns,
// after every goroutine has stopped.
func (p *params) buildTree(ctx context.Context, tree []byte, skSeed, pubSeed *[n]byte, parallelism int) error {
	split := min(p.h, 8)
	jobs := 1 << uint(split)
	sub := p.h - split // height of each subtree
	workers := min(parallelism, jobs)

	var (
		next atomic.Int64
		wg   sync.WaitGroup
	)
	for range workers {
		wg.Go(func() {
			for {
				j := uint64(next.Add(1) - 1)
				if j >= uint64(jobs) {
					return
				}
				first := j << uint(sub)
				for i := first; i < first+1<<uint(sub); i++ {
					if ctx.Err() != nil {
						return
					}
					*p.node(tree, 0, i) = p.wotsLeaf(skSeed, pubSeed, uint32(i))
				}
				for layer := 1; layer <= sub; layer++ {
					lfirst := j << uint(sub-layer)
					for i := lfirst; i < lfirst+1<<uint(sub-layer); i++ {
						p.hashNode(tree, pubSeed, layer, i)
					}
				}
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	for layer := sub + 1; layer <= p.h; layer++ {
		for i := uint64(0); i < uint64(1)<<uint(p.h-layer); i++ {
			p.hashNode(tree, pubSeed, layer, i)
		}
	}
	// A cancellation that arrived while the top layers were hashed still
	// wins: the caller then wipes the tree instead of publishing a key.
	return ctx.Err()
}

// root returns the tree root.
func (p *params) root(tree []byte) *[n]byte { return p.node(tree, p.h, 0) }

// putAuthPath writes the authentication path of leaf idx (h nodes) to dst.
func (p *params) putAuthPath(dst []byte, tree []byte, idx uint64) {
	for k := 0; k < p.h; k++ {
		copy(dst[k*n:], p.node(tree, k, (idx>>uint(k))^1)[:])
	}
}

// rootFromAuthPath climbs from leaf idx to the root along auth (h nodes),
// RFC 8391 Algorithm 13. It runs exactly h tree hashes.
func (p *params) rootFromAuthPath(leaf *[n]byte, idx uint32, auth []byte, pubSeed *[n]byte) [n]byte {
	a := address{3: addrTypeHashTree}
	node := *leaf
	for k := 0; k < p.h; k++ {
		var sib [n]byte
		copy(sib[:], auth[k*n:(k+1)*n])
		a[5] = uint32(k)
		a[6] = idx >> uint(k+1)
		if (idx>>uint(k))&1 == 1 {
			node = p.thashH(&sib, &node, pubSeed, &a)
		} else {
			node = p.thashH(&node, &sib, pubSeed, &a)
		}
	}
	return node
}
