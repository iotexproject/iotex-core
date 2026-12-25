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

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
)

func (s *bunkerStack) startRelayerLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.CheckpointInterval)
	defer ticker.Stop()

	log.Printf("[relayer] background checkpoint relayer started (interval=%s)", s.cfg.CheckpointInterval)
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
	registryAddr := common.HexToAddress(snap.Contracts.LightClientRegistry)
	s9001BoxAddr := common.HexToAddress(snap.Contracts.Subnet9001InboxOutbox)
	s9002BoxAddr := common.HexToAddress(snap.Contracts.Subnet9002InboxOutbox)

	tickCtx, cancel := context.WithTimeout(parentCtx, 45*time.Second)
	defer cancel()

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
	if e, ok := byID[0x9001]; ok && e.Status == "ACTIVE" {
		if err := s.anchorCompactMQCheckpoint(tickCtx, registryAddr, s9001BoxAddr, e.FinalizedHeight); err != nil {
			log.Printf("[relayer] warn: 0x9001 checkpoint failed: %v", err)
		}
	}

	// 2. Anchor fresh Sidecar-signed Alice-WOTS-Quorum (0x9002) checkpoint
	if e, ok := byID[0x9002]; ok && e.Status == "ACTIVE" {
		if err := s.anchorAliceWOTSCheckpoint(tickCtx, registryAddr, s9002BoxAddr, e.FinalizedHeight); err != nil {
			log.Printf("[relayer] warn: 0x9002 checkpoint failed: %v", err)
		}
	}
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
) error {
	nextSeq := lastFinalized + 1
	maxLeaves := uint64(1) << aliceXMSSHeight
	if nextSeq >= maxLeaves {
		return fmt.Errorf("XMSS tree capacity (%d leaves) exhausted for 0x9002", maxLeaves)
	}
	tip, err := s.subnet9002.client.Eth.BlockNumber(ctx)
	if err != nil {
		return fmt.Errorf("read 0x9002 tip: %w", err)
	}
	hdr, err := s.subnet9002.client.Eth.HeaderByNumber(ctx, new(big.Int).SetUint64(tip))
	if err != nil {
		return fmt.Errorf("read 0x9002 header #%d: %w", tip, err)
	}
	var outboxRoot common.Hash
	if inboxAddr != (common.Address{}) {
		if _, root, err := subnet.FetchOutboxLeaves(ctx, s.subnet9002.client, inboxAddr); err == nil {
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
	qc, err := signViaSidecar(ctx, s.aliceSidecar, cpHdr, []uint16{0, 1, 2})
	if err != nil {
		return err
	}

	s.deployerMu.Lock()
	vGas, rcpt, err := subnet.SubmitCheckpoint(ctx, s.hub.client, s.keys.Deployer, registryAddr, cpHdr, qc)
	s.deployerMu.Unlock()
	if err != nil {
		return err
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
	return nil
}
