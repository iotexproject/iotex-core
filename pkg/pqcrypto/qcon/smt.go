// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"math/bits"
	"sort"
)

type StateWrite struct {
	Namespace  string
	Key, Value []byte
	Delete     bool
}

func sortedWrites(w []StateWrite) ([]StateWrite, error) {
	for _, v := range w {
		if uint64(len(v.Namespace)) > math.MaxUint32 || uint64(len(v.Key)) > math.MaxUint32 || uint64(len(v.Value)) > math.MaxUint32 {
			return nil, ErrInvalid
		}
	}
	out := append([]StateWrite(nil), w...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return bytes.Compare(out[i].Key, out[j].Key) < 0
	})
	for i := 1; i < len(out); i++ {
		if out[i].Namespace == out[i-1].Namespace && bytes.Equal(out[i].Key, out[i-1].Key) {
			return nil, ErrInvalid
		}
	}
	return out, nil
}
func smtKey(ns string, key []byte) [32]byte {
	return sha256.Sum256(blob(blob([]byte("IoTeX-PQ-SMT-Key-v1"), []byte(ns)), key))
}
func smtValue(value []byte) [32]byte {
	return sha256.Sum256(blob([]byte("IoTeX-PQ-SMT-Val-v1"), value))
}
func smtNode(left, right [32]byte) [32]byte {
	b := append([]byte("IoTeX-PQ-SMT-Node-v1"), left[:]...)
	return sha256.Sum256(append(b, right[:]...))
}

// Empty leaves are zero; emptyHash[h] is an empty subtree of height h.
var emptyHash = func() (out [257][32]byte) {
	for i := 1; i <= 256; i++ {
		out[i] = smtNode(out[i-1], out[i-1])
	}
	return
}()

type smtBranch struct {
	left, right *smtBranch
	hash        [32]byte
}

// SMT256 is a persistent binary trie; ApplyWrites replaces its root only after
// validating the batch. The zero value is the empty tree. Callers serialize access.
type SMT256 struct{ root *smtBranch }

func NewSMT256() *SMT256 { return &SMT256{} }
func nodeHash(n *smtBranch, height int) [32]byte {
	if n == nil {
		return emptyHash[height]
	}
	return n.hash
}
func keyBit(key [32]byte, depth int) byte { return (key[depth/8] >> uint(7-depth%8)) & 1 }
func setLeaf(n *smtBranch, key, value [32]byte, depth int, del bool) *smtBranch {
	if depth == 256 {
		if del {
			return nil
		}
		return &smtBranch{hash: value}
	}
	v := smtBranch{}
	if n != nil {
		v = *n
	}
	if keyBit(key, depth) == 0 {
		v.left = setLeaf(v.left, key, value, depth+1, del)
	} else {
		v.right = setLeaf(v.right, key, value, depth+1, del)
	}
	if v.left == nil && v.right == nil {
		return nil
	}
	v.hash = smtNode(nodeHash(v.left, 255-depth), nodeHash(v.right, 255-depth))
	return &v
}
func (s *SMT256) ApplyWrites(writes []StateWrite) error {
	ws, e := sortedWrites(writes)
	if e != nil {
		return e
	}
	root := s.root
	for _, w := range ws {
		root = setLeaf(root, smtKey(w.Namespace, w.Key), smtValue(w.Value), 0, w.Delete)
	}
	s.root = root
	return nil
}
func (s *SMT256) Root() [32]byte { return nodeHash(s.root, 256) }

// SMTProof siblings run from root towards leaf; bit d selects a nonempty sibling
// at depth d. Zero siblings must be omitted for a unique encoding.
type SMTProof struct {
	Mask     [32]byte
	Siblings [][32]byte
}

func (p *SMTProof) has(d int) bool { return p.Mask[d/8]&(1<<uint(7-d%8)) != 0 }
func (s *SMT256) Prove(ns string, key []byte) (*SMTProof, error) {
	p := &SMTProof{}
	k := smtKey(ns, key)
	n := s.root
	for d := 0; d < 256; d++ {
		var sibling *smtBranch
		if n != nil {
			if keyBit(k, d) == 0 {
				sibling = n.right
				n = n.left
			} else {
				sibling = n.left
				n = n.right
			}
		}
		h := nodeHash(sibling, 255-d)
		if h != emptyHash[255-d] {
			p.Mask[d/8] |= 1 << uint(7-d%8)
			p.Siblings = append(p.Siblings, h)
		}
	}
	return p, nil
}
func (p *SMTProof) valid() bool {
	if p == nil {
		return false
	}
	count := 0
	for _, b := range p.Mask {
		count += bits.OnesCount8(b)
	}
	if count != len(p.Siblings) {
		return false
	}
	i := 0
	for d := 0; d < 256; d++ {
		if p.has(d) {
			if p.Siblings[i] == emptyHash[255-d] {
				return false
			}
			i++
		}
	}
	return true
}
func VerifySMTProof(root [32]byte, ns string, key, value []byte, exists bool, p *SMTProof) bool {
	if !p.valid() || (!exists && len(value) != 0) {
		return false
	}
	k := smtKey(ns, key)
	h := emptyHash[0]
	if exists {
		h = smtValue(value)
	}
	i := len(p.Siblings) - 1
	for d := 255; d >= 0; d-- {
		sib := emptyHash[255-d]
		if p.has(d) {
			sib = p.Siblings[i]
			i--
		}
		if keyBit(k, d) == 0 {
			h = smtNode(h, sib)
		} else {
			h = smtNode(sib, h)
		}
	}
	return h == root
}

// MarshalBinary uses a bitmask for up to 254 siblings. Dense encodings are
// distinguished by length: 8161 bytes = omitted-depth byte plus 255 siblings;
// 8192 bytes = all 256 siblings. This avoids the bitmask's 32-byte worst-case
// overhead without truncating any hash. The profile must be pinned at activation.
func (p *SMTProof) MarshalBinary() ([]byte, error) {
	if !p.valid() {
		return nil, ErrInvalid
	}
	var b []byte
	switch len(p.Siblings) {
	case 256:
	case 255:
		for d := 0; d < 256; d++ {
			if !p.has(d) {
				b = append(b, byte(d))
				break
			}
		}
	default:
		b = append(b, p.Mask[:]...)
	}
	for _, s := range p.Siblings {
		b = append(b, s[:]...)
	}
	return b, nil
}
func (p *SMTProof) UnmarshalBinary(b []byte) error {
	var v SMTProof
	switch len(b) {
	case 8192:
		for i := range v.Mask {
			v.Mask[i] = 255
		}
	case 8161:
		for i := range v.Mask {
			v.Mask[i] = 255
		}
		d := int(b[0])
		v.Mask[d/8] &^= 1 << uint(7-d%8)
		b = b[1:]
	default:
		if len(b) < 32 || len(b) > 8160 || len(b)%32 != 0 {
			return ErrInvalid
		}
		copy(v.Mask[:], b[:32])
		b = b[32:]
	}
	for len(b) > 0 {
		v.Siblings = append(v.Siblings, [32]byte(b[:32]))
		b = b[32:]
	}
	if !v.valid() {
		return ErrInvalid
	}
	*p = v
	return nil
}
func CanonicalEpochStateCommitment(records []StateWrite) ([32]byte, error) {
	ws, e := sortedWrites(records)
	if e != nil {
		return [32]byte{}, e
	}
	count := uint64(0)
	for _, w := range ws {
		if !w.Delete {
			count++
		}
	}
	h := sha256.New()
	h.Write(binary.BigEndian.AppendUint64([]byte("IoTeX-PQ-Epoch-State-v1"), count))
	for _, w := range ws {
		if !w.Delete {
			h.Write(blob(blob(blob(nil, []byte(w.Namespace)), w.Key), w.Value))
		}
	}
	return [32]byte(h.Sum(nil)), nil
}
