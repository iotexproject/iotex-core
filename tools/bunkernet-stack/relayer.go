// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"fmt"
	"log"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
)

const (
	bobLowLeafAnchorStrideTicks uint64 = 45 // ~15 min at 20s tick when cached XMSSHeight <= 8 (256 leaves)
	bobXMSSSafetyReserveLeaves  uint64 = 4
	pqicmPulseStrideTicks       uint64 = 20 // ~6.6 min bidirectional cross-subnet PQ-ICM transfer pulse
)

func (s *bunkerStack) startRelayerLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.CheckpointInterval)
	defer ticker.Stop()

	log.Printf("[relayer] background checkpoint & PQ-ICM relayer started (interval=%s)", s.cfg.CheckpointInterval)
	for {
		select {
		case <-ctx.Done():
			log.Printf("[relayer] stopping background checkpoint relayer")
			return
		case <-ticker.C:
			s.runRelayerTick(ctx)
		}
	}
}

func (s *bunkerStack) runRelayerTick(parentCtx context.Context) {
	snap := s.state.Snapshot()
	if !snap.Bootstrapped || snap.Contracts.LightClientRegistry == "" {
		return
	}

	s.relayerMu.Lock()
	s.relayerTickCount++
	tickNum := s.relayerTickCount
	forceBob := s.bobForceAnchor
	s.bobForceAnchor = false
	s.relayerMu.Unlock()

	registryAddr := common.HexToAddress(snap.Contracts.LightClientRegistry)
	routerAddr := common.HexToAddress(snap.Contracts.SubnetEscrowRouter)
	s9001BoxAddr := common.HexToAddress(snap.Contracts.Subnet9001InboxOutbox)
	s9002BoxAddr := common.HexToAddress(snap.Contracts.Subnet9002InboxOutbox)
	s9003BoxAddr := common.HexToAddress(snap.Contracts.Subnet9003InboxOutbox)

	tickCtx, cancel := context.WithTimeout(parentCtx, 55*time.Second)
	defer cancel()

	// 0. Auto-respawn Rung-0 Red-Team Canary whenever the previous epoch was slain.
	if err := s.ensureActiveCanary(tickCtx); err != nil {
		log.Printf("[relayer] warn: ensureActiveCanary failed: %v", err)
	}

	// Fetch live finalized heights from Hub LightClientRegistry so we always remain monotonic across restarts.
	entries, err := subnet.FetchScorecard(tickCtx, s.hub.client, registryAddr)
	if err != nil {
		log.Printf("[relayer] warn: fetch scorecard failed: %v", err)
		return
	}
	byID := make(map[uint32]subnet.ScorecardEntry, len(entries))
	for _, e := range entries {
		byID[e.SubnetID] = e
	}

	// 1. Anchor fresh Sidecar-signed CompactMQ-GF256 (0x9001) checkpoint
	if s.subnet9001 != nil {
		if e, ok := byID[0x9001]; ok && e.Status == "ACTIVE" {
			if err := s.anchorCompactMQCheckpoint(tickCtx, registryAddr, s9001BoxAddr, e.FinalizedHeight); err != nil {
				log.Printf("[relayer] warn: 0x9001 checkpoint failed: %v", err)
			}
		}
	}

	// 2. Anchor fresh Sidecar-signed Alice-WOTS-Quorum (0x9002) checkpoint
	if s.subnet9002 != nil {
		if e, ok := byID[0x9002]; ok && e.Status == "ACTIVE" {
			if _, _, err := s.anchorAliceWOTSCheckpoint(tickCtx, registryAddr, s9002BoxAddr, e.FinalizedHeight); err != nil {
				log.Printf("[relayer] warn: 0x9002 checkpoint failed: %v", err)
			}
		}
	}

	// 3. Anchor fresh Sidecar-signed Bob-WOTS-Quorum (0x9003) checkpoint with XMSS leaf-budget protection
	if s.subnet9003 != nil {
		if e, ok := byID[0x9003]; ok && e.Status == "ACTIVE" {
			bobH := s.bobXMSSHeightEffective()
			shouldAnchorBob := bobH >= 14 || forceBob || tickNum == 1 || tickNum%bobLowLeafAnchorStrideTicks == 0
			if shouldAnchorBob {
				if _, _, err := s.anchorBobWOTSCheckpoint(tickCtx, registryAddr, s9003BoxAddr, e.FinalizedHeight); err != nil {
					log.Printf("[relayer] warn: 0x9003 checkpoint failed: %v", err)
				}
			}
		}
	}

	// 4. Periodic Bidirectional PQ-ICM Cross-Chain Pulse (every 20 relayer ticks ≈ 6-7 min):
	// alternates 1 BPQ transfers 0x9002 -> 0x9003 and 0x9003 -> 0x9002 through Hub Escrow Firewall.
	if tickNum%pqicmPulseStrideTicks == 0 {
		if err := s.runBidirectionalPQICMPulse(tickCtx, registryAddr, routerAddr, s9002BoxAddr, s9003BoxAddr); err != nil {
			log.Printf("[relayer] warn: bidirectional PQ-ICM pulse failed: %v", err)
		}
	}
}

func (s *bunkerStack) bobXMSSHeightEffective() uint8 {
	if s.bobPlugin != nil && s.bobPlugin.XMSSHeight > 0 {
		return s.bobPlugin.XMSSHeight
	}
	return 8
}

func (s *bunkerStack) aliceXMSSHeightEffective() uint8 {
	if s.alicePlugin != nil && s.alicePlugin.XMSSHeight > 0 {
		return s.alicePlugin.XMSSHeight
	}
	return aliceXMSSHeight
}

func (s *bunkerStack) anchorCompactMQCheckpoint(
	ctx context.Context,
	registryAddr common.Address,
	inboxAddr common.Address,
	lastFinalized uint64,
) error {
	tip, err := s.subnet9001.client.Eth.BlockNumber(ctx)
	if err != nil {
		return fmt.Errorf("read 0x9001 tip: %w", err)
	}
	if tip <= lastFinalized {
		return nil
	}
	hdr, err := s.subnet9001.client.Eth.HeaderByNumber(ctx, new(big.Int).SetUint64(tip))
	if err != nil {
		return fmt.Errorf("read 0x9001 header #%d: %w", tip, err)
	}
	var outboxRoot common.Hash
	if inboxAddr != (common.Address{}) {
		if _, root, err := subnet.FetchOutboxLeaves(ctx, s.subnet9001.client, inboxAddr); err == nil {
			outboxRoot = root
		}
	}

	cpHdr := subnet.CheckpointHeader{
		CommitteeRoot: s.sidecarKeys.CMQ.CommitteeRoot,
		SubnetID:      0x9001,
		Height:        tip,
		Round:         0,
		BlockHash:     hdr.Hash(),
		OutboxRoot:    outboxRoot,
		Bitmap:        0b0111,
	}
	qc, err := signViaSidecar(ctx, s.cmqSidecar, cpHdr, []uint16{0, 1, 2})
	if err != nil {
		return err
	}

	s.deployerMu.Lock()
	vGas, rcpt, err := subnet.SubmitCheckpoint(ctx, s.hub.client, s.keys.Deployer, registryAddr, cpHdr, qc)
	s.deployerMu.Unlock()
	if err != nil {
		return err
	}

	s.state.SetSubnetCheckpoint(0x9001, rcpt.TxHash.Hex(), tip)
	s.state.AddActivity(ActivityItem{
		Timestamp:   time.Now().UnixMilli(),
		Chain:       "hub",
		Kind:        "checkpointVerified",
		Summary:     fmt.Sprintf("0x9001 CompactMQ-GF256 checkpoint #%d verified (%d B, %d RV64 gas)", tip, len(qc), vGas),
		TxHash:      rcpt.TxHash.Hex(),
		BlockNumber: rcpt.BlockNumber.Uint64(),
		GasUsed:     vGas,
		SubnetID:    "0x9001",
	})
	log.Printf("[relayer] anchored 0x9001 CompactMQ-GF256 checkpoint #%d tx=%s verifyGas=%d qcBytes=%d",
		tip, rcpt.TxHash.Hex(), vGas, len(qc))
	return nil
}

func (s *bunkerStack) anchorAliceWOTSCheckpoint(
	ctx context.Context,
	registryAddr common.Address,
	inboxAddr common.Address,
	lastFinalized uint64,
) (uint64, []common.Hash, error) {
	nextSeq := lastFinalized + 1
	maxLeaves := uint64(1) << s.aliceXMSSHeightEffective()
	if nextSeq+bobXMSSSafetyReserveLeaves > maxLeaves {
		return 0, nil, fmt.Errorf("XMSS tree capacity (%d leaves) exhausted for 0x9002", maxLeaves)
	}
	tip, err := s.subnet9002.client.Eth.BlockNumber(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("read 0x9002 tip: %w", err)
	}
	hdr, err := s.subnet9002.client.Eth.HeaderByNumber(ctx, new(big.Int).SetUint64(tip))
	if err != nil {
		return 0, nil, fmt.Errorf("read 0x9002 header #%d: %w", tip, err)
	}
	var (
		leaves     []common.Hash
		outboxRoot common.Hash
	)
	if inboxAddr != (common.Address{}) {
		if lvs, root, err := subnet.FetchOutboxLeaves(ctx, s.subnet9002.client, inboxAddr); err == nil {
			leaves = lvs
			outboxRoot = root
		}
	}

	cpHdr := subnet.CheckpointHeader{
		CommitteeRoot: s.sidecarKeys.Alice.CommitteeRoot,
		SubnetID:      0x9002,
		Height:        nextSeq,
		Round:         0,
		BlockHash:     hdr.Hash(),
		OutboxRoot:    outboxRoot,
		Bitmap:        0b0111,
	}
	var qc []byte
	if s.aliceSidecar != nil {
		qc, err = signViaSidecar(ctx, s.aliceSidecar, cpHdr, []uint16{0, 1, 2})
	} else {
		votes := make(map[uint16][]byte, 3)
		for _, idx := range []uint16{0, 1, 2} {
			v, sErr := s.alicePlugin.SignVote(idx, cpHdr, s.sidecarKeys.Alice.ValidatorKeys[idx])
			if sErr != nil {
				return 0, nil, sErr
			}
			votes[idx] = v
		}
		qc, err = s.alicePlugin.AggregateQC(cpHdr, votes, s.sidecarKeys.Alice.AggregatorKey)
	}
	if err != nil {
		return 0, nil, err
	}

	s.deployerMu.Lock()
	vGas, rcpt, err := subnet.SubmitCheckpoint(ctx, s.hub.client, s.keys.Deployer, registryAddr, cpHdr, qc)
	s.deployerMu.Unlock()
	if err != nil {
		return 0, nil, err
	}

	s.state.SetSubnetCheckpoint(0x9002, rcpt.TxHash.Hex(), tip)
	s.state.AddActivity(ActivityItem{
		Timestamp:   time.Now().UnixMilli(),
		Chain:       "hub",
		Kind:        "checkpointVerified",
		Summary:     fmt.Sprintf("0x9002 Alice-WOTS-Quorum checkpoint #%d (subnet blk #%d) verified (%d B, %d RV64 gas)", nextSeq, tip, len(qc), vGas),
		TxHash:      rcpt.TxHash.Hex(),
		BlockNumber: rcpt.BlockNumber.Uint64(),
		GasUsed:     vGas,
		SubnetID:    "0x9002",
	})
	log.Printf("[relayer] anchored 0x9002 Alice-WOTS-Quorum checkpoint #%d (subnet blk #%d) tx=%s verifyGas=%d qcBytes=%d",
		nextSeq, tip, rcpt.TxHash.Hex(), vGas, len(qc))
	return nextSeq, leaves, nil
}

func (s *bunkerStack) anchorBobWOTSCheckpoint(
	ctx context.Context,
	registryAddr common.Address,
	inboxAddr common.Address,
	lastFinalized uint64,
) (uint64, []common.Hash, error) {
	if s.subnet9003 == nil || s.subnet9003.client == nil {
		return 0, nil, nil
	}
	nextSeq := lastFinalized + 1
	bobH := s.bobXMSSHeightEffective()
	maxLeaves := uint64(1) << bobH
	if maxLeaves <= bobXMSSSafetyReserveLeaves || nextSeq >= maxLeaves-bobXMSSSafetyReserveLeaves {
		s.relayerMu.Lock()
		warned := s.bobLeafWarned
		s.bobLeafWarned = true
		s.relayerMu.Unlock()
		if !warned {
			log.Printf("[relayer] 0x9003 Bob-WOTS-Quorum reached leaf-budget safety ceiling (seq=%d, XMSSHeight=%d, maxLeaves=%d); pausing 0x9003 checkpoints cleanly",
				nextSeq, bobH, maxLeaves)
		}
		return 0, nil, nil
	}

	tip, err := s.subnet9003.client.Eth.BlockNumber(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("read 0x9003 tip: %w", err)
	}
	hdr, err := s.subnet9003.client.Eth.HeaderByNumber(ctx, new(big.Int).SetUint64(tip))
	if err != nil {
		return 0, nil, fmt.Errorf("read 0x9003 header #%d: %w", tip, err)
	}
	var (
		leaves     []common.Hash
		outboxRoot common.Hash
	)
	if inboxAddr != (common.Address{}) {
		if lvs, root, err := subnet.FetchOutboxLeaves(ctx, s.subnet9003.client, inboxAddr); err == nil {
			leaves = lvs
			outboxRoot = root
		}
	}

	cpHdr := subnet.CheckpointHeader{
		CommitteeRoot: s.sidecarKeys.Bob.CommitteeRoot,
		SubnetID:      0x9003,
		Height:        nextSeq,
		Round:         0,
		BlockHash:     hdr.Hash(),
		OutboxRoot:    outboxRoot,
		Bitmap:        0b1011,
	}
	var qc []byte
	if s.bobSidecar != nil {
		qc, err = signViaSidecar(ctx, s.bobSidecar, cpHdr, []uint16{0, 1, 3})
	} else {
		votes := make(map[uint16][]byte, 3)
		for _, idx := range []uint16{0, 1, 3} {
			v, sErr := s.bobPlugin.SignVote(idx, cpHdr, s.sidecarKeys.Bob.ValidatorKeys[idx])
			if sErr != nil {
				return 0, nil, sErr
			}
			votes[idx] = v
		}
		qc, err = s.bobPlugin.AggregateQC(cpHdr, votes, s.sidecarKeys.Bob.AggregatorKey)
	}
	if err != nil {
		return 0, nil, err
	}

	s.deployerMu.Lock()
	vGas, rcpt, err := subnet.SubmitCheckpoint(ctx, s.hub.client, s.keys.Deployer, registryAddr, cpHdr, qc)
	s.deployerMu.Unlock()
	if err != nil {
		return 0, nil, err
	}

	s.state.SetSubnetCheckpoint(0x9003, rcpt.TxHash.Hex(), tip)
	s.state.AddActivity(ActivityItem{
		Timestamp:   time.Now().UnixMilli(),
		Chain:       "hub",
		Kind:        "checkpointVerified",
		Summary:     fmt.Sprintf("0x9003 Bob-WOTS-Quorum checkpoint #%d (subnet blk #%d) verified (%d B, %d RV64 gas)", nextSeq, tip, len(qc), vGas),
		TxHash:      rcpt.TxHash.Hex(),
		BlockNumber: rcpt.BlockNumber.Uint64(),
		GasUsed:     vGas,
		SubnetID:    "0x9003",
	})
	log.Printf("[relayer] anchored 0x9003 Bob-WOTS-Quorum checkpoint #%d (subnet blk #%d) tx=%s verifyGas=%d qcBytes=%d",
		nextSeq, tip, rcpt.TxHash.Hex(), vGas, len(qc))
	return nextSeq, leaves, nil
}

// runBidirectionalPQICMPulse alternates live 1 BPQ cross-subnet PQ-ICM settlements
// (0x9002 -> 0x9003 and 0x9003 -> 0x9002) through SubnetInboxOutbox + Sidecar QC +
// SubnetEscrowRouter so Explorer and bunkerpq.ai continuously display verified cross-chain traffic.
func (s *bunkerStack) runBidirectionalPQICMPulse(
	ctx context.Context,
	registryAddr common.Address,
	routerAddr common.Address,
	s9002BoxAddr common.Address,
	s9003BoxAddr common.Address,
) error {
	if s.hub == nil || s.subnet9002 == nil || s.subnet9003 == nil {
		return nil
	}
	if routerAddr == (common.Address{}) || s9002BoxAddr == (common.Address{}) || s9003BoxAddr == (common.Address{}) {
		return nil
	}

	entries, err := subnet.FetchScorecard(ctx, s.hub.client, registryAddr)
	if err != nil {
		return err
	}
	byID := make(map[uint32]subnet.ScorecardEntry, len(entries))
	for _, e := range entries {
		byID[e.SubnetID] = e
	}
	e9002, ok2 := byID[0x9002]
	e9003, ok3 := byID[0x9003]
	if !ok2 || !ok3 || e9002.Status != "ACTIVE" || e9003.Status != "ACTIVE" {
		return nil
	}

	s.relayerMu.Lock()
	s.pqicmPulseCount++
	pulseIdx := s.pqicmPulseCount
	s.relayerMu.Unlock()

	var (
		srcID       uint32
		dstID       uint32
		srcChain    *runningChain
		srcLabel    string
		srcBox      common.Address
		senderKey   = s.keys.Alice
		senderAddr  = s.keys.AliceAddr
		recipAddr   = s.keys.BobAddr
		senderLabel = "Alice"
		recipLabel  = "Bob"
	)
	if pulseIdx%2 == 1 {
		srcID, dstID = 0x9002, 0x9003
		srcChain, srcLabel, srcBox = s.subnet9002, "subnet-9002", s9002BoxAddr
		maxLeaves := uint64(1) << s.aliceXMSSHeightEffective()
		if e9002.FinalizedHeight+1 >= maxLeaves-bobXMSSSafetyReserveLeaves {
			return nil
		}
	} else {
		srcID, dstID = 0x9003, 0x9002
		srcChain, srcLabel, srcBox = s.subnet9003, "subnet-9003", s9003BoxAddr
		senderKey, senderAddr = s.keys.Bob, s.keys.BobAddr
		recipAddr = s.keys.AliceAddr
		senderLabel, recipLabel = "Bob", "Alice"
		maxLeaves := uint64(1) << s.bobXMSSHeightEffective()
		if e9003.FinalizedHeight+1 >= maxLeaves-bobXMSSSafetyReserveLeaves {
			return nil
		}
	}

	// Safety guard: require source subnet Hub Escrow balance > 5 BPQ before sending.
	escrowBal, err := s.readSubnetEscrowBalance(ctx, routerAddr, srcID)
	if err != nil {
		return err
	}
	if escrowBal.Cmp(unit.ConvertIotxToRau(5)) <= 0 {
		log.Printf("[pqicm] skipping 0x%04x -> 0x%04x pulse: 0x%04x Hub Escrow %s BPQ <= 5 BPQ",
			srcID, dstID, srcID, formatIotx(escrowBal))
		return nil
	}

	amount := unit.ConvertIotxToRau(1)
	inboxABI := bnc.SubnetInboxOutboxABI()
	sendCall, err := inboxABI.Pack("sendToSubnet", dstID, recipAddr)
	if err != nil {
		return err
	}
	sendRcpt, err := srcChain.client.SendTx(ctx, senderKey, &srcBox, amount, 5_000_000, sendCall)
	if err != nil || sendRcpt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("sendToSubnet(0x%04x -> 0x%04x) failed: err=%v", srcID, dstID, err)
	}

	var srcSeq uint64
	outEvID := inboxABI.Events["OutboundTransfer"].ID
	for _, lg := range sendRcpt.Logs {
		if lg.Address == srcBox && len(lg.Topics) >= 2 && lg.Topics[0] == outEvID {
			srcSeq = new(big.Int).SetBytes(lg.Topics[1].Bytes()).Uint64()
			break
		}
	}

	s.state.AddActivity(ActivityItem{
		Timestamp:   time.Now().UnixMilli(),
		Chain:       srcLabel,
		Kind:        "pqicmSend",
		Summary:     fmt.Sprintf("%s sent 1 BPQ on 0x%04x -> %s on 0x%04x", senderLabel, srcID, recipLabel, dstID),
		TxHash:      sendRcpt.TxHash.Hex(),
		BlockNumber: sendRcpt.BlockNumber.Uint64(),
		GasUsed:     sendRcpt.GasUsed,
		SubnetID:    fmt.Sprintf("0x%04x", srcID),
	})

	// Immediately anchor a fresh checkpoint on srcID so Hub LightClientRegistry commits the new outboxRoot!
	freshEntries, err := subnet.FetchScorecard(ctx, s.hub.client, registryAddr)
	if err != nil {
		return err
	}
	var liveFinalized uint64
	for _, fe := range freshEntries {
		if fe.SubnetID == srcID {
			liveFinalized = fe.FinalizedHeight
			break
		}
	}

	var (
		cpHeight uint64
		leaves   []common.Hash
	)
	if srcID == 0x9002 {
		cpHeight, leaves, err = s.anchorAliceWOTSCheckpoint(ctx, registryAddr, srcBox, liveFinalized)
	} else {
		cpHeight, leaves, err = s.anchorBobWOTSCheckpoint(ctx, registryAddr, srcBox, liveFinalized)
	}
	if err != nil {
		return fmt.Errorf("anchor checkpoint for PQ-ICM 0x%04x: %w", srcID, err)
	}
	if cpHeight == 0 || len(leaves) == 0 {
		return nil
	}
	if srcSeq == 0 || int(srcSeq) > len(leaves) {
		srcSeq = uint64(len(leaves))
	}

	proof := bnc.ComputeSortedMerkleProof(leaves, int(srcSeq-1))
	routerABI := bnc.SubnetEscrowRouterABI()
	routeCall, err := routerABI.Pack(
		"routeCrossSubnetTransfer",
		srcID,
		dstID,
		cpHeight,
		srcSeq,
		senderAddr,
		recipAddr,
		amount,
		proof,
	)
	if err != nil {
		return err
	}

	s.deployerMu.Lock()
	routeRcpt, err := s.hub.client.SendTx(ctx, s.keys.Deployer, &routerAddr, nil, 5_000_000, routeCall)
	s.deployerMu.Unlock()
	if err != nil || routeRcpt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("routeCrossSubnetTransfer(0x%04x -> 0x%04x seq=%d) failed: err=%v", srcID, dstID, srcSeq, err)
	}

	s.state.AddActivity(ActivityItem{
		Timestamp:   time.Now().UnixMilli(),
		Chain:       "hub",
		Kind:        "pqicmRoute",
		Summary:     fmt.Sprintf("Hub Escrow routed 1 BPQ: 0x%04x (%s) -> 0x%04x (%s)", srcID, senderLabel, dstID, recipLabel),
		TxHash:      routeRcpt.TxHash.Hex(),
		BlockNumber: routeRcpt.BlockNumber.Uint64(),
		GasUsed:     routeRcpt.GasUsed,
		SubnetID:    fmt.Sprintf("0x%04x", srcID),
	})
	if s.api != nil {
		s.api.invalidateNetworkCache()
	}
	log.Printf("[pqicm] routed live 1 BPQ cross-subnet settlement 0x%04x -> 0x%04x (seq=%d cpHeight=%d sendTx=%s routeTx=%s)",
		srcID, dstID, srcSeq, cpHeight, sendRcpt.TxHash.Hex(), routeRcpt.TxHash.Hex())
	return nil
}
