package qcon

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestDomainsAndTranscripts(t *testing.T) {
	for _, v := range []struct {
		id   uint32
		gen  [32]byte
		want string
	}{{1, MainnetGenesisHash(), "4b70545d6d93cab4cb3eddcf511f892e38b45c5cf72cca9ab0b3bc1a73cbd154"}, {2, TestnetGenesisHash(), "7130591019bb75ee91c56664fe9716836fd6474f90f0315f25e8f4e9ccc45090"}} {
		d := QConDomain(v.id, v.gen)
		require.Equal(t, v.want, hex.EncodeToString(d[:]))
	}
	require.NotEqual(t, QConDomain(1, MainnetGenesisHash()), QConDomain(BunkerNetNativeChainID, MainnetGenesisHash()))
	require.Equal(t, 24, len(ContextSubtreeCert))
	require.Equal(t, 23, len(ContextEpochFinal))
	require.Equal(t, 21, len(ContextPeerCert))
	for _, k := range []MsgKind{0, 1, 2, 0x10, 0x11, 3, 255} {
		for _, raw := range [][]byte{nil, make([]byte, 32), {1}, bytes.Repeat([]byte{1}, 32)} {
			h, e := NormalizeVoteDocumentHash(k, raw)
			valid := ((k == 0 || k == 1) && (len(raw) == 0 || len(raw) == 32)) || ((k == 2 || k == 0x10 || k == 0x11) && len(raw) == 32 && raw[0] != 0)
			if valid {
				require.NoError(t, e)
				b, e := VoteMsgTranscript([32]byte{1}, [32]byte{2}, 0x0102030405060708, 0x09101112, k, 42, h)
				require.NoError(t, e)
				require.Len(t, b, 117)
				require.Equal(t, uint64(0x0102030405060708), binary.BigEndian.Uint64(b[64:72]))
				require.Equal(t, byte(k), b[76])
				require.Equal(t, h[:], b[85:])
			} else {
				require.Error(t, e)
			}
		}
	}
	_, e := VoteMsgTranscript([32]byte{}, [32]byte{}, 0, 0, 0, ^uint64(0), [32]byte{})
	require.Error(t, e)
}
func TestPol(t *testing.T) {
	a := PolTuple{CandidateID: [20]byte{1}, CertID: [32]byte{2}, LeafIndex: 3}
	b := PolTuple{CandidateID: [20]byte{2}, CertID: [32]byte{3}, LeafIndex: 4}
	x, e := ComputePolDigest(PolModeLockQuorum, []PolTuple{b, a})
	require.NoError(t, e)
	y, e := ComputePolDigest(PolModeLockQuorum, []PolTuple{a, b})
	require.NoError(t, e)
	require.Equal(t, x, y)
	raw := []byte{1, 0, 0, 0, 2}
	for _, v := range []PolTuple{a, b} {
		raw = append(raw, v.CandidateID[:]...)
		raw = append(raw, v.CertID[:]...)
		raw = binary.BigEndian.AppendUint32(raw, v.LeafIndex)
	}
	require.Equal(t, sha256.Sum256(raw), x)
	b.CandidateID = a.CandidateID
	_, e = ComputePolDigest(1, []PolTuple{a, b})
	require.Error(t, e)
	for _, mode := range []PolMode{0, 3, 255} {
		_, e = ComputePolDigest(mode, []PolTuple{a})
		require.Error(t, e)
	}
	_, e = RoundProposalDocHash([32]byte{}, 0, [32]byte{})
	require.Error(t, e)
	_, e = RoundProposalDocHash([32]byte{1}, 0, [32]byte{1})
	require.Error(t, e)
}
func TestWire(t *testing.T) {
	e := EndorsementV2{CandidateID: [20]byte{1}, HeaderSigV2: HeaderSigV2{CertID: [32]byte{2}, SubtreeSeq: 3, LeafIndex: 65535, TimestampNano: 7}}
	binary.BigEndian.PutUint32(e.XMSSSignature[:], e.LeafIndex)
	b, err := e.MarshalBinary()
	require.NoError(t, err)
	require.Len(t, b, 1708)
	var out EndorsementV2
	require.NoError(t, out.UnmarshalBinary(b))
	require.Equal(t, e, out)
	for _, bad := range [][]byte{nil, b[:1707], append(bytes.Clone(b), 0)} {
		require.Error(t, out.UnmarshalBinary(bad))
		require.Equal(t, e, out)
	}
	binary.BigEndian.PutUint32(b[60:64], 65536)
	require.Error(t, out.UnmarshalBinary(b))
	e.LeafIndex = 1
	_, err = e.MarshalBinary()
	require.Error(t, err)
}
