// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"errors"
	"testing"
	"time"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type stakingErigonEmptyReader struct {
	erigonstate.StateReader
}

func (stakingErigonEmptyReader) ReadAccountData(libcommon.Address) (*accounts.Account, error) {
	return nil, nil
}

func (stakingErigonEmptyReader) ReadAccountIncarnation(libcommon.Address) (uint64, error) {
	return 0, nil
}

type stakingErigonPrimarySM struct {
	protocol.StateManager
	intra *erigonstate.IntraBlockState
}

func (e stakingErigonPrimarySM) Erigon() (*erigonstate.IntraBlockState, bool) {
	return e.intra, true
}

type stakingFailCodeReadSM struct {
	protocol.StateManager
	err error
}

func (f stakingFailCodeReadSM) State(s interface{}, opts ...protocol.StateOption) (uint64, error) {
	cfg := &protocol.StateConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	if cfg.Namespace == state.CodeKVNameSpace {
		return 0, f.err
	}
	return f.StateManager.State(s, opts...)
}

// TestTransferStakeConsignmentRejectsLockedPQAccount verifies Must-Fix 2:
// once account A locks to EIP-7851 (0xef0101 || impl), A's retired ECDSA key
// MUST NOT authorize TransferStake consignments post-Atlantic (on both StateDB
// and Erigon), while pre-Atlantic consignments remain valid and code-read DB
// errors fail closed.
func TestTransferStakeConsignmentRejectsLockedPQAccount(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := uint64(25_000_000)
	if g.YapBlockHeight+10 > fork {
		fork = g.YapBlockHeight + 10
	}
	g.AtlanticBlockHeight = fork

	ownerKey := identityset.PrivateKey(32)
	ownerAddr := identityset.Address(32)
	transfereeAddr := identityset.Address(1)
	lockedCode := append([]byte{0xef, 0x01, 0x01}, identityset.Address(27).Bytes()...)
	lockedCodeHash := hash.Hash256b(lockedCode)

	runCase := func(t *testing.T, height uint64, lockCode []byte, wrapSM func(protocol.StateManager) protocol.StateManager) (*action.Receipt, protocol.StateManager, error) {
		ctrl := gomock.NewController(t)
		sm, p, _, cand2 := initAll(t, ctrl)
		initBalance := int64(1000)
		r.NoError(setupAccount(sm, transfereeAddr, initBalance))
		stakeAmount := "100000000000000000000"
		gasLimit := uint64(10000)
		ctx, _ := initCreateStake(t, sm, ownerAddr, initBalance, testGasPrice, gasLimit, 1, height, time.Now(), gasLimit, p, cand2, stakeAmount, false)

		if len(lockCode) > 0 {
			acc, err := accountutil.LoadAccount(sm, ownerAddr)
			r.NoError(err)
			ch := hash.Hash256b(lockCode)
			acc.CodeHash = ch[:]
			r.NoError(accountutil.StoreAccount(sm, ownerAddr, acc))
			_, err = sm.PutState(protocol.SerializableBytes(lockCode), protocol.NamespaceOption(state.CodeKVNameSpace), protocol.KeyOption(ch[:]))
			r.NoError(err)
		}

		consign := newconsignment(r, 0, 1, ownerKey.HexString(), transfereeAddr.String(), "Ethereum", _reclaim, false)
		act, err := action.NewTransferStake(transfereeAddr.String(), 0, consign)
		r.NoError(err)
		intrinsic, err := act.IntrinsicGas()
		r.NoError(err)
		elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(gasLimit).SetGasPrice(testGasPrice).SetAction(act).Build()

		ctx = genesis.WithGenesisContext(ctx, g)
		ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{
			Caller:       transfereeAddr,
			GasPrice:     testGasPrice,
			IntrinsicGas: intrinsic,
			Nonce:        1,
		})
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    height,
			BlockTimeStamp: time.Now(),
			GasLimit:       gasLimit,
		})
		ctx = protocol.WithFeatureCtx(ctx)

		var execSM protocol.StateManager = sm
		if wrapSM != nil {
			execSM = wrapSM(sm)
		}
		rcpt, err := p.Handle(ctx, elp, execSM)
		return rcpt, sm, err
	}

	// 1. Pre-Atlantic (fork - 1): even with 0xef0101 code stored, pre-fork consignment succeeds.
	rcptPre, smPre, err := runCase(t, fork-1, lockedCode, nil)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcptPre.Status)
	bPre, err := newCandidateStateReader(smPre).NativeBucket(0)
	r.NoError(err)
	r.Equal(transfereeAddr.String(), bPre.Owner.String())

	// 2. Post-Atlantic (fork) on StateDB: locked 0xef0101 signer consignment MUST be rejected!
	rcptPost, smPost, err := runCase(t, fork, lockedCode, nil)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrUnauthorizedOperator), rcptPost.Status)
	bPost, err := newCandidateStateReader(smPost).NativeBucket(0)
	r.NoError(err)
	r.Equal(ownerAddr.String(), bPost.Owner.String(), "bucket ownership must remain with locked account A")

	// 3. Post-Atlantic (fork) on unlocked EOA: consignment still succeeds.
	rcptUnlocked, _, err := runCase(t, fork, nil, nil)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcptUnlocked.Status)

	// 4. Post-Atlantic (fork) with Erigon primary: reads code from IntraBlockState and rejects!
	rcptErigon, smErigon, err := runCase(t, fork, lockedCode, func(sm protocol.StateManager) protocol.StateManager {
		_, delErr := sm.DelState(protocol.NamespaceOption(state.CodeKVNameSpace), protocol.KeyOption(lockedCodeHash[:]))
		r.NoError(delErr)
		intra := erigonstate.New(stakingErigonEmptyReader{})
		intra.CreateAccount(libcommon.BytesToAddress(ownerAddr.Bytes()), true)
		intra.SetCode(libcommon.BytesToAddress(ownerAddr.Bytes()), lockedCode)
		return stakingErigonPrimarySM{StateManager: sm, intra: intra}
	})
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrUnauthorizedOperator), rcptErigon.Status)
	bErigon, err := newCandidateStateReader(smErigon).NativeBucket(0)
	r.NoError(err)
	r.Equal(ownerAddr.String(), bErigon.Owner.String())

	// 5. Post-Atlantic (fork) with DB code-read failure: fails closed by propagating error!
	dbErr := errors.New("simulated code DB failure")
	rcptErr, _, err := runCase(t, fork, lockedCode, func(sm protocol.StateManager) protocol.StateManager {
		return stakingFailCodeReadSM{StateManager: sm, err: dbErr}
	})
	r.ErrorIs(err, dbErr)
	r.Nil(rcptErr)
}
