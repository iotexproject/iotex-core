// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

const alg = AlgSLHDSA192s

func mustHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

func testAddr(t testing.TB, fill byte) address.Address {
	t.Helper()
	a, err := address.FromBytes(bytes.Repeat([]byte{fill}, addressLen))
	require.NoError(t, err)
	return a
}

func newTestKey(t testing.TB, fill byte) *signer.PrivateKey {
	t.Helper()
	rawAlg := pqcrypto.AlgSLHDSASHA2192s
	k, err := signer.NewKeyFromSeeds(rawAlg, bytes.Repeat([]byte{fill}, signer.SeedSize(rawAlg)))
	require.NoError(t, err)
	return k
}

func zeroSig() []byte { return make([]byte, AlgSignatureSize(alg)) }
func zeroPub() []byte { return make([]byte, AlgPublicKeySize(alg)) }

func zeroNewGuard() *NewGuard {
	return &NewGuard{AlgID: alg, PublicKey: zeroPub(), AcceptSig: zeroSig()}
}

const testAnchorHeight = 1000

func testAnchorHash() []byte { return bytes.Repeat([]byte{0x33}, AnchorHashLen) }

// TestTranscriptVectors pins the normative IIP-65 §7 qsbDomain and transcript
// vectors (computed independently in Python).
func TestTranscriptVectors(t *testing.T) {
	var mainnetGenesis, testnetGenesis, bunkerGenesis [32]byte
	copy(mainnetGenesis[:], mustHex(t, "b337983730981c2d50f114eed5da9dd20b83c8c5e130beefdb3001dc858cfe8b"))
	copy(testnetGenesis[:], mustHex(t, "5e31a9f95ca4de82bd6f5ed9b465c6474bba27f1c5d31747393a555ce1f41607"))
	copy(bunkerGenesis[:], bytes.Repeat([]byte{0xb6}, 32))

	dMainnet := NewDomain(1, mainnetGenesis)
	require.Equal(t, "49d87941a7e817ba842f0f3ec9252840a56d0d090ec50f1d6938fc8a82bed871", hex.EncodeToString(dMainnet[:]))

	dTestnet := NewDomain(2, testnetGenesis)
	require.Equal(t, "5f917f80a9bc0a0ed98df4b02f74ebe111f8289f4e467a92e48fb3a2ae9f997d", hex.EncodeToString(dTestnet[:]))

	// BunkerNet uses native chainID = 3, never EVM chainId = 4691.
	dBunker := NewDomain(3, bunkerGenesis)
	dEVMWrong := NewDomain(4691, bunkerGenesis)
	require.NotEqual(t, dBunker, dEVMWrong)

	owner := testAddr(t, 0x11)
	op := &GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Nonce: 0, Deadline: 1010,
		AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpUnstake,
	}
	wantCall := "49d87941a7e817ba842f0f3ec9252840a56d0d090ec50f1d6938fc8a82bed871000000000000000111111111111111111111111111111111111111110000000000000001000000000000000000000000000003f200000000000003e8333333333333333333333333333333333333333333333333333333333333333300000001000000000000000000000000000000000000000000000000000000"
	require.Equal(t, wantCall, hex.EncodeToString(EncodeCall(dMainnet, owner, op)))

	pub := mustHex(t, "c3530472b05ab2c631028bf08d7fa740f87ccbe26c8290b286f8317dbc30787febe5366d8be38345ec93d0fca288459a")
	wantAccept := "49d87941a7e817ba842f0f3ec9252840a56d0d090ec50f1d6938fc8a82bed8710000000000000001000000000000000111111111111111111111111111111111111111110000001200000030c3530472b05ab2c631028bf08d7fa740f87ccbe26c8290b286f8317dbc30787febe5366d8be38345ec93d0fca288459a" + strings.Repeat("00", CallHashLen)
	require.Equal(t, wantAccept, hex.EncodeToString(EncodeAccept(dMainnet, 1, 1, owner, alg, pub, [CallHashLen]byte{})))

	rot := &GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Nonce: 2, Deadline: 1010,
		AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpRotate,
		NewGuard: &NewGuard{AlgID: alg, PublicKey: pub}, Sponsor: bytes.Repeat([]byte{0x22}, addressLen),
	}
	h := CallHash(dMainnet, owner, rot)
	require.Equal(t, "f098e3c9f256a7293c8f1e3c155d16011c9b74286435a9c015803f9c5221e0dd7b3c6a31032eba2a1ccc471a4e708e90af5349b6c829381765350cf93aae51bd", hex.EncodeToString(h[:]))
	acc := sha256.Sum256(EncodeAccept(dMainnet, 1, 2, owner, alg, pub, h))
	require.Equal(t, "98ace1e9e138f66d6beab41858ef6e20f69e28f1ab9e0417ba5170e87241167c", hex.EncodeToString(acc[:]))

	id := (&Guard{AlgID: alg, PublicKey: pub}).KeyID()
	require.Equal(t, "5822fceae8513928ac3b49fc3f87696a3ec93bcaf812bcdcf43d83b750dbe653", hex.EncodeToString(id[:]))

	// CLEAR_COSIGNER appends no trailing co-signer parameter bytes; SET_COSIGNER and RENEW_COSIGNER do.
	clearCall := EncodeCall(dMainnet, owner, &GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Nonce: 0, Deadline: 1010,
		AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpClearCoSigner,
	})
	require.Len(t, clearCall, len(EncodeCall(dMainnet, owner, op)))

	setCall := EncodeCall(dMainnet, owner, &GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Nonce: 0, Deadline: 1010,
		AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpSetCoSigner,
		CoSignerAlgID: alg, CoSignerPubKey: pub, CoSignerExpiryHeight: 5000,
	})
	require.Len(t, setCall, len(clearCall)+4+4+48+8)

	renewCall := EncodeCall(dMainnet, owner, &GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Nonce: 0, Deadline: 1010,
		AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpRenewCoSigner,
		CoSignerExpiryHeight: 9000,
	})
	require.Len(t, renewCall, len(clearCall)+8)
}

// TestCanonicalVectors checks QSBSizeV1 sizes, C(m) SHA-256 digests and
// ParamsV1 intrinsic gas across Scenario 1 and Scenario 2 (including 2-byte
// protobuf tags on fields 16–22).
func TestCanonicalVectors(t *testing.T) {
	type canonicalAction interface {
		canonicalBytes() []byte
		CanonicalSize() int
		IntrinsicGas(Params) uint64
	}
	p := ParamsV1()
	addr := bytes.Repeat([]byte{0x44}, addressLen)
	coPub := bytes.Repeat([]byte{0x01}, AlgPublicKeySize(alg))
	op := func(o Op, f func(*GuardedBucketOp)) *GuardedBucketOp {
		m := &GuardedBucketOp{
			BucketIndex: 1, Generation: 1, Nonce: 0, Deadline: 1010,
			AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(),
			Op: o, Sig: zeroSig(),
		}
		f(m)
		return m
	}

	for _, tc := range []struct {
		name   string
		act    canonicalAction
		size   int
		gas    uint64
		sha256 string
	}{
		{
			"BindBucketGuard",
			&BindBucketGuard{BucketIndex: 1, AlgID: alg, PublicKey: zeroPub(), AcceptSig: zeroSig()},
			16281, 1_788_100, "e39fec5a6a1739ff165ab0c0ffe59878fcec475778da8bdddd08f4e4aad09ce4",
		},
		{
			"UNSTAKE",
			op(OpUnstake, func(*GuardedBucketOp) {}),
			16275, 1_787_500, "5e036b59d04be808968a4831c5eff1259959c7e42889fa4b66050055d06bf1ee",
		},
		{
			"WITHDRAW",
			op(OpWithdraw, func(m *GuardedBucketOp) { m.Recipient = addr }),
			16297, 1_789_700, "a29d9725e9d92e65752889227036b86bc66944060b75fc3e86efecd7083f179d",
		},
		{
			"TRANSFER + clearGuard",
			op(OpTransfer, func(m *GuardedBucketOp) { m.NewOwner, m.ClearGuard = addr, true }),
			16299, 1_789_900, "d7aa8801752cb5f8bb2042781c1fd4409f2f1b597f114e57eccbbc31df4cad93",
		},
		{
			"CHANGE_CANDIDATE (delegateab)",
			op(OpChangeCandidate, func(m *GuardedBucketOp) { m.CandidateName, m.ExpectedCandidateID = "delegateab", addr }),
			16309, 1_790_900, "8c8fd5613a39f05403f804add7068d30db525c7837adfe89419268c9fc37e726",
		},
		{
			"RESTAKE (7 days, autoStake)",
			op(OpRestake, func(m *GuardedBucketOp) { m.Duration, m.AutoStake = 7, true }),
			16279, 1_787_900, "9c869032738758f64a7ab884a436174d3bbad40daf75c960d286c624f1d50783",
		},
		{
			"ROTATE",
			op(OpRotate, func(m *GuardedBucketOp) { m.NewGuard = zeroNewGuard() }),
			32557, 3_565_700, "e7836c0e0df88bf9f6348a1d2840f9055a9383358ae4273647f814fef0b5ec17",
		},
		{
			"TRANSFER + newGuard",
			op(OpTransfer, func(m *GuardedBucketOp) { m.NewOwner, m.NewGuard = addr, zeroNewGuard() }),
			32579, 3_567_900, "d831db5b5e2d3038ca27ddd3cccda2476e3d0a239eba9142a90808359e5170e3",
		},
		{
			"UNSTAKE + sponsor",
			op(OpUnstake, func(m *GuardedBucketOp) { m.Sponsor = bytes.Repeat([]byte{0x22}, addressLen) }),
			16297, 1_789_700, "2d14d32b020768b6a3e273e10a57fbbe16cb6e9c7b8ffc5ec09705440dbb64d5",
		},
		{
			"UNSTAKE, anchorHeight = 2^28",
			op(OpUnstake, func(m *GuardedBucketOp) { m.AnchorHeight = 1 << 28 }),
			16278, 1_787_800, "e34256c46d6ea409dd0c815faf38c9f1c5cd7e902c870d717fb4abb79455c19d",
		},
		{
			"ROTATE with empty newGuard",
			op(OpRotate, func(m *GuardedBucketOp) { m.NewGuard = &NewGuard{} }),
			16277, 1_937_700, "2565c01dd96ee1fad524b7bd9c0aa07d7eb346b73b2519861ecd4db7374b6d9a",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.size, tc.act.CanonicalSize())
			require.Equal(t, tc.gas, tc.act.IntrinsicGas(p))
			sum := sha256.Sum256(tc.act.canonicalBytes())
			require.Equal(t, tc.sha256, hex.EncodeToString(sum[:]))
		})
	}

	// Scenario 2 2-sig worst-case sizing and gas checks (IIP-65 §6.1, §8):
	bind2 := &BindBucketGuard{
		BucketIndex: ^uint64(0), AlgID: alg, PublicKey: zeroPub(), AcceptSig: zeroSig(),
		CoSignerAlgID: alg, CoSignerPubKey: coPub, CoSignerExpiryHeight: ^uint64(0), CoSignerAcceptSig: zeroSig(),
	}
	require.NoError(t, bind2.Validate(p))
	require.LessOrEqual(t, bind2.CanonicalSize(), 32_580)
	require.LessOrEqual(t, bind2.CanonicalSize(), p.MaxBind2SigSize)
	require.Equal(t, uint64(2), bind2.Verifications())

	setCo := &GuardedBucketOp{
		BucketIndex: ^uint64(0), Generation: ^uint64(0), Nonce: ^uint64(0),
		Deadline: 1000 + p.MaxDeadlineWindow, AnchorHeight: 1000, AnchorHash: testAnchorHash(),
		Op: OpSetCoSigner, Sig: zeroSig(), Sponsor: addr,
		CoSignerAlgID: alg, CoSignerPubKey: coPub, CoSignerExpiryHeight: ^uint64(0), CoSignerAcceptSig: zeroSig(),
	}
	require.NoError(t, setCo.Validate(p))
	require.LessOrEqual(t, setCo.CanonicalSize(), 32_646)
	require.LessOrEqual(t, setCo.CanonicalSize(), p.MaxOp2SigSize)
	require.Equal(t, p.GasBase+p.GasPerByte*uint64(setCo.CanonicalSize())+2*p.GasPerVerify, setCo.IntrinsicGas(p))

	coChange := &GuardedBucketOp{
		BucketIndex: ^uint64(0), Generation: ^uint64(0), Nonce: ^uint64(0),
		Deadline: 1000 + p.MaxDeadlineWindow, AnchorHeight: 1000, AnchorHash: testAnchorHash(),
		Op: OpChangeCandidate, CandidateName: "abcdefghijkl", ExpectedCandidateID: addr,
		Sponsor: addr, Sig: zeroSig(), CoSignerSig: zeroSig(),
	}
	require.NoError(t, coChange.Validate(p))
	require.LessOrEqual(t, coChange.CanonicalSize(), 32_606)
}

func TestValidateRules(t *testing.T) {
	p := ParamsV1()
	coPub := bytes.Repeat([]byte{0x02}, AlgPublicKeySize(alg))

	// Partial co-signer fields on BindBucketGuard must fail.
	partialBind := &BindBucketGuard{
		BucketIndex: 1, AlgID: alg, PublicKey: zeroPub(), AcceptSig: zeroSig(),
		CoSignerAlgID: alg,
	}
	require.ErrorIs(t, partialBind.Validate(p), ErrMalformed)

	// coSignerPubKey == publicKey on BindBucketGuard must fail.
	dupKeyBind := &BindBucketGuard{
		BucketIndex: 1, AlgID: alg, PublicKey: zeroPub(), AcceptSig: zeroSig(),
		CoSignerAlgID: alg, CoSignerPubKey: zeroPub(), CoSignerExpiryHeight: 100, CoSignerAcceptSig: zeroSig(),
	}
	require.ErrorIs(t, dupKeyBind.Validate(p), ErrMalformed)

	// Endorsement ops 7–9 fail stateless validation prior to QConGuardHeight, and succeed once enabled.
	for _, o := range []Op{OpIntentToRevoke, OpRevoke, OpEndorse} {
		m := &GuardedBucketOp{
			BucketIndex: 1, Generation: 1, Deadline: 1010,
			AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: o, Sig: zeroSig(),
		}
		require.ErrorIs(t, m.Validate(p), ErrMalformed)
		require.NoError(t, m.ValidateForFork(p, true))
	}

	// ROTATE and TRANSFER+newGuard forbid coSignerSig (strict <= 2 signatures).
	rot3 := &GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Deadline: 1010,
		AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpRotate,
		NewGuard: zeroNewGuard(), Sig: zeroSig(), CoSignerSig: zeroSig(),
	}
	require.ErrorIs(t, rot3.Validate(p), ErrMalformed)

	// Invalid UTF-8 candidateName fails stateless validation.
	badUTF8 := &GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Deadline: 1010,
		AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpChangeCandidate,
		CandidateName: string([]byte{0xff, 0xfe}), ExpectedCandidateID: bytes.Repeat([]byte{1}, 20), Sig: zeroSig(),
	}
	require.ErrorIs(t, badUTF8.Validate(p), ErrMalformed)

	// Valid SET_COSIGNER, RENEW_COSIGNER, CLEAR_COSIGNER.
	require.NoError(t, (&GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Deadline: 1010,
		AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpSetCoSigner,
		CoSignerAlgID: alg, CoSignerPubKey: coPub, CoSignerExpiryHeight: 5000, CoSignerAcceptSig: zeroSig(),
		Sig: zeroSig(),
	}).Validate(p))
	require.NoError(t, (&GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Deadline: 1010,
		AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpRenewCoSigner,
		CoSignerExpiryHeight: 9000, Sig: zeroSig(), CoSignerSig: zeroSig(),
	}).Validate(p))
	require.NoError(t, (&GuardedBucketOp{
		BucketIndex: 1, Generation: 1, Deadline: 1010,
		AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpClearCoSigner,
		Sig: zeroSig(), CoSignerSig: zeroSig(),
	}).Validate(p))

	// Zero address rejected for recipient, newOwner, sponsor.
	for _, fn := range []func() *GuardedBucketOp{
		func() *GuardedBucketOp {
			return &GuardedBucketOp{BucketIndex: 1, Deadline: 1010, AnchorHeight: 1000, AnchorHash: testAnchorHash(), Op: OpWithdraw, Recipient: make([]byte, 20), Sig: zeroSig()}
		},
		func() *GuardedBucketOp {
			return &GuardedBucketOp{BucketIndex: 1, Deadline: 1010, AnchorHeight: 1000, AnchorHash: testAnchorHash(), Op: OpTransfer, NewOwner: make([]byte, 20), ClearGuard: true, Sig: zeroSig()}
		},
		func() *GuardedBucketOp {
			return &GuardedBucketOp{BucketIndex: 1, Deadline: 1010, AnchorHeight: 1000, AnchorHash: testAnchorHash(), Op: OpUnstake, Sponsor: make([]byte, 20), Sig: zeroSig()}
		},
	} {
		if err := fn().Validate(p); !errors.Is(err, ErrMalformed) {
			t.Fatalf("expected ErrMalformed, got %v", err)
		}
	}
}
