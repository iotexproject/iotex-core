// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func newType4Container(t *testing.T) *action.SealedEnvelope {
	t.Helper()
	require := require.New(t)
	const chainID, evmNetworkID = uint32(1), uint32(1)
	sk := identityset.PrivateKey(1).EcdsaPrivateKey().(*ecdsa.PrivateKey)
	signer := types.LatestSignerForChainID(big.NewInt(int64(evmNetworkID)))
	auth, err := types.SignSetCode(sk, types.SetCodeAuthorization{
		ChainID: *uint256.NewInt(uint64(evmNetworkID)),
		Address: common.Address(identityset.Address(5).Bytes()),
		Nonce:   3,
	})
	require.NoError(err)
	to := common.HexToAddress("0x1234567890123456789012345678901234567890")
	tx := types.MustSignNewTx(sk, signer, &types.SetCodeTx{
		ChainID:   uint256.NewInt(uint64(evmNetworkID)),
		Nonce:     1,
		GasTipCap: uint256.NewInt(1),
		GasFeeCap: uint256.NewInt(2),
		Gas:       100000,
		To:        to,
		Value:     uint256.NewInt(0),
		AuthList:  []types.SetCodeAuthorization{auth},
	})
	raw, err := tx.MarshalBinary()
	require.NoError(err)
	_, sig, pubkey, err := action.ExtractTypeSigPubkey(tx)
	require.NoError(err)
	core, err := action.EthRawToContainer(chainID, hex.EncodeToString(raw))
	require.NoError(err)
	selp, err := (&action.Deserializer{}).SetEvmNetworkID(evmNetworkID).ActionToSealedEnvelope(&iotextypes.Action{
		Core:         core,
		SenderPubKey: pubkey.Bytes(),
		Signature:    sig,
		Encoding:     iotextypes.Encoding_TX_CONTAINER,
	})
	require.NoError(err)
	require.Equal(uint32(action.SetCodeTxType), selp.TxType())
	return selp
}

// TestSetCodeRejectValidator_Unit checks the validator rejects type-4 and
// passes everything else, including a folded TX_CONTAINER.
func TestSetCodeRejectValidator_Unit(t *testing.T) {
	require := require.New(t)
	v := NewSetCodeRejectValidator()
	setcode := newType4Container(t)
	require.Equal(action.ErrInvalidAct, errors.Cause(v.Validate(context.Background(), setcode)))

	legacy, err := action.SignedTransfer(identityset.Address(2).String(), identityset.PrivateKey(1), 1, big.NewInt(1), nil, 100000, big.NewInt(0))
	require.NoError(err)
	require.NoError(v.Validate(context.Background(), legacy))
}

// TestSetCodeRejectValidator_AdmissionOnly is the resync-safety property: as a
// private validator the reject fires on the Add path but NOT on the Validate
// path (which block-sync validation and the bundle pool reach), so an
// already-committed type-4 block is never rejected.
func TestSetCodeRejectValidator_AdmissionOnly(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()

	Ap, err := NewActPool(genesis.TestDefault(), sf, getActPoolCfg(), WithPrivateValidator(NewSetCodeRejectValidator()))
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })

	setcode := newType4Container(t)
	ctx := protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{BlockHeight: 1})

	// Add path (checkSelpWithoutState runs privateValidators): type-4 rejected.
	require.Equal(action.ErrInvalidAct, errors.Cause(ap.checkSelpWithoutState(ctx, setcode)))
	// Validate path (block-sync / bundle; privateValidators NOT run): type-4
	// passes, so a resyncing node does not reject a committed type-4 block.
	require.NoError(ap.Validate(ctx, setcode))

	// a non-type-4 is admitted normally on the Add path
	legacy, err := action.SignedTransfer(identityset.Address(2).String(), identityset.PrivateKey(1), 1, big.NewInt(1), nil, 100000, big.NewInt(0))
	require.NoError(err)
	require.NoError(ap.checkSelpWithoutState(ctx, legacy))
}

// TestCheckSelpWithoutState_ConcurrentNoRace guards a data race:
// adding the SetCode private validator can leave privateValidators with spare
// capacity, so appending the envelope validators onto it writes a shared
// backing array. Run with -race; it fails without the two-loop fix in
// checkSelpWithoutState.
func TestCheckSelpWithoutState_ConcurrentNoRace(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	Ap, err := NewActPool(genesis.TestDefault(), sf, getActPoolCfg())
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })
	// force spare capacity (len 1, cap 4) so append() would write in place
	ap.privateValidators = append(make([]action.SealedEnvelopeValidator, 0, 4), NewSetCodeRejectValidator())
	ap.AddActionEnvelopeValidators(NewSetCodeRejectValidator())

	legacy, err := action.SignedTransfer(identityset.Address(2).String(), identityset.PrivateKey(1), 1, big.NewInt(1), nil, 100000, big.NewInt(0))
	require.NoError(err)
	ctx := protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{BlockHeight: 1})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = ap.checkSelpWithoutState(ctx, legacy) }()
	}
	wg.Wait()
}
