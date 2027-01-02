// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package block

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestValidator(t *testing.T) {
	require := require.New(t)

	ctx := context.Background()
	blk := &Block{}

	v := NewValidator(nil)
	require.NoError(v.Validate(ctx, blk))

	valid := protocol.NewGenericValidator(nil, func(ctx context.Context, sr protocol.StateReader, addr address.Address) (*state.Account, error) {
		pk := identityset.PrivateKey(27).PublicKey()
		eAddr := pk.Address()
		if strings.EqualFold(eAddr.String(), addr.String()) {
			return nil, errors.New("MockChainManager nonce error")
		}
		account, err := state.NewAccount()
		require.NoError(err)
		require.NoError(account.SetPendingNonce(3))
		return account, nil
	})

	tsf1, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), 1, big.NewInt(20), []byte{}, 100000, big.NewInt(10))
	require.NoError(err)

	tsf2, err := action.SignedTransfer(identityset.Address(29).String(), identityset.PrivateKey(27), 1, big.NewInt(30), []byte{}, 100000, big.NewInt(10))
	require.NoError(err)

	blkhash, err := tsf1.Hash()
	require.NoError(err)
	nblk, err := NewTestingBuilder().
		SetHeight(1).
		SetPrevBlockHash(blkhash).
		SetTimeStamp(testutil.TimestampNow()).
		AddActions(tsf1, tsf2).
		SignAndBuild(identityset.PrivateKey(27))
	require.NoError(err)

	v = NewValidator(nil, valid)
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(genesis.WithGenesisContext(ctx, genesis.TestDefault()),
		protocol.BlockCtx{BlockHeight: 1}))
	require.Contains(v.Validate(ctx, &nblk).Error(), "MockChainManager nonce error")

}

type panicOnNonceValidator struct {
	panicNonce uint64
}

func (p panicOnNonceValidator) Validate(_ context.Context, act *action.SealedEnvelope) error {
	if act.Nonce() == p.panicNonce {
		panic("validator boom")
	}
	return nil
}

func TestValidatorParallelRecoversPanic(t *testing.T) {
	r := require.New(t)
	core, logs := observer.New(zapcore.ErrorLevel)
	defer zap.ReplaceGlobals(zap.New(core))()

	acts := make([]*action.SealedEnvelope, 16)
	for i := range acts {
		tsf, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), uint64(i+1), big.NewInt(1), nil, 100000, big.NewInt(10))
		r.NoError(err)
		acts[i] = tsf
	}
	blk := &Block{Body: Body{Actions: acts}}

	v := NewValidator(nil, panicOnNonceValidator{panicNonce: 10})
	err := v.Validate(context.Background(), blk)
	r.Error(err)
	r.ErrorContains(err, "panic validating action 9: validator boom")
	entries := logs.TakeAll()
	r.Len(entries, 1)
	r.Equal(zapcore.ErrorLevel, entries[0].Level)
	ctxMap := entries[0].ContextMap()
	r.Equal(int64(9), ctxMap["index"])
	r.Equal("validator boom", ctxMap["panic"])
	r.Contains(ctxMap["stack"], "validateActionSafe")
}

type orderedErrValidator struct {
	slowNonce uint64
	fastNonce uint64
}

func (o orderedErrValidator) Validate(_ context.Context, act *action.SealedEnvelope) error {
	switch act.Nonce() {
	case o.slowNonce:
		time.Sleep(30 * time.Millisecond)
		return fmt.Errorf("err-nonce-%d", act.Nonce())
	case o.fastNonce:
		return fmt.Errorf("err-nonce-%d", act.Nonce())
	}
	return nil
}

func TestValidatorParallelDeterministicLowestIndexError(t *testing.T) {
	r := require.New(t)
	acts := make([]*action.SealedEnvelope, 16)
	for i := range acts {
		tsf, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(27), uint64(i+1), big.NewInt(1), nil, 100000, big.NewInt(10))
		r.NoError(err)
		acts[i] = tsf
	}
	blk := &Block{Body: Body{Actions: acts}}
	v := NewValidator(nil, orderedErrValidator{slowNonce: 3, fastNonce: 8})
	for iter := 0; iter < 5; iter++ {
		err := v.Validate(context.Background(), blk)
		r.Error(err)
		r.ErrorContains(err, "err-nonce-3", "must deterministically report lowest-index action error")
	}
}
