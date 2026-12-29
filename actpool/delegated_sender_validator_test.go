// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

// a 7702 delegation designator's hash stands in for any non-empty code hash
var _testDelegatedCodeHash = hash.Hash256b(append([]byte{0xef, 0x01, 0x00}, identityset.Address(5).Bytes()...))

// newCodeHashStateReader returns a state reader whose accounts are funded and
// carry the code hash given for their address, if any.
func newCodeHashStateReader(t *testing.T, codeHashes map[int][]byte) *mock_chainmanager.MockStateReader {
	t.Helper()
	sf := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, opts ...protocol.StateOption) (uint64, error) {
		cfg := &protocol.StateConfig{}
		for _, opt := range opts {
			opt(cfg)
		}
		if cfg.Namespace == state.CodeKVNameSpace {
			return 0, state.ErrStateNotExist
		}
		acct, ok := s.(*state.Account)
		require.True(t, ok)
		require.NoError(t, acct.AddBalance(big.NewInt(1e18)))
		for idx, codeHash := range codeHashes {
			if bytes.Equal(cfg.Key, identityset.Address(idx).Bytes()) {
				acct.CodeHash = codeHash
			}
		}
		return 0, nil
	}).AnyTimes()
	return sf
}

func signedTransferFrom(t *testing.T, senderIdx int) *action.SealedEnvelope {
	t.Helper()
	selp, err := action.SignedTransfer(identityset.Address(2).String(), identityset.PrivateKey(senderIdx), 1, big.NewInt(1), nil, 100000, big.NewInt(0))
	require.NoError(t, err)
	return selp
}

// TestDelegatedSenderRejectValidator_Unit checks the validator against the
// condition the mint uses: a code hash that is neither absent nor the empty
// code hash.
func TestDelegatedSenderRejectValidator_Unit(t *testing.T) {
	ctx := context.Background()
	const sender = 1
	for _, tc := range []struct {
		name     string
		codeHash []byte
		rejected bool
	}{
		{"no code hash", nil, false},
		{"zero-length code hash", []byte{}, false},
		{"empty code hash of a cleared delegation", _emptyCodeHash[:], false},
		{"delegated", _testDelegatedCodeHash[:], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			v := NewDelegatedSenderRejectValidator(newCodeHashStateReader(t, map[int][]byte{sender: tc.codeHash}))
			err := v.Validate(ctx, signedTransferFrom(t, sender))
			if !tc.rejected {
				require.NoError(err)
				return
			}
			require.Equal(action.ErrInvalidAct, errors.Cause(err))
			require.ErrorContains(err, "EIP-7702 delegation")
			require.ErrorContains(err, identityset.Address(sender).String())
		})
	}

	t.Run("only the sender's code matters", func(t *testing.T) {
		// the recipient (2) is delegated, the sender is not
		v := NewDelegatedSenderRejectValidator(newCodeHashStateReader(t, map[int][]byte{2: _testDelegatedCodeHash[:]}))
		require.NoError(t, v.Validate(ctx, signedTransferFrom(t, sender)))
	})

	t.Run("account does not exist", func(t *testing.T) {
		sf := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
		sf.EXPECT().State(gomock.Any(), gomock.Any()).Return(uint64(0), errors.Wrap(state.ErrStateNotExist, "no account")).AnyTimes()
		require.NoError(t, NewDelegatedSenderRejectValidator(sf).Validate(ctx, signedTransferFrom(t, sender)))
	})

	t.Run("state cannot be read", func(t *testing.T) {
		// the mint leaves the action out when it cannot tell, so does admission
		errRead := errors.New("db is closed")
		sf := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
		sf.EXPECT().State(gomock.Any(), gomock.Any()).Return(uint64(0), errRead).AnyTimes()
		err := NewDelegatedSenderRejectValidator(sf).Validate(ctx, signedTransferFrom(t, sender))
		require.Equal(t, errRead, errors.Cause(err))
	})
}

// TestDelegatedSenderRejectValidator_Admission adds actions to a pool that has
// the validator: one from an ordinary account gets in, one from a delegated
// account does not and takes no room in the pool.
func TestDelegatedSenderRejectValidator_Admission(t *testing.T) {
	require := require.New(t)
	const eoa, delegated = 1, 3
	sf := newCodeHashStateReader(t, map[int][]byte{delegated: _testDelegatedCodeHash[:]})
	Ap, err := NewActPool(genesis.TestDefault(), sf, getActPoolCfg(), WithPrivateValidator(NewDelegatedSenderRejectValidator(sf)))
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })
	ctx := context.Background()

	fromEOA := signedTransferFrom(t, eoa)
	require.NoError(ap.Add(ctx, fromEOA))
	require.EqualValues(1, ap.GetSize())
	h, err := fromEOA.Hash()
	require.NoError(err)
	_, err = ap.GetActionByHash(h)
	require.NoError(err)

	fromDelegated := signedTransferFrom(t, delegated)
	err = ap.Add(ctx, fromDelegated)
	require.Equal(action.ErrInvalidAct, errors.Cause(err))
	require.ErrorContains(err, "EIP-7702 delegation")
	require.EqualValues(1, ap.GetSize())
	require.Empty(ap.GetUnconfirmedActs(identityset.Address(delegated).String()))
	h, err = fromDelegated.Hash()
	require.NoError(err)
	_, err = ap.GetActionByHash(h)
	require.Equal(action.ErrNotFound, errors.Cause(err))
}

// TestDelegatedSenderRejectValidator_AdmissionOnly is the consensus-safety
// property: the reject is on the Add path and NOT on the Validate path, which
// block validation and the bundle pool reach, so a block that includes an
// action from a delegated sender stays valid.
func TestDelegatedSenderRejectValidator_AdmissionOnly(t *testing.T) {
	require := require.New(t)
	const delegated = 3
	sf := newCodeHashStateReader(t, map[int][]byte{delegated: _testDelegatedCodeHash[:]})
	Ap, err := NewActPool(genesis.TestDefault(), sf, getActPoolCfg(), WithPrivateValidator(NewDelegatedSenderRejectValidator(sf)))
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })

	fromDelegated := signedTransferFrom(t, delegated)
	ctx := protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{BlockHeight: 1})
	require.Equal(action.ErrInvalidAct, errors.Cause(ap.checkSelpWithoutState(ctx, fromDelegated)))
	require.NoError(ap.Validate(ctx, fromDelegated))
}

func TestDelegatedSenderRejectValidator_EIP7851PermanentLockMessage(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	const lockedSender, eip7702Sender = 1, 3

	lockedCode := append([]byte{0xef, 0x01, 0x01}, identityset.Address(5).Bytes()...)
	lockedHash := hash.Hash256b(lockedCode)
	eip7702Code := append([]byte{0xef, 0x01, 0x00}, identityset.Address(5).Bytes()...)
	eip7702Hash := hash.Hash256b(eip7702Code)

	sf := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, opts ...protocol.StateOption) (uint64, error) {
		cfg := &protocol.StateConfig{}
		for _, opt := range opts {
			opt(cfg)
		}
		if cfg.Namespace == state.CodeKVNameSpace {
			if bytes.Equal(cfg.Key, lockedHash[:]) {
				*s.(*protocol.SerializableBytes) = lockedCode
				return 1, nil
			}
			if bytes.Equal(cfg.Key, eip7702Hash[:]) {
				*s.(*protocol.SerializableBytes) = eip7702Code
				return 1, nil
			}
			return 0, state.ErrStateNotExist
		}
		acct := s.(*state.Account)
		require.NoError(acct.AddBalance(big.NewInt(1e18)))
		switch {
		case bytes.Equal(cfg.Key, identityset.Address(lockedSender).Bytes()):
			acct.CodeHash = lockedHash[:]
		case bytes.Equal(cfg.Key, identityset.Address(eip7702Sender).Bytes()):
			acct.CodeHash = eip7702Hash[:]
		}
		return 1, nil
	}).AnyTimes()

	v := NewDelegatedSenderRejectValidator(sf)

	errLocked := v.Validate(ctx, signedTransferFrom(t, lockedSender))
	require.Equal(action.ErrInvalidAct, errors.Cause(errLocked))
	require.ErrorContains(errLocked, "0xef0101 permanent delegation lock")

	err7702 := v.Validate(ctx, signedTransferFrom(t, eip7702Sender))
	require.Equal(action.ErrInvalidAct, errors.Cause(err7702))
	require.ErrorContains(err7702, "EIP-7702 delegation")
}
