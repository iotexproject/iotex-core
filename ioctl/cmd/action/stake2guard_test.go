// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/ioctl/qsb"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func testGuardedOp() *bucketguard.GuardedBucketOp {
	alg := bucketguard.AlgSLHDSA192s
	pubSize := bucketguard.AlgPublicKeySize(alg)
	sigSize := bucketguard.AlgSignatureSize(alg)
	return &bucketguard.GuardedBucketOp{
		BucketIndex: 7, Generation: 3, Nonce: 5, Deadline: 1100, Op: bucketguard.OpTransfer,
		AnchorHeight: 1000, AnchorHash: bytes.Repeat([]byte{0xab}, 32), Sponsor: identityset.Address(4).Bytes(),
		NewOwner: identityset.Address(3).Bytes(),
		NewGuard: &bucketguard.NewGuard{
			AlgID: alg, PublicKey: bytes.Repeat([]byte{1}, pubSize),
			AcceptSig: bytes.Repeat([]byte{2}, sigSize),
		},
		Sig: bytes.Repeat([]byte{3}, sigSize),
	}
}

func newGasCmd(t *testing.T, args ...string) *cobra.Command {
	cmd := &cobra.Command{Use: "x", RunE: func(*cobra.Command, []string) error { return nil }}
	RegisterWriteCommand(cmd)
	require.NoError(t, cmd.ParseFlags(args))
	return cmd
}

func TestStake2GuardCommandTree(t *testing.T) {
	r := require.New(t)
	var names []string
	for _, sub := range _stake2GuardCmd.Commands() {
		name := strings.Fields(sub.Use)[0]
		names = append(names, name)
		r.NotEqual("vault", name, "retired Draft 5 vault subcommand must not exist")
	}
	for _, want := range []string{
		"wallet", "show", "bind", "unstake", "withdraw", "transfer",
		"change-candidate", "restake", "rotate", "set-cosigner",
		"renew-cosigner", "clear-cosigner", "sign", "accept", "cosign",
		"coaccept", "inspect", "submit",
	} {
		r.Contains(names, want)
	}
}

func TestGuardGasLimit(t *testing.T) {
	r := require.New(t)
	a := action.NewGuardedBucketOp(testGuardedOp())
	intrinsic, err := a.IntrinsicGas()
	r.NoError(err)

	got, err := guardGasLimit(newGasCmd(t, "-l", "123456"), a)
	r.NoError(err)
	r.EqualValues(123456, got)
	got, err = guardGasLimit(newGasCmd(t), a)
	r.NoError(err)
	r.Equal(intrinsic+_guardGasMargin, got)

	alg := bucketguard.AlgSLHDSA192s
	b := action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: 1, AlgID: alg,
		PublicKey: make([]byte, bucketguard.AlgPublicKeySize(alg)),
		AcceptSig: make([]byte, bucketguard.AlgSignatureSize(alg)),
	})
	bi, _ := b.IntrinsicGas()
	got, err = guardGasLimit(newGasCmd(t), b)
	r.NoError(err)
	r.Equal(bi+_guardGasMargin, got)
}

func TestGuardDeadline(t *testing.T) {
	r := require.New(t)
	newCmd := func(args ...string) *cobra.Command {
		cmd := &cobra.Command{Use: "x"}
		cmd.Flags().Uint64Var(&_guardDeadlineBlocks, "deadline-blocks", _defaultDeadlineBlocks, "")
		cmd.Flags().Uint64Var(&_guardDeadline, "deadline", 0, "")
		r.NoError(cmd.ParseFlags(args))
		return cmd
	}
	d, err := guardDeadline(newCmd(), 1000, false)
	r.NoError(err)
	r.EqualValues(1100, d)
	d, err = guardDeadline(newCmd(), 1000, true)
	r.NoError(err)
	r.EqualValues(1720, d)
	d, err = guardDeadline(newCmd("--deadline-blocks", "5"), 1000, true)
	r.NoError(err)
	r.EqualValues(1005, d)
	d, err = guardDeadline(newCmd("--deadline", "2000"), 1000, false)
	r.NoError(err)
	r.EqualValues(2000, d)
	_, err = guardDeadline(newCmd("--deadline", "1000"), 1000, false)
	r.Error(err)
	_, err = guardDeadline(newCmd("--deadline", "2000", "--deadline-blocks", "5"), 1000, false)
	r.Error(err)
	_, err = guardDeadline(newCmd("--deadline-blocks", "0"), 1000, false)
	r.Error(err)
	d, err = guardDeadline(newCmd("--deadline-blocks", "241920"), 1000, false)
	r.NoError(err)
	r.EqualValues(242920, d)
	_, err = guardDeadline(newCmd("--deadline-blocks", "241921"), 1000, false)
	r.ErrorContains(err, "1..241920")
	_, err = guardDeadline(newCmd("--deadline", "242921"), 1000, false)
	r.ErrorContains(err, "more than 241920 blocks after the tip 1000")
}

func TestPrintGuardActionProto(t *testing.T) {
	r := require.New(t)
	sk := identityset.PrivateKey(1)
	alg := bucketguard.AlgSLHDSA192s
	pubSize := bucketguard.AlgPublicKeySize(alg)
	sigSize := bucketguard.AlgSignatureSize(alg)

	coSignedOp := &bucketguard.GuardedBucketOp{
		BucketIndex: 7, Generation: 3, Nonce: 5, Deadline: 1100, Op: bucketguard.OpSetCoSigner,
		AnchorHeight: 1000, AnchorHash: bytes.Repeat([]byte{0xcd}, 32),
		CoSignerAlgID:        alg,
		CoSignerPubKey:       bytes.Repeat([]byte{0x02}, pubSize),
		CoSignerExpiryHeight: 5000,
		CoSignerAcceptSig:    bytes.Repeat([]byte{0x05}, sigSize),
		Sig:                  bytes.Repeat([]byte{0x03}, sigSize),
	}

	for name, payload := range map[string]interface {
		IntrinsicGas() (uint64, error)
		SanityCheck() error
		FillAction(*iotextypes.ActionCore)
	}{
		"op":          action.NewGuardedBucketOp(testGuardedOp()),
		"cosigner_op": action.NewGuardedBucketOp(coSignedOp),
		"bind": action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
			BucketIndex: 9, AlgID: alg,
			PublicKey: make([]byte, pubSize), AcceptSig: bytes.Repeat([]byte{4}, sigSize),
			CoSignerAlgID:        alg,
			CoSignerPubKey:       bytes.Repeat([]byte{6}, pubSize),
			CoSignerExpiryHeight: 9000,
			CoSignerAcceptSig:    bytes.Repeat([]byte{7}, sigSize),
		}),
	} {
		elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(250000).SetChainID(2).SetAction(payload).Build()
		selp, err := action.Sign(elp, sk)
		r.NoError(err)
		out, err := printActionProto(selp.Proto())
		r.NoError(err, name)
		r.Less(len(out), 3000, name)
		r.Contains(out, "<16224 bytes, sha256 ", name)
		switch name {
		case "op":
			for _, want := range []string{
				"guardedBucketOp: <", "op: 3 (TRANSFER)", "generation: 3", "nonce: 5",
				"deadline: 1100", "anchorHeight: 1000", "anchorHash: abab",
				"sponsor: " + identityset.Address(4).String(),
				"newOwner: " + identityset.Address(3).String(), "newGuard: <", "SLH-DSA-SHA2-192s",
			} {
				r.Contains(out, want)
			}
			r.Equal(2, strings.Count(out, "<16224 bytes"))
		case "cosigner_op":
			r.Contains(out, "op: 10 (SET_COSIGNER)")
			r.Contains(out, "coSignerExpiryHeight: 5000")
			r.Contains(out, "coSignerAcceptSig: <16224 bytes")
		case "bind":
			r.Contains(out, "bindBucketGuard: <")
			r.Contains(out, "bucketIndex: 9")
			r.Contains(out, "coSignerExpiryHeight: 9000")
			r.Equal(2, strings.Count(out, "<16224 bytes"))
		}
	}
}

func TestGuardShowMessage(t *testing.T) {
	r := require.New(t)
	alg := bucketguard.AlgSLHDSA192s
	pub := bytes.Repeat([]byte{0x11}, bucketguard.AlgPublicKeySize(alg))
	coPub := bytes.Repeat([]byte{0x22}, bucketguard.AlgPublicKeySize(alg))

	pb := &iotextypes.BucketGuard{
		AlgID:                alg,
		PublicKey:            pub,
		Generation:           2,
		Nonce:                4,
		BoundHeight:          900,
		FirstBoundHeight:     500,
		CoSignerAlgID:        alg,
		CoSignerPubKey:       coPub,
		CoSignerExpiryHeight: 2000,
	}
	active := newGuardShowMessage(7, 1500, pb)
	r.True(active.CoSignerActive)
	r.EqualValues(500, active.FirstBoundHeight)
	r.Contains(active.String(), "first bound at:   500")
	r.Contains(active.String(), "active (2-of-2 required); expires at block 2000")

	expired := newGuardShowMessage(7, 2000, pb)
	r.False(expired.CoSignerActive)
	r.Contains(expired.String(), "passively expired; expires at block 2000")
}

func TestMatchGuardStatuses(t *testing.T) {
	r := require.New(t)
	for s := 216; s <= 221; s++ {
		m := Match(strconv.Itoa(s), "status")
		r.True(strings.HasPrefix(m, "(Failure : "), "%d: %q", s, m)
	}
	r.Contains(Match("218", "status"), "anchor")
	r.Contains(Match("219", "status"), "signature")
	r.Equal("", Match("222", "status"))
}

const testGuardMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon " +
	"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon art"

func testKeyring(t *testing.T, passphrase string) *qsb.Keyring {
	seed, err := qsb.Seed(testGuardMnemonic, passphrase)
	require.NoError(t, err)
	return qsb.NewKeyring(seed, 0)
}

func TestSignRequest(t *testing.T) {
	r := require.New(t)
	kr := testKeyring(t, "")
	defer kr.Zero()
	cur, err := kr.Key(2)
	r.NoError(err)
	defer cur.Close()
	coKey, err := kr.Key(1)
	r.NoError(err)
	defer coKey.Close()

	s := &qsb.ChainState{
		ChainID: 2, Height: 1000, BucketIndex: 7, Owner: identityset.Address(1),
		Guard: &bucketguard.Guard{AlgID: bucketguard.AlgSLHDSA192s, PublicKey: cur.PublicKey().Bytes(), Generation: 1},
	}
	req, err := qsb.NewOpRequest(s, &qsb.OpParams{Op: bucketguard.OpRotate, Deadline: 1100})
	r.NoError(err)
	r.Contains(nextSteps(req, "f.json"), "sign f.json --new-key-index N")

	two, high := uint32(3), uint32(5000)
	err = signRequest(req, kr, &guardSignOptions{scanWindow: 2, newKeyIndex: &two, signCall: true})
	r.ErrorContains(err, "not among key indices 0..1")
	r.True(req.AcceptSigned())
	r.False(req.CallSigned())

	wrong := uint32(0)
	r.ErrorContains(signRequest(req, kr, &guardSignOptions{keyIndex: &wrong, signCall: true}), "does not match the expected public key")
	r.NoError(signRequest(req, kr, &guardSignOptions{scanWindow: 4, signCall: true}))
	r.True(req.Complete())
	r.NoError(qsb.Verify(req))
	r.Contains(nextSteps(req, "f.json"), "valid until block 1100")
	r.Contains(nextSteps(req, "f.json"), "from any account")

	// Scenario 2 bind signed in one shot with --key-index and --cosigner-key-index.
	unbindState := &qsb.ChainState{
		ChainID: 2, Height: 1000, BucketIndex: 8, Owner: identityset.Address(1),
	}
	bindReq, err := qsb.NewBindRequest(unbindState, nil, &qsb.CoSignerSpec{ExpiryHeight: 5000})
	r.NoError(err)
	k0, k1 := uint32(0), uint32(1)
	r.NoError(signRequest(bindReq, kr, &guardSignOptions{keyIndex: &k0, coSignerKeyIndex: &k1}))
	r.True(bindReq.Complete())
	r.NoError(qsb.Verify(bindReq))

	// Scenario 2 active 2-of-2 op signed in one shot with --key-index and --cosigner-key-index.
	coState := &qsb.ChainState{
		ChainID: 2, Height: 1000, BucketIndex: 7, Owner: identityset.Address(1),
		Guard: &bucketguard.Guard{
			AlgID: bucketguard.AlgSLHDSA192s, PublicKey: cur.PublicKey().Bytes(), Generation: 1,
			CoSignerAlgID: bucketguard.AlgSLHDSA192s, CoSignerPubKey: coKey.PublicKey().Bytes(), CoSignerExpiryHeight: 5000,
		},
	}
	op2Req, err := qsb.NewOpRequest(coState, &qsb.OpParams{Op: bucketguard.OpUnstake, Deadline: 1100})
	r.NoError(err)
	r.Contains(nextSteps(op2Req, "f.json"), "ioctl stake2 guard cosign f.json")
	k2 := uint32(2)
	r.NoError(signRequest(op2Req, kr, &guardSignOptions{keyIndex: &k2, coSignerKeyIndex: &k1, signCall: true}))
	r.True(op2Req.Complete())
	r.NoError(qsb.Verify(op2Req))

	r.ErrorContains(checkKeyIndex(high), "--allow-high-index")
	r.NoError(checkKeyIndex(1023))
}

func TestCheckAnchorAndSponsor(t *testing.T) {
	r := require.New(t)
	kr := testKeyring(t, "")
	defer kr.Zero()
	cur, err := kr.Key(0)
	r.NoError(err)
	defer cur.Close()
	anchor := [32]byte{0xa1}
	s := &qsb.ChainState{
		ChainID: 2, Height: 1000, HeightHash: anchor, BucketIndex: 7, Owner: identityset.Address(1),
		Guard: &bucketguard.Guard{AlgID: bucketguard.AlgSLHDSA192s, PublicKey: cur.PublicKey().Bytes(), Generation: 1},
	}
	sponsor := identityset.Address(4)
	req, err := qsb.NewOpRequest(s, &qsb.OpParams{Op: bucketguard.OpUnstake, Deadline: 1100, Sponsor: sponsor})
	r.NoError(err)

	chain := func(h [32]byte) func(uint64) ([32]byte, error) {
		return func(height uint64) ([32]byte, error) {
			r.EqualValues(1000, height)
			return h, nil
		}
	}
	r.NoError(checkAnchor(req, 1010, chain(anchor)))
	r.ErrorContains(checkAnchor(req, 1010, chain([32]byte{0xa2})), "status 218")
	r.ErrorContains(checkAnchor(req, 999, chain(anchor)), "above the tip")

	r.NoError(checkSponsor(req, sponsor.String()))
	r.ErrorContains(checkSponsor(req, identityset.Address(5).String()), "status 203")
	r.ErrorContains(checkSponsor(req, "hdw::1/2"), "hdwallet")
	r.Contains(nextSteps(req, "f.json"), "as the sponsor:   ioctl stake2 guard submit f.json -s "+sponsor.String())

	bearer, err := qsb.NewOpRequest(s, &qsb.OpParams{Op: bucketguard.OpUnstake, Deadline: 1100})
	r.NoError(err)
	r.NoError(checkSponsor(bearer, identityset.Address(5).String()))
}
