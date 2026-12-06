// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package rolldpos

import (
	"context"
	"encoding/binary"
	"math"
	"sync"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/poll"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/state/factory"
)

const (
	_stakingSubtreeCertPrefix byte = 15
	_qconBoundSnapshotMagic        = "QCS\x02"
	_qconBoundSnapshotHeader       = 4 + 8 + 32
)

type frozenEpochEntry struct {
	boundaryHeight uint64
	boundaryHash   hash.Hash256
	snap           *qcon.CommitteeSnapshot
}

func marshalBoundEpochSnapshot(boundaryHeight uint64, boundaryHash hash.Hash256, snap *qcon.CommitteeSnapshot) ([]byte, error) {
	snapBytes, err := snap.MarshalBinary()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, _qconBoundSnapshotHeader+len(snapBytes))
	out = append(out, _qconBoundSnapshotMagic...)
	out = binary.BigEndian.AppendUint64(out, boundaryHeight)
	out = append(out, boundaryHash[:]...)
	return append(out, snapBytes...), nil
}

func unmarshalBoundEpochSnapshot(data []byte) (uint64, hash.Hash256, *qcon.CommitteeSnapshot, bool, error) {
	if len(data) < _qconBoundSnapshotHeader || string(data[:4]) != _qconBoundSnapshotMagic {
		return 0, hash.ZeroHash256, nil, false, nil
	}
	bhHeight := binary.BigEndian.Uint64(data[4:12])
	var bhHash hash.Hash256
	copy(bhHash[:], data[12:44])
	var snap qcon.CommitteeSnapshot
	if err := snap.UnmarshalBinary(data[44:]); err != nil {
		return 0, hash.ZeroHash256, nil, true, err
	}
	return bhHeight, bhHash, &snap, true, nil
}

// EpochSnapshotStore persists and loads serialized epoch-boundary committee snapshots.
type EpochSnapshotStore interface {
	PutQConEpochSnapshot(epoch uint64, data []byte) error
	QConEpochSnapshot(epoch uint64) ([]byte, error)
}

// StateCommitteeConfig configures the state-backed IIP-66 committee provider.
type StateCommitteeConfig struct {
	Chain              blockchain.Blockchain
	SnapshotStore      EpochSnapshotStore
	StateReaderFactory StateReaderFactory
	ChainMgr           ChainManager
	RollDPoSProtocol   *rolldpos.Protocol
	PollProtocol       poll.Protocol
	Genesis            genesis.Genesis
	BlockIntervalFunc  func(uint64) time.Duration
	BeringHeight       uint64
}

// NewStateCommitteeProvider builds a CommitteeProvider backed by on-chain poll
// delegates, CandidateGuard records, and published StoredSubtreeCert state.
// Committee snapshots are frozen and persisted at each epoch's parent boundary
// block so mid-epoch key rotations and node restarts never diverge or halt.
func NewStateCommitteeProvider(cfg StateCommitteeConfig) func(uint64) (*qcon.CommitteeSnapshot, error) {
	var (
		mu            sync.Mutex
		frozenByEpoch = make(map[uint64]frozenEpochEntry)
	)
	attachRoundInfo := func(snap *qcon.CommitteeSnapshot) error {
		if snap == nil || len(snap.Members) != 24 {
			return qcon.ErrInvalid
		}
		proposerAddrs := make([]string, 24)
		opToCand := make(map[string][20]byte, 24)
		for i, m := range snap.Members {
			opAddr, err := address.FromBytes(m.OperatorAddr[:])
			if err != nil {
				return err
			}
			addrStr := opAddr.String()
			proposerAddrs[i] = addrStr
			opToCand[addrStr] = m.CandidateID
		}
		roundCalc := &roundCalculator{
			chain:             cfg.ChainMgr,
			timeBasedRotation: cfg.Genesis.TimeBasedRotation,
			rp:                cfg.RollDPoSProtocol,
			beringHeight:      cfg.BeringHeight,
		}
		snap.RoundInfo = func(h, tsNano uint64) (uint32, [20]byte, error) {
			if tsNano > math.MaxInt64 {
				return 0, [20]byte{}, qcon.ErrInvalid
			}
			ts := time.Unix(0, int64(tsNano)).UTC()
			r, _, err := roundCalc.RoundInfo(h, cfg.BlockIntervalFunc(h), ts)
			if err != nil {
				return 0, [20]byte{}, err
			}
			op, err := roundCalc.calculateProposer(h, r, proposerAddrs)
			if err != nil {
				return 0, [20]byte{}, err
			}
			cid, ok := opToCand[op]
			if !ok {
				return 0, [20]byte{}, qcon.ErrInvalid
			}
			return r, cid, nil
		}
		return snap.Validate()
	}
	return func(height uint64) (*qcon.CommitteeSnapshot, error) {
		if cfg.ChainMgr == nil || cfg.RollDPoSProtocol == nil || cfg.PollProtocol == nil || cfg.BlockIntervalFunc == nil {
			return nil, qcon.ErrInvalid
		}
		epoch := cfg.RollDPoSProtocol.GetEpochNum(height)
		startHeight := cfg.RollDPoSProtocol.GetEpochHeight(epoch)
		endHeight := cfg.RollDPoSProtocol.GetEpochLastBlockHeight(epoch)
		boundaryHeight := uint64(0)
		if startHeight > 0 {
			boundaryHeight = startHeight - 1
		}
		if cfg.Genesis.QConDualBlockHeight != math.MaxUint64 && cfg.Genesis.QConDualBlockHeight > 0 &&
			startHeight < cfg.Genesis.QConDualBlockHeight && cfg.Genesis.QConDualBlockHeight <= endHeight {
			// Transition epoch where QConDual activates mid-epoch: guards/certs are published
			// during Stage A before QConDualBlockHeight, so freeze at QConDualBlockHeight - 1.
			boundaryHeight = cfg.Genesis.QConDualBlockHeight - 1
		}

		tipHeight := cfg.ChainMgr.TipHeight()
		tipEpoch := cfg.RollDPoSProtocol.GetEpochNum(tipHeight)
		resolveBoundaryHash := func() (hash.Hash256, error) {
			if boundaryHeight == 0 {
				return cfg.Genesis.Hash(), nil
			}
			if tipHeight == boundaryHeight {
				return cfg.ChainMgr.TipHash(), nil
			}
			if cfg.Chain == nil {
				return hash.ZeroHash256, errors.Wrapf(factory.ErrNotSupported, "missing Chain for boundary height %d", boundaryHeight)
			}
			hdr, herr := cfg.Chain.BlockHeaderByHeight(boundaryHeight)
			if herr != nil {
				return hash.ZeroHash256, herr
			}
			if hdr == nil {
				return hash.ZeroHash256, errors.Errorf("missing boundary header at height %d", boundaryHeight)
			}
			return hdr.HashBlock(), nil
		}

		var (
			boundaryHash    hash.Hash256
			hasBoundaryHash bool
		)
		if tipHeight >= boundaryHeight {
			var bhErr error
			boundaryHash, bhErr = resolveBoundaryHash()
			if bhErr != nil {
				return nil, bhErr
			}
			hasBoundaryHash = true

			mu.Lock()
			if entry, ok := frozenByEpoch[epoch]; ok && entry.boundaryHeight == boundaryHeight && entry.boundaryHash == boundaryHash {
				mu.Unlock()
				return entry.snap, nil
			}
			mu.Unlock()

			if cfg.SnapshotStore != nil {
				raw, serr := cfg.SnapshotStore.QConEpochSnapshot(epoch)
				switch {
				case serr == nil && len(raw) > 0:
					storedHeight, storedHash, snap, hasMagic, uerr := unmarshalBoundEpochSnapshot(raw)
					if uerr != nil {
						return nil, uerr
					}
					if hasMagic && storedHeight == boundaryHeight && storedHash == boundaryHash {
						if aerr := attachRoundInfo(snap); aerr != nil {
							return nil, aerr
						}
						mu.Lock()
						if existing, ok := frozenByEpoch[epoch]; ok && existing.boundaryHeight == boundaryHeight && existing.boundaryHash == boundaryHash {
							mu.Unlock()
							return existing.snap, nil
						}
						frozenByEpoch[epoch] = frozenEpochEntry{
							boundaryHeight: boundaryHeight,
							boundaryHash:   boundaryHash,
							snap:           snap,
						}
						mu.Unlock()
						return snap, nil
					}
				case serr == nil, errors.Is(serr, db.ErrNotExist), errors.Is(serr, db.ErrBucketNotExist), errors.Is(serr, filedao.ErrNotSupported):
				default:
					return nil, serr
				}
			}
		}

		re := protocol.NewRegistry()
		if err := cfg.RollDPoSProtocol.Register(re); err != nil {
			return nil, err
		}
		ctx := genesis.WithGenesisContext(
			protocol.WithRegistry(context.Background(), re),
			cfg.Genesis,
		)
		ctx = protocol.WithFeatureWithHeightCtx(ctx)

		readBoundary := func() (protocol.StateReader, error) {
			if tipHeight == boundaryHeight {
				fork, ferr := cfg.ChainMgr.Fork(cfg.ChainMgr.TipHash())
				if ferr != nil {
					return nil, ferr
				}
				return fork.StateReader()
			}
			if cfg.StateReaderFactory == nil {
				return nil, errors.Wrapf(factory.ErrNotSupported, "missing StateReaderFactory for boundary height %d", boundaryHeight)
			}
			var boundaryHash hash.Hash256
			if boundaryHeight == 0 {
				boundaryHash = cfg.Genesis.Hash()
			} else {
				if cfg.Chain == nil {
					return nil, errors.Wrapf(factory.ErrNotSupported, "missing Chain for boundary height %d", boundaryHeight)
				}
				hdr, herr := cfg.Chain.BlockHeaderByHeight(boundaryHeight)
				if herr != nil {
					return nil, herr
				}
				boundaryHash = hdr.HashBlock()
			}
			return cfg.StateReaderFactory.StateReaderAt(boundaryHeight, boundaryHash)
		}

		var (
			sr     protocol.StateReader
			cands  state.CandidateList
			freeze bool
			err    error
		)
		switch {
		case tipHeight >= boundaryHeight && (epoch <= tipEpoch || tipHeight == boundaryHeight):
			// Always load the immutable boundary state rather than falling back to mutable live tip
			// state; mid-epoch key rotations would otherwise diverge between restarted and continuous nodes.
			sr, err = readBoundary()
			if err != nil {
				return nil, err
			}
			if cfg.RollDPoSProtocol.GetEpochNum(boundaryHeight) == epoch {
				cands, err = cfg.PollProtocol.Delegates(ctx, sr)
			} else {
				cands, err = cfg.PollProtocol.NextDelegates(ctx, sr)
			}
			if tipHeight > boundaryHeight || cfg.ChainMgr.TipHeight() == boundaryHeight {
				freeze = true
			}
		case epoch == tipEpoch+1:
			// Speculative preview before boundaryHeight is finalized; do not freeze yet.
			fork, ferr := cfg.ChainMgr.Fork(cfg.ChainMgr.TipHash())
			if ferr != nil {
				return nil, ferr
			}
			if sr, ferr = fork.StateReader(); ferr != nil {
				return nil, ferr
			}
			cands, err = cfg.PollProtocol.NextDelegates(ctx, sr)
		default:
			return nil, errors.Errorf("invalid epoch number %d compared to tip epoch %d", epoch, tipEpoch)
		}
		if err != nil {
			return nil, err
		}
		if len(cands) != 24 {
			return nil, errors.Wrapf(qcon.ErrInvalid, "expected 24 delegates, got %d", len(cands))
		}

		members := make([]qcon.CommitteeMember, 24)
		for i, cand := range cands {
			if cand == nil {
				return nil, qcon.ErrInvalid
			}
			opAddr, err := address.FromString(cand.Address)
			if err != nil {
				return nil, err
			}
			candAddr := opAddr
			if cand.Identity != "" {
				candAddr, err = address.FromString(cand.Identity)
				if err != nil {
					return nil, err
				}
			}
			var candID, opBytes, rewBytes [20]byte
			copy(candID[:], candAddr.Bytes())
			copy(opBytes[:], opAddr.Bytes())
			if cand.RewardAddress != "" {
				if rewAddr, err := address.FromString(cand.RewardAddress); err == nil {
					copy(rewBytes[:], rewAddr.Bytes())
				}
			}
			rewUpdated := false
			if rewAddr, updated, rerr := staking.CandidateRewardAddress(sr, candAddr); rerr == nil {
				if rewAddr != nil {
					copy(rewBytes[:], rewAddr.Bytes())
				}
				rewUpdated = updated
			}
			guardRec, err := staking.ReadCandidateGuard(sr, candID)
			if err != nil {
				return nil, err
			}
			certs, err := readCandidateSubtreeCerts(sr, candID)
			if err != nil {
				return nil, err
			}
			members[i] = qcon.CommitteeMember{
				CandidateID:          candID,
				OperatorAddr:         opBytes,
				RewardAddr:           rewBytes,
				RewardAddressUpdated: rewUpdated,
				Guard:                &guardRec.Guard,
				SubtreeCerts:         certs,
			}
		}

		snap := &qcon.CommitteeSnapshot{
			Epoch:       epoch,
			StartHeight: startHeight,
			EndHeight:   endHeight,
			Members:     members,
		}
		if err := attachRoundInfo(snap); err != nil {
			return nil, err
		}

		if freeze && hasBoundaryHash {
			if cfg.SnapshotStore != nil {
				raw, merr := marshalBoundEpochSnapshot(boundaryHeight, boundaryHash, snap)
				if merr != nil {
					return nil, merr
				}
				if perr := cfg.SnapshotStore.PutQConEpochSnapshot(epoch, raw); perr != nil {
					return nil, perr
				}
			}
			mu.Lock()
			if existing, ok := frozenByEpoch[epoch]; ok && existing.boundaryHeight == boundaryHeight && existing.boundaryHash == boundaryHash {
				mu.Unlock()
				return existing.snap, nil
			}
			frozenByEpoch[epoch] = frozenEpochEntry{
				boundaryHeight: boundaryHeight,
				boundaryHash:   boundaryHash,
				snap:           snap,
			}
			mu.Unlock()
		}

		return snap, nil
	}
}

func readCandidateSubtreeCerts(sr protocol.StateReader, candID [20]byte) ([]*qcon.SubtreeCert, error) {
	prefix := append([]byte{_stakingSubtreeCertPrefix}, candID[:]...)
	end := make([]byte, len(prefix)+33)
	copy(end, prefix)
	for i := len(prefix); i < len(end); i++ {
		end[i] = 255
	}
	_, it, err := sr.States(
		protocol.NamespaceOption(state.StakingNamespace),
		protocol.RangeOption(prefix, end),
		protocol.ObjectOption(&staking.StoredSubtreeCert{}),
	)
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	certs := make([]*qcon.SubtreeCert, 0, it.Size())
	for i := 0; i < it.Size(); i++ {
		var rec staking.StoredSubtreeCert
		if _, err := it.Next(&rec); err != nil {
			return nil, err
		}
		c, err := qcon.ParseSubtreeCert(rec.Certificate)
		if err != nil {
			return nil, err
		}
		certs = append(certs, c)
	}
	return certs, nil
}
