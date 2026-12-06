// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	candguardpkg "github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/ioctl/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestCandGuardCLIEndToEndOffline(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()
	keyDir := filepath.Join(tmp, "keys")

	// 1. Run `keygen` CLI command.
	kgCmd := newCandGuardKeygenCmd()
	kgCmd.SetArgs([]string{"--out-dir", keyDir})
	r.NoError(kgCmd.Execute())

	for _, name := range []string{"root.sk", "root.pk", "subroot.sk", "subroot.pk"} {
		info, err := os.Stat(filepath.Join(keyDir, name))
		r.NoError(err)
		r.Equal(os.FileMode(0o600), info.Mode().Perm(), name)
	}

	// 2. Run `gen-subtree` CLI command offline.
	owner := identityset.Address(1)
	bundlePath := filepath.Join(tmp, "validator-qcon-bundle.json")
	certPath := filepath.Join(tmp, "subtree.cert")
	genHashHex := hex.EncodeToString(bytes.Repeat([]byte{0x11}, 32))

	gsCmd := newCandGuardGenSubtreeCmd()
	gsCmd.SetArgs([]string{
		"--candidate-id", owner.String(),
		"--subroot-key", filepath.Join(keyDir, "subroot.sk"),
		"--generation", "1",
		"--seq", "1",
		"--start-epoch", "1",
		"--expires-epoch", "4",
		"--chain-id", "1",
		"--genesis-hash", genHashHex,
		"--out", bundlePath,
		"--cert-out", certPath,
	})
	r.NoError(gsCmd.Execute())

	bInfo, err := os.Stat(bundlePath)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), bInfo.Mode().Perm())
	bundle, err := candguard.ReadValidatorBundle(bundlePath)
	r.NoError(err)
	r.Equal(owner.String(), bundle.CandidateID)

	certBytes, err := candguard.LoadCertBytes(certPath)
	r.NoError(err)
	r.Len(certBytes, candguardpkg.SubtreeCertSize)

	// 3. Prepare an offline Bind request, sign it via `sign` CLI, and inspect via `inspect` CLI.
	rootPK, err := candguard.LoadPublicKey(filepath.Join(keyDir, "root.pk"))
	r.NoError(err)
	subPK, err := candguard.LoadPublicKey(filepath.Join(keyDir, "subroot.pk"))
	r.NoError(err)

	var cid [20]byte
	copy(cid[:], owner.Bytes())
	cs := &candguard.ChainState{
		ChainID:     1,
		GenesisHash: [32]byte(bytes.Repeat([]byte{0x11}, 32)),
		Height:      100,
		HeightHash:  [32]byte(bytes.Repeat([]byte{0x22}, 32)),
		CandidateID: cid,
		Owner:       owner,
		Name:        "cand1",
	}
	bindReq, err := candguard.NewBindRequest(cs, rootPK, subPK, true)
	r.NoError(err)
	bindPath := filepath.Join(tmp, "bind-req.json")
	r.NoError(candguard.WriteRequestFile(bindPath, bindReq))

	signCmd := newCandGuardSignCmd()
	signCmd.SetArgs([]string{
		bindPath,
		"--root-key", filepath.Join(keyDir, "root.sk"),
		"--subroot-key", filepath.Join(keyDir, "subroot.sk"),
	})
	r.NoError(signCmd.Execute())

	inspectCmd := newCandGuardInspectCmd()
	inspectCmd.SetArgs([]string{bindPath})
	r.NoError(inspectCmd.Execute())

	signedBind, err := candguard.ReadRequestFile(bindPath)
	r.NoError(err)
	r.True(signedBind.Complete())
	r.NoError(candguard.VerifyRequest(signedBind))

	// 4. Prepare an offline OpPublishSubtreeCert request, sign & inspect via CLI.
	cs.Guard = &candguardpkg.Guard{
		RootAlgID:          pqcrypto.AlgSLHDSA192s,
		RootPubKey:         rootPK.Bytes(),
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: subPK.Bytes(),
		Generation:         1,
		Nonce:              0,
	}
	pubReq, err := candguard.NewOpRequest(cs, &candguardpkg.GuardedCandidateOp{
		Deadline:    200,
		Op:          candguardpkg.OpPublishSubtreeCert,
		SubtreeCert: certBytes,
	})
	r.NoError(err)
	pubPath := filepath.Join(tmp, "pub-req.json")
	r.NoError(candguard.WriteRequestFile(pubPath, pubReq))

	signOpCmd := newCandGuardSignCmd()
	signOpCmd.SetArgs([]string{
		pubPath,
		"--root-key", filepath.Join(keyDir, "root.sk"),
	})
	r.NoError(signOpCmd.Execute())

	inspectOpCmd := newCandGuardInspectCmd()
	inspectOpCmd.SetArgs([]string{pubPath})
	r.NoError(inspectOpCmd.Execute())
}

func TestCandGuardDeadlineAndProtoPrinter(t *testing.T) {
	r := require.New(t)
	o := &candGuardCommonOpts{}
	cmd := newCandGuardDeactivateCmd()
	r.NoError(cmd.Flags().Parse([]string{"--candidate-id", "cand1", "--deadline-blocks", "50"}))
	// Extract the parsed flag behavior via helper directly.
	o.deadlineBlocks = 50
	dl, err := candGuardDeadline(cmd, o, 1000, false)
	r.NoError(err)
	r.Equal(uint64(1050), dl)

	o.deadline = 1000
	r.NoError(cmd.Flags().Set("deadline", "1000"))
	_, err = candGuardDeadline(cmd, o, 1000, false)
	r.ErrorContains(err, "not both")

	// Proto printer digests 16KB signatures cleanly.
	sk := identityset.PrivateKey(1)
	alg := pqcrypto.AlgSLHDSA192s
	sig := bytes.Repeat([]byte{0x01}, alg.SignatureSize())
	pk := bytes.Repeat([]byte{0x02}, alg.PublicKeySize())
	var id [20]byte
	copy(id[:], identityset.Address(1).Bytes())

	bindAct := action.NewBindCandidateGuard(&candguardpkg.BindCandidateGuard{
		CandidateID: id,
		RootAlgID:   alg,
		RootPubKey:  pk,
		AcceptSig:   sig,
	})
	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(2_000_000).SetChainID(1).SetAction(bindAct).Build()
	selp, err := action.Sign(elp, sk)
	r.NoError(err)
	out, err := printActionProto(selp.Proto())
	r.NoError(err)
	r.Contains(out, "bindCandidateGuard: <")
	r.Contains(out, "<16224 bytes, sha256 ")
	r.Less(len(out), 2500)

	opAct := action.NewGuardedCandidateOp(&candguardpkg.GuardedCandidateOp{
		CandidateID:  id,
		Generation:   1,
		Nonce:        0,
		AnchorHeight: 10,
		Deadline:     100,
		Op:           candguardpkg.OpRotateRoot,
		NewRootGuard: &candguardpkg.NewRootGuard{RootAlgID: alg, RootPubKey: pk, AcceptSig: sig},
		Sig:          sig,
	})
	elpOp := (&action.EnvelopeBuilder{}).SetNonce(2).SetGasLimit(4_000_000).SetChainID(1).SetAction(opAct).Build()
	selpOp, err := action.Sign(elpOp, sk)
	r.NoError(err)
	outOp, err := printActionProto(selpOp.Proto())
	r.NoError(err)
	r.Contains(outOp, "guardedCandidateOp: <")
	r.Equal(2, strings.Count(outOp, "<16224 bytes"))

	cp := &qcon.EpochFinalityCheckpoint{
		EpochNum:          1,
		TerminalHeight:    72,
		TerminalBlockHash: [32]byte{1},
	}
	for i := 0; i < 17; i++ {
		var s qcon.EpochFinalSigner
		s.CandidateID[0] = byte(i + 1)
		s.Generation = 1
		cp.Signers = append(cp.Signers, s)
	}
	cpAct := action.NewSubmitEpochCheckpoint(cp)
	elpCP := (&action.EnvelopeBuilder{}).SetNonce(3).SetGasLimit(10_000_000).SetChainID(1).SetAction(cpAct).Build()
	selpCP, err := action.Sign(elpCP, sk)
	r.NoError(err)
	outCP, err := printActionProto(selpCP.Proto())
	r.NoError(err)
	r.Contains(outCP, "submitEpochCheckpoint: <")
	r.Less(len(outCP), 1500)
}
