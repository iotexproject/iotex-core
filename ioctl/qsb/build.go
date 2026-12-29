// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package qsb

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

// ChainState is what a request is prepared from: the network and one bucket
// with its guard record, read at Height.
type ChainState struct {
	ChainID     uint32
	GenesisHash [32]byte
	Height      uint64
	// HeightHash is the hash of block Height. An op is anchored to it.
	HeightHash  [32]byte
	BucketIndex uint64
	Owner       address.Address
	Candidate   string
	Amount      string
	// Guard is the bucket's guard record; nil means no record.
	Guard *bucketguard.Guard
}

// Domain returns the transcript domain of the chain.
func (s *ChainState) Domain() bucketguard.Domain {
	return bucketguard.NewDomain(s.ChainID, s.GenesisHash)
}

func (s *ChainState) bucketInfo() BucketInfo {
	return BucketInfo{
		Index:      s.BucketIndex,
		Owner:      s.Owner,
		Candidate:  s.Candidate,
		Amount:     s.Amount,
		ReadHeight: s.Height,
	}
}

// CoSignerSpec configures an incoming Scenario 2 expiring co-signer on
// BindBucketGuard or SET_COSIGNER. Key may be nil while offline-pending.
type CoSignerSpec struct {
	Key          *signer.PublicKey
	ExpiryHeight uint64
}

// OpParams are the operation-specific inputs of a guarded op.
type OpParams struct {
	Op       bucketguard.Op
	Deadline uint64
	// Sponsor, when set, is the only account that may submit the op; nil
	// makes the signed op a bearer authorization.
	Sponsor address.Address
	// WITHDRAW
	Recipient address.Address
	// TRANSFER
	NewOwner   address.Address
	ClearGuard bool
	// CHANGE_CANDIDATE
	CandidateName       string
	ExpectedCandidateID address.Address
	// RESTAKE
	Duration  uint32
	AutoStake bool
	// TRANSFER without ClearGuard, and ROTATE: the incoming primary key. nil
	// leaves it pending, to be filled in when the request is signed.
	NewGuardKey *signer.PublicKey
	// SET_COSIGNER / RENEW_COSIGNER (Scenario 2):
	CoSignerKey          *signer.PublicKey
	CoSignerExpiryHeight uint64
}

func addrBytes(a address.Address) []byte {
	if a == nil {
		return nil
	}
	return a.Bytes()
}

// NewOpRequest prepares a guarded op on a guarded bucket, anchored to the
// block the state was read at (IIP-65 §6).
func NewOpRequest(s *ChainState, p *OpParams) (*Request, error) {
	if !s.Guard.IsGuarded() {
		return nil, fmt.Errorf("bucket %d is not guarded", s.BucketIndex)
	}
	if s.Owner == nil {
		return nil, errors.New("missing bucket owner")
	}
	if p.Deadline <= s.Height {
		return nil, fmt.Errorf("deadline %d is not after the read height %d", p.Deadline, s.Height)
	}
	params := bucketguard.ParamsV1()
	if p.Deadline-s.Height > params.MaxDeadlineWindow {
		return nil, fmt.Errorf("deadline %d is more than %d blocks after the anchor block %d", p.Deadline, params.MaxDeadlineWindow, s.Height)
	}
	execHeight := s.Height + 1
	coActive := s.Guard.IsCoSignerActive(execHeight)
	op := &bucketguard.GuardedBucketOp{
		BucketIndex:         s.BucketIndex,
		Generation:          s.Guard.Generation,
		Nonce:               s.Guard.Nonce,
		Deadline:            p.Deadline,
		AnchorHeight:        s.Height,
		AnchorHash:          bytes.Clone(s.HeightHash[:]),
		Sponsor:             addrBytes(p.Sponsor),
		Op:                  p.Op,
		Recipient:           addrBytes(p.Recipient),
		NewOwner:            addrBytes(p.NewOwner),
		CandidateName:       p.CandidateName,
		ExpectedCandidateID: addrBytes(p.ExpectedCandidateID),
		Duration:            p.Duration,
		AutoStake:           p.AutoStake,
		ClearGuard:          p.ClearGuard,
	}
	switch p.Op {
	case bucketguard.OpRotate:
		if coActive {
			return nil, errors.New("ROTATE is forbidden while a co-signer is active; run clear-cosigner or wait for expiry")
		}
		op.NewGuard = &bucketguard.NewGuard{AlgID: bucketguard.AlgSLHDSA192s}
		if k := p.NewGuardKey; k != nil {
			op.NewGuard.AlgID, op.NewGuard.PublicKey = k.AlgU32(), k.Bytes()
		}
	case bucketguard.OpTransfer:
		if !p.ClearGuard {
			if coActive {
				return nil, errors.New("TRANSFER with a new guard key is forbidden while a co-signer is active")
			}
			op.NewGuard = &bucketguard.NewGuard{AlgID: bucketguard.AlgSLHDSA192s}
			if k := p.NewGuardKey; k != nil {
				op.NewGuard.AlgID, op.NewGuard.PublicKey = k.AlgU32(), k.Bytes()
			}
		} else if p.NewGuardKey != nil {
			return nil, errors.New("TRANSFER with clearGuard does not install a new guard key")
		}
	case bucketguard.OpSetCoSigner:
		if coActive {
			return nil, errors.New("bucket already has an active co-signer")
		}
		if p.CoSignerExpiryHeight <= execHeight || p.CoSignerExpiryHeight-execHeight > params.MaxCoSignerTermBlocks {
			return nil, fmt.Errorf("co-signer expiry %d must be in (%d, %d]", p.CoSignerExpiryHeight, execHeight, execHeight+params.MaxCoSignerTermBlocks)
		}
		op.CoSignerAlgID = bucketguard.AlgSLHDSA192s
		op.CoSignerExpiryHeight = p.CoSignerExpiryHeight
		if k := p.CoSignerKey; k != nil {
			if bytes.Equal(k.Bytes(), s.Guard.PublicKey) {
				return nil, errors.New("co-signer public key must differ from the primary guard public key")
			}
			op.CoSignerAlgID, op.CoSignerPubKey = k.AlgU32(), k.Bytes()
		}
	case bucketguard.OpRenewCoSigner:
		if !coActive {
			return nil, errors.New("bucket has no active co-signer to renew")
		}
		if p.CoSignerExpiryHeight <= s.Guard.CoSignerExpiryHeight || p.CoSignerExpiryHeight-execHeight > params.MaxCoSignerTermBlocks {
			return nil, fmt.Errorf("renewed co-signer expiry %d must exceed current expiry %d and be <= %d",
				p.CoSignerExpiryHeight, s.Guard.CoSignerExpiryHeight, execHeight+params.MaxCoSignerTermBlocks)
		}
		op.CoSignerExpiryHeight = p.CoSignerExpiryHeight
	case bucketguard.OpClearCoSigner:
		if !coActive {
			return nil, errors.New("bucket has no active co-signer to clear")
		}
	default:
		if p.NewGuardKey != nil {
			return nil, fmt.Errorf("%s does not install a new guard key", p.Op)
		}
		if p.CoSignerKey != nil || p.CoSignerExpiryHeight != 0 {
			return nil, fmt.Errorf("%s does not set a co-signer expiry", p.Op)
		}
	}
	guardCopy := bucketguard.Guard{
		AlgID:                s.Guard.AlgID,
		PublicKey:            bytes.Clone(s.Guard.PublicKey),
		Generation:           s.Guard.Generation,
		Nonce:                s.Guard.Nonce,
		BoundHeight:          s.Guard.BoundHeight,
		FirstBoundHeight:     s.Guard.FirstBoundHeight,
		CoSignerAlgID:        s.Guard.CoSignerAlgID,
		CoSignerPubKey:       bytes.Clone(s.Guard.CoSignerPubKey),
		CoSignerExpiryHeight: s.Guard.CoSignerExpiryHeight,
	}
	r := &Request{
		Kind:        KindOp,
		ChainID:     s.ChainID,
		GenesisHash: s.GenesisHash,
		Bucket:      s.bucketInfo(),
		Guard:       guardCopy,
		Op:          op,
	}
	if err := r.check(); err != nil {
		return nil, err
	}
	return r, nil
}

// NewBindRequest prepares binding a guard (and optional Scenario 2 co-signer)
// to an unguarded bucket. key (and coSigner.Key) may be nil while pending.
func NewBindRequest(s *ChainState, key *signer.PublicKey, coSigner ...*CoSignerSpec) (*Request, error) {
	if s.Guard.IsGuarded() {
		return nil, fmt.Errorf("bucket %d is already guarded", s.BucketIndex)
	}
	if s.Owner == nil {
		return nil, errors.New("missing bucket owner")
	}
	bind := &bucketguard.BindBucketGuard{BucketIndex: s.BucketIndex, AlgID: bucketguard.AlgSLHDSA192s}
	if key != nil {
		bind.AlgID, bind.PublicKey = key.AlgU32(), key.Bytes()
	}
	if len(coSigner) > 0 && coSigner[0] != nil {
		cs := coSigner[0]
		execHeight := s.Height + 1
		maxTerm := bucketguard.ParamsV1().MaxCoSignerTermBlocks
		if cs.ExpiryHeight <= execHeight || cs.ExpiryHeight-execHeight > maxTerm {
			return nil, fmt.Errorf("co-signer expiry %d must be in (%d, %d]", cs.ExpiryHeight, execHeight, execHeight+maxTerm)
		}
		bind.CoSignerAlgID = bucketguard.AlgSLHDSA192s
		bind.CoSignerExpiryHeight = cs.ExpiryHeight
		if cs.Key != nil {
			if key != nil && cs.Key.Equal(key) {
				return nil, errors.New("co-signer public key must differ from the primary guard public key")
			}
			bind.CoSignerAlgID, bind.CoSignerPubKey = cs.Key.AlgU32(), cs.Key.Bytes()
		}
	}
	r := &Request{
		Kind:        KindBind,
		ChainID:     s.ChainID,
		GenesisHash: s.GenesisHash,
		Bucket:      s.bucketInfo(),
		Bind:        bind,
	}
	if s.Guard != nil {
		r.Guard.Generation, r.Guard.Nonce, r.Guard.BoundHeight = s.Guard.Generation, s.Guard.Nonce, s.Guard.BoundHeight
	}
	if err := r.check(); err != nil {
		return nil, err
	}
	return r, nil
}
