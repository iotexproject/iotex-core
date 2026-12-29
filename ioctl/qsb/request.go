// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package qsb

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

// Request file envelope. Version 2 supports Scenario 1 and Scenario 2 optional
// expiring 2-of-2 co-signers; version 1 files predate the anchor and are
// rejected.
const (
	RequestType    = "iotex-qsb-request"
	RequestVersion = 2
)

// Kind is the kind of a request.
type Kind string

// Request kinds.
const (
	KindOp   Kind = "op"
	KindBind Kind = "bind"
)

// Request is an IIP-65 action being prepared, signed and submitted: a guarded
// op (CALL by the current guard key, plus COSIGN by an active co-signer, ACCEPT
// by an incoming primary key, or CO_ACCEPT by an incoming co-signer) or a bind
// (ACCEPT by the new primary key, plus CO_ACCEPT when attaching a co-signer).
type Request struct {
	Kind        Kind
	ChainID     uint32
	GenesisHash [32]byte
	Bucket      BucketInfo
	// Guard is the bucket's guard record at Bucket.ReadHeight: the current
	// key, co-signer, and counters of an op; the counters (tombstone or none)
	// of a bind.
	Guard bucketguard.Guard
	// Op is set for KindOp.
	Op *bucketguard.GuardedBucketOp
	// Bind is set for KindBind.
	Bind *bucketguard.BindBucketGuard
}

// BucketInfo describes the bucket. Owner is signed (CALL, ACCEPT, CO_ACCEPT);
// the other fields are informational.
type BucketInfo struct {
	Index      uint64
	Owner      address.Address
	Candidate  string
	Amount     string // rau
	ReadHeight uint64
}

// Domain returns the transcript domain of r's network.
func (r *Request) Domain() bucketguard.Domain {
	return bucketguard.NewDomain(r.ChainID, r.GenesisHash)
}

// Owner returns the bucket owner CALL is signed for.
func (r *Request) Owner() address.Address { return r.Bucket.Owner }

// ResultingOwner returns the bucket owner after the action, the owner an
// incoming key accepts.
func (r *Request) ResultingOwner() (address.Address, error) {
	if r.Kind == KindOp && r.Op.Op == bucketguard.OpTransfer {
		return address.FromBytes(r.Op.NewOwner)
	}
	return r.Bucket.Owner, nil
}

// CurrentGuard returns the current primary guard key of an op request.
func (r *Request) CurrentGuard() (*signer.PublicKey, error) {
	return signer.ParsePublicKey(r.Guard.AlgID, r.Guard.PublicKey)
}

// ActiveCoSigner returns the active co-signer key at AnchorHeight + 1 on a
// KindOp request, or nil when no co-signer is active.
func (r *Request) ActiveCoSigner() (*signer.PublicKey, error) {
	if !r.NeedsCoSign() {
		return nil, nil
	}
	return signer.ParsePublicKey(r.Guard.CoSignerAlgID, r.Guard.CoSignerPubKey)
}

// IncomingKey returns the primary key a bind installs or an op's NewGuard; nil
// if the request installs none or the key is pending.
func (r *Request) IncomingKey() (*signer.PublicKey, error) {
	alg, pub := r.incoming()
	if len(pub) == 0 {
		return nil, nil
	}
	return signer.ParsePublicKey(alg, pub)
}

// IncomingCoSignerKey returns the co-signer key a Scenario 2 bind or
// SET_COSIGNER installs; nil if none or pending.
func (r *Request) IncomingCoSignerKey() (*signer.PublicKey, error) {
	alg, pub, _ := r.incomingCoSigner()
	if len(pub) == 0 {
		return nil, nil
	}
	return signer.ParsePublicKey(alg, pub)
}

func (r *Request) incoming() (uint32, []byte) {
	switch {
	case r.Kind == KindBind:
		return r.Bind.AlgID, r.Bind.PublicKey
	case r.Op != nil && r.Op.NewGuard != nil:
		return r.Op.NewGuard.AlgID, r.Op.NewGuard.PublicKey
	}
	return 0, nil
}

func (r *Request) incomingCoSigner() (uint32, []byte, uint64) {
	switch {
	case r.Kind == KindBind && r.Bind.CoSignerExpiryHeight > 0:
		return r.Bind.CoSignerAlgID, r.Bind.CoSignerPubKey, r.Bind.CoSignerExpiryHeight
	case r.Kind == KindOp && r.Op != nil && r.Op.Op == bucketguard.OpSetCoSigner:
		return r.Op.CoSignerAlgID, r.Op.CoSignerPubKey, r.Op.CoSignerExpiryHeight
	}
	return 0, nil, 0
}

func (r *Request) acceptSig() []byte {
	switch {
	case r.Kind == KindBind:
		return r.Bind.AcceptSig
	case r.Op != nil && r.Op.NewGuard != nil:
		return r.Op.NewGuard.AcceptSig
	}
	return nil
}

func (r *Request) coAcceptSig() []byte {
	switch {
	case r.Kind == KindBind && r.Bind.CoSignerExpiryHeight > 0:
		return r.Bind.CoSignerAcceptSig
	case r.Kind == KindOp && r.Op != nil && r.Op.Op == bucketguard.OpSetCoSigner:
		return r.Op.CoSignerAcceptSig
	}
	return nil
}

// NeedsAccept reports whether the request carries a primary ACCEPT signature.
func (r *Request) NeedsAccept() bool {
	return r.Kind == KindBind || (r.Op != nil && r.Op.NewGuard != nil)
}

// NeedsCoSign reports whether the request requires an active co-signer COSIGN
// signature (Scenario 2 2-of-2 op).
func (r *Request) NeedsCoSign() bool {
	return r.Kind == KindOp && r.Op != nil && r.Guard.IsCoSignerActive(r.Op.AnchorHeight+1)
}

// NeedsCoAccept reports whether the request carries a CO_ACCEPT signature
// (Scenario 2 BindBucketGuard or SET_COSIGNER).
func (r *Request) NeedsCoAccept() bool {
	return (r.Kind == KindBind && r.Bind != nil && r.Bind.CoSignerExpiryHeight > 0) ||
		(r.Kind == KindOp && r.Op != nil && r.Op.Op == bucketguard.OpSetCoSigner)
}

// IncomingPending reports whether the incoming primary key is still pending.
func (r *Request) IncomingPending() bool {
	_, pub := r.incoming()
	return r.NeedsAccept() && len(pub) == 0
}

// IncomingCoSignerPending reports whether an incoming co-signer key is still pending.
func (r *Request) IncomingCoSignerPending() bool {
	_, pub, _ := r.incomingCoSigner()
	return r.NeedsCoAccept() && len(pub) == 0
}

// CallSigned reports whether CALL is signed (ops only).
func (r *Request) CallSigned() bool { return r.Kind == KindOp && len(r.Op.Sig) > 0 }

// AcceptSigned reports whether ACCEPT is signed.
func (r *Request) AcceptSigned() bool { return len(r.acceptSig()) > 0 }

// CoSignSigned reports whether COSIGN is signed.
func (r *Request) CoSignSigned() bool { return r.Kind == KindOp && len(r.Op.CoSignerSig) > 0 }

// CoAcceptSigned reports whether CO_ACCEPT is signed.
func (r *Request) CoAcceptSigned() bool { return len(r.coAcceptSig()) > 0 }

// Complete reports whether every signature the action needs is present.
func (r *Request) Complete() bool {
	if r.NeedsAccept() && !r.AcceptSigned() {
		return false
	}
	if r.NeedsCoAccept() && !r.CoAcceptSigned() {
		return false
	}
	if r.NeedsCoSign() && !r.CoSignSigned() {
		return false
	}
	return r.Kind == KindBind || r.CallSigned()
}

// CallHash returns SHA-512 of the CALL transcript of an op. ok is false for a
// bind, or while any incoming key committed by CALL is still pending.
func (r *Request) CallHash() (h [bucketguard.CallHashLen]byte, ok bool) {
	if r.Kind != KindOp || r.IncomingPending() || r.IncomingCoSignerPending() {
		return h, false
	}
	return bucketguard.CallHash(r.Domain(), r.Bucket.Owner, r.Op), true
}

// GuardedOp returns the op.
func (r *Request) GuardedOp() *bucketguard.GuardedBucketOp { return r.Op }

// Sponsor returns the only account that may submit an op request, or nil if
// anyone may.
func (r *Request) Sponsor() address.Address {
	if r.Kind != KindOp || len(r.Op.Sponsor) == 0 {
		return nil
	}
	a, err := address.FromBytes(r.Op.Sponsor)
	if err != nil {
		return nil
	}
	return a
}

// BindOp returns the bind.
func (r *Request) BindOp() *bucketguard.BindBucketGuard { return r.Bind }

// ---- op names ----

var opNames = map[string]bucketguard.Op{
	"unstake":          bucketguard.OpUnstake,
	"withdraw":         bucketguard.OpWithdraw,
	"transfer":         bucketguard.OpTransfer,
	"change-candidate": bucketguard.OpChangeCandidate,
	"restake":          bucketguard.OpRestake,
	"rotate":           bucketguard.OpRotate,
	"set-cosigner":     bucketguard.OpSetCoSigner,
	"renew-cosigner":   bucketguard.OpRenewCoSigner,
	"clear-cosigner":   bucketguard.OpClearCoSigner,
}

// ParseOp parses an op by its command name (change-candidate) or IIP name
// (CHANGE_CANDIDATE).
func ParseOp(s string) (bucketguard.Op, error) {
	if o, ok := opNames[strings.ToLower(strings.ReplaceAll(s, "_", "-"))]; ok {
		return o, nil
	}
	return 0, fmt.Errorf("unknown guarded op %q", s)
}

// CommandName returns the command name of op (change-candidate).
func CommandName(o bucketguard.Op) string {
	for n, v := range opNames {
		if v == o {
			return n
		}
	}
	return o.String()
}

// ---- JSON ----

type u64 uint64

func (v u64) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatUint(uint64(v), 10))
}

func (v *u64) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("uint64 must be a decimal string: %w", err)
	}
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return fmt.Errorf("uint64 %q is not canonical", s)
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return err
	}
	*v = u64(n)
	return nil
}

type wireRequest struct {
	Type     string      `json:"type"`
	Version  int         `json:"version"`
	Kind     Kind        `json:"kind"`
	Network  wireNetwork `json:"network"`
	Bucket   wireBucket  `json:"bucket"`
	Guard    wireGuard   `json:"guard"`
	Op       *wireOp     `json:"op,omitempty"`
	Bind     *wireBind   `json:"bind,omitempty"`
	CallHash string      `json:"callHash,omitempty"`
}

type wireNetwork struct {
	ChainID     uint32 `json:"chainID"`
	GenesisHash string `json:"genesisHash"`
	Domain      string `json:"domain"`
}

type wireBucket struct {
	Index      u64    `json:"index"`
	Owner      string `json:"owner"`
	Candidate  string `json:"candidate,omitempty"`
	Amount     string `json:"amount,omitempty"`
	ReadHeight u64    `json:"readHeight"`
}

type wireGuard struct {
	AlgID                uint32 `json:"algID"`
	PublicKey            string `json:"publicKey"`
	Generation           u64    `json:"generation"`
	Nonce                u64    `json:"nonce"`
	BoundHeight          u64    `json:"boundHeight,omitempty"`
	FirstBoundHeight     u64    `json:"firstBoundHeight,omitempty"`
	CoSignerAlgID        uint32 `json:"coSignerAlgID,omitempty"`
	CoSignerPubKey       string `json:"coSignerPubKey,omitempty"`
	CoSignerExpiryHeight u64    `json:"coSignerExpiryHeight,omitempty"`
}

type wireKey struct {
	AlgID     uint32 `json:"algID"`
	PublicKey string `json:"publicKey"`
	AcceptSig string `json:"acceptSig"`
}

type wireBind struct {
	AlgID                uint32 `json:"algID"`
	PublicKey            string `json:"publicKey"`
	AcceptSig            string `json:"acceptSig"`
	CoSignerAlgID        uint32 `json:"coSignerAlgID,omitempty"`
	CoSignerPubKey       string `json:"coSignerPubKey,omitempty"`
	CoSignerExpiryHeight u64    `json:"coSignerExpiryHeight,omitempty"`
	CoSignerAcceptSig    string `json:"coSignerAcceptSig,omitempty"`
}

type wireOp struct {
	Op                   string   `json:"op"`
	Deadline             u64      `json:"deadline"`
	AnchorHeight         u64      `json:"anchorHeight"`
	AnchorHash           string   `json:"anchorHash"`
	Sponsor              string   `json:"sponsor,omitempty"`
	Recipient            string   `json:"recipient,omitempty"`
	NewOwner             string   `json:"newOwner,omitempty"`
	CandidateName        string   `json:"candidateName,omitempty"`
	ExpectedCandidateID  string   `json:"expectedCandidateID,omitempty"`
	Duration             uint32   `json:"duration,omitempty"`
	AutoStake            bool     `json:"autoStake,omitempty"`
	NewGuard             *wireKey `json:"newGuard,omitempty"`
	ClearGuard           bool     `json:"clearGuard,omitempty"`
	Sig                  string   `json:"sig"`
	CoSignerSig          string   `json:"coSignerSig,omitempty"`
	CoSignerAlgID        uint32   `json:"coSignerAlgID,omitempty"`
	CoSignerPubKey       string   `json:"coSignerPubKey,omitempty"`
	CoSignerExpiryHeight u64      `json:"coSignerExpiryHeight,omitempty"`
	CoSignerAcceptSig    string   `json:"coSignerAcceptSig,omitempty"`
}

func encodeAddr(b []byte) (string, error) {
	if len(b) == 0 {
		return "", nil
	}
	a, err := address.FromBytes(b)
	if err != nil {
		return "", err
	}
	return a.String(), nil
}

func decodeAddr(field, s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	a, err := address.FromString(s)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	return a.Bytes(), nil
}

func decodeHex(field, s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	if s != strings.ToLower(s) {
		return nil, fmt.Errorf("%s must be lowercase hex", field)
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	return b, nil
}

// MarshalJSON writes request file v2.
func (r *Request) MarshalJSON() ([]byte, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	d := r.Domain()
	w := wireRequest{
		Type:    RequestType,
		Version: RequestVersion,
		Kind:    r.Kind,
		Network: wireNetwork{
			ChainID:     r.ChainID,
			GenesisHash: hex.EncodeToString(r.GenesisHash[:]),
			Domain:      hex.EncodeToString(d[:]),
		},
		Bucket: wireBucket{
			Index:      u64(r.Bucket.Index),
			Owner:      r.Bucket.Owner.String(),
			Candidate:  r.Bucket.Candidate,
			Amount:     r.Bucket.Amount,
			ReadHeight: u64(r.Bucket.ReadHeight),
		},
		Guard: wireGuard{
			AlgID:                r.Guard.AlgID,
			PublicKey:            hex.EncodeToString(r.Guard.PublicKey),
			Generation:           u64(r.Guard.Generation),
			Nonce:                u64(r.Guard.Nonce),
			BoundHeight:          u64(r.Guard.BoundHeight),
			FirstBoundHeight:     u64(r.Guard.FirstBoundHeight),
			CoSignerAlgID:        r.Guard.CoSignerAlgID,
			CoSignerPubKey:       hex.EncodeToString(r.Guard.CoSignerPubKey),
			CoSignerExpiryHeight: u64(r.Guard.CoSignerExpiryHeight),
		},
	}
	switch r.Kind {
	case KindBind:
		w.Bind = &wireBind{
			AlgID:                r.Bind.AlgID,
			PublicKey:            hex.EncodeToString(r.Bind.PublicKey),
			AcceptSig:            hex.EncodeToString(r.Bind.AcceptSig),
			CoSignerAlgID:        r.Bind.CoSignerAlgID,
			CoSignerPubKey:       hex.EncodeToString(r.Bind.CoSignerPubKey),
			CoSignerExpiryHeight: u64(r.Bind.CoSignerExpiryHeight),
			CoSignerAcceptSig:    hex.EncodeToString(r.Bind.CoSignerAcceptSig),
		}
	case KindOp:
		op := r.Op
		wo := &wireOp{
			Op:                   op.Op.String(),
			Deadline:             u64(op.Deadline),
			AnchorHeight:         u64(op.AnchorHeight),
			AnchorHash:           hex.EncodeToString(op.AnchorHash),
			CandidateName:        op.CandidateName,
			Duration:             op.Duration,
			AutoStake:            op.AutoStake,
			ClearGuard:           op.ClearGuard,
			Sig:                  hex.EncodeToString(op.Sig),
			CoSignerSig:          hex.EncodeToString(op.CoSignerSig),
			CoSignerAlgID:        op.CoSignerAlgID,
			CoSignerPubKey:       hex.EncodeToString(op.CoSignerPubKey),
			CoSignerExpiryHeight: u64(op.CoSignerExpiryHeight),
			CoSignerAcceptSig:    hex.EncodeToString(op.CoSignerAcceptSig),
		}
		var err error
		if wo.Recipient, err = encodeAddr(op.Recipient); err != nil {
			return nil, err
		}
		if wo.NewOwner, err = encodeAddr(op.NewOwner); err != nil {
			return nil, err
		}
		if wo.ExpectedCandidateID, err = encodeAddr(op.ExpectedCandidateID); err != nil {
			return nil, err
		}
		if wo.Sponsor, err = encodeAddr(op.Sponsor); err != nil {
			return nil, err
		}
		if ng := op.NewGuard; ng != nil {
			wo.NewGuard = &wireKey{
				AlgID:     ng.AlgID,
				PublicKey: hex.EncodeToString(ng.PublicKey),
				AcceptSig: hex.EncodeToString(ng.AcceptSig),
			}
		}
		w.Op = wo
		if h, ok := r.CallHash(); ok {
			w.CallHash = hex.EncodeToString(h[:])
		}
	}
	return json.MarshalIndent(w, "", "  ")
}

// UnmarshalJSON reads request file v2 strictly.
func (r *Request) UnmarshalJSON(b []byte) error {
	var env struct {
		Type    string `json:"type"`
		Version int    `json:"version"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return fmt.Errorf("request: %w", err)
	}
	switch {
	case env.Type != RequestType:
		return fmt.Errorf("request: unsupported type %q", env.Type)
	case env.Version == 1:
		return errors.New("request: version 1 files predate IIP-65 anchor blocks; prepare the request again")
	case env.Version != RequestVersion:
		return fmt.Errorf("request: unsupported version %d (this ioctl reads version %d)", env.Version, RequestVersion)
	}
	var w wireRequest
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&w); err != nil {
		return fmt.Errorf("request: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("request: trailing data after the JSON object")
	}
	var out Request
	out.Kind = w.Kind
	out.ChainID = w.Network.ChainID
	gh, err := decodeHex("network.genesisHash", w.Network.GenesisHash)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	if len(gh) != 32 {
		return errors.New("request: network.genesisHash must be 32 bytes")
	}
	copy(out.GenesisHash[:], gh)
	d := out.Domain()
	if w.Network.Domain != hex.EncodeToString(d[:]) {
		return errors.New("request: network.domain does not match chainID and genesisHash")
	}
	owner, err := address.FromString(w.Bucket.Owner)
	if err != nil {
		return fmt.Errorf("request: bucket.owner: %w", err)
	}
	out.Bucket = BucketInfo{
		Index:      uint64(w.Bucket.Index),
		Owner:      owner,
		Candidate:  w.Bucket.Candidate,
		Amount:     w.Bucket.Amount,
		ReadHeight: uint64(w.Bucket.ReadHeight),
	}
	gPub, err := decodeHex("guard.publicKey", w.Guard.PublicKey)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	gCoPub, err := decodeHex("guard.coSignerPubKey", w.Guard.CoSignerPubKey)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	out.Guard = bucketguard.Guard{
		AlgID:                w.Guard.AlgID,
		PublicKey:            gPub,
		Generation:           uint64(w.Guard.Generation),
		Nonce:                uint64(w.Guard.Nonce),
		BoundHeight:          uint64(w.Guard.BoundHeight),
		FirstBoundHeight:     uint64(w.Guard.FirstBoundHeight),
		CoSignerAlgID:        w.Guard.CoSignerAlgID,
		CoSignerPubKey:       gCoPub,
		CoSignerExpiryHeight: uint64(w.Guard.CoSignerExpiryHeight),
	}
	if w.Bind != nil {
		pub, err := decodeHex("bind.publicKey", w.Bind.PublicKey)
		if err != nil {
			return fmt.Errorf("request: %w", err)
		}
		sig, err := decodeHex("bind.acceptSig", w.Bind.AcceptSig)
		if err != nil {
			return fmt.Errorf("request: %w", err)
		}
		coPub, err := decodeHex("bind.coSignerPubKey", w.Bind.CoSignerPubKey)
		if err != nil {
			return fmt.Errorf("request: %w", err)
		}
		coSig, err := decodeHex("bind.coSignerAcceptSig", w.Bind.CoSignerAcceptSig)
		if err != nil {
			return fmt.Errorf("request: %w", err)
		}
		out.Bind = &bucketguard.BindBucketGuard{
			BucketIndex:          out.Bucket.Index,
			AlgID:                w.Bind.AlgID,
			PublicKey:            pub,
			AcceptSig:            sig,
			CoSignerAlgID:        w.Bind.CoSignerAlgID,
			CoSignerPubKey:       coPub,
			CoSignerExpiryHeight: uint64(w.Bind.CoSignerExpiryHeight),
			CoSignerAcceptSig:    coSig,
		}
	}
	if w.Op != nil {
		out.Op, err = decodeWireOp(out.Bucket.Index, &out.Guard, w.Op)
		if err != nil {
			return err
		}
	}
	if err := out.check(); err != nil {
		return err
	}
	var wantHash string
	if h, ok := out.CallHash(); ok {
		wantHash = hex.EncodeToString(h[:])
	}
	if w.CallHash != wantHash {
		return errors.New("request: callHash does not match the CALL transcript")
	}
	*r = out
	return nil
}

func decodeKey(field string, wk *wireKey) (*bucketguard.NewGuard, error) {
	pub, err := decodeHex(field+".publicKey", wk.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	sig, err := decodeHex(field+".acceptSig", wk.AcceptSig)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	return &bucketguard.NewGuard{AlgID: wk.AlgID, PublicKey: pub, AcceptSig: sig}, nil
}

func decodeWireOp(index uint64, g *bucketguard.Guard, wo *wireOp) (*bucketguard.GuardedBucketOp, error) {
	o, err := ParseOp(wo.Op)
	if err != nil || wo.Op != o.String() {
		return nil, fmt.Errorf("request: invalid op %q", wo.Op)
	}
	op := &bucketguard.GuardedBucketOp{
		BucketIndex:          index,
		Generation:           g.Generation,
		Nonce:                g.Nonce,
		Deadline:             uint64(wo.Deadline),
		AnchorHeight:         uint64(wo.AnchorHeight),
		Op:                   o,
		CandidateName:        wo.CandidateName,
		Duration:             wo.Duration,
		AutoStake:            wo.AutoStake,
		ClearGuard:           wo.ClearGuard,
		CoSignerAlgID:        wo.CoSignerAlgID,
		CoSignerExpiryHeight: uint64(wo.CoSignerExpiryHeight),
	}
	if op.Recipient, err = decodeAddr("op.recipient", wo.Recipient); err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if op.NewOwner, err = decodeAddr("op.newOwner", wo.NewOwner); err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if op.ExpectedCandidateID, err = decodeAddr("op.expectedCandidateID", wo.ExpectedCandidateID); err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if op.Sponsor, err = decodeAddr("op.sponsor", wo.Sponsor); err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if op.AnchorHash, err = decodeHex("op.anchorHash", wo.AnchorHash); err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if op.Sig, err = decodeHex("op.sig", wo.Sig); err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if op.CoSignerSig, err = decodeHex("op.coSignerSig", wo.CoSignerSig); err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if op.CoSignerPubKey, err = decodeHex("op.coSignerPubKey", wo.CoSignerPubKey); err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if op.CoSignerAcceptSig, err = decodeHex("op.coSignerAcceptSig", wo.CoSignerAcceptSig); err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if wo.NewGuard != nil {
		if op.NewGuard, err = decodeKey("op.newGuard", wo.NewGuard); err != nil {
			return nil, err
		}
	}
	return op, nil
}

// check validates the shape of r. Missing signatures and pending keys are
// allowed; with stand-ins of the right size, the request must pass the
// stateless checks of the action (bucketguard Validate with ParamsV1).
func (r *Request) check() error {
	p := bucketguard.ParamsV1()
	if r.Bucket.Owner == nil {
		return errors.New("request: missing bucket owner")
	}
	switch r.Kind {
	case KindBind:
		if r.Bind == nil || r.Op != nil {
			return errors.New("request: a bind carries bind and no op")
		}
		if r.Guard.IsGuarded() || r.Guard.AlgID != 0 {
			return errors.New("request: bind of a bucket that is already guarded")
		}
		if r.Bind.BucketIndex != r.Bucket.Index {
			return errors.New("request: bind bucket index mismatch")
		}
		m := *r.Bind
		if len(m.PublicKey) == 0 {
			if len(m.AcceptSig) > 0 {
				return errors.New("request: ACCEPT is signed but the primary key is pending")
			}
			m.PublicKey = bytes.Repeat([]byte{0x01}, bucketguard.AlgPublicKeySize(m.AlgID))
		}
		if len(m.AcceptSig) == 0 {
			m.AcceptSig = make([]byte, bucketguard.AlgSignatureSize(m.AlgID))
		}
		if m.CoSignerExpiryHeight > 0 {
			if len(m.CoSignerPubKey) == 0 {
				if len(r.Bind.AcceptSig) > 0 {
					return errors.New("request: primary ACCEPT is signed but co-signer key is pending")
				}
				if len(m.CoSignerAcceptSig) > 0 {
					return errors.New("request: CO_ACCEPT is signed but co-signer key is pending")
				}
				m.CoSignerPubKey = bytes.Repeat([]byte{0x02}, bucketguard.AlgPublicKeySize(m.CoSignerAlgID))
				if bytes.Equal(m.CoSignerPubKey, m.PublicKey) {
					m.CoSignerPubKey[0] ^= 0xff
				}
			}
			if len(m.CoSignerAcceptSig) == 0 {
				m.CoSignerAcceptSig = make([]byte, bucketguard.AlgSignatureSize(m.CoSignerAlgID))
			}
		}
		if err := m.Validate(p); err != nil {
			return fmt.Errorf("request: %w", err)
		}
	case KindOp:
		if r.Op == nil || r.Bind != nil {
			return errors.New("request: an op carries op and no bind")
		}
		if _, err := r.CurrentGuard(); err != nil {
			return fmt.Errorf("request: guard: %w", err)
		}
		if len(r.Guard.CoSignerPubKey) > 0 {
			if _, err := signer.ParsePublicKey(r.Guard.CoSignerAlgID, r.Guard.CoSignerPubKey); err != nil {
				return fmt.Errorf("request: guard co-signer: %w", err)
			}
		}
		op := *r.Op
		if op.Op == bucketguard.OpChangeCandidate && !action.IsValidCandidateName(op.CandidateName) {
			return fmt.Errorf("request: invalid candidate name %q", op.CandidateName)
		}
		if op.BucketIndex != r.Bucket.Index || op.Generation != r.Guard.Generation || op.Nonce != r.Guard.Nonce {
			return errors.New("request: op index, generation or nonce mismatch")
		}
		sigSize := bucketguard.AlgSignatureSize(r.Guard.AlgID)
		if len(op.Sig) == 0 {
			op.Sig = make([]byte, sigSize)
		} else if len(op.Sig) != sigSize {
			return fmt.Errorf("request: CALL signature has %d bytes, want %d", len(op.Sig), sigSize)
		}
		if r.NeedsCoSign() {
			coSigSize := bucketguard.AlgSignatureSize(r.Guard.CoSignerAlgID)
			if len(op.CoSignerSig) == 0 {
				op.CoSignerSig = make([]byte, coSigSize)
			} else if len(op.CoSignerSig) != coSigSize {
				return fmt.Errorf("request: COSIGN signature has %d bytes, want %d", len(op.CoSignerSig), coSigSize)
			}
		} else if len(op.CoSignerSig) > 0 {
			return errors.New("request: unexpected coSignerSig when no co-signer is active")
		}
		if ng := op.NewGuard; ng != nil {
			if len(ng.PublicKey) == 0 && len(r.Op.Sig) > 0 {
				return errors.New("request: CALL is signed but the incoming key is pending")
			}
			if len(ng.PublicKey) == 0 && len(ng.AcceptSig) > 0 {
				return errors.New("request: ACCEPT is signed but the incoming key is pending")
			}
			c := *ng
			if len(c.PublicKey) == 0 {
				c.PublicKey = make([]byte, bucketguard.AlgPublicKeySize(c.AlgID))
			}
			if len(c.AcceptSig) == 0 {
				c.AcceptSig = make([]byte, bucketguard.AlgSignatureSize(c.AlgID))
			}
			op.NewGuard = &c
		}
		if op.Op == bucketguard.OpSetCoSigner {
			if len(op.CoSignerPubKey) == 0 && (len(r.Op.Sig) > 0 || len(r.Op.CoSignerAcceptSig) > 0) {
				return errors.New("request: signed while incoming co-signer key is pending")
			}
			if len(op.CoSignerPubKey) == 0 {
				op.CoSignerPubKey = bytes.Repeat([]byte{0x02}, bucketguard.AlgPublicKeySize(op.CoSignerAlgID))
				if bytes.Equal(op.CoSignerPubKey, r.Guard.PublicKey) {
					op.CoSignerPubKey[0] ^= 0xff
				}
			} else if bytes.Equal(op.CoSignerPubKey, r.Guard.PublicKey) {
				return errors.New("request: co-signer key must differ from primary guard key")
			}
			if len(op.CoSignerAcceptSig) == 0 {
				op.CoSignerAcceptSig = make([]byte, bucketguard.AlgSignatureSize(op.CoSignerAlgID))
			}
		}
		if err := op.ValidateForFork(p, false); err != nil {
			return fmt.Errorf("request: %w", err)
		}
	default:
		return fmt.Errorf("request: unknown kind %q", r.Kind)
	}
	if _, pub := r.incoming(); len(pub) > 0 {
		if _, err := r.IncomingKey(); err != nil {
			return fmt.Errorf("request: incoming key: %w", err)
		}
	}
	if _, pub, _ := r.incomingCoSigner(); len(pub) > 0 {
		if _, err := r.IncomingCoSignerKey(); err != nil {
			return fmt.Errorf("request: incoming co-signer key: %w", err)
		}
	}
	return nil
}

// ReadRequest reads and validates a request file.
func ReadRequest(path string) (*Request, error) {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var r Request
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &r, nil
}

// WriteRequestFile writes r to path atomically with mode 0600.
func WriteRequestFile(path string, r *Request) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, b, "", "  "); err != nil {
		return err
	}
	buf.WriteByte('\n')
	return WriteFileAtomic(path, buf.Bytes())
}

// WriteFileAtomic writes data to a temporary file next to path with mode
// 0600 and renames it over path (closing before Chmod/Rename for Windows).
func WriteFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
