// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"math/big"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

// rejectingProtocol stands in for a protocol whose feature gate makes an action
// unacceptable at the current height.
type rejectingProtocol struct {
	err    error
	sawCtx bool
}

func (p *rejectingProtocol) Name() string { return "rejecting" }
func (p *rejectingProtocol) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (p *rejectingProtocol) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	return nil, 0, nil
}
func (p *rejectingProtocol) Register(r *protocol.Registry) error { return r.Register(p.Name(), p) }
func (p *rejectingProtocol) ForceRegister(r *protocol.Registry) error {
	return r.ForceRegister(p.Name(), p)
}

func (p *rejectingProtocol) Validate(ctx context.Context, _ action.Envelope, _ protocol.StateReader) error {
	// The protocols' own rules read ActionCtx; assert the validator supplies it
	// rather than leaving them to panic on MustGetActionCtx.
	if _, ok := protocol.GetActionCtx(ctx); ok {
		p.sawCtx = true
	}
	return p.err
}

func testEnvelope(t *testing.T) *action.SealedEnvelope {
	t.Helper()
	tsf := action.NewTransfer(big.NewInt(1), identityset.Address(1).String(), nil)
	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(100000).
		SetGasPrice(big.NewInt(1)).SetAction(tsf).Build()
	selp, err := action.Sign(elp, identityset.PrivateKey(0))
	require.NoError(t, err)
	return selp
}

// A protocol that rejects the action must make admission fail, so the sender
// gets an error from eth_sendRawTransaction instead of a nonce that silently
// stalls every later action from that account.
func TestProtocolValidatorRejectsAtAdmission(t *testing.T) {
	r := require.New(t)
	reg := protocol.NewRegistry()
	p := &rejectingProtocol{err: errors.New("feature not enabled yet")}
	r.NoError(p.Register(reg))

	v := NewProtocolValidator(reg, nil)
	err := v.Validate(context.Background(), testEnvelope(t))
	r.ErrorContains(err, "feature not enabled yet")
	r.True(p.sawCtx, "protocol validators must see an ActionCtx")
}

// The registry is read at validation time, not captured at construction: the
// action pool is built before any protocol is registered.
func TestProtocolValidatorResolvesRegistryLazily(t *testing.T) {
	r := require.New(t)
	reg := protocol.NewRegistry()

	// Built while the registry is still empty, exactly as chainservice does.
	v := NewProtocolValidator(reg, nil)
	selp := testEnvelope(t)
	r.NoError(v.Validate(context.Background(), selp))

	p := &rejectingProtocol{err: errors.New("registered later")}
	r.NoError(p.Register(reg))
	r.ErrorContains(v.Validate(context.Background(), selp), "registered later")
}

// System actions are proposer-produced and several carry no sender, so they
// must bypass the ActionCtx construction rather than error out.
func TestProtocolValidatorSkipsSystemActions(t *testing.T) {
	r := require.New(t)
	reg := protocol.NewRegistry()
	p := &rejectingProtocol{err: errors.New("should not be consulted")}
	r.NoError(p.Register(reg))

	gr := action.NewGrantReward(action.BlockReward, 1)
	elp := (&action.EnvelopeBuilder{}).SetNonce(0).SetGasLimit(0).SetAction(gr).Build()
	selp, err := action.Sign(elp, identityset.PrivateKey(0))
	r.NoError(err)
	r.True(action.IsSystemAction(selp))

	r.NoError(v(reg).Validate(context.Background(), selp))
	r.False(p.sawCtx)
}

func v(reg *protocol.Registry) action.SealedEnvelopeValidator {
	return NewProtocolValidator(reg, nil)
}

// WithPrivateValidator must land the validator on the Add-only list. Putting it
// on actionEnvelopeValidators would also run it in actPool.Validate, which
// block validation reaches through the bundle pool -- turning "included with a
// failure receipt" into "invalid block", a consensus change.
func TestPrivateValidatorIsNotOnTheBlockValidationPath(t *testing.T) {
	r := require.New(t)
	ap := &actPool{}
	r.NoError(WithPrivateValidator(NewProtocolValidator(protocol.NewRegistry(), nil))(ap))

	r.Len(ap.privateValidators, 1)
	r.Empty(ap.actionEnvelopeValidators,
		"protocol validation must not reach actPool.Validate, which block validation uses")

	r.Error(WithPrivateValidator(nil)(ap))
}

type guardAdmissionProtocol struct {
	checked bool
}

func (p *guardAdmissionProtocol) Name() string { return "staking" }
func (p *guardAdmissionProtocol) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (p *guardAdmissionProtocol) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	return nil, 0, nil
}
func (p *guardAdmissionProtocol) Register(r *protocol.Registry) error { return r.Register(p.Name(), p) }
func (p *guardAdmissionProtocol) ForceRegister(r *protocol.Registry) error {
	return r.ForceRegister(p.Name(), p)
}
func (p *guardAdmissionProtocol) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}
func (p *guardAdmissionProtocol) PreflightBucketGuard(context.Context, action.Envelope, protocol.StateReader) error {
	p.checked = true
	return errors.New("guard preflight rejected signature")
}

func TestProtocolValidatorGuardPreflight(t *testing.T) {
	reg := protocol.NewRegistry()
	p := &guardAdmissionProtocol{}
	require.NoError(t, reg.Register("staking", p))
	g := genesis.Default
	g.ToBeEnabledBlockHeight = 0
	g.ZanzibarGammaBlockHeight = 0
	ctx := protocol.WithBlockchainCtx(genesis.WithGenesisContext(context.Background(), g), protocol.BlockchainCtx{})
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 1}))
	require.True(t, protocol.MustGetFeatureCtx(ctx).EnableAssetShelter)

	a := action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: 1,
		AlgID:       bucketguard.AlgSLHDSA192s,
		PublicKey:   make([]byte, 48),
		AcceptSig:   make([]byte, 16224),
	})
	elp := (&action.EnvelopeBuilder{}).SetAction(a).SetGasLimit(2_000_000).Build()
	se, err := action.Sign(elp, identityset.PrivateKey(0))
	require.NoError(t, err)
	sf := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	sf.EXPECT().State(gomock.Any(), gomock.Any()).Return(uint64(0), state.ErrStateNotExist)
	v := NewProtocolValidator(reg, sf)
	require.ErrorContains(t, v.Validate(ctx, se), "guard preflight rejected signature")
	require.True(t, p.checked)
	p.checked = false
	// Consensus calls regular Validate, never PreflightBucketGuard.
	require.NoError(t, p.Validate(ctx, elp, nil))
	require.False(t, p.checked)
}

func TestProtocolValidatorGuardSenderResources(t *testing.T) {
	for _, tc := range []struct {
		name    string
		nonce   uint64
		balance int64
		want    error
		checked bool
	}{
		{"unfunded", 1, 0, action.ErrInsufficientFunds, false},
		{"stale", 0, 1_000_000_000, action.ErrNonceTooLow, false},
		{"queued", 2, 1_000_000_000, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := protocol.NewRegistry()
			p := &guardAdmissionProtocol{}
			require.NoError(t, reg.Register("staking", p))
			g := genesis.Default
			g.ToBeEnabledBlockHeight = 0
			g.ZanzibarGammaBlockHeight = 0
			ctx := protocol.WithBlockchainCtx(genesis.WithGenesisContext(context.Background(), g), protocol.BlockchainCtx{})
			ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 1}))
			a := action.NewGuardedBucketOp(&bucketguard.GuardedBucketOp{
				BucketIndex:  1,
				Generation:   1,
				Deadline:     20,
				Op:           bucketguard.OpUnstake,
				AnchorHeight: 1,
				AnchorHash:   make([]byte, 32),
				Sig:          make([]byte, 16224),
			})
			elp := (&action.EnvelopeBuilder{}).SetAction(a).SetNonce(tc.nonce).SetGasPrice(big.NewInt(1)).SetGasLimit(10_000_000).Build()
			se, err := action.Sign(elp, identityset.PrivateKey(0))
			require.NoError(t, err)
			sf := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
			sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(v interface{}, _ ...protocol.StateOption) (uint64, error) {
				acct, err := state.NewAccount()
				require.NoError(t, err)
				require.NoError(t, acct.SetPendingNonce(1))
				require.NoError(t, acct.AddBalance(big.NewInt(tc.balance)))
				*v.(*state.Account) = *acct
				return 0, nil
			})
			err = NewProtocolValidator(reg, sf).Validate(ctx, se)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			} else {
				require.ErrorContains(t, err, "guard preflight rejected signature")
			}
			require.NotErrorIs(t, err, bucketguard.ErrGuardSignature)
			require.Equal(t, tc.checked, p.checked)
		})
	}
}
