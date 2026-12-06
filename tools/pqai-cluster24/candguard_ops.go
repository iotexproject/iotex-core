// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	candguardpkg "github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/ioctl/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/state"
)

// verifyStageAKZGSunset verifies on the live node RPC that both the 0x0a KZG
// precompile and post-sunset EIP-4844 blob transactions are rejected.
func (c *cluster) verifyStageAKZGSunset(ctx context.Context) error {
	v := c.validators[0]
	cli, err := c.grpcClient(v)
	if err != nil {
		return err
	}
	inj := c.injectors[0]
	kzgAddr, err := address.FromBytes(common.HexToAddress("0x000000000000000000000000000000000000000a").Bytes())
	if err != nil {
		return err
	}

	// 1. ReadContract call to 0x0a KZG point evaluation precompile with a valid KZG proof
	//    vector must explicitly fail execution (proving the sunset disabled 0x0a).
	blobVec := new(kzg4844.Blob)
	vecCommit, err := kzg4844.BlobToCommitment(blobVec)
	if err != nil {
		return err
	}
	point := kzg4844.Point{}
	vecProof, vecClaim, err := kzg4844.ComputeProof(blobVec, point)
	if err != nil {
		return err
	}
	versionedHash := kzg4844.CalcBlobHashV1(sha256.New(), &vecCommit)
	kzgInput := make([]byte, 0, 192)
	kzgInput = append(kzgInput, versionedHash[:]...)
	kzgInput = append(kzgInput, point[:]...)
	kzgInput = append(kzgInput, vecClaim[:]...)
	kzgInput = append(kzgInput, vecCommit[:]...)
	kzgInput = append(kzgInput, vecProof[:]...)
	kzgExec := action.NewExecution(kzgAddr.String(), big.NewInt(0), kzgInput)
	nonce, err := c.accountNonce(ctx, v, inj.Addr.String())
	if err != nil {
		return err
	}
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(nonce).
		SetGasLimit(200000).
		SetGasPrice(big.NewInt(gasPriceRau)).
		SetChainID(chainID).
		SetAction(kzgExec).
		Build()
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	readResp, readErr := cli.ReadContract(readCtx, &iotexapi.ReadContractRequest{
		Execution:     kzgExec.Proto(),
		CallerAddress: inj.Addr.String(),
		GasLimit:      200000,
	})
	cancel()
	if readErr != nil {
		if !strings.Contains(readErr.Error(), "KZG") && !strings.Contains(readErr.Error(), "execution reverted") {
			return errors.Wrap(readErr, "0x0a KZG precompile ReadContract failed unexpectedly")
		}
	} else {
		if readResp.GetReceipt() == nil {
			return errors.New("expected 0x0a KZG precompile ReadContract to return a receipt")
		}
		if readResp.GetReceipt().GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
			return errors.New("expected 0x0a KZG precompile ReadContract to fail after QConStageA")
		}
	}

	// Also submit an on-chain execution targeting 0x0a and verify an explicit failed receipt.
	h, sendErr := c.sendEnvelope(ctx, v, elp, inj.PrivKey)
	if sendErr != nil {
		return errors.Wrap(sendErr, "send on-chain 0x0a KZG precompile tx")
	}
	r, rErr := c.waitReceiptSuccess(ctx, v, h, 20*time.Second)
	if r == nil {
		return errors.Wrap(rErr, "0x0a KZG precompile receipt unavailable")
	}
	if r.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
		return errors.New("expected on-chain 0x0a KZG precompile tx to fail after QConStageA")
	}

	// 2. Post-sunset EIP-4844 blob tx must be rejected by SendAction with a blob-disabled error.
	var blob kzg4844.Blob
	blob[0], blob[1] = 1, 2
	commit, err := kzg4844.BlobToCommitment(&blob)
	if err != nil {
		return err
	}
	proof, err := kzg4844.ComputeBlobProof(&blob, commit)
	if err != nil {
		return err
	}
	sidecar := &types.BlobTxSidecar{
		Blobs:       []kzg4844.Blob{blob},
		Commitments: []kzg4844.Commitment{commit},
		Proofs:      []kzg4844.Proof{proof},
	}
	nonce, err = c.accountNonce(ctx, v, inj.Addr.String())
	if err != nil {
		return err
	}
	blobExec := action.NewExecution(inj.Addr.String(), big.NewInt(0), nil)
	blobElp := (&action.EnvelopeBuilder{}).
		SetTxType(action.BlobTxType).
		SetNonce(nonce).
		SetGasLimit(100000).
		SetDynamicGas(big.NewInt(gasPriceRau*2), big.NewInt(gasPriceRau)).
		SetChainID(chainID).
		SetBlobTxData(uint256.NewInt(15), sidecar.BlobHashes(), sidecar).
		SetAction(blobExec).
		Build()
	if _, err := c.sendEnvelope(ctx, v, blobElp, inj.PrivKey); err == nil {
		return errors.New("expected post-sunset EIP-4844 blob tx to be rejected by SendAction")
	} else if !strings.Contains(strings.ToLower(err.Error()), "blob") {
		return errors.Wrap(err, "expected EIP-4844 blob tx rejection error, got non-blob error")
	}

	fmt.Println("[Stage A] Verified 0x0a KZG precompile & EIP-4844 blob tx rejection on live RPC.")
	return nil
}

// generateAllQConKeys generates cold SLH-DSA Root/SubRoot keys, builds XMSS-SHA2_16_192
// subtrees across CPU cores, and writes each validator's qcon-key.json before cluster boot.
func (c *cluster) generateAllQConKeys() error {
	start := time.Now()
	fmt.Println("[Keygen] Generating cold SLH-DSA Root/SubRoot keys + XMSS h=16 subtrees for all 24 validators...")

	workersPerTree := runtime.NumCPU()
	if workersPerTree < 1 {
		workersPerTree = 1
	}

	for i, v := range c.validators {
		if err := os.MkdirAll(v.CandGuardKeyDir, 0o700); err != nil {
			return errors.Wrapf(err, "mkdir candguard dir val-%02d", i)
		}
		if err := os.Chmod(v.CandGuardKeyDir, 0o700); err != nil {
			return errors.Wrapf(err, "chmod candguard dir val-%02d", i)
		}
		meta, err := candguard.GenerateOperatorKeys(v.CandGuardKeyDir, true)
		if err != nil {
			return errors.Wrapf(err, "keygen val-%02d", i)
		}
		_ = os.Chmod(meta.RootKeyFile, 0o600)
		_ = os.Chmod(meta.SubRootKeyFile, 0o600)
		rootSK, _, err := candguard.LoadPrivateKey(meta.RootKeyFile)
		if err != nil {
			return err
		}
		subSK, subKF, err := candguard.LoadPrivateKey(meta.SubRootKeyFile)
		if err != nil {
			return err
		}
		v.RootSK = rootSK
		v.SubRootSK = subSK

		bundle, certBytes, err := candguard.GenerateSubtreeBundle(candguard.SubtreeGenParams{
			CandidateID:  v.CandID,
			SubRootKey:   subSK,
			RootPubKey:   rootSK.PublicKey().Bytes(),
			SignerRole:   qcon.SignerRoleSubroot,
			Generation:   1,
			Seq:          1,
			StartEpoch:   3,
			ExpiresEpoch: 10,
			ChainID:      chainID,
			GenesisHash:  c.genesisHash,
			Workers:      workersPerTree,
			TreeHeight:   16,
		})
		if err != nil {
			return errors.Wrapf(err, "gen-subtree val-%02d", i)
		}
		v.QConCert = certBytes

		if err := qcon.SaveKeystoreFile(v.QConKeyPath, qcon.Keystore{
			Version:             qcon.KeystoreVersion,
			CandidateID:         hex.EncodeToString(v.CandID[:]),
			SubtreeCert:         bundle.CertHex,
			XMSSSeed:            bundle.XMSSSeedHex,
			ConsensusSubRootSK:  subKF.SeedHex,
			InitialResumeHeight: c.dualHeight,
		}); err != nil {
			return errors.Wrapf(err, "save qcon-key val-%02d", i)
		}
		if err := os.Chmod(v.QConKeyPath, 0o600); err != nil {
			return errors.Wrapf(err, "chmod qcon-key val-%02d", i)
		}
	}
	fmt.Printf("[Keygen] Generated 24 XMSS-SHA2_16_192 subtrees + SubtreeCerts in %s.\n", time.Since(start).Round(time.Millisecond))
	return nil
}

// setupStageACandGuards submits BindCandidateGuard + OpPublishSubtreeCert for all 24
// validators, verifies via real `ioctl bc candguard`, and activates qcon-key.json.
func (c *cluster) setupStageACandGuards(ctx context.Context) error {

	// Submit BindCandidateGuard for all 24 validators.
	bindHashes := make([]string, numValidators)
	for i, v := range c.validators {
		h, err := c.getHeight(ctx, v)
		if err != nil {
			return err
		}
		hHash, err := c.blockHashAt(ctx, v, h)
		if err != nil {
			return err
		}
		cs := &candguard.ChainState{
			ChainID:     chainID,
			GenesisHash: c.genesisHash,
			Height:      h,
			HeightHash:  hHash,
			CandidateID: v.CandID,
			Owner:       v.Addr,
			Name:        v.Name,
		}
		req, err := candguard.NewBindRequest(cs, v.RootSK.PublicKey(), v.SubRootSK.PublicKey(), false)
		if err != nil {
			return err
		}
		if err := candguard.SignRequest(req, v.RootSK, nil, v.SubRootSK); err != nil {
			return err
		}
		pay, err := req.ActionPayload()
		if err != nil {
			return err
		}
		gas, err := pay.IntrinsicGas()
		if err != nil {
			return err
		}
		nonce, err := c.accountNonce(ctx, v, v.Addr.String())
		if err != nil {
			return err
		}
		elp, err := req.BuildEnvelope(nonce, gas+50000, big.NewInt(gasPriceRau))
		if err != nil {
			return err
		}
		txHash, err := c.sendEnvelope(ctx, v, elp, v.PrivKey)
		if err != nil {
			return errors.Wrapf(err, "send BindCandidateGuard val-%02d", i)
		}
		bindHashes[i] = txHash
	}
	if err := c.waitReceiptsParallel(ctx, bindHashes, 60*time.Second); err != nil {
		return errors.Wrap(err, "BindCandidateGuard receipts")
	}
	fmt.Println("[Stage A] All 24 BindCandidateGuard actions committed with Status=Success.")

	// Submit GuardedCandidateOp(OpPublishSubtreeCert) for all 24 validators.
	// StartEpoch=3 is valid in both Epoch 2 (heights 49..96) and Epoch 3 (97..144).
	blocksPerEpoch := uint64(numValidators) * c.genesisCfg.WakeNumSubEpochs
	if err := c.waitForAllHeight(ctx, blocksPerEpoch+1, 60*time.Second, nil); err != nil {
		return errors.Wrap(err, "wait for Epoch 2 before OpPublishSubtreeCert")
	}
	pubHashes := make([]string, numValidators)
	anchorH, err := c.getHeight(ctx, c.validators[0])
	if err != nil {
		return err
	}
	pubEpoch := (anchorH-1)/blocksPerEpoch + 1
	if pubEpoch < 2 || pubEpoch > 3 {
		return fmt.Errorf("cannot publish SubtreeCert with StartEpoch=3 during epoch %d (height %d)", pubEpoch, anchorH)
	}
	anchorHash, err := c.blockHashAt(ctx, c.validators[0], anchorH)
	if err != nil {
		return err
	}
	for i, v := range c.validators {
		cs := &candguard.ChainState{
			ChainID:     chainID,
			GenesisHash: c.genesisHash,
			Height:      anchorH,
			HeightHash:  anchorHash,
			CandidateID: v.CandID,
			Owner:       v.Addr,
			Name:        v.Name,
			Guard: &candguardpkg.Guard{
				RootAlgID:          pqcrypto.AlgSLHDSA192s,
				RootPubKey:         v.RootSK.PublicKey().Bytes(),
				SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
				ConsensusSubRootPK: v.SubRootSK.PublicKey().Bytes(),
				Generation:         1,
				Nonce:              0,
				MinSubtreeSeqFloor: 1,
			},
		}
		req, err := candguard.NewOpRequest(cs, &candguardpkg.GuardedCandidateOp{
			Op:          candguardpkg.OpPublishSubtreeCert,
			Deadline:    anchorH + 180,
			SubtreeCert: v.QConCert,
		})
		if err != nil {
			return err
		}
		if err := candguard.SignRequest(req, v.RootSK, nil, nil); err != nil {
			return err
		}
		pay, err := req.ActionPayload()
		if err != nil {
			return err
		}
		gas, err := pay.IntrinsicGas()
		if err != nil {
			return err
		}
		nonce, err := c.accountNonce(ctx, v, v.Addr.String())
		if err != nil {
			return err
		}
		elp, err := req.BuildEnvelope(nonce, gas+50000, big.NewInt(gasPriceRau))
		if err != nil {
			return err
		}
		txHash, err := c.sendEnvelope(ctx, v, elp, v.PrivKey)
		if err != nil {
			return errors.Wrapf(err, "send OpPublishSubtreeCert val-%02d", i)
		}
		pubHashes[i] = txHash
	}
	if err := c.waitReceiptsParallel(ctx, pubHashes, 60*time.Second); err != nil {
		return errors.Wrap(err, "OpPublishSubtreeCert receipts")
	}
	fmt.Println("[Stage A] All 24 OpPublishSubtreeCert actions committed with Status=Success.")

	// Verify via real `ioctl bc candguard` for all 24 validators.
	for i, v := range c.validators {
		out, err := c.runIoctlJSON(ctx, "bc", "candguard", v.Addr.String(),
			"--endpoint", v.remoteEndpoint(), "--insecure", "-o", "json")
		if err != nil {
			return errors.Wrapf(err, "ioctl bc candguard val-%02d", i)
		}
		var resp struct {
			Message struct {
				Guarded      bool   `json:"guarded"`
				Generation   uint64 `json:"generation"`
				SubtreeCerts []any  `json:"subtreeCerts"`
			} `json:"message"`
		}
		if err := json.Unmarshal(out, &resp); err != nil {
			return errors.Wrapf(err, "parse ioctl bc candguard output for val-%02d: %s", i, string(out))
		}
		view := resp.Message
		if !view.Guarded || view.Generation != 1 || len(view.SubtreeCerts) != 1 {
			return fmt.Errorf("val-%02d candguard mismatch: %s", i, strings.TrimSpace(string(out)))
		}
	}
	fmt.Println("[Stage A] Verified all 24 CandidateGuards + SubtreeCerts via `ioctl bc candguard`.")

	// Rolling restart all 24 validators in 4 waves of 6 so consensus never halts
	// and every node activates qcon-key.json before QConDualBlockHeight.
	fmt.Println("[Stage A] Performing rolling restart (4 waves x 6 validators) to activate qcon-key.json...")
	for wave := 0; wave < 4; wave++ {
		startIdx := wave * 6
		endIdx := startIdx + 6
		var stopWG sync.WaitGroup
		stopErrs := make(chan error, 6)
		for i := startIdx; i < endIdx; i++ {
			stopWG.Add(1)
			go func(v *validatorAccount) {
				defer stopWG.Done()
				if err := c.stopValidator(ctx, v, false); err != nil {
					stopErrs <- err
					return
				}
				if err := c.writeValidatorConfig(v, true, true); err != nil {
					stopErrs <- err
					return
				}
				if c.remoteMode {
					remoteBase := filepath.Dir(v.RemoteConfigPath)
					if err := c.scpToRemote(ctx, v, v.QConKeyPath, filepath.Join(remoteBase, "qcon-key.json")); err != nil {
						stopErrs <- err
						return
					}
					if err := c.scpToRemote(ctx, v, v.ConfigPath, v.RemoteConfigPath); err != nil {
						stopErrs <- err
						return
					}
				}
			}(c.validators[i])
		}
		stopWG.Wait()
		close(stopErrs)
		for err := range stopErrs {
			if err != nil {
				return err
			}
		}

		for i := startIdx; i < endIdx; i++ {
			if err := c.startValidator(ctx, c.validators[i]); err != nil {
				return err
			}
			if err := sleepContext(ctx, 500*time.Millisecond); err != nil {
				return err
			}
		}
		var wg sync.WaitGroup
		errs := make(chan error, 6)
		for i := startIdx; i < endIdx; i++ {
			wg.Add(1)
			go func(val *validatorAccount) {
				defer wg.Done()
				if err := c.waitForGRPCPort(ctx, val, 45*time.Second); err != nil {
					errs <- err
				}
			}(c.validators[i])
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				return err
			}
		}
		tip, err := c.getHeight(ctx, c.validators[endIdx%numValidators])
		if err == nil && tip > 0 {
			var syncWG sync.WaitGroup
			for i := startIdx; i < endIdx; i++ {
				syncWG.Add(1)
				go func(val *validatorAccount) {
					defer syncWG.Done()
					_ = c.waitForHeightSingle(ctx, val, tip, 30*time.Second)
				}(c.validators[i])
			}
			syncWG.Wait()
		}
		curTip, _ := c.getHeight(ctx, c.validators[0])
		fmt.Printf("[Stage A] Rolling restart wave %d/4 complete (tip=%d, dualHeight=%d).\n", wave+1, curTip, c.dualHeight)
	}
	curTip, err := c.getHeight(ctx, c.validators[0])
	if err != nil {
		return err
	}
	if err := c.waitForAllHeight(ctx, curTip, 90*time.Second, nil); err != nil {
		return errors.Wrap(err, "wait for all 24 validators to converge after rolling restart")
	}
	curTip, err = c.getHeight(ctx, c.validators[0])
	if err != nil {
		return err
	}
	if curTip >= c.dualHeight {
		return fmt.Errorf("rolling restart finished at height %d >= dualHeight %d; increase --dual-height", curTip, c.dualHeight)
	}
	return nil
}

func (c *cluster) waitReceiptsParallel(ctx context.Context, hashes []string, timeout time.Duration) error {
	var wg sync.WaitGroup
	errs := make(chan error, len(hashes))
	for i, h := range hashes {
		wg.Add(1)
		go func(idx int, hash string) {
			defer wg.Done()
			if _, err := c.waitReceiptSuccess(ctx, c.validators[idx%numValidators], hash, timeout); err != nil {
				errs <- fmt.Errorf("val-%02d: %w", idx, err)
			}
		}(i, h)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *cluster) waitForHeightSingle(ctx context.Context, v *validatorAccount, target uint64, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := c.getHeight(ctx, v)
		if err == nil && h >= target {
			return nil
		}
		if err := sleepContext(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("val-%02d failed to reach height %d", v.Index, target)
}

func (c *cluster) submitAndVerifyEpochCheckpoint(ctx context.Context, epochNum uint64) error {
	v := c.validators[0]
	cli, err := c.grpcClient(v)
	if err != nil {
		return err
	}
	// Read EpochCommittee from staking state for epochNum to preserve exact delegate ordering.
	arg := make([]byte, 8)
	_, err = fmt.Sscanf(fmt.Sprintf("%d", epochNum), "%d", &epochNum)
	if err != nil {
		return err
	}
	arg[0] = byte(epochNum >> 56)
	arg[1] = byte(epochNum >> 48)
	arg[2] = byte(epochNum >> 40)
	arg[3] = byte(epochNum >> 32)
	arg[4] = byte(epochNum >> 24)
	arg[5] = byte(epochNum >> 16)
	arg[6] = byte(epochNum >> 8)
	arg[7] = byte(epochNum)
	// EpochCommittee state key prefix is 16 + bigEndian(epochNum) in staking, or read ReadState if supported;
	// let's read ReadMethodEpochCommittee or construct from block/state.
	// Let's check ReadState("staking", "EpochCommittee") first, and fallback to reading tip candidates.
	var members []qcon.CommitteeMember
	var startH, endH uint64

	// Compute epoch bounds directly from genesis parameters (NumDelegates=24, NumSubEpochs=2 => 48 blocks/epoch).
	blocksPerEpoch := uint64(numValidators) * c.genesisCfg.WakeNumSubEpochs
	startH = (epochNum-1)*blocksPerEpoch + 1
	endH = epochNum * blocksPerEpoch

	// Wait until block > endH is committed on chain.
	if _, err := c.waitForAnyHeight(ctx, endH+1, 120*time.Second, nil); err != nil {
		return err
	}
	termHash, err := c.blockHashAt(ctx, v, endH)
	if err != nil {
		return err
	}

	// Query the actual active delegate order for epochNum+1 via ActiveBlockProducersByEpoch.
	abpCtx, abpCancel := context.WithTimeout(ctx, 5*time.Second)
	abpResp, err := cli.ReadState(abpCtx, &iotexapi.ReadStateRequest{
		ProtocolID: []byte("poll"),
		MethodName: []byte("ActiveBlockProducersByEpoch"),
		Arguments:  [][]byte{[]byte(fmt.Sprintf("%d", epochNum+1))},
	})
	abpCancel()
	if err != nil {
		return errors.Wrapf(err, "ReadState poll ActiveBlockProducersByEpoch(%d)", epochNum+1)
	}
	var activeCands state.CandidateList
	if err := activeCands.Deserialize(abpResp.GetData()); err != nil {
		return errors.Wrapf(err, "deserialize ActiveBlockProducersByEpoch(%d)", epochNum+1)
	}
	if len(activeCands) != numValidators {
		return fmt.Errorf("epoch %d ActiveBlockProducersByEpoch returned %d delegates, want %d", epochNum+1, len(activeCands), numValidators)
	}

	byAddr := make(map[string]*validatorAccount, numValidators)
	for _, val := range c.validators {
		byAddr[val.Addr.String()] = val
	}
	for _, cand := range activeCands {
		val, ok := byAddr[cand.Address]
		if !ok {
			return fmt.Errorf("unknown active delegate %s in epoch %d", cand.Address, epochNum+1)
		}
		members = append(members, qcon.CommitteeMember{
			CandidateID:  val.CandID,
			OperatorAddr: val.CandID,
			RewardAddr:   val.CandID,
			Guard: &candguardpkg.Guard{
				RootAlgID:          pqcrypto.AlgSLHDSA192s,
				RootPubKey:         val.RootSK.PublicKey().Bytes(),
				SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
				ConsensusSubRootPK: val.SubRootSK.PublicKey().Bytes(),
				Generation:         1,
				MinSubtreeSeqFloor: 1,
			},
		})
	}
	nextRoot, err := qcon.NextEpochCommitteeRoot(members)
	if err != nil {
		return err
	}

	domain := qcon.QConDomain(chainID, c.genesisHash)
	cp := &qcon.EpochFinalityCheckpoint{
		EpochNum:               epochNum,
		TerminalHeight:         endH,
		TerminalBlockHash:      termHash,
		EpochStateCommitment:   termHash,
		NextEpochCommitteeRoot: nextRoot,
	}
	for i := 0; i < 17; i++ {
		val := c.validators[i]
		sig, err := qcon.SignEpochFinal(domain, cp, val.CandID, 1, val.SubRootSK)
		if err != nil {
			return err
		}
		cp.Signers = append(cp.Signers, sig)
	}
	sort.Slice(cp.Signers, func(i, j int) bool {
		return bytes.Compare(cp.Signers[i].CandidateID[:], cp.Signers[j].CandidateID[:]) < 0
	})

	inj := c.injectors[1]
	nonce, err := c.accountNonce(ctx, v, inj.Addr.String())
	if err != nil {
		return err
	}
	act := action.NewSubmitEpochCheckpoint(cp)
	gas, err := act.IntrinsicGas()
	if err != nil {
		return err
	}
	elp, err := (&action.EnvelopeBuilder{}).
		SetNonce(nonce).
		SetGasLimit(gas + 50000).
		SetGasPrice(big.NewInt(gasPriceRau)).
		SetChainID(chainID).
		BuildSubmitEpochCheckpoint(cp)
	if err != nil {
		return err
	}
	txHash, err := c.sendEnvelope(ctx, v, elp, inj.PrivKey)
	if err != nil {
		return errors.Wrap(err, "send SubmitEpochCheckpoint")
	}
	if _, err := c.waitReceiptSuccess(ctx, v, txHash, 30*time.Second); err != nil {
		return errors.Wrap(err, "SubmitEpochCheckpoint receipt")
	}

	// Verify via real `ioctl bc epochcheckpoint`!
	out, err := c.runIoctlJSON(ctx, "bc", "epochcheckpoint", fmt.Sprintf("%d", epochNum),
		"--endpoint", v.remoteEndpoint(), "--insecure", "-o", "json")
	if err != nil {
		return errors.Wrap(err, "ioctl bc epochcheckpoint")
	}
	var cpResp struct {
		Message struct {
			Found                  bool   `json:"found"`
			EpochNum               uint64 `json:"epochNum"`
			SignerCount            int    `json:"signerCount"`
			TermHash               string `json:"terminalBlockHash"`
			NextEpochCommitteeRoot string `json:"nextEpochCommitteeRoot"`
		} `json:"message"`
	}
	if err := json.Unmarshal(out, &cpResp); err != nil {
		return errors.Wrapf(err, "parse ioctl bc epochcheckpoint: %s", string(out))
	}
	cpView := cpResp.Message
	_ = startH
	wantRootHex := hex.EncodeToString(nextRoot[:])
	if !cpView.Found || cpView.EpochNum != epochNum || cpView.SignerCount != 17 || cpView.NextEpochCommitteeRoot != wantRootHex {
		return fmt.Errorf("unexpected epochcheckpoint view (want root=%s): %s", wantRootHex, strings.TrimSpace(string(out)))
	}
	fmt.Printf("[Stage C] Anchored & verified EpochFinalityCheckpoint for epoch %d (endHeight=%d, signers=%d/24) via `ioctl bc epochcheckpoint`.\n",
		epochNum, endH, cpView.SignerCount)
	return nil
}

// Keep unused import check clean if staking isn't directly referenced.
var _ = staking.ReadMethodCandidateGuard
