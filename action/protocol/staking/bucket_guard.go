// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"
	"encoding/binary"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

// Asset Shelter: Quantum-Safe Staking Buckets (IIP-65). Rules and transcripts
// live in bucketguard; this file persists _bucketGuard = 9 and _anchorRing = 13,
// wires BindBucketGuard and GuardedBucketOp, and enforces §10 write guards on
// native buckets, candidate self-stake references, and endorsements.

// bucketGuardEventTopic is
// Keccak-256("BucketGuard(uint64,uint64,bytes32,uint64,uint64,address,address)")
// (IIP-65 §11).
var bucketGuardEventTopic = hash.BytesToHash256(common.FromHex("0x4f1fdf0147920455e35f6845574ab0c83ec3a3a8dd8f8c5fcce1be972acc5a49"))

// bucketGuardOpBind is the event op tag of BindBucketGuard; guarded ops use
// their bucketguard.Op value.
const (
	bucketGuardOpBind = 0

	// AnchorRingSize is the bounded slot count of _anchorRing = 13 (IIP-65 §4).
	AnchorRingSize uint64 = 262_144

	anchorRingRecordLen = 8 + 32
)

// BucketGuardRecord is the state form of bucketguard.Guard, stored under
// _bucketGuard = 9 in the staking namespace. Exported so that the Erigon
// storage registry can register it explicitly (IIP-65 §4).
type BucketGuardRecord struct {
	bucketguard.Guard
}

// Serialize implements state.Serializer.
func (r *BucketGuardRecord) Serialize() ([]byte, error) { return r.Guard.Serialize() }

// Deserialize implements state.Deserializer.
func (r *BucketGuardRecord) Deserialize(b []byte) error { return r.Guard.Deserialize(b) }

// Encode implements systemcontracts.GenericValueContainer for Erigon dual-storage.
func (r *BucketGuardRecord) Encode() (systemcontracts.GenericValue, error) {
	data, err := r.Serialize()
	if err != nil {
		return systemcontracts.GenericValue{}, err
	}
	return systemcontracts.GenericValue{PrimaryData: data}, nil
}

// Decode implements systemcontracts.GenericValueContainer for Erigon dual-storage.
func (r *BucketGuardRecord) Decode(v systemcontracts.GenericValue) error {
	return r.Deserialize(v.PrimaryData)
}

func bucketGuardKey(index uint64) []byte {
	return append([]byte{_bucketGuard}, byteutil.Uint64ToBytesBigEndian(index)...)
}

// getBucketGuard returns the guard record of a bucket, or nil if there is none.
// Any other read error is a backend failure and must abort the block (IIP-65 §9.3).
func getBucketGuard(sr protocol.StateReader, index uint64) (*bucketguard.Guard, error) {
	var r BucketGuardRecord
	_, err := sr.State(&r, protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(bucketGuardKey(index)))
	switch errors.Cause(err) {
	case nil:
		return &r.Guard, nil
	case state.ErrStateNotExist:
		return nil, nil
	default:
		return nil, errors.Wrapf(err, "failed to read guard of bucket %d", index)
	}
}

func putBucketGuard(sm protocol.StateManager, index uint64, g *bucketguard.Guard) error {
	_, err := sm.PutState(&BucketGuardRecord{Guard: *g}, protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(bucketGuardKey(index)))
	return errors.Wrapf(err, "failed to write guard of bucket %d", index)
}

// deleteBucketGuardWithBucket removes a bucket's guard record, a tombstone
// included, in the same snapshot that deletes the bucket (IIP-65 §4). Bucket
// indices are never reused, so the record would otherwise be orphaned.
func deleteBucketGuardWithBucket(ctx context.Context, sm protocol.StateManager, index uint64) error {
	if !protocol.MustGetFeatureCtx(ctx).EnableAssetShelter {
		return nil
	}
	g, err := getBucketGuard(sm, index)
	if err != nil || g == nil {
		return err
	}
	_, err = sm.DelState(protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(bucketGuardKey(index)), protocol.ObjectOption(&BucketGuardRecord{}))
	return errors.Wrapf(err, "failed to delete guard of bucket %d", index)
}

// AnchorRingRecord is one 40-byte EIP-2935-style block-hash anchor slot stored
// under _anchorRing = 13 in the staking namespace (IIP-65 §4):
//
//	key   = _anchorRing || uint32_be(uint32(h % AnchorRingSize))
//	value = uint64_be(recordedHeight) || blockHash(32)
//
// Exported so that the Erigon storage registry can register it explicitly.
type AnchorRingRecord struct {
	RecordedHeight uint64
	BlockHash      hash.Hash256
}

// Serialize implements state.Serializer.
func (r *AnchorRingRecord) Serialize() ([]byte, error) {
	b := make([]byte, anchorRingRecordLen)
	binary.BigEndian.PutUint64(b[:8], r.RecordedHeight)
	copy(b[8:], r.BlockHash[:])
	return b, nil
}

// Deserialize implements state.Deserializer.
func (r *AnchorRingRecord) Deserialize(b []byte) error {
	if len(b) != anchorRingRecordLen {
		return errors.Errorf("anchor ring: invalid record length %d, want %d", len(b), anchorRingRecordLen)
	}
	r.RecordedHeight = binary.BigEndian.Uint64(b[:8])
	copy(r.BlockHash[:], b[8:])
	return nil
}

// Encode implements systemcontracts.GenericValueContainer for Erigon dual-storage.
func (r *AnchorRingRecord) Encode() (systemcontracts.GenericValue, error) {
	data, err := r.Serialize()
	if err != nil {
		return systemcontracts.GenericValue{}, err
	}
	return systemcontracts.GenericValue{PrimaryData: data}, nil
}

// Decode implements systemcontracts.GenericValueContainer for Erigon dual-storage.
func (r *AnchorRingRecord) Decode(v systemcontracts.GenericValue) error {
	return r.Deserialize(v.PrimaryData)
}

func anchorRingKey(height uint64) []byte {
	key := make([]byte, 5)
	key[0] = _anchorRing
	binary.BigEndian.PutUint32(key[1:], uint32(height%AnchorRingSize))
	return key
}

func getAnchorRing(sr protocol.StateReader, height uint64) (bucketguard.AnchorEntry, error) {
	var r AnchorRingRecord
	_, err := sr.State(&r, protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(anchorRingKey(height)))
	switch errors.Cause(err) {
	case nil:
		return bucketguard.AnchorEntry{
			RecordedHeight: r.RecordedHeight,
			Hash:           [32]byte(r.BlockHash),
			Exists:         true,
		}, nil
	case state.ErrStateNotExist:
		return bucketguard.AnchorEntry{}, nil
	default:
		return bucketguard.AnchorEntry{}, errors.Wrapf(err, "failed to read anchor ring slot for block %d", height)
	}
}

func putAnchorRing(sm protocol.StateManager, recordedHeight uint64, blockHash hash.Hash256) error {
	r := &AnchorRingRecord{
		RecordedHeight: recordedHeight,
		BlockHash:      blockHash,
	}
	_, err := sm.PutState(r, protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(anchorRingKey(recordedHeight)))
	return errors.Wrapf(err, "failed to write anchor ring slot for block %d", recordedHeight)
}

// writeAnchorRingPreState writes (H - 1, parentBlockHash) into _anchorRing at
// the prologue (CreatePreStates) of every block H >= QSBHeight with H > 0
// (IIP-65 §4).
func writeAnchorRingPreState(ctx context.Context, sm protocol.StateManager) error {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	if !featureCtx.EnableAssetShelter || blkCtx.BlockHeight == 0 {
		return nil
	}
	parentHeight := blkCtx.BlockHeight - 1
	bcCtx, ok := protocol.GetBlockchainCtx(ctx)
	if !ok {
		return errors.New("blockchain context unavailable for anchor ring pre-state")
	}
	var parentHash hash.Hash256
	switch {
	case bcCtx.Tip.Height == parentHeight && (parentHeight > 0 || bcCtx.Tip.Hash != hash.ZeroHash256):
		parentHash = bcCtx.Tip.Hash
	case parentHeight == 0:
		if g, gOk := genesis.ExtractGenesisContext(ctx); gOk {
			parentHash = g.Hash()
		}
	case bcCtx.GetBlockHash != nil:
		var err error
		parentHash, err = bcCtx.GetBlockHash(parentHeight)
		if err != nil {
			return errors.Wrapf(err, "failed to read parent block hash at height %d", parentHeight)
		}
	default:
		return errors.Errorf("parent block hash unavailable at height %d (tip height %d)", parentHeight, bcCtx.Tip.Height)
	}
	return putAnchorRing(sm, parentHeight, parentHash)
}

// ReadAnchorRing reads _anchorRing[height % AnchorRingSize] from sr. Absent
// slots return Exists = false and err = nil.
func ReadAnchorRing(sr protocol.StateReader, height uint64) (bucketguard.AnchorEntry, error) {
	return getAnchorRing(sr, height)
}

// bucketAuth is the authority under which a native bucket or endorsement is
// written (IIP-65 §10). The zero value, legacyAuth, is any authority other than
// the guard: the owner's ECDSA key, a deposit, or a protocol rule. On a guarded
// bucket it may only add to the staked amount. A guard grant authorizes the
// changes of the one verified operation it was issued for.
type bucketAuth struct {
	grant *bucketguard.Grant
}

var legacyAuth = bucketAuth{}

func guardAuth(g *bucketguard.Grant) bucketAuth { return bucketAuth{grant: g} }

// bucketField is one field of a native bucket that an operation may change.
type bucketField uint16

const (
	fieldOwner bucketField = 1 << iota
	fieldCandidate
	fieldStakedAmount
	fieldStakedDuration
	fieldStakeStartTime
	fieldUnstakeStartTime
	fieldAutoStake
	fieldOther // any field no native-bucket operation changes
)

// changedFields returns the fields in which next differs from prior.
func changedFields(prior, next *VoteBucket) bucketField {
	var f bucketField
	if !address.Equal(prior.Owner, next.Owner) {
		f |= fieldOwner
	}
	if !address.Equal(prior.Candidate, next.Candidate) {
		f |= fieldCandidate
	}
	if prior.StakedAmount.Cmp(next.StakedAmount) != 0 {
		f |= fieldStakedAmount
	}
	if prior.StakedDuration != next.StakedDuration {
		f |= fieldStakedDuration
	}
	if !prior.StakeStartTime.Equal(next.StakeStartTime) {
		f |= fieldStakeStartTime
	}
	if !prior.UnstakeStartTime.Equal(next.UnstakeStartTime) {
		f |= fieldUnstakeStartTime
	}
	if prior.AutoStake != next.AutoStake {
		f |= fieldAutoStake
	}
	if prior.Index != next.Index || !prior.CreateTime.Equal(next.CreateTime) ||
		prior.ContractAddress != next.ContractAddress ||
		prior.StakedDurationBlockNumber != next.StakedDurationBlockNumber ||
		prior.CreateBlockHeight != next.CreateBlockHeight ||
		prior.StakeStartBlockHeight != next.StakeStartBlockHeight ||
		prior.UnstakeStartBlockHeight != next.UnstakeStartBlockHeight ||
		prior.Timestamped != next.Timestamped {
		f |= fieldOther
	}
	return f
}

// guardedOpFields are the fields each guarded operation changes. WITHDRAW
// deletes the bucket and ROTATE / co-signer / endorsement ops write none.
var guardedOpFields = map[bucketguard.Op]bucketField{
	bucketguard.OpUnstake:         fieldUnstakeStartTime,
	bucketguard.OpTransfer:        fieldOwner,
	bucketguard.OpChangeCandidate: fieldCandidate,
	bucketguard.OpRestake:         fieldStakedDuration | fieldStakeStartTime | fieldAutoStake,
}

// checkBucketWrite enforces IIP-65 §10 on a write of bucket index from prior
// to next, or its deletion when next is nil. On a guarded bucket, legacy
// authority may only add to the staked amount, and a guard grant only covers
// its own bucket, counters and operation.
func (csm *candSM) checkBucketWrite(index uint64, prior, next *VoteBucket, auth bucketAuth) error {
	if !csm.guardEnforced {
		return nil
	}
	g, err := getBucketGuard(csm.StateManager, index)
	if err != nil || !g.IsGuarded() {
		return err
	}
	if auth.grant != nil {
		if !auth.grant.Covers(index, g) {
			return guardReceiptError(errors.Wrapf(bucketguard.ErrBucketGuarded, "grant does not cover bucket %d", index))
		}
		op := auth.grant.Op()
		if next == nil {
			if op == bucketguard.OpWithdraw {
				return nil
			}
		} else if changed := changedFields(prior, next); changed&^guardedOpFields[op] == 0 {
			return nil
		}
		return guardReceiptError(errors.Wrapf(bucketguard.ErrBucketGuarded, "%s may not make this change to bucket %d", op, index))
	}
	if next != nil && changedFields(prior, next)&^fieldStakedAmount == 0 && next.StakedAmount.Cmp(prior.StakedAmount) >= 0 {
		return nil
	}
	return guardReceiptError(errors.Wrapf(bucketguard.ErrBucketGuarded, "bucket %d", index))
}

// checkSelfStakeWrite refuses a candidate write that makes a guarded bucket a
// self-stake bucket under classical candidate activation (IIP-65 §3(b)).
func (csm *candSM) checkSelfStakeWrite(d *Candidate) error {
	if !csm.guardEnforced || !d.isSelfStakeBucketSettled() {
		return nil
	}
	if cur := csm.candCenter.GetByIdentifier(d.GetIdentifier()); cur != nil && cur.SelfStakeBucketIdx == d.SelfStakeBucketIdx {
		return nil
	}
	g, err := getBucketGuard(csm.StateManager, d.SelfStakeBucketIdx)
	if err != nil {
		return err
	}
	return guardReceiptError(bucketguard.RejectIfGuarded(g))
}

// keepReceiptError wraps err unless it is a ReceiptError, which the staking
// protocol recognizes only unwrapped.
func keepReceiptError(err error, format string, args ...any) error {
	if _, ok := err.(ReceiptError); ok {
		return err
	}
	return errors.Wrapf(err, format, args...)
}

// rejectGuardedBucket is the IIP-65 §10 check of every legacy action that would
// change a native bucket's owner, candidate, duration, auto-stake flag,
// stake status, role or existence.
func (p *Protocol) rejectGuardedBucket(ctx context.Context, csm CandidateStateManager, index uint64) error {
	if !protocol.MustGetFeatureCtx(ctx).EnableAssetShelter {
		return nil
	}
	g, err := getBucketGuard(csm.SM(), index)
	if err != nil {
		return err
	}
	return guardReceiptError(bucketguard.RejectIfGuarded(g))
}

// guardReceiptError maps a bucketguard error to its receipt status. Errors
// from outside bucketguard pass through unchanged.
func guardReceiptError(err error) error {
	if err == nil {
		return nil
	}
	for _, m := range []struct {
		target error
		status iotextypes.ReceiptStatus
	}{
		{bucketguard.ErrBucketGuarded, iotextypes.ReceiptStatus_ErrBucketGuarded},
		{bucketguard.ErrBucketNotGuarded, iotextypes.ReceiptStatus_ErrBucketNotGuarded},
		{bucketguard.ErrGuardMismatch, iotextypes.ReceiptStatus_ErrGuardMismatch},
		{bucketguard.ErrGuardSignature, iotextypes.ReceiptStatus_ErrGuardSignature},
		{bucketguard.ErrGuardScope, iotextypes.ReceiptStatus_ErrGuardScope},
		{bucketguard.ErrCandidateMismatch, iotextypes.ReceiptStatus_ErrCandidateMismatch},
		{bucketguard.ErrSponsorMismatch, iotextypes.ReceiptStatus_ErrUnauthorizedOperator},
		// Stateless failures are rejected before execution; one surfacing here
		// is still a deterministic verdict on the action, not a node fault.
		{bucketguard.ErrMalformed, iotextypes.ReceiptStatus_Failure},
	} {
		if errors.Is(err, m.target) {
			return &handleError{err: err, failureStatus: m.status}
		}
	}
	return err
}

// guardDomain is the chain-instance domain of the guard transcripts: the
// native chain ID and the genesis block hash (IIP-65 §7).
func guardDomain(ctx context.Context) bucketguard.Domain {
	g := genesis.MustExtractGenesisContext(ctx)
	return bucketguard.NewDomain(protocol.MustGetBlockchainCtx(ctx).ChainID, g.Hash())
}

func qsbActivationHeight(ctx context.Context, execHeight uint64) uint64 {
	g, ok := genesis.ExtractGenesisContext(ctx)
	if !ok {
		return 0
	}
	h := max(g.ToBeEnabledBlockHeight, g.ZanzibarGammaBlockHeight)
	if h > execHeight {
		return 0
	}
	return h
}

func (p *Protocol) validateBindBucketGuard(ctx context.Context, elp action.Envelope) error {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if !featureCtx.EnableAssetShelter {
		return errors.Wrap(action.ErrInvalidAct, "bucket guard is disabled")
	}
	return checkGuardEnvelope(ctx, elp)
}

// validateGuardedBucketOp applies the stateless guard checks (including the
// fork gate on coordinated endorsement ops 7–9) and the staking rules of the
// underlying operation, matching legacy actions.
func (p *Protocol) validateGuardedBucketOp(ctx context.Context, elp action.Envelope, act *action.GuardedBucketOp) error {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if !featureCtx.EnableAssetShelter {
		return errors.Wrap(action.ErrInvalidAct, "bucket guard is disabled")
	}
	if err := checkGuardEnvelope(ctx, elp); err != nil {
		return err
	}
	op := act.Guard()
	switch op.Op {
	case bucketguard.OpRestake:
		if featureCtx.CheckStakingDurationUpperLimit && op.Duration > _stakeDurationLimit {
			return ErrDurationTooHigh
		}
	case bucketguard.OpChangeCandidate:
		if !action.IsValidCandidateName(op.CandidateName) {
			return action.ErrInvalidCanName
		}
	}
	return nil
}

// checkGuardEnvelope repeats the stateless checks of a guard action (IIP-65 §8,
// §9.1): its SanityCheck (and fork-dependent endorsement-op check), and its
// intrinsic gas against the gas limit. An action submitted in a TX_CONTAINER is
// checked by the action pool as the container, whose SanityCheck does not read
// the calldata and whose intrinsic gas uses the execution formula. Repeating the
// check in Validate and before execution keeps invalid container actions out of
// proposed blocks and invalidates blocks that include them.
func checkGuardEnvelope(ctx context.Context, elp action.Envelope) error {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if err := elp.Action().SanityCheck(); err != nil {
		return errors.Wrap(action.ErrInvalidAct, err.Error())
	}
	if opAct, ok := elp.Action().(*action.GuardedBucketOp); ok {
		if err := opAct.Guard().ValidateForFork(bucketguard.ParamsV1(), featureCtx.EnablePQConsensusGuard); err != nil {
			return errors.Wrap(action.ErrInvalidAct, err.Error())
		}
	}
	gas, err := elp.IntrinsicGas()
	if err != nil {
		return errors.Wrap(action.ErrInvalidAct, err.Error())
	}
	if gas > elp.Gas() {
		return errors.Wrapf(action.ErrIntrinsicGas, "guard action needs %d gas, limit %d", gas, elp.Gas())
	}
	return nil
}

// fetchNativeBucket loads a bucket for the guard actions. Unlike fetchBucket,
// only "no such bucket" is a receipt; any other read error is a backend
// failure and aborts the block (IIP-65 §9.3). A bucket that is not native fails
// with notNative: ErrGuardScope for BIND (§5), ErrBucketNotGuarded for an op
// (§9.2 step 2), since no such bucket can be guarded.
func fetchNativeBucket(csm CandidateStateManager, index uint64, notNative error) (*VoteBucket, error) {
	bucket, err := csm.NativeBucket(index)
	switch errors.Cause(err) {
	case nil:
	case state.ErrStateNotExist:
		return nil, &handleError{
			err:           errors.Wrapf(err, "bucket %d does not exist", index),
			failureStatus: iotextypes.ReceiptStatus_ErrInvalidBucketIndex,
		}
	default:
		return nil, errors.Wrapf(err, "failed to read bucket %d", index)
	}
	if !bucket.IsNative() {
		return nil, guardReceiptError(errors.Wrapf(notNative, "bucket %d is not native", index))
	}
	return bucket, nil
}

// handleBindBucketGuard follows IIP-65 §5. Steps 1–3 (snapshot, native bucket,
// caller is owner) are here; steps 4–7 are bucketguard.AuthorizeBind.
func (p *Protocol) handleBindBucketGuard(ctx context.Context, act *action.BindBucketGuard, csm CandidateStateManager,
) (*receiptLog, []*action.TransactionLog, error) {
	return p.checkBindBucketGuard(ctx, act, csm, false)
}

func (p *Protocol) checkBindBucketGuard(ctx context.Context, act *action.BindBucketGuard, csm CandidateStateManager, preflight bool,
) (*receiptLog, []*action.TransactionLog, error) {
	actionCtx := protocol.MustGetActionCtx(ctx)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if !featureCtx.EnableAssetShelter {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "bucket guard is disabled")
	}
	log := newReceiptLog(p.addr.String())
	index := act.BucketIndex()

	bucket, err := fetchNativeBucket(csm, index, bucketguard.ErrGuardScope)
	if err != nil {
		return log, nil, err
	}
	if err := validateBucketOwner(bucket, actionCtx.Caller); err != nil {
		return log, nil, err
	}
	scope, err := resolveBindScope(featureCtx, csm, bucket, blkCtx.BlockHeight)
	if err != nil {
		return log, nil, err
	}
	cur, err := getBucketGuard(csm.SM(), index)
	if err != nil {
		return log, nil, err
	}
	next, err := bucketguard.AuthorizeBind(bucketguard.ParamsV1(), guardDomain(ctx),
		bucket.Owner, scope, cur, act.Guard(), blkCtx.BlockHeight)
	if err != nil {
		return log, nil, guardReceiptError(err)
	}
	if preflight {
		return nil, nil, nil
	}
	if err := putBucketGuard(csm.SM(), index, next); err != nil {
		return log, nil, err
	}
	addBucketGuardEvent(log, index, bucketGuardOpBind, next, actionCtx.Caller, nil)
	return log, nil, nil
}

// resolveBindScope evaluates the structural §3(b) and §3(c) scope rules on
// BindBucketGuard (IIP-65 §3, §5 step 4). Prior to EnablePQConsensusGuard, any
// self-stake reference or any endorsement record (even expired) disqualifies
// the bucket. Under EnablePQConsensusGuard, a non-candidate-owned bucket with
// an active Endorsed record is permitted so the endorser can bind a BucketGuard.
func resolveBindScope(featureCtx protocol.FeatureCtx, csm CandidateStateManager, bucket *VoteBucket, height uint64) (bucketguard.BindScope, error) {
	index := bucket.Index
	selfCand := csm.GetBySelfStakingIndex(index)
	var endorse *Endorsement
	switch e, err := NewEndorsementStateReader(csm.SM()).Get(index); errors.Cause(err) {
	case nil:
		endorse = e
	case state.ErrStateNotExist:
	default:
		return bucketguard.BindScope{}, errors.Wrapf(err, "failed to read endorsement of bucket %d", index)
	}
	if !featureCtx.EnablePQConsensusGuard {
		return bucketguard.BindScope{
			SelfStake: selfCand != nil,
			Endorsed:  endorse != nil,
		}, nil
	}
	candOwnedSelfStake := selfCand != nil && address.Equal(selfCand.Owner, bucket.Owner)
	if candOwnedSelfStake {
		return bucketguard.BindScope{SelfStake: true, Endorsed: endorse != nil}, nil
	}
	if endorse == nil {
		return bucketguard.BindScope{SelfStake: selfCand != nil}, nil
	}
	var status EndorsementStatus
	if featureCtx.EnforceLegacyEndorsement {
		status = endorse.LegacyStatus(height)
	} else {
		status = endorse.Status(height)
	}
	if status == Endorsed {
		return bucketguard.BindScope{}, nil
	}
	return bucketguard.BindScope{SelfStake: selfCand != nil, Endorsed: true}, nil
}

// anchorRingReader reads _anchorRing[height % AnchorRingSize] from state
// (IIP-65 §4, §9.2 step 4). In consensus (preflight == false) it reads strictly
// from _anchorRing so snapshot-restored validators never consult historical
// block headers. During local mempool / estimateGas preflight (preflight ==
// true) at upcoming height tip + 1, CreatePreStates for block tip + 1 has not
// run yet, so an anchor at tip is served from BlockchainCtx.Tip.
func anchorRingReader(ctx context.Context, sr protocol.StateReader, preflight bool) func(uint64) (bucketguard.AnchorEntry, error) {
	return func(height uint64) (bucketguard.AnchorEntry, error) {
		if preflight {
			blkHeight := protocol.MustGetBlockCtx(ctx).BlockHeight
			if bcCtx, ok := protocol.GetBlockchainCtx(ctx); ok && blkHeight > 0 && height == blkHeight-1 && bcCtx.Tip.Height == height {
				return bucketguard.AnchorEntry{
					RecordedHeight: height,
					Hash:           [32]byte(bcCtx.Tip.Hash),
					Exists:         true,
				}, nil
			}
		}
		return getAnchorRing(sr, height)
	}
}

// handleGuardedBucketOp follows IIP-65 §9.2:
//
//  2. the bucket exists, is native and guarded;
//  3. a bound sponsor is the sender;
//  4. generation, nonce, anchor window and _anchorRing match (bucketguard.CheckOp);
//  5. co-signer preconditions, op staking preconditions, and coSignerSig presence;
//  6. k in {1, 2} SLH-DSA signature verifications (bucketguard.VerifyOp);
//  7. bucket/endorsement writes under the verified grant, and guard transition
//     (bucketguard.Next);
//  8. one BucketGuard event.
//
// Nothing is written before step 6 succeeds. The staking snapshot still
// covers any failure after step 6.
func (p *Protocol) handleGuardedBucketOp(ctx context.Context, act *action.GuardedBucketOp, csm CandidateStateManager,
) (*receiptLog, []*action.TransactionLog, error) {
	return p.checkGuardedBucketOp(ctx, act, csm, false)
}

func (p *Protocol) checkGuardedBucketOp(ctx context.Context, act *action.GuardedBucketOp, csm CandidateStateManager, preflight bool,
) (*receiptLog, []*action.TransactionLog, error) {
	actionCtx := protocol.MustGetActionCtx(ctx)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if !featureCtx.EnableAssetShelter {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "bucket guard is disabled")
	}
	log := newReceiptLog(p.addr.String())
	op := act.Guard()
	index := op.BucketIndex
	height := blkCtx.BlockHeight
	params := bucketguard.ParamsV1()

	// step 2
	bucket, err := fetchNativeBucket(csm, index, bucketguard.ErrBucketNotGuarded)
	if err != nil {
		return log, nil, err
	}
	cur, err := getBucketGuard(csm.SM(), index)
	if err != nil {
		return log, nil, err
	}
	// steps 2 (guarded), 3 and 4
	env := bucketguard.OpEnv{
		Height:     height,
		QSBHeight:  qsbActivationHeight(ctx, height),
		Sender:     actionCtx.Caller,
		AnchorRing: anchorRingReader(ctx, csm.SM(), preflight),
	}
	if err := bucketguard.CheckOp(params, cur, op, env); err != nil {
		return log, nil, guardReceiptError(err)
	}
	// The CALL commits to the owner at execution time, before any effect.
	owner := bucket.Owner

	// step 5: Scenario 2 co-signer preconditions, op staking preconditions,
	// and spurious coSignerSig presence check.
	if err := bucketguard.CheckCoSignerPreconditions(params, cur, op, height); err != nil {
		return log, nil, guardReceiptError(err)
	}
	var (
		change       bucketChange
		counterparty address.Address
	)
	switch op.Op {
	case bucketguard.OpUnstake:
		change, err = p.checkUnstake(ctx, csm, index, bucket)
	case bucketguard.OpWithdraw:
		if counterparty, err = address.FromBytes(op.Recipient); err != nil {
			return log, nil, guardReceiptError(errors.Wrap(bucketguard.ErrMalformed, err.Error()))
		}
		change, err = p.checkGuardedWithdraw(ctx, csm, index, bucket, counterparty)
	case bucketguard.OpTransfer:
		if counterparty, err = address.FromBytes(op.NewOwner); err != nil {
			return log, nil, guardReceiptError(errors.Wrap(bucketguard.ErrMalformed, err.Error()))
		}
		if err := checkGuardedNewOwner(csm.SM(), bucket.Owner, counterparty, op.ClearGuard); err != nil {
			return log, nil, err
		}
		change, err = p.checkTransfer(ctx, csm, index, bucket, counterparty)
	case bucketguard.OpChangeCandidate:
		candidate := csm.GetByName(op.CandidateName)
		if candidate == nil {
			return log, nil, errCandNotExist
		}
		if err := op.CheckCandidate(candidate.GetIdentifier()); err != nil {
			return log, nil, guardReceiptError(err)
		}
		change, err = p.checkChangeCandidate(ctx, csm, index, bucket, candidate)
	case bucketguard.OpRestake:
		change, err = p.checkRestake(ctx, csm, index, bucket, op.Duration, op.AutoStake)
	case bucketguard.OpRotate, bucketguard.OpSetCoSigner, bucketguard.OpRenewCoSigner, bucketguard.OpClearCoSigner:
		// guard-record-only transitions; no bucket write
	case bucketguard.OpIntentToRevoke:
		if !featureCtx.EnablePQConsensusGuard {
			err = guardReceiptError(errors.Wrapf(bucketguard.ErrGuardScope, "%s requires IIP-66 activation", op.Op))
		} else {
			change, err = p.checkGuardedIntentToRevoke(ctx, csm, index, bucket)
		}
	case bucketguard.OpRevoke:
		if !featureCtx.EnablePQConsensusGuard {
			err = guardReceiptError(errors.Wrapf(bucketguard.ErrGuardScope, "%s requires IIP-66 activation", op.Op))
		} else {
			change, err = p.checkGuardedRevoke(ctx, csm, index, bucket)
		}
	case bucketguard.OpEndorse:
		if !featureCtx.EnablePQConsensusGuard {
			err = guardReceiptError(errors.Wrapf(bucketguard.ErrGuardScope, "%s requires IIP-66 activation", op.Op))
		} else {
			change, err = p.checkGuardedEndorse(ctx, csm, index, bucket)
		}
	default:
		err = guardReceiptError(errors.Wrapf(bucketguard.ErrMalformed, "unknown op %d", uint32(op.Op)))
	}
	if err != nil {
		return log, nil, err
	}
	if err := bucketguard.CheckCoSignerSigPresence(cur, op, height); err != nil {
		return log, nil, guardReceiptError(err)
	}

	// step 6
	grant, err := bucketguard.VerifyOp(params, guardDomain(ctx), owner, cur, op, height)
	if err != nil {
		return log, nil, guardReceiptError(err)
	}

	if preflight {
		return nil, nil, nil
	}

	// step 7
	var tLogs []*action.TransactionLog
	if change != nil {
		if err := change.apply(ctx, csm, guardAuth(grant)); err != nil {
			return log, nil, err
		}
	}
	if op.Op == bucketguard.OpWithdraw {
		tLogs = append(tLogs, &action.TransactionLog{
			Type:      iotextypes.TransactionLogType_WITHDRAW_BUCKET,
			Sender:    address.StakingBucketPoolAddr,
			Recipient: counterparty.String(),
			Amount:    new(big.Int).Set(bucket.StakedAmount),
		})
	}
	// WITHDRAW removed the record together with the bucket.
	next, deleted := bucketguard.Next(cur, op, height)
	if !deleted {
		if err := putBucketGuard(csm.SM(), index, next); err != nil {
			return log, nil, err
		}
	} else {
		next = &bucketguard.Guard{Generation: cur.Generation, Nonce: cur.Nonce + 1}
	}
	addBucketGuardEvent(log, index, uint32(op.Op), next, actionCtx.Caller, counterparty)
	return log, tLogs, nil
}

// nativeProtocolAddrs are the addresses of the native protocols, the hash160
// of each protocol ID (protocol.HashStringToAddress), and of the staking
// bucket pool. None of them can send a staking action.
var nativeProtocolAddrs = func() map[hash.Hash160]bool {
	m := map[hash.Hash160]bool{}
	for _, id := range []string{
		"account",        // account.protocolID
		_protocolID,      // staking
		"rewarding",      // rewarding._protocolID
		"poll",           // poll._protocolID
		"rolldpos",       // rolldpos.protocolID
		"smart_contract", // execution._protocolID
		_stakingBucketPool,
	} {
		m[hash.Hash160b([]byte(id))] = true
	}
	return m
}()

// checkGuardedNewOwner applies the newOwner rules of IIP-65 §6 to a guarded
// TRANSFER (step 5). A transfer to the current owner is a ROTATE in disguise.
// With clearGuard the bucket returns to ECDSA control, so the new owner must
// be able to send staking actions: an address with contract code at
// execution time, or a native protocol address, would lock the bucket.
// A missing account is an EOA. Any other read error is a storage failure.
func checkGuardedNewOwner(sr protocol.StateReader, owner, newOwner address.Address, clearGuard bool) error {
	if address.Equal(owner, newOwner) {
		return guardReceiptError(errors.Wrap(bucketguard.ErrGuardScope, "TRANSFER to the current owner"))
	}
	if !clearGuard {
		return nil
	}
	if nativeProtocolAddrs[hash.BytesToHash160(newOwner.Bytes())] {
		return guardReceiptError(errors.Wrapf(bucketguard.ErrGuardScope, "TRANSFER with clearGuard to native protocol address %s", newOwner))
	}
	acct, err := accountutil.LoadAccount(sr, newOwner)
	if err != nil {
		return errors.Wrapf(err, "failed to load account %s", newOwner)
	}
	if acct.IsContract() {
		return guardReceiptError(errors.Wrapf(bucketguard.ErrGuardScope, "TRANSFER with clearGuard to contract %s", newOwner))
	}
	return nil
}

// checkGuardedWithdraw checks a guarded withdrawal of bucket to recipient,
// which, unlike the legacy WithdrawStake, need not be the sender. A missing
// recipient account is created in memory only; the apply stores it.
func (p *Protocol) checkGuardedWithdraw(ctx context.Context, csm CandidateStateManager, index uint64, bucket *VoteBucket, recipient address.Address,
) (*withdrawChange, error) {
	opts := []state.AccountCreationOption{}
	if protocol.MustGetFeatureCtx(ctx).CreateLegacyNonceAccount {
		opts = append(opts, state.LegacyNonceAccountTypeOption())
	}
	acct, err := accountutil.LoadAccount(csm.SM(), recipient, opts...)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to load account %s", recipient.String())
	}
	return p.checkWithdraw(ctx, csm, index, bucket, recipient, acct)
}

// addBucketGuardEvent emits the single IIP-65 §11 event of a successful bind or
// op: topics (BucketGuard, bucketIndex, op, guardKeyID); data
// abi.encode(generation, nonce, sponsor, counterparty), with the resulting
// counters. guardKeyID is the key of g, the record after the action, and
// zero when the bucket has no key after it (clear, withdraw).
func addBucketGuardEvent(log *receiptLog, index uint64, op uint32, g *bucketguard.Guard, sponsor, counterparty address.Address) {
	word := func(b []byte) []byte {
		w := hash.BytesToHash256(b)
		return w[:]
	}
	var cp []byte
	if counterparty != nil {
		cp = counterparty.Bytes()
	}
	data := make([]byte, 0, 4*32)
	data = append(data, word(byteutil.Uint64ToBytesBigEndian(g.Generation))...)
	data = append(data, word(byteutil.Uint64ToBytesBigEndian(g.Nonce))...)
	data = append(data, word(sponsor.Bytes())...)
	data = append(data, word(cp)...)
	log.AddEvent(action.Topics{
		bucketGuardEventTopic,
		hash.BytesToHash256(byteutil.Uint64ToBytesBigEndian(index)),
		hash.BytesToHash256(byteutil.Uint64ToBytesBigEndian(uint64(op))),
		hash.Hash256(g.KeyID()),
	}, data)
}

// readStateBucketGuard serves ReadStakingDataMethod_BUCKET_GUARD. A bucket
// without a record yields an all-zero BucketGuard (empty publicKey: unguarded).
func readStateBucketGuard(sr protocol.StateReader, req *iotexapi.ReadStakingDataRequest_BucketGuard) (*iotextypes.BucketGuard, error) {
	g, err := getBucketGuard(sr, req.GetIndex())
	if err != nil || g == nil {
		return &iotextypes.BucketGuard{}, err
	}
	return &iotextypes.BucketGuard{
		AlgID:                g.AlgID,
		PublicKey:            bytes.Clone(g.PublicKey),
		Generation:           g.Generation,
		Nonce:                g.Nonce,
		BoundHeight:          g.BoundHeight,
		FirstBoundHeight:     g.FirstBoundHeight,
		CoSignerAlgID:        g.CoSignerAlgID,
		CoSignerPubKey:       bytes.Clone(g.CoSignerPubKey),
		CoSignerExpiryHeight: g.CoSignerExpiryHeight,
	}, nil
}

// ReadBucketGuard returns the guard record of a native bucket, or nil if the
// bucket has none.
func ReadBucketGuard(sr protocol.StateReader, index uint64) (*bucketguard.Guard, error) {
	return getBucketGuard(sr, index)
}
