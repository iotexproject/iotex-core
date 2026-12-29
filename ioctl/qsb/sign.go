// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package qsb

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

// SetIncomingKey fills in a pending incoming primary key (bind, ROTATE,
// TRANSFER with a new guard). Once set and signed over, it may only be set
// again to the same key.
func (r *Request) SetIncomingKey(pub *signer.PublicKey) error {
	if !r.NeedsAccept() {
		return errors.New("the request installs no primary guard key")
	}
	alg, cur := r.incoming()
	if len(cur) > 0 {
		if alg != pub.AlgU32() || !bytes.Equal(cur, pub.Bytes()) {
			return errors.New("the incoming key of the request is a different key")
		}
		return nil
	}
	if r.CallSigned() || r.CoAcceptSigned() {
		return errors.New("request already carries signatures over the primary key; incoming key cannot be set")
	}
	if r.Kind == KindBind {
		if len(r.Bind.CoSignerPubKey) > 0 && bytes.Equal(r.Bind.CoSignerPubKey, pub.Bytes()) {
			return errors.New("primary guard key must differ from co-signer key")
		}
		r.Bind.AlgID, r.Bind.PublicKey = pub.AlgU32(), pub.Bytes()
	} else {
		r.Op.NewGuard.AlgID, r.Op.NewGuard.PublicKey = pub.AlgU32(), pub.Bytes()
	}
	return nil
}

// SetIncomingCoSignerKey fills in a pending incoming Scenario 2 co-signer key
// (BindBucketGuard with co-signer or SET_COSIGNER).
func (r *Request) SetIncomingCoSignerKey(pub *signer.PublicKey) error {
	if !r.NeedsCoAccept() {
		return errors.New("the request installs no co-signer key")
	}
	alg, cur, _ := r.incomingCoSigner()
	if len(cur) > 0 {
		if alg != pub.AlgU32() || !bytes.Equal(cur, pub.Bytes()) {
			return errors.New("the incoming co-signer key of the request is a different key")
		}
		return nil
	}
	if r.CallSigned() || r.AcceptSigned() {
		return errors.New("request already carries signatures over the co-signer commitment; co-signer key cannot be set")
	}
	if r.Kind == KindBind {
		if len(r.Bind.PublicKey) > 0 && bytes.Equal(r.Bind.PublicKey, pub.Bytes()) {
			return errors.New("co-signer key must differ from primary guard key")
		}
		r.Bind.CoSignerAlgID, r.Bind.CoSignerPubKey = pub.AlgU32(), pub.Bytes()
	} else {
		if bytes.Equal(r.Guard.PublicKey, pub.Bytes()) {
			return errors.New("co-signer key must differ from primary guard key")
		}
		r.Op.CoSignerAlgID, r.Op.CoSignerPubKey = pub.AlgU32(), pub.Bytes()
	}
	return nil
}

func (r *Request) acceptMessage() ([]byte, error) {
	alg, pub := r.incoming()
	if len(pub) == 0 {
		return nil, errors.New("the incoming key is pending")
	}
	owner, err := r.ResultingOwner()
	if err != nil {
		return nil, err
	}
	var h [bucketguard.CallHashLen]byte
	switch {
	case r.Kind == KindBind && r.Bind.CoSignerExpiryHeight > 0:
		if len(r.Bind.CoSignerPubKey) == 0 {
			return nil, errors.New("the co-signer key is pending; set it before signing primary ACCEPT")
		}
		h = bucketguard.BindCoSignerCommit(r.Bind.CoSignerAlgID, r.Bind.CoSignerPubKey, r.Bind.CoSignerExpiryHeight)
	case r.Kind == KindOp:
		var ok bool
		if h, ok = r.CallHash(); !ok {
			return nil, errors.New("CALL transcript is incomplete")
		}
	}
	return bucketguard.EncodeAccept(r.Domain(), r.Bucket.Index, r.Guard.Generation+1, owner, alg, pub, h), nil
}

func (r *Request) coAcceptMessage() ([]byte, error) {
	coAlg, coPub, coExp := r.incomingCoSigner()
	if len(coPub) == 0 {
		return nil, errors.New("the incoming co-signer key is pending")
	}
	owner, err := r.ResultingOwner()
	if err != nil {
		return nil, err
	}
	var (
		primaryAlg uint32
		primaryPub []byte
		callHash   [bucketguard.CallHashLen]byte
	)
	switch r.Kind {
	case KindBind:
		if len(r.Bind.PublicKey) == 0 {
			return nil, errors.New("the primary guard key is pending; set it before signing CO_ACCEPT")
		}
		primaryAlg, primaryPub = r.Bind.AlgID, r.Bind.PublicKey
	case KindOp:
		primaryAlg, primaryPub = r.Guard.AlgID, r.Guard.PublicKey
		var ok bool
		if callHash, ok = r.CallHash(); !ok {
			return nil, errors.New("CALL transcript is incomplete")
		}
	}
	return bucketguard.EncodeCoAccept(
		r.Domain(), r.Bucket.Index, r.Guard.Generation+1, owner,
		primaryAlg, primaryPub, coAlg, coPub, coExp, callHash,
	), nil
}

// SignAccept signs ACCEPT with the incoming primary key k.
func SignAccept(r *Request, k *signer.PrivateKey) error {
	if err := r.SetIncomingKey(k.PublicKey()); err != nil {
		return err
	}
	msg, err := r.acceptMessage()
	if err != nil {
		return err
	}
	sig, err := k.Sign([]byte(bucketguard.AcceptContext), msg)
	if err != nil {
		return err
	}
	if !k.PublicKey().Verify([]byte(bucketguard.AcceptContext), msg, sig) {
		return errors.New("ACCEPT signature does not verify")
	}
	if r.Kind == KindBind {
		r.Bind.AcceptSig = sig
	} else {
		r.Op.NewGuard.AcceptSig = sig
	}
	return nil
}

// SignCoAccept signs CO_ACCEPT with the incoming Scenario 2 co-signer key k.
func SignCoAccept(r *Request, k *signer.PrivateKey) error {
	if err := r.SetIncomingCoSignerKey(k.PublicKey()); err != nil {
		return err
	}
	msg, err := r.coAcceptMessage()
	if err != nil {
		return err
	}
	sig, err := k.Sign([]byte(bucketguard.CoAcceptContext), msg)
	if err != nil {
		return err
	}
	if !k.PublicKey().Verify([]byte(bucketguard.CoAcceptContext), msg, sig) {
		return errors.New("CO_ACCEPT signature does not verify")
	}
	if r.Kind == KindBind {
		r.Bind.CoSignerAcceptSig = sig
	} else {
		r.Op.CoSignerAcceptSig = sig
	}
	return nil
}

// SignCall signs CALL with k, which must be the bucket's current primary guard key.
func SignCall(r *Request, k *signer.PrivateKey) error {
	if r.Kind != KindOp {
		return errors.New("a bind has no CALL")
	}
	if r.IncomingPending() {
		return errors.New("the incoming key is pending; set it before signing CALL")
	}
	if r.IncomingCoSignerPending() {
		return errors.New("the incoming co-signer key is pending; set it before signing CALL")
	}
	cur, err := r.CurrentGuard()
	if err != nil {
		return err
	}
	if !cur.Equal(k.PublicKey()) {
		return errors.New("the signing key is not the bucket's current guard key")
	}
	msg := bucketguard.EncodeCall(r.Domain(), r.Bucket.Owner, r.Op)
	sig, err := k.Sign([]byte(bucketguard.CallContext), msg)
	if err != nil {
		return err
	}
	if !cur.Verify([]byte(bucketguard.CallContext), msg, sig) {
		return errors.New("CALL signature does not verify")
	}
	r.Op.Sig = sig
	return nil
}

// SignCoSign signs COSIGN (IoTeX-PQ-Bucket-CoSign-v1) over CALL with k, which
// must be the bucket's active Scenario 2 co-signer key.
func SignCoSign(r *Request, k *signer.PrivateKey) error {
	if !r.NeedsCoSign() {
		return errors.New("the request has no active co-signer")
	}
	coPub, err := r.ActiveCoSigner()
	if err != nil {
		return err
	}
	if !coPub.Equal(k.PublicKey()) {
		return errors.New("the signing key is not the bucket's active co-signer key")
	}
	msg := bucketguard.EncodeCall(r.Domain(), r.Bucket.Owner, r.Op)
	sig, err := k.Sign([]byte(bucketguard.CoSignContext), msg)
	if err != nil {
		return err
	}
	if !coPub.Verify([]byte(bucketguard.CoSignContext), msg, sig) {
		return errors.New("COSIGN signature does not verify")
	}
	r.Op.CoSignerSig = sig
	return nil
}

// SigStatus is the state of one signature of a request.
type SigStatus string

// Signature states.
const (
	SigNotNeeded SigStatus = "not needed"
	SigMissing   SigStatus = "missing"
	SigValid     SigStatus = "valid"
	SigInvalid   SigStatus = "INVALID"
)

// Signatures reports the state of CALL, ACCEPT, COSIGN and CO_ACCEPT.
func Signatures(r *Request) (call, accept, cosign, coaccept SigStatus) {
	call, accept, cosign, coaccept = SigNotNeeded, SigNotNeeded, SigNotNeeded, SigNotNeeded
	if r.Kind == KindOp {
		call = SigMissing
		if r.CallSigned() {
			call = SigInvalid
			if pk, err := r.CurrentGuard(); err == nil &&
				pk.Verify([]byte(bucketguard.CallContext), bucketguard.EncodeCall(r.Domain(), r.Bucket.Owner, r.Op), r.Op.Sig) {
				call = SigValid
			}
		}
	}
	if r.NeedsAccept() {
		accept = SigMissing
		if r.AcceptSigned() {
			accept = SigInvalid
			pk, err := r.IncomingKey()
			msg, merr := r.acceptMessage()
			if err == nil && merr == nil && pk != nil && pk.Verify([]byte(bucketguard.AcceptContext), msg, r.acceptSig()) {
				accept = SigValid
			}
		}
	}
	if r.NeedsCoSign() {
		cosign = SigMissing
		if r.CoSignSigned() {
			cosign = SigInvalid
			if pk, err := r.ActiveCoSigner(); err == nil && pk != nil &&
				pk.Verify([]byte(bucketguard.CoSignContext), bucketguard.EncodeCall(r.Domain(), r.Bucket.Owner, r.Op), r.Op.CoSignerSig) {
				cosign = SigValid
			}
		}
	}
	if r.NeedsCoAccept() {
		coaccept = SigMissing
		if r.CoAcceptSigned() {
			coaccept = SigInvalid
			pk, err := r.IncomingCoSignerKey()
			msg, merr := r.coAcceptMessage()
			if err == nil && merr == nil && pk != nil && pk.Verify([]byte(bucketguard.CoAcceptContext), msg, r.coAcceptSig()) {
				coaccept = SigValid
			}
		}
	}
	return call, accept, cosign, coaccept
}

// Verify checks every present signature and, when complete, runs the consensus
// verifier (AuthorizeBind or VerifyOp) plus action SanityCheck.
func Verify(r *Request) error {
	call, accept, cosign, coaccept := Signatures(r)
	if call == SigInvalid {
		return fmt.Errorf("%w: CALL", bucketguard.ErrGuardSignature)
	}
	if accept == SigInvalid {
		return fmt.Errorf("%w: ACCEPT", bucketguard.ErrGuardSignature)
	}
	if cosign == SigInvalid {
		return fmt.Errorf("%w: COSIGN", bucketguard.ErrGuardSignature)
	}
	if coaccept == SigInvalid {
		return fmt.Errorf("%w: CO_ACCEPT", bucketguard.ErrGuardSignature)
	}
	if !r.Complete() {
		return nil
	}
	if r.Kind == KindBind {
		g := r.Guard
		if _, err := bucketguard.AuthorizeBind(bucketguard.ParamsV1(), r.Domain(), r.Bucket.Owner, bucketguard.BindScope{}, &g, r.Bind, r.Bucket.ReadHeight+1); err != nil {
			return err
		}
		return action.NewBindBucketGuard(r.Bind).SanityCheck()
	}
	g := r.Guard
	if _, err := bucketguard.VerifyOp(bucketguard.ParamsV1(), r.Domain(), r.Bucket.Owner, &g, r.Op, r.Op.AnchorHeight+1); err != nil {
		return err
	}
	return action.NewGuardedBucketOp(r.Op).SanityCheck()
}

// Action is the action a complete request is submitted as.
type Action interface {
	action.EthCompatibleAction
	IntrinsicGas() (uint64, error)
	SanityCheck() error
	FillAction(*iotextypes.ActionCore)
}

// Payload returns the action of a complete request.
func Payload(r *Request) (Action, error) {
	if !r.Complete() {
		return nil, errors.New("the request is not fully signed")
	}
	if r.Kind == KindBind {
		return action.NewBindBucketGuard(r.Bind), nil
	}
	return action.NewGuardedBucketOp(r.Op), nil
}
