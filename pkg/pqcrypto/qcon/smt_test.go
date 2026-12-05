package qcon

import (
	"bytes"
	"crypto/sha256"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestSMT(t *testing.T) {
	s := NewSMT256()
	empty := s.Root()
	records := []StateWrite{{Namespace: "b", Key: []byte("x"), Value: []byte("v")}, {Namespace: "a", Key: []byte("x"), Value: nil}}
	require.NoError(t, s.ApplyWrites(records))
	root := s.Root()
	require.NotEqual(t, empty, root)
	other := NewSMT256()
	require.NoError(t, other.ApplyWrites([]StateWrite{records[1], records[0]}))
	require.Equal(t, root, other.Root())
	for _, r := range records {
		p, e := s.Prove(r.Namespace, r.Key)
		require.NoError(t, e)
		require.True(t, VerifySMTProof(root, r.Namespace, r.Key, r.Value, true, p))
		require.False(t, VerifySMTProof(root, r.Namespace, r.Key, r.Value, false, p))
		raw, e := p.MarshalBinary()
		require.NoError(t, e)
		require.LessOrEqual(t, len(raw), 8192)
		var q SMTProof
		require.NoError(t, q.UnmarshalBinary(raw))
		require.Equal(t, p, &q)
		require.True(t, VerifySMTProof(root, r.Namespace, r.Key, r.Value, true, &q))
		require.False(t, VerifySMTProof(root, r.Namespace, r.Key, []byte("wrong"), true, &q))
	}
	p, e := s.Prove("missing", nil)
	require.NoError(t, e)
	require.True(t, VerifySMTProof(root, "missing", nil, nil, false, p))
	require.False(t, VerifySMTProof(root, "missing", nil, nil, true, p))
	require.Error(t, s.ApplyWrites([]StateWrite{records[0], records[0]}))
	require.Equal(t, root, s.Root())
	for i := range records {
		records[i].Delete = true
	}
	require.NoError(t, s.ApplyWrites(records))
	require.Equal(t, empty, s.Root())
}
func TestSMTProofDenseBound(t *testing.T) {
	for _, n := range []int{0, 1, 254, 255, 256} {
		p := &SMTProof{}
		for d := 0; d < n; d++ {
			p.Mask[d/8] |= 1 << uint(7-d%8)
			p.Siblings = append(p.Siblings, sha256.Sum256([]byte{byte(d)}))
		}
		b, e := p.MarshalBinary()
		require.NoError(t, e)
		require.LessOrEqual(t, len(b), 8192)
		var q SMTProof
		require.NoError(t, q.UnmarshalBinary(b))
		require.Equal(t, p, &q)
	}
	var p SMTProof
	require.Error(t, p.UnmarshalBinary(bytes.Repeat([]byte{255}, 32)))
}
func TestEpochStateCommitment(t *testing.T) {
	records := []StateWrite{{Namespace: "n", Key: []byte("k"), Value: nil}, {Namespace: "n", Key: []byte("deleted"), Delete: true}}
	root, e := CanonicalEpochStateCommitment(records)
	require.NoError(t, e)
	b := append([]byte("IoTeX-PQ-Epoch-State-v1"), 0, 0, 0, 0, 0, 0, 0, 1)
	b = append(b, 0, 0, 0, 1, 'n', 0, 0, 0, 1, 'k', 0, 0, 0, 0)
	require.Equal(t, sha256.Sum256(b), root)
	empty, e := CanonicalEpochStateCommitment(nil)
	require.NoError(t, e)
	require.NotEqual(t, root, empty)
	_, e = CanonicalEpochStateCommitment([]StateWrite{records[0], records[0]})
	require.Error(t, e)
}
