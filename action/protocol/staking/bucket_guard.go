// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"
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
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

// Quantum-safe staking buckets (IIP-65). The rules live in bucketguard; this
// file stores the guard record, wires the two actions, and gives the legacy
// handlers their guard check.

// bucketGuardEventTopic is
// Keccak-256("BucketGuard(uint64,uint64,bytes32,uint64,uint64,address,address)")
// (IIP §11).
var bucketGuardEventTopic = hash.BytesToHash256(common.FromHex("0x4f1fdf0147920455e35f6845574ab0c83ec3a3a8dd8f8c5fcce1be972acc5a49"))

// bucketGuardOpBind is the event op tag of BindBucketGuard; guarded ops use
// their bucketguard.Op value.
const bucketGuardOpBind = 0

// BucketGuardRecord is the state form of bucketguard.Guard, stored under
// _bucketGuard in the staking namespace. It is exported so that the Erigon
// storage registry can name it (IIP-65 §4).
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
// Any other read error is a backend failure and must abort the block.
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

// deleteBucketGuardWithBucket removes native bucket guard records, including
// Class B recovery metadata. Class A tombstones live under _vaultGuard and
// remain permanent even when a native bucket with the same index is deleted.
func deleteBucketGuardWithBucket(ctx context.Context, sm protocol.StateManager, index uint64) error {
	if !protocol.MustGetFeatureCtx(ctx).EnableBucketGuard {
		return nil
	}
	g, err := getBucketGuard(sm, index)
	if err != nil {
		return err
	}
	if g != nil {
		if _, err := sm.DelState(protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(bucketGuardKey(index)), protocol.ObjectOption(&BucketGuardRecord{})); err != nil {
			return errors.Wrapf(err, "failed to delete guard of bucket %d", index)
		}
	}
	if _, err := ReadStakingGuardV2(sm, index); errors.Cause(err) == state.ErrStateNotExist {
		return nil
	} else if err != nil {
		return err
	}
	_, err = sm.DelState(append(vaultStateOptions(vaultKey(_stakingGuardV2, index)), protocol.ObjectOption(&BucketGuardV2Record{}))...)
	return errors.Wrapf(err, "failed to delete V2 guard of bucket %d", index)
}

// bucketAuth is the authority under which a native bucket is written
// (IIP-65 §10). The zero value, legacyAuth, is any user authority other than
// the guard (owner's ECDSA key or a deposit); on a guarded bucket it may only
// add to the staked amount. slashAuth is package-private protocol authority for
// unproductive-delegate slashing (decreasing only StakedAmount). A guard grant
// authorizes the changes of the one verified operation it was issued for.
type bucketAuth struct {
	grant               *bucketguard.Grant
	protocolSlash       bool
	protocolCandRelease bool
}

var (
	legacyAuth      = bucketAuth{}
	slashAuth       = bucketAuth{protocolSlash: true}
	candReleaseAuth = bucketAuth{protocolCandRelease: true}
)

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
// deletes the bucket and ROTATE writes none.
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
	if err := csm.checkCandidateBucketWrite(index, prior, next, auth); err != nil {
		return err
	}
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
	if next != nil && changedFields(prior, next)&^fieldStakedAmount == 0 &&
		(next.StakedAmount.Cmp(prior.StakedAmount) >= 0 || (auth.protocolSlash && next.StakedAmount.Sign() >= 0)) {
		return nil
	}
	return guardReceiptError(errors.Wrapf(bucketguard.ErrBucketGuarded, "bucket %d", index))
}

// checkSelfStakeWrite refuses a candidate write that makes a guarded bucket a
// self-stake bucket (IIP-65 §3 (b)), except when a third-party endorser
// explicitly endorsed the candidate post-QConStageA with their own PQ-guarded bucket.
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
	if csm.candidateGuardEnforced && g.IsGuarded() {
		b, berr := csm.NativeBucket(d.SelfStakeBucketIdx)
		if berr != nil && errors.Cause(berr) != state.ErrStateNotExist {
			return berr
		}
		if b != nil && !address.Equal(b.Owner, d.Owner) && address.Equal(b.Candidate, d.GetIdentifier()) {
			en, eerr := NewEndorsementStateReader(csm.StateManager).Get(d.SelfStakeBucketIdx)
			if eerr == nil && en.ExpireHeight == endorsementNotExpireHeight {
				return nil
			}
			if eerr != nil && errors.Cause(eerr) != state.ErrStateNotExist {
				return eerr
			}
		}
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

// rejectGuardedBucket is the IIP §10 check of every legacy action that would
// change a native bucket's owner, candidate, duration, auto-stake flag,
// stake status, role or existence.
func (p *Protocol) rejectGuardedBucket(ctx context.Context, csm CandidateStateManager, index uint64) error {
	if protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		e, err := protectedCandidateBucket(csm.SR(), index)
		if err != nil {
			return err
		}
		if e != nil {
			return candguard.ErrCandidateGuarded
		}
	}
	if !protocol.MustGetFeatureCtx(ctx).EnableBucketGuard {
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
// native chain ID and the genesis block hash (IIP §7).
func guardDomain(ctx context.Context) bucketguard.Domain {
	g := genesis.MustExtractGenesisContext(ctx)
	return bucketguard.NewDomain(protocol.MustGetBlockchainCtx(ctx).ChainID, g.Hash())
}

func (p *Protocol) validateBindBucketGuard(ctx context.Context, elp action.Envelope) error {
	if !protocol.MustGetFeatureCtx(ctx).EnableBucketGuard {
		return errors.Wrap(action.ErrInvalidAct, "bucket guard is disabled")
	}
	return checkGuardEnvelope(elp)
}

// validateGuardedBucketOp applies the stateless guard checks and the staking
// rules of the underlying operation, exactly as for the legacy actions.
func (p *Protocol) validateGuardedBucketOp(ctx context.Context, elp action.Envelope, act *action.GuardedBucketOp) error {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if !featureCtx.EnableBucketGuard {
		return errors.Wrap(action.ErrInvalidAct, "bucket guard is disabled")
	}
	if err := checkGuardEnvelope(elp); err != nil {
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
	case bucketguard.OpIntentToRevoke, bucketguard.OpRevoke, bucketguard.OpEndorse:
		if !featureCtx.EnableQConStageA {
			return errors.Wrap(action.ErrInvalidAct, "guarded endorsement op is disabled before QConStageA")
		}
	}
	return nil
}

// checkGuardEnvelope repeats the stateless checks of a guard action (IIP §8,
// §9.1): its SanityCheck, and its intrinsic gas against the gas limit. The
// generic validator runs both, but an action submitted in a TX_CONTAINER is
// checked by the action pool as the container, whose SanityCheck does not read
// the calldata and whose intrinsic gas uses the execution formula, and a block
// validator skips actions its pool has already seen. The protocol therefore
// checks again in Validate, so that proposers leave such an action out, and
// before execution, where a failure invalidates the block on every node.
func checkGuardEnvelope(elp action.Envelope) error {
	if err := elp.Action().SanityCheck(); err != nil {
		return errors.Wrap(action.ErrInvalidAct, err.Error())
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
// failure and aborts the block (IIP §9.3). A bucket that is not native fails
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

// handleBindBucketGuard follows IIP §5. Steps 1–3 (snapshot, native bucket,
// caller is owner) are here; steps 4–7 are bucketguard.AuthorizeBind.
func (p *Protocol) handleBindBucketGuard(ctx context.Context, act *action.BindBucketGuard, csm CandidateStateManager,
) (*receiptLog, []*action.TransactionLog, error) {
	return p.checkBindBucketGuard(ctx, act, csm, false)
}

func (p *Protocol) checkBindBucketGuard(ctx context.Context, act *action.BindBucketGuard, csm CandidateStateManager, preflight bool,
) (*receiptLog, []*action.TransactionLog, error) {
	actionCtx := protocol.MustGetActionCtx(ctx)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	if !protocol.MustGetFeatureCtx(ctx).EnableBucketGuard {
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
	scope := bucketguard.BindScope{SelfStake: csm.ContainsSelfStakingBucket(index)}
	switch _, err := NewEndorsementStateReader(csm.SM()).Get(index); errors.Cause(err) {
	case nil:
		scope.Endorsed = true
	case state.ErrStateNotExist:
	default:
		return log, nil, errors.Wrapf(err, "failed to read endorsement of bucket %d", index)
	}
	if protocol.MustGetFeatureCtx(ctx).EnableQConStageA && (scope.SelfStake || scope.Endorsed) {
		cand := csm.GetByIdentifier(bucket.Candidate)
		if cand != nil && !address.Equal(bucket.Owner, cand.Owner) {
			protected, perr := protectedCandidateBucket(csm.SR(), index)
			if perr != nil {
				return log, nil, perr
			}
			if protected == nil {
				// A third-party endorser whose bucket is not locked in
				// ProtectedSelfStakeBuckets may bind their own PQ BucketGuard.
				scope = bucketguard.BindScope{}
			}
		}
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

// anchorBlockHash returns the hash of a committed block, for the anchor check
// of bucketguard.CheckOp. A failed read is a storage error, which aborts the
// block (IIP §9.3).
func anchorBlockHash(ctx context.Context) func(uint64) ([32]byte, error) {
	get := protocol.MustGetBlockchainCtx(ctx).GetBlockHash
	return func(height uint64) ([32]byte, error) {
		if get == nil {
			return [32]byte{}, errors.New("block hash lookup is unavailable")
		}
		h, err := get(height)
		return [32]byte(h), err
	}
}

// handleGuardedBucketOp follows IIP §9.2:
//
//  2. the bucket exists, is native and guarded;
//  3. a bound sponsor is the sender;
//  4. generation, nonce, anchor and deadline match (bucketguard.CheckOp);
//  5. the op's staking preconditions, checked on copies by the same check
//     functions the legacy handlers use from the QSB fork (bucket_ops.go),
//     and for TRANSFER the newOwner rules of IIP §6;
//  6. the CALL and ACCEPT signatures (bucketguard.VerifyOp), which yield the
//     grant that authorizes the writes;
//  7. the bucket writes under that grant, and the guard record transition
//     (bucketguard.Next).
//
// Nothing is written before step 6 succeeds. The staking snapshot still
// covers a failure after it.
func (p *Protocol) handleGuardedBucketOp(ctx context.Context, act *action.GuardedBucketOp, csm CandidateStateManager,
) (*receiptLog, []*action.TransactionLog, error) {
	return p.checkGuardedBucketOp(ctx, act, csm, false)
}

func (p *Protocol) checkGuardedBucketOp(ctx context.Context, act *action.GuardedBucketOp, csm CandidateStateManager, preflight bool,
) (*receiptLog, []*action.TransactionLog, error) {
	actionCtx := protocol.MustGetActionCtx(ctx)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	if !protocol.MustGetFeatureCtx(ctx).EnableBucketGuard {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "bucket guard is disabled")
	}
	log := newReceiptLog(p.addr.String())
	op := act.Guard()
	index := op.BucketIndex
	height := blkCtx.BlockHeight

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
	env := bucketguard.OpEnv{Height: height, Sender: actionCtx.Caller, BlockHash: anchorBlockHash(ctx)}
	if err := bucketguard.CheckOp(bucketguard.ParamsV1(), cur, op, env); err != nil {
		return log, nil, guardReceiptError(err)
	}
	// The CALL commits to the owner at execution time, before any effect.
	owner := bucket.Owner

	// step 5
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	esm := NewEndorsementStateManager(csm.SM()).enforceBucketGuard(featureCtx.EnableBucketGuard).enforceCandidateGuard(featureCtx.EnableQConStageA)
	type guardedEndorseKind uint8
	const (
		endorseNone guardedEndorseKind = iota
		endorseCreate
		endorseIntentToRevoke
		endorseRevokeRequest
		endorseRevokeComplete
	)
	var (
		change       bucketChange
		counterparty address.Address
		endorseKind  guardedEndorseKind
		endorseCand  *Candidate
		expireHeight uint64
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
		if featureCtx.EnableQConStageA && !featureCtx.DisableDelegateEndorsement {
			if cerr := checkBucketNotEndorsed(featureCtx, csm.SR(), bucket, height); cerr != nil {
				return log, nil, cerr
			}
		}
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
	case bucketguard.OpRotate:
		// no bucket change
	case bucketguard.OpEndorse:
		if !featureCtx.EnableQConStageA {
			return log, nil, errors.Wrap(action.ErrInvalidAct, "guarded endorsement op is disabled before QConStageA")
		}
		protected, perr := protectedCandidateBucket(csm.SR(), index)
		if perr != nil {
			return log, nil, perr
		}
		if protected != nil {
			return log, nil, candguard.ErrCandidateGuarded
		}
		endorseCand = csm.GetByIdentifier(bucket.Candidate)
		if endorseCand == nil {
			return log, nil, errCandNotExist
		}
		if address.Equal(bucket.Owner, endorseCand.Owner) {
			return log, nil, guardReceiptError(errors.Wrap(bucketguard.ErrGuardScope, "candidate owner cannot endorse own bucket via BucketGuard"))
		}
		if rErr := p.validateEndorsement(ctx, csm, esm, bucket.Owner, bucket, endorseCand); rErr != nil {
			return log, nil, rErr
		}
		endorseKind = endorseCreate
		expireHeight = uint64(endorsementNotExpireHeight)
	case bucketguard.OpIntentToRevoke:
		if !featureCtx.EnableQConStageA {
			return log, nil, errors.Wrap(action.ErrInvalidAct, "guarded endorsement op is disabled before QConStageA")
		}
		endorseCand = csm.GetByIdentifier(bucket.Candidate)
		if endorseCand == nil {
			return log, nil, errCandNotExist
		}
		if address.Equal(bucket.Owner, endorseCand.Owner) {
			protected, perr := protectedCandidateBucket(csm.SR(), index)
			if perr != nil {
				return log, nil, perr
			}
			if protected != nil {
				return log, nil, candguard.ErrCandidateGuarded
			}
		}
		if rErr := p.validateIntentToRevokeEndorsement(ctx, esm, bucket.Owner, bucket); rErr != nil {
			return log, nil, rErr
		}
		expireHeight = height
		selfStake, serr := isSelfStakeBucket(featureCtx, csm, bucket)
		if serr != nil {
			return log, nil, serr
		}
		if selfStake {
			expireHeight += p.config.EndorsementWithdrawWaitingBlocks
		}
		endorseKind = endorseIntentToRevoke
	case bucketguard.OpRevoke:
		if !featureCtx.EnableQConStageA {
			return log, nil, errors.Wrap(action.ErrInvalidAct, "guarded endorsement op is disabled before QConStageA")
		}
		endorseCand = csm.GetByIdentifier(bucket.Candidate)
		if endorseCand == nil {
			return log, nil, errCandNotExist
		}
		if address.Equal(bucket.Owner, endorseCand.Owner) {
			protected, perr := protectedCandidateBucket(csm.SR(), index)
			if perr != nil {
				return log, nil, perr
			}
			if protected != nil {
				return log, nil, candguard.ErrCandidateGuarded
			}
		}
		if rErr := p.validateRevokeEndorsement(ctx, esm, bucket.Owner, bucket); rErr != nil {
			return log, nil, rErr
		}
		if endorseCand.SelfStakeBucketIdx == bucket.Index {
			if !featureCtx.NoCandidateExitQueue {
				if endorseCand.DeactivatedAt == 0 {
					endorseKind = endorseRevokeRequest
					break
				}
				switch {
				case endorseCand.DeactivatedAt == candidateExitRequested:
					return log, nil, csmErrorToHandleError(endorseCand.GetIdentifier().String(), ErrExitNotScheduled)
				case endorseCand.DeactivatedAt > height:
					return log, nil, csmErrorToHandleError(endorseCand.GetIdentifier().String(), ErrExitNotReady)
				}
			}
			// Dry-run vote weight calculation on a cloned candidate before step 6 verifies signatures.
			candCopy := endorseCand.Clone()
			if cerr := p.clearCandidateSelfStake(bucket, candCopy); cerr != nil {
				return log, nil, errors.Wrap(cerr, "failed to clear candidate self-stake")
			}
		}
		endorseKind = endorseRevokeComplete
	default:
		err = guardReceiptError(errors.Wrapf(bucketguard.ErrMalformed, "unknown op %d", uint32(op.Op)))
	}
	if err != nil {
		return log, nil, err
	}

	// step 6
	var grant *bucketguard.Grant
	var nextV2 *bucketguard.BucketGuardV2
	recovery, e := ReadStakingGuardV2(csm.SM(), index)
	if e != nil && errors.Cause(e) != state.ErrStateNotExist {
		return log, nil, e
	}
	if e == nil && len(recovery.PublicKey) > 0 {
		engine, e := bucketguard.LoadVaultTransition(guardDomain(ctx), bucketguard.ParamsV2(), 0, bucketguard.ClassBStaking, index, &bucketguard.VaultBucket{VaultIndex: index, Owner: owner.Bytes(), Amount: bucket.StakedAmount.Bytes()}, &recovery.BucketGuardV2, new(big.Int), new(big.Int))
		if e != nil {
			return log, nil, e
		}
		grant, nextV2, err = engine.AuthorizeStakingV2(env, op)
	} else {
		grant, err = bucketguard.VerifyOp(bucketguard.ParamsV1(), guardDomain(ctx), owner, cur, op)
	}
	if err != nil {
		return log, nil, guardReceiptError(err)
	}

	if preflight {
		return nil, nil, nil
	}

	// step 7
	var tLogs []*action.TransactionLog
	var preOpSelfStake bool
	if featureCtx.EnableQConStageA && (op.Op == bucketguard.OpRestake || op.Op == bucketguard.OpUnstake) {
		var serr error
		if preOpSelfStake, serr = checkSelfStakeBucket(featureCtx, csm, bucket); serr != nil {
			return log, nil, serr
		}
	}
	if change != nil {
		if err := change.apply(ctx, csm, guardAuth(grant)); err != nil {
			return log, nil, err
		}
	}
	if featureCtx.EnableQConStageA {
		if ferr := p.updateEmergencyFreezeForBucketOp(csm.SM(), bucket, change, preOpSelfStake); ferr != nil {
			return log, nil, ferr
		}
	}
	switch endorseKind {
	case endorseCreate, endorseIntentToRevoke:
		if err := esm.PutWithAuth(bucket.Index, &Endorsement{ExpireHeight: expireHeight}, guardAuth(grant)); err != nil {
			return log, nil, errors.Wrapf(err, "failed to put endorsement with bucket index %d", bucket.Index)
		}
	case endorseRevokeRequest:
		if err := requestThirdPartyCandidateDeactivation(csm, endorseCand); err != nil {
			return log, nil, csmErrorToHandleError(endorseCand.GetIdentifier().String(), err)
		}
		topics, eventData, err := action.PackCandidateDeactivationRequestedEvent(endorseCand.GetIdentifier())
		if err != nil {
			return log, nil, err
		}
		log.AddEvent(topics, eventData)
	case endorseRevokeComplete:
		if endorseCand.SelfStakeBucketIdx == bucket.Index {
			if err := p.completeThirdPartyEndorsementDeactivationWithHeight(csm, endorseCand, bucket, height, !featureCtx.NoCandidateExitQueue); err != nil {
				return log, nil, csmErrorToHandleError(endorseCand.GetIdentifier().String(), err)
			}
			if featureCtx.EnableQConStageA {
				freeze, ferr := loadActiveEmergencyFreeze(csm.SM())
				if ferr != nil {
					return log, nil, ferr
				}
				if freeze != nil && freeze.IsPreFreezeBucket(bucket.Index) {
					cid := candidateID(endorseCand)
					if freeze.HasFrozenSelfStakeBonus(cid, bucket.Index) {
						_, bonus := freeze.TakeSelfStakeBonus(cid)
						freeze.SubVote(cid, bonus)
						if perr := PutEmergencyElectionFreeze(csm.SM(), freeze); perr != nil {
							return log, nil, perr
						}
					}
				}
			}
		}
		if !address.Equal(bucket.Owner, endorseCand.Owner) {
			if err := removeProtectedThirdPartyBucket(csm.SM(), candidateID(endorseCand), bucket.Index); err != nil {
				return log, nil, err
			}
		}
		if err := esm.DeleteWithAuth(bucket.Index, guardAuth(grant)); err != nil {
			return log, nil, errors.Wrapf(err, "failed to delete endorsement with bucket index %d", bucket.Index)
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
	if nextV2 != nil && !deleted {
		next = &bucketguard.Guard{AlgID: nextV2.AlgID, PublicKey: nextV2.PublicKey, Generation: nextV2.Generation, Nonce: nextV2.GuardNonce, BoundHeight: nextV2.BoundHeight}
		if err := putBucketGuard(csm.SM(), index, next); err != nil {
			return log, nil, err
		}
		if _, err := csm.SM().PutState(&BucketGuardV2Record{*nextV2}, vaultStateOptions(vaultKey(_stakingGuardV2, index))...); err != nil {
			return log, nil, err
		}
	}
	if featureCtx.EnableQConStageA && (deleted || !next.IsGuarded()) {
		if err := clearPreFreezeBucketIfFrozen(ctx, csm.SM(), index); err != nil {
			return log, nil, err
		}
	}
	addBucketGuardEvent(log, index, uint32(op.Op), next, actionCtx.Caller, counterparty)
	return log, tLogs, nil
}

func (p *Protocol) updateEmergencyFreezeForBucketOp(
	sm protocol.StateManager,
	preBucket *VoteBucket,
	change bucketChange,
	preOpSelfStake bool,
) error {
	if preBucket == nil || change == nil {
		return nil
	}
	freeze, err := loadActiveEmergencyFreeze(sm)
	if err != nil || freeze == nil || !freeze.IsPreFreezeBucket(preBucket.Index) || preBucket.Index >= freeze.SnapshotBucketCount {
		return err
	}
	switch ch := change.(type) {
	case *changeCandidateChange:
		w := p.eligibleBucketVoteWeight(preBucket, false, freeze)
		return moveFrozenCandidateWeight(sm, freeze, candidateID(ch.prevCand), candidateID(ch.targetCand), w)
	case *restakeChange:
		cid := candidateID(ch.candidate)
		hasBonus := preOpSelfStake && freeze.HasFrozenSelfStakeBonus(cid, preBucket.Index)
		oldW := p.eligibleBucketVoteWeight(preBucket, hasBonus, freeze)
		newW := p.eligibleBucketVoteWeight(ch.bucket, hasBonus, freeze)
		if hasBonus {
			newBonus := new(big.Int).Sub(newW, p.eligibleBucketVoteWeight(ch.bucket, false, freeze))
			freeze.SetSelfStakeBonus(cid, ch.bucket.Index, newBonus)
		}
		return adjustFrozenCandidateWeight(sm, freeze, cid, oldW, newW)
	case *unstakeChange:
		cid := candidateID(ch.candidate)
		hasBonus := preOpSelfStake && freeze.HasFrozenSelfStakeBonus(cid, preBucket.Index)
		oldW := p.eligibleBucketVoteWeight(preBucket, hasBonus, freeze)
		if hasBonus {
			freeze.TakeSelfStakeBonus(cid)
		}
		return adjustFrozenCandidateWeight(sm, freeze, cid, oldW, big.NewInt(0))
	default:
		return nil
	}
}

// nativeProtocolAddrs are the addresses of the native protocols, the hash160
// of each protocol ID (protocol.HashStringToAddress), and of the vault and staking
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
	pool := bucketguard.VaultPool()
	m[hash.BytesToHash160(pool[:])] = true
	return m
}()

// checkGuardedNewOwner applies the newOwner rules of IIP §6 to a guarded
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
	pool := bucketguard.VaultPool()
	if bytes.Equal(recipient.Bytes(), pool[:]) {
		return nil, guardReceiptError(errors.Wrap(bucketguard.ErrGuardScope, "WITHDRAW to vault pool"))
	}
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

// addBucketGuardEvent emits the single IIP §11 event of a successful bind or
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
		AlgID:       uint32(g.AlgID),
		PublicKey:   g.PublicKey,
		Generation:  g.Generation,
		Nonce:       g.Nonce,
		BoundHeight: g.BoundHeight,
	}, nil
}

// ReadBucketGuard returns the guard record of a native bucket, or nil if the
// bucket has none.
func ReadBucketGuard(sr protocol.StateReader, index uint64) (*bucketguard.Guard, error) {
	return getBucketGuard(sr, index)
}
