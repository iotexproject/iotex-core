// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/mohae/deepcopy"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/actpool/actioniterator"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	. "github.com/iotexproject/iotex-core/v2/pkg/util/assertions"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_sealed_envelope_validator"
)

const (
	_maxNumActsPerPool   = 8192
	_maxGasLimitPerPool  = 81920000
	_maxNumActsPerAcct   = 256
	_maxNumBlobTxPerAcct = 3
)

var (
	_addr1   = identityset.Address(28).String()
	_priKey1 = identityset.PrivateKey(28)
	_addr2   = identityset.Address(29).String()
	_priKey2 = identityset.PrivateKey(29)
	_addr3   = identityset.Address(30).String()
	_priKey3 = identityset.PrivateKey(30)
	_addr4   = identityset.Address(31).String()
	_priKey4 = identityset.PrivateKey(31)
	_addr5   = identityset.Address(32).String()
	_priKey5 = identityset.PrivateKey(32)
	_addr6   = identityset.Address(33).String()
	_priKey6 = identityset.PrivateKey(33)
)

func TestActPool_NewActPool(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)
	g := genesis.TestDefault()

	//error caused by nil blockchain
	_, err := NewActPool(genesis.TestDefault(), nil, DefaultConfig, nil)
	require.Error(err)

	// all good
	require.Panics(func() { blockchain.NewBlockchain(blockchain.DefaultConfig, g, nil, nil, nil) }, "option is nil")
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	act, err := NewActPool(g, sf, DefaultConfig)
	require.NoError(err)
	require.NotNil(act)

	// panic caused by option is nil
	require.Panics(func() { NewActPool(g, sf, DefaultConfig, nil) }, "option is nil")

	// error caused by option
	opt2 := func(pool *actPool) error {
		return errors.New("test error")
	}
	_, err = NewActPool(g, sf, DefaultConfig, opt2)
	require.Error(err)

	// test AddAction nil
	require.NotPanics(func() { act.AddActionEnvelopeValidators(nil) }, "option is nil")
}

func TestValidate(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)

	g := genesis.TestDefault()
	g.InitBalanceMap[_addr1] = "100"
	re := protocol.NewRegistry()
	acc := account.NewProtocol(rewarding.DepositGas)
	require.NoError(acc.Register(re))
	ctx := genesis.WithGenesisContext(
		protocol.WithRegistry(context.Background(), re),
		g,
	)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	sev := mock_sealed_envelope_validator.NewMockSealedEnvelopeValidator(ctrl)
	mockError := errors.New("mock error")
	sev.EXPECT().Validate(gomock.Any(), gomock.Any()).Return(mockError).Times(1)
	apConfig := getActPoolCfg()
	Ap, err := NewActPool(g, sf, apConfig)
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	ap.AddActionEnvelopeValidators(sev)
	ctx = ap.context(ctx)
	// Case 0: Blacklist
	tsfFromBL, err := action.SignedTransfer(_addr6, _priKey6, 1, big.NewInt(1), nil, 0, big.NewInt(0))
	require.NoError(err)
	require.Equal(action.ErrAddress, errors.Cause(ap.Validate(ctx, tsfFromBL)))
	// Case I: failed by sealed envelope validator
	tsf, err := action.SignedTransfer(_addr1, _priKey1, 1, big.NewInt(1), nil, 0, big.NewInt(0))
	require.NoError(err)
	require.Equal(mockError, errors.Cause(ap.Validate(ctx, tsf)))
}

func TestActPool_AddActs(t *testing.T) {
	ctrl := gomock.NewController(t)

	require := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := account.(*state.Account)
		require.True(ok)
		cfg := &protocol.StateConfig{}
		for _, opt := range opts {
			opt(cfg)
		}
		if bytes.Equal(cfg.Key, identityset.Address(28).Bytes()) {
			require.NoError(acct.AddBalance(big.NewInt(100)))
		} else if bytes.Equal(cfg.Key, identityset.Address(1).Bytes()) {
			require.NoError(acct.AddBalance(unit.ConvertIotxToRau(100)))
		} else {
			require.NoError(acct.AddBalance(big.NewInt(10)))
		}
		return 0, nil
	}).AnyTimes()
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	// Create actpool
	apConfig := getActPoolCfg()
	Ap, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))
	// Test actpool status after adding a sequence of Tsfs/votes: need to check confirmed nonce, pending nonce, and pending balance
	tsf1, err := action.SignedTransfer(_addr1, _priKey1, uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf2, err := action.SignedTransfer(_addr1, _priKey1, uint64(2), big.NewInt(20), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf3, err := action.SignedTransfer(_addr1, _priKey1, uint64(3), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf4, err := action.SignedTransfer(_addr1, _priKey1, uint64(4), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf5, err := action.SignedTransfer(_addr1, _priKey1, uint64(5), big.NewInt(50), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf6, err := action.SignedTransfer(_addr2, _priKey2, uint64(1), big.NewInt(5), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf7, err := action.SignedTransfer(_addr2, _priKey2, uint64(3), big.NewInt(1), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf8, err := action.SignedTransfer(_addr2, _priKey2, uint64(4), big.NewInt(5), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)

	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	require.NoError(ap.Add(ctx, tsf1))
	require.NoError(ap.Add(ctx, tsf2))
	require.NoError(ap.Add(ctx, tsf3))
	require.NoError(ap.Add(ctx, tsf4))
	require.Equal(action.ErrInsufficientFunds, errors.Cause(ap.Add(ctx, tsf5)))
	require.NoError(ap.Add(ctx, tsf6))
	require.NoError(ap.Add(ctx, tsf7))
	require.NoError(ap.Add(ctx, tsf8))

	pBalance1, _ := getPendingBalance(ap, _addr1)
	require.Equal(uint64(10), pBalance1.Uint64())
	pNonce1, _ := ap.GetPendingNonce(_addr1)
	require.Equal(uint64(5), pNonce1)

	pBalance2, _ := getPendingBalance(ap, _addr2)
	require.Equal(uint64(5), pBalance2.Uint64())
	pNonce2, _ := ap.GetPendingNonce(_addr2)
	require.Equal(uint64(2), pNonce2)

	tsf9, err := action.SignedTransfer(_addr2, _priKey2, uint64(2), big.NewInt(3), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	require.NoError(ap.Add(ctx, tsf9))
	pBalance2, _ = getPendingBalance(ap, _addr2)
	require.Equal(uint64(1), pBalance2.Uint64())
	pNonce2, _ = ap.GetPendingNonce(_addr2)
	require.Equal(uint64(4), pNonce2)
	// Error Case Handling
	// case 0: invalid transfer address
	for _, addr := range []string{"", "wrongaddress", "io18743s33zmsvmvyynfxu5sy2f80e2g5mzk3y5uf"} {
		tsf, err := action.SignedTransfer(addr, _priKey1, uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		require.ErrorIs(ap.Add(ctx, tsf), address.ErrInvalidAddr)
	}
	// Case I: Action source address is blacklisted
	bannedTsf, err := action.SignedTransfer(_addr6, _priKey6, uint64(1), big.NewInt(0), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	err = ap.Add(ctx, bannedTsf)
	require.Contains(err.Error(), "action source address is blacklisted")
	// Case II: Action already exists in pool
	require.Error(ap.Add(ctx, tsf1))
	require.Error(ap.Add(ctx, tsf4))
	// Case III: Pool space/gas space is full
	Ap2, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap2, ok := Ap2.(*actPool)
	require.True(ok)
	for i := uint64(0); i < ap2.cfg.MaxNumActsPerPool; i++ {
		nTsf, err := action.SignedTransfer(_addr2, _priKey2, i, big.NewInt(50), nil, uint64(0), big.NewInt(0))
		require.NoError(err)
		nTsfHash, err := nTsf.Hash()
		require.NoError(err)
		ap2.allActions.Set(nTsfHash, nTsf)
	}
	require.Equal(uint64(ap2.allActions.Count()), apConfig.MaxNumActsPerPool)
	// The pool is at capacity and the counted entries are in no queue, so the
	// only evictable action is the new one: it is rejected and nothing else is
	// touched.
	require.ErrorIs(ap2.Add(ctx, tsf1), action.ErrTxPoolOverflow)
	require.Equal(uint64(ap2.allActions.Count()), apConfig.MaxNumActsPerPool)
	require.ErrorIs(ap2.Add(ctx, tsf4), action.ErrTxPoolOverflow)
	require.Equal(uint64(ap2.allActions.Count()), apConfig.MaxNumActsPerPool)

	Ap3, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap3, ok := Ap3.(*actPool)
	require.True(ok)
	for i := uint64(1); i < apConfig.MaxGasLimitPerPool/10000; i++ {
		nTsf, err := action.SignedTransfer(_addr2, _priKey2, i, big.NewInt(50), nil, uint64(10000), big.NewInt(0))
		require.NoError(err)
		nTsfHash, err := nTsf.Hash()
		require.NoError(err)
		intrinsicGas, err := nTsf.IntrinsicGas()
		require.NoError(err)
		ap3.trackAction(nTsfHash, nTsf, intrinsicGas)
	}
	tsf10, err := action.SignedTransfer(_addr2, _priKey2, uint64(apConfig.MaxGasLimitPerPool/10000), big.NewInt(50), []byte{1, 2, 3}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	require.Equal(uint64(ap2.allActions.Count()), apConfig.MaxNumActsPerPool)
	require.Error(action.ErrNonceTooHigh, ap3.Add(ctx, tsf10))
	require.Equal(uint64(ap2.allActions.Count()), apConfig.MaxNumActsPerPool)

	// Case IV: Nonce already exists
	replaceTsf, err := action.SignedTransfer(_addr2, _priKey1, uint64(1), big.NewInt(1), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	err = ap.Add(ctx, replaceTsf)
	require.Equal(action.ErrReplaceUnderpriced, errors.Cause(err))
	replaceTransfer := action.NewTransfer(big.NewInt(1), _addr2, []byte{})
	elp := (&action.EnvelopeBuilder{}).SetNonce(4).SetAction(replaceTransfer).SetGasLimit(100000).Build()
	selp, err := action.Sign(elp, _priKey1)

	require.NoError(err)

	err = ap.Add(ctx, selp)
	require.Equal(action.ErrReplaceUnderpriced, errors.Cause(err))
	// Case V: Nonce is too large
	outOfBoundsTsf, err := action.SignedTransfer(_addr1, _priKey1, ap.cfg.MaxNumActsPerAcct+1, big.NewInt(1), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	err = ap.Add(ctx, outOfBoundsTsf)
	require.Equal(action.ErrNonceTooHigh, errors.Cause(err))
	// Case VI: Insufficient balance
	overBalTsf, err := action.SignedTransfer(_addr2, _priKey2, uint64(4), big.NewInt(20), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	err = ap.Add(ctx, overBalTsf)
	require.Equal(action.ErrInsufficientFunds, errors.Cause(err))
	// Case VII: insufficient gas
	tmpData := [1234]byte{}
	creationExecution := action.NewExecution(action.EmptyAddress, big.NewInt(int64(0)), tmpData[:])
	bd := &action.EnvelopeBuilder{}
	elp = bd.SetNonce(5).SetGasPrice(big.NewInt(10)).SetGasLimit(10).
		SetAction(creationExecution).Build()
	selp, err = action.Sign(elp, _priKey1)
	require.NoError(err)

	err = ap.Add(ctx, selp)
	require.Equal(action.ErrIntrinsicGas, errors.Cause(err))

	// test reject system action
	elp = bd.SetAction(&action.GrantReward{}).Build()
	err = ap.Add(ctx, action.FakeSeal(elp, _priKey1.PublicKey()))
	require.Equal(action.ErrInvalidAct, errors.Cause(err))
	elp = bd.SetAction(&action.PutPollResult{}).Build()
	err = ap.Add(ctx, action.FakeSeal(elp, _priKey1.PublicKey()))
	require.Equal(action.ErrInvalidAct, errors.Cause(err))

	t.Run("blobTx", func(t *testing.T) {
		blob := kzg4844.Blob{}
		commitment := MustNoErrorV(kzg4844.BlobToCommitment(&blob))
		testBlobTxWithNonce := func(n uint64, tip, fee, blobFee int64) *action.SealedEnvelope {
			tx := types.MustSignNewTx(identityset.PrivateKey(1).EcdsaPrivateKey().(*ecdsa.PrivateKey),
				types.NewCancunSigner(big.NewInt(int64(4689))), &types.BlobTx{
					Nonce:      n,
					GasTipCap:  uint256.MustFromBig(big.NewInt(tip)),
					GasFeeCap:  uint256.MustFromBig(big.NewInt(fee)),
					Gas:        100000,
					To:         common.BytesToAddress(identityset.Address(1).Bytes()),
					Value:      uint256.MustFromBig(big.NewInt(1)),
					BlobFeeCap: uint256.MustFromBig(big.NewInt(blobFee)),
					BlobHashes: []common.Hash{kzg4844.CalcBlobHashV1(sha256.New(), &commitment)},
					Sidecar: &types.BlobTxSidecar{
						Blobs:       []kzg4844.Blob{blob},
						Commitments: []kzg4844.Commitment{commitment},
						Proofs:      []kzg4844.Proof{MustNoErrorV(kzg4844.ComputeBlobProof(&blob, commitment))},
					},
				})
			_, sig, pubkey, err := action.ExtractTypeSigPubkey(tx)
			require.NoError(err)
			req := &iotextypes.Action{
				Core:         MustNoErrorV(action.EthRawToContainer(1, hex.EncodeToString(MustNoErrorV(tx.MarshalBinary())))),
				SenderPubKey: pubkey.Bytes(),
				Signature:    sig,
				Encoding:     iotextypes.Encoding_TX_CONTAINER,
			}
			return MustNoErrorV((&action.Deserializer{}).SetEvmNetworkID(4689).ActionToSealedEnvelope(req))
		}
		// reject non-continuous nonce
		g := deepcopy.Copy(genesis.TestDefault()).(genesis.Genesis)
		g.VanuatuBlockHeight = 0
		ap, err := NewActPool(g, sf, apConfig)
		require.NoError(err)
		require.NoError(ap.Start(ctx))
		defer ap.Stop(ctx)
		ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))
		require.ErrorIs(ap.Add(ctx, testBlobTxWithNonce(2, 10, 2000000000000, 10)), action.ErrNonceTooHigh)
		// accept continuous nonce
		require.NoError(ap.Add(ctx, testBlobTxWithNonce(1, 10, 2000000000000, 10)))
		// 2x price bump to replace
		require.ErrorIs(ap.Add(ctx, testBlobTxWithNonce(1, 10, 4000000000000, 20)), action.ErrReplaceUnderpriced)
		require.ErrorIs(ap.Add(ctx, testBlobTxWithNonce(1, 20, 2000000000000, 20)), action.ErrReplaceUnderpriced)
		require.ErrorIs(ap.Add(ctx, testBlobTxWithNonce(1, 20, 4000000000000, 10)), action.ErrReplaceUnderpriced)
		require.NoError(ap.Add(ctx, testBlobTxWithNonce(1, 20, 4000000000000, 20)))
		// max blob tx per account
		require.NoError(ap.Add(ctx, testBlobTxWithNonce(2, 10, 2000000000000, 10)))
		require.NoError(ap.Add(ctx, testBlobTxWithNonce(3, 10, 2000000000000, 10)))
		require.ErrorIs(ap.Add(ctx, testBlobTxWithNonce(4, 10, 2000000000000, 10)), action.ErrNonceTooHigh)
		validator := ap.(*actPool).privateValidators[0].(*blobValidator)
		sender := identityset.Address(1).String()
		require.Len(validator.blobNoncesPerAcc[sender], 3)
		require.ErrorIs(ap.Add(ctx, testBlobTxWithNonce(2, 10, 4000000000000, 20)), action.ErrReplaceUnderpriced)
		require.Len(validator.blobNoncesPerAcc[sender], 3)
		replacement := testBlobTxWithNonce(2, 20, 4000000000000, 20)
		require.NoError(ap.Add(ctx, replacement))
		require.EqualValues(3, ap.GetSize())
		require.Len(validator.blobNoncesPerAcc[sender], 3)
		h, err := replacement.Hash()
		require.NoError(err)
		got, err := ap.GetActionByHash(h)
		require.NoError(err)
		require.Equal(replacement, got)
		require.ErrorIs(ap.Add(ctx, testBlobTxWithNonce(4, 10, 2000000000000, 10)), action.ErrNonceTooHigh)
		ap.DeleteAction(identityset.Address(1))
		require.Empty(validator.blobNoncesPerAcc)
		require.Zero(ap.GetSize())
		require.NoError(ap.Add(ctx, testBlobTxWithNonce(1, 10, 2000000000000, 10)))
		require.Len(validator.blobNoncesPerAcc[sender], 1)
	})
}

func TestActPool_ConcurrentBlobLimit(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(acct interface{}, opts ...protocol.StateOption) (uint64, error) {
		a := acct.(*state.Account)
		r.NoError(a.AddBalance(big.NewInt(maxBalance)))
		r.NoError(a.SetPendingNonce(1))
		return 0, nil
	}).AnyTimes()
	pool, err := NewActPool(genesis.TestDefault(), sf, getActPoolCfg())
	r.NoError(err)
	ap := pool.(*actPool)
	ctx := context.Background()
	defer func() { r.NoError(ap.Stop(ctx)) }()

	const submissions = 2 * _maxNumBlobTxPerAcct
	acts := make([]*action.SealedEnvelope, submissions)
	for i := range acts {
		nonce := uint64(i + 1)
		// Seed continuous nonces so each concurrent blob replacement is eligible
		// regardless of the order in which the worker receives submissions.
		seed, err := action.SignedTransfer(_addr2, _priKey1, nonce, big.NewInt(1), nil, 100000, big.NewInt(1))
		r.NoError(err)
		r.NoError(ap.Add(ctx, seed))
		elp := (&action.EnvelopeBuilder{}).SetTxType(action.BlobTxType).
			SetNonce(nonce).SetGasLimit(100000).SetDynamicGas(big.NewInt(2), big.NewInt(2)).
			SetBlobTxData(uint256.NewInt(1), []common.Hash{{1}}, nil).
			SetAction(action.NewTransfer(big.NewInt(1), _addr2, nil)).Build()
		acts[i], err = action.Sign(elp, _priKey1)
		r.NoError(err)
	}

	// Hold all submissions after caller-side validation and before enqueue.
	var validated sync.WaitGroup
	validated.Add(submissions)
	release := make(chan struct{})
	validator := mock_sealed_envelope_validator.NewMockSealedEnvelopeValidator(ctrl)
	validator.EXPECT().Validate(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, *action.SealedEnvelope) error {
		validated.Done()
		<-release
		return nil
	}).Times(submissions)
	ap.AddActionEnvelopeValidators(validator)
	results := make(chan error, submissions)
	for _, act := range acts {
		go func(act *action.SealedEnvelope) { results <- ap.Add(ctx, act) }(act)
	}
	validated.Wait()
	close(release)
	accepted := 0
	for range acts {
		if err := <-results; err == nil {
			accepted++
		} else {
			r.ErrorIs(err, action.ErrNonceTooHigh)
			r.Contains(err.Error(), "too many blob txs in the queue")
		}
	}
	r.Equal(_maxNumBlobTxPerAcct, accepted)
	blobs := 0
	for _, act := range ap.GetUnconfirmedActs(_addr1) {
		if len(act.BlobHashes()) > 0 {
			blobs++
		}
	}
	r.Equal(_maxNumBlobTxPerAcct, blobs)
	ap.blobValidator.mutex.RLock()
	defer ap.blobValidator.mutex.RUnlock()
	r.Len(ap.blobValidator.blobNoncesPerAcc[_addr1], _maxNumBlobTxPerAcct)
}

func TestActPool_PickActs(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	createActPool := func(cfg Config) (*actPool, []*action.SealedEnvelope, []*action.SealedEnvelope, []*action.SealedEnvelope) {
		// Create actpool
		Ap, err := NewActPool(genesis.TestDefault(), sf, cfg)
		require.NoError(err)
		ap, ok := Ap.(*actPool)
		require.True(ok)
		ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))

		tsf1, err := action.SignedTransfer(_addr1, _priKey1, uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		tsf2, err := action.SignedTransfer(_addr1, _priKey1, uint64(2), big.NewInt(20), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		tsf3, err := action.SignedTransfer(_addr1, _priKey1, uint64(3), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		tsf4, err := action.SignedTransfer(_addr1, _priKey1, uint64(4), big.NewInt(40), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		tsf5, err := action.SignedTransfer(_addr1, _priKey1, uint64(5), big.NewInt(50), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		tsf6, err := action.SignedTransfer(_addr1, _priKey1, uint64(7), big.NewInt(50), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		tsf7, err := action.SignedTransfer(_addr2, _priKey2, uint64(1), big.NewInt(50), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		tsf8, err := action.SignedTransfer(_addr2, _priKey2, uint64(3), big.NewInt(5), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		tsf9, err := action.SignedTransfer(_addr2, _priKey2, uint64(4), big.NewInt(1), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		tsf10, err := action.SignedTransfer(_addr2, _priKey2, uint64(5), big.NewInt(5), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)

		sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
			acct, ok := account.(*state.Account)
			require.True(ok)
			cfg := &protocol.StateConfig{}
			for _, opt := range opts {
				opt(cfg)
			}
			if bytes.Equal(cfg.Key, identityset.Address(28).Bytes()) {
				require.NoError(acct.AddBalance(big.NewInt(100)))
			} else {
				require.NoError(acct.AddBalance(big.NewInt(10)))
			}
			return 0, nil
		}).AnyTimes()
		sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
		require.NoError(ap.Add(ctx, tsf1))
		require.NoError(ap.Add(ctx, tsf2))
		require.NoError(ap.Add(ctx, tsf3))
		require.NoError(ap.Add(ctx, tsf4))
		require.Equal(action.ErrInsufficientFunds, errors.Cause(ap.Add(ctx, tsf5)))
		require.Error(ap.Add(ctx, tsf6))

		require.Error(ap.Add(ctx, tsf7))
		require.NoError(ap.Add(ctx, tsf8))
		require.NoError(ap.Add(ctx, tsf9))
		require.NoError(ap.Add(ctx, tsf10))

		return ap, []*action.SealedEnvelope{tsf1, tsf2, tsf3, tsf4}, []*action.SealedEnvelope{}, []*action.SealedEnvelope{}
	}

	t.Run("no-expiry", func(t *testing.T) {
		apConfig := getActPoolCfg()
		ap, transfers, _, executions := createActPool(apConfig)
		pickedActs := ap.PendingActionMap()
		require.Equal(len(transfers)+len(executions), lenPendingActionMap(pickedActs))
		time.Sleep(2 * time.Second)
		pickedActs = ap.PendingActionMap()
		require.Equal(len(transfers)+len(executions), lenPendingActionMap(pickedActs))
	})
}

func TestActPool_removeConfirmedActs(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	// Create actpool
	apConfig := getActPoolCfg()
	Ap, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))

	tsf1, err := action.SignedTransfer(_addr1, _priKey1, uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf2, err := action.SignedTransfer(_addr1, _priKey1, uint64(2), big.NewInt(20), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf3, err := action.SignedTransfer(_addr1, _priKey1, uint64(3), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf4, err := action.SignedTransfer(_addr1, _priKey1, uint64(4), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)

	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := account.(*state.Account)
		require.True(ok)
		require.NoError(acct.AddBalance(big.NewInt(100000000000000000)))

		return 0, nil
	}).Times(5)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	require.NoError(ap.Add(ctx, tsf1))
	require.NoError(ap.Add(ctx, tsf2))
	require.NoError(ap.Add(ctx, tsf3))
	require.NoError(ap.Add(ctx, tsf4))

	require.Equal(4, ap.allActions.Count())
	addr, err := address.FromString(_addr1)
	require.NoError(err)
	require.NotNil(ap.worker[ap.allocatedWorker(addr)].accountActs.Account(addr.String()))
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := account.(*state.Account)
		require.True(ok)
		for i := uint64(1); i <= 4; i++ {
			require.NoError(acct.SetPendingNonce(i + 1))
		}
		require.NoError(acct.AddBalance(big.NewInt(100000000000000000)))

		return 0, nil
	}).Times(1)
	ap.Reset()
	require.Equal(0, ap.allActions.Count())
	require.True(ap.worker[ap.allocatedWorker(addr)].accountActs.Account(addr.String()).Empty())
}

func TestActPool_Reset(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)

	balances := []*big.Int{
		big.NewInt(100),
		big.NewInt(200),
		big.NewInt(300),
		big.NewInt(10),
		big.NewInt(20),
	}
	nonces := []uint64{0, 0, 0, 0, 0}
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := account.(*state.Account)
		require.True(ok)
		cfg := &protocol.StateConfig{}
		for _, opt := range opts {
			opt(cfg)
		}
		switch {
		case bytes.Equal(cfg.Key, identityset.Address(28).Bytes()):
			require.NoError(acct.AddBalance(new(big.Int).Set(balances[0])))
			for i := uint64(1); i <= nonces[0]; i++ {
				require.NoError(acct.SetPendingNonce(i + 1))
			}
		case bytes.Equal(cfg.Key, identityset.Address(29).Bytes()):
			require.NoError(acct.AddBalance(new(big.Int).Set(balances[1])))
			for i := uint64(1); i <= nonces[1]; i++ {
				require.NoError(acct.SetPendingNonce(i + 1))
			}
		case bytes.Equal(cfg.Key, identityset.Address(30).Bytes()):
			require.NoError(acct.AddBalance(new(big.Int).Set(balances[2])))
			for i := uint64(1); i <= nonces[2]; i++ {
				require.NoError(acct.SetPendingNonce(i + 1))
			}
		case bytes.Equal(cfg.Key, identityset.Address(31).Bytes()):
			require.NoError(acct.AddBalance(new(big.Int).Set(balances[3])))
			for i := uint64(1); i <= nonces[3]; i++ {
				require.NoError(acct.SetPendingNonce(i + 1))
			}
		case bytes.Equal(cfg.Key, identityset.Address(32).Bytes()):
			require.NoError(acct.AddBalance(new(big.Int).Set(balances[4])))
			for i := uint64(1); i <= nonces[4]; i++ {
				require.NoError(acct.SetPendingNonce(i + 1))
			}
		}
		return 0, nil
	}).AnyTimes()
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()

	apConfig := getActPoolCfg()
	Ap1, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap1, ok := Ap1.(*actPool)
	require.True(ok)
	ap1.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))
	Ap2, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap2, ok := Ap2.(*actPool)
	require.True(ok)
	ap2.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))

	// Tsfs to be added to ap1
	tsf1, err := action.SignedTransfer(_addr2, _priKey1, uint64(1), big.NewInt(50), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf2, err := action.SignedTransfer(_addr3, _priKey1, uint64(2), big.NewInt(30), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf3, err := action.SignedTransfer(_addr2, _priKey1, uint64(3), big.NewInt(60), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf4, err := action.SignedTransfer(_addr1, _priKey2, uint64(1), big.NewInt(100), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf5, err := action.SignedTransfer(_addr3, _priKey2, uint64(2), big.NewInt(50), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf6, err := action.SignedTransfer(_addr1, _priKey2, uint64(3), big.NewInt(60), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf7, err := action.SignedTransfer(_addr1, _priKey3, uint64(1), big.NewInt(100), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf8, err := action.SignedTransfer(_addr2, _priKey3, uint64(2), big.NewInt(100), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf9, err := action.SignedTransfer(_addr1, _priKey3, uint64(4), big.NewInt(100), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)

	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	require.NoError(ap1.Add(ctx, tsf1))
	require.NoError(ap1.Add(ctx, tsf2))
	err = ap1.Add(ctx, tsf3)
	require.Equal(action.ErrInsufficientFunds, errors.Cause(err))
	require.NoError(ap1.Add(ctx, tsf4))
	require.NoError(ap1.Add(ctx, tsf5))
	err = ap1.Add(ctx, tsf6)
	require.Equal(action.ErrInsufficientFunds, errors.Cause(err))
	require.NoError(ap1.Add(ctx, tsf7))
	require.NoError(ap1.Add(ctx, tsf8))
	require.NoError(ap1.Add(ctx, tsf9))
	// Tsfs to be added to ap2 only
	tsf10, err := action.SignedTransfer(_addr2, _priKey1, uint64(3), big.NewInt(20), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf11, err := action.SignedTransfer(_addr3, _priKey1, uint64(4), big.NewInt(10), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf12, err := action.SignedTransfer(_addr3, _priKey2, uint64(2), big.NewInt(70), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf13, err := action.SignedTransfer(_addr1, _priKey3, uint64(1), big.NewInt(200), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf14, err := action.SignedTransfer(_addr2, _priKey3, uint64(2), big.NewInt(50), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)

	require.NoError(ap2.Add(ctx, tsf1))
	require.NoError(ap2.Add(ctx, tsf2))
	require.NoError(ap2.Add(ctx, tsf10))
	err = ap2.Add(ctx, tsf11)
	require.Equal(action.ErrInsufficientFunds, errors.Cause(err))
	require.NoError(ap2.Add(ctx, tsf4))
	require.NoError(ap2.Add(ctx, tsf12))
	require.NoError(ap2.Add(ctx, tsf13))
	require.NoError(ap2.Add(ctx, tsf14))
	err = ap2.Add(ctx, tsf9)
	require.Equal(action.ErrInsufficientFunds, errors.Cause(err))
	// Check confirmed nonce, pending nonce, and pending balance after adding Tsfs above for each account
	// ap1
	// Addr1
	ap1PNonce1, _ := ap1.GetPendingNonce(_addr1)
	require.Equal(uint64(3), ap1PNonce1)
	ap1PBalance1, _ := getPendingBalance(ap1, _addr1)
	require.Equal(big.NewInt(20).Uint64(), ap1PBalance1.Uint64())
	// Addr2
	ap1PNonce2, _ := ap1.GetPendingNonce(_addr2)
	require.Equal(uint64(3), ap1PNonce2)
	ap1PBalance2, _ := getPendingBalance(ap1, _addr2)
	require.Equal(big.NewInt(50).Uint64(), ap1PBalance2.Uint64())
	// Addr3
	ap1PNonce3, _ := ap1.GetPendingNonce(_addr3)
	require.Equal(uint64(3), ap1PNonce3)
	ap1PBalance3, _ := getPendingBalance(ap1, _addr3)
	require.Equal(big.NewInt(100).Uint64(), ap1PBalance3.Uint64())
	// ap2
	// Addr1
	ap2PNonce1, _ := ap2.GetPendingNonce(_addr1)
	require.Equal(uint64(4), ap2PNonce1)
	ap2PBalance1, _ := getPendingBalance(ap2, _addr1)
	require.Equal(big.NewInt(0).Uint64(), ap2PBalance1.Uint64())
	// Addr2
	ap2PNonce2, _ := ap2.GetPendingNonce(_addr2)
	require.Equal(uint64(3), ap2PNonce2)
	ap2PBalance2, _ := getPendingBalance(ap2, _addr2)
	require.Equal(big.NewInt(30).Uint64(), ap2PBalance2.Uint64())
	// Addr3
	ap2PNonce3, _ := ap2.GetPendingNonce(_addr3)
	require.Equal(uint64(3), ap2PNonce3)
	ap2PBalance3, _ := getPendingBalance(ap2, _addr3)
	require.Equal(big.NewInt(50).Uint64(), ap2PBalance3.Uint64())
	// Let ap1 be BP's actpool
	balances[0] = big.NewInt(220)
	nonces[0] = 2
	balances[1] = big.NewInt(200)
	nonces[1] = 2
	balances[2] = big.NewInt(180)
	nonces[2] = 2
	//Reset
	ap1.Reset()
	ap2.Reset()
	// Check confirmed nonce, pending nonce, and pending balance after resetting actpool for each account
	// ap1
	// Addr1
	ap1PNonce1, _ = ap1.GetPendingNonce(_addr1)
	require.Equal(uint64(3), ap1PNonce1)
	ap1PBalance1, _ = getPendingBalance(ap1, _addr1)
	require.Equal(big.NewInt(220).Uint64(), ap1PBalance1.Uint64())
	// Addr2
	ap1PNonce2, _ = ap1.GetPendingNonce(_addr2)
	require.Equal(uint64(3), ap1PNonce2)
	ap1PBalance2, _ = getPendingBalance(ap1, _addr2)
	require.Equal(big.NewInt(200).Uint64(), ap1PBalance2.Uint64())
	// Addr3
	ap1PNonce3, _ = ap1.GetPendingNonce(_addr3)
	require.Equal(uint64(3), ap1PNonce3)
	ap1PBalance3, _ = getPendingBalance(ap1, _addr3)
	require.Equal(big.NewInt(180).Uint64(), ap1PBalance3.Uint64())
	// ap2
	// Addr1
	ap2PNonce1, _ = ap2.GetPendingNonce(_addr1)
	require.Equal(uint64(4), ap2PNonce1)
	ap2PBalance1, _ = getPendingBalance(ap2, _addr1)
	require.Equal(big.NewInt(200).Uint64(), ap2PBalance1.Uint64())
	// Addr2
	ap2PNonce2, _ = ap2.GetPendingNonce(_addr2)
	require.Equal(uint64(3), ap2PNonce2)
	ap2PBalance2, _ = getPendingBalance(ap2, _addr2)
	require.Equal(big.NewInt(200).Uint64(), ap2PBalance2.Uint64())
	// Addr3
	ap2PNonce3, _ = ap2.GetPendingNonce(_addr3)
	require.Equal(uint64(3), ap2PNonce3)
	ap2PBalance3, _ = getPendingBalance(ap2, _addr3)
	require.Equal(big.NewInt(180).Uint64(), ap2PBalance3.Uint64())
	// Add more Tsfs after resetting
	// Tsfs To be added to ap1 only
	tsf15, err := action.SignedTransfer(_addr2, _priKey3, uint64(3), big.NewInt(80), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	// Tsfs To be added to ap2 only
	tsf16, err := action.SignedTransfer(_addr2, _priKey1, uint64(4), big.NewInt(150), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf17, err := action.SignedTransfer(_addr1, _priKey2, uint64(3), big.NewInt(90), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf18, err := action.SignedTransfer(_addr3, _priKey2, uint64(4), big.NewInt(100), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf19, err := action.SignedTransfer(_addr1, _priKey2, uint64(5), big.NewInt(50), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf20, err := action.SignedTransfer(_addr2, _priKey3, uint64(3), big.NewInt(200), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)

	require.NoError(ap1.Add(ctx, tsf15))
	require.NoError(ap2.Add(ctx, tsf16))
	require.NoError(ap2.Add(ctx, tsf17))
	require.NoError(ap2.Add(ctx, tsf18))
	err = ap2.Add(ctx, tsf19)
	require.Equal(action.ErrInsufficientFunds, errors.Cause(err))
	err = ap2.Add(ctx, tsf20)
	require.Equal(action.ErrInsufficientFunds, errors.Cause(err))
	// Check confirmed nonce, pending nonce, and pending balance after adding Tsfs above for each account
	// ap1
	// Addr1
	ap1PNonce1, _ = ap1.GetPendingNonce(_addr1)
	require.Equal(uint64(3), ap1PNonce1)
	ap1PBalance1, _ = getPendingBalance(ap1, _addr1)
	require.Equal(big.NewInt(220).Uint64(), ap1PBalance1.Uint64())
	// Addr2
	ap1PNonce2, _ = ap1.GetPendingNonce(_addr2)
	require.Equal(uint64(3), ap1PNonce2)
	ap1PBalance2, _ = getPendingBalance(ap1, _addr2)
	require.Equal(big.NewInt(200).Uint64(), ap1PBalance2.Uint64())
	// Addr3
	ap1PNonce3, _ = ap1.GetPendingNonce(_addr3)
	require.Equal(uint64(5), ap1PNonce3)
	ap1PBalance3, _ = getPendingBalance(ap1, _addr3)
	require.Equal(big.NewInt(0).Uint64(), ap1PBalance3.Uint64())
	// ap2
	// Addr1
	ap2PNonce1, _ = ap2.GetPendingNonce(_addr1)
	require.Equal(uint64(5), ap2PNonce1)
	ap2PBalance2, _ = getPendingBalance(ap2, _addr2)
	require.Equal(big.NewInt(10).Uint64(), ap2PBalance2.Uint64())
	// Addr2
	ap2PNonce2, _ = ap2.GetPendingNonce(_addr2)
	require.Equal(uint64(5), ap2PNonce2)
	ap2PBalance2, _ = getPendingBalance(ap2, _addr2)
	require.Equal(big.NewInt(10).Uint64(), ap2PBalance2.Uint64())
	// Addr3
	ap2PNonce3, _ = ap2.GetPendingNonce(_addr3)
	require.Equal(uint64(3), ap2PNonce3)
	ap2PBalance3, _ = getPendingBalance(ap2, _addr3)
	require.Equal(big.NewInt(180).Uint64(), ap2PBalance3.Uint64())
	// Let ap2 be BP's actpool
	balances[0] = big.NewInt(140)
	nonces[0] = 4
	balances[1] = big.NewInt(180)
	nonces[1] = 4
	balances[2] = big.NewInt(280)
	nonces[2] = 2

	//Reset
	ap1.Reset()
	ap2.Reset()
	// Check confirmed nonce, pending nonce, and pending balance after resetting actpool for each account
	// ap1
	// Addr1
	ap1PNonce1, _ = ap1.GetPendingNonce(_addr1)
	require.Equal(uint64(5), ap1PNonce1)
	ap1PBalance1, _ = getPendingBalance(ap1, _addr1)
	require.Equal(big.NewInt(140).Uint64(), ap1PBalance1.Uint64())
	// Addr2
	ap1PNonce2, _ = ap1.GetPendingNonce(_addr2)
	require.Equal(uint64(5), ap1PNonce2)
	ap1PBalance2, _ = getPendingBalance(ap1, _addr2)
	require.Equal(big.NewInt(180).Uint64(), ap1PBalance2.Uint64())
	// Addr3
	ap1PNonce3, _ = ap1.GetPendingNonce(_addr3)
	require.Equal(uint64(5), ap1PNonce3)
	ap1PBalance3, _ = getPendingBalance(ap1, _addr3)
	require.Equal(big.NewInt(100).Uint64(), ap1PBalance3.Uint64())
	// ap2
	// Addr1
	ap2PNonce1, _ = ap2.GetPendingNonce(_addr1)
	require.Equal(uint64(5), ap2PNonce1)
	ap2PBalance1, _ = getPendingBalance(ap2, _addr1)
	require.Equal(big.NewInt(140).Uint64(), ap2PBalance1.Uint64())
	// Addr2
	ap2PNonce2, _ = ap2.GetPendingNonce(_addr2)
	require.Equal(uint64(5), ap2PNonce2)
	ap2PBalance2, _ = getPendingBalance(ap2, _addr2)
	require.Equal(big.NewInt(180).Uint64(), ap2PBalance2.Uint64())
	// Addr3
	ap2PNonce3, _ = ap2.GetPendingNonce(_addr3)
	require.Equal(uint64(3), ap2PNonce3)
	ap2PBalance3, _ = getPendingBalance(ap2, _addr3)
	require.Equal(big.NewInt(280).Uint64(), ap2PBalance3.Uint64())

	// Add two more players
	tsf21, err := action.SignedTransfer(_addr5, _priKey4, uint64(1), big.NewInt(10), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf22, err := action.SignedTransfer(_addr5, _priKey4, uint64(2), big.NewInt(10), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf23 := action.NewTransfer(big.NewInt(1), "", []byte{})
	elp := (&action.EnvelopeBuilder{}).SetNonce(3).SetGasLimit(20000).SetAction(tsf23).Build()
	selp23, err := action.Sign(elp, _priKey4)
	require.NoError(err)

	tsf24, err := action.SignedTransfer(_addr5, _priKey5, uint64(1), big.NewInt(10), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf25, err := action.SignedTransfer(_addr4, _priKey5, uint64(2), big.NewInt(10), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf26 := action.NewTransfer(big.NewInt(1), _addr4, []byte{})
	elp = (&action.EnvelopeBuilder{}).SetNonce(3).SetGasLimit(20000).SetAction(tsf26).Build()
	selp26, err := action.Sign(elp, _priKey5)
	require.NoError(err)

	require.NoError(ap1.Add(ctx, tsf21))
	require.Error(ap1.Add(ctx, tsf22))
	require.Error(ap1.Add(ctx, selp23))
	require.NoError(ap1.Add(ctx, tsf24))
	require.NoError(ap1.Add(ctx, tsf25))
	require.Error(ap1.Add(ctx, selp26))
	// Check confirmed nonce, pending nonce, and pending balance after adding actions above for account4 and account5
	// ap1
	// Addr4
	ap1PNonce4, _ := ap1.GetPendingNonce(_addr4)
	require.Equal(uint64(2), ap1PNonce4)
	ap1PBalance4, _ := getPendingBalance(ap1, _addr4)
	require.Equal(big.NewInt(0).Uint64(), ap1PBalance4.Uint64())
	// Addr5
	ap1PNonce5, _ := ap1.GetPendingNonce(_addr5)
	require.Equal(uint64(3), ap1PNonce5)
	ap1PBalance5, _ := getPendingBalance(ap1, _addr5)
	require.Equal(big.NewInt(0).Uint64(), ap1PBalance5.Uint64())
	// Let ap1 be BP's actpool
	balances[3] = big.NewInt(10)
	nonces[3] = 1
	balances[4] = big.NewInt(20)
	nonces[4] = 2
	//Reset
	ap1.Reset()
	// Check confirmed nonce, pending nonce, and pending balance after resetting actpool for each account
	// ap1
	// Addr4
	ap1PNonce4, _ = ap1.GetPendingNonce(_addr4)
	require.Equal(uint64(2), ap1PNonce4)
	ap1PBalance4, _ = getPendingBalance(ap1, _addr4)
	require.Equal(big.NewInt(10).Uint64(), ap1PBalance4.Uint64())
	// Addr5
	ap1PNonce5, _ = ap1.GetPendingNonce(_addr5)
	require.Equal(uint64(3), ap1PNonce5)
	ap1PBalance5, _ = getPendingBalance(ap1, _addr5)
	require.Equal(big.NewInt(20).Uint64(), ap1PBalance5.Uint64())
}

func TestActPool_removeInvalidActs(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	// Create actpool
	apConfig := getActPoolCfg()
	Ap, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))

	tsf1, err := action.SignedTransfer(_addr1, _priKey1, uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf2, err := action.SignedTransfer(_addr1, _priKey1, uint64(2), big.NewInt(20), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf3, err := action.SignedTransfer(_addr1, _priKey1, uint64(3), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf4, err := action.SignedTransfer(_addr1, _priKey1, uint64(4), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := account.(*state.Account)
		require.True(ok)
		require.NoError(acct.AddBalance(big.NewInt(100000000000000000)))

		return 0, nil
	}).Times(5)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	require.NoError(ap.Add(ctx, tsf1))
	require.NoError(ap.Add(ctx, tsf2))
	require.NoError(ap.Add(ctx, tsf3))
	require.NoError(ap.Add(ctx, tsf4))

	hash1, err := tsf1.Hash()
	require.NoError(err)
	hash2, err := tsf4.Hash()
	require.NoError(err)
	acts := []*action.SealedEnvelope{tsf1, tsf4}
	_, exist1 := ap.allActions.Get(hash1)
	require.True(exist1)
	_, exist2 := ap.allActions.Get(hash2)
	require.True(exist2)
	ap.removeInvalidActs(acts)
	_, exist1 = ap.allActions.Get(hash1)
	require.False(exist1)
	_, exist2 = ap.allActions.Get(hash2)
	require.False(exist2)
}

func TestActPool_GetPendingNonce(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	// Create actpool
	apConfig := getActPoolCfg()
	Ap, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))

	tsf1, err := action.SignedTransfer(_addr1, _priKey1, uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf2, err := action.SignedTransfer(_addr1, _priKey1, uint64(2), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf3, err := action.SignedTransfer(_addr1, _priKey1, uint64(3), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf4, err := action.SignedTransfer(_addr1, _priKey1, uint64(4), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := account.(*state.Account)
		require.True(ok)
		require.NoError(acct.AddBalance(big.NewInt(100000000000000000)))

		return 0, nil
	}).Times(6)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()

	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	require.NoError(ap.Add(ctx, tsf1))
	require.NoError(ap.Add(ctx, tsf3))
	require.NoError(ap.Add(ctx, tsf4))

	nonce, err := ap.GetPendingNonce(_addr2)
	require.NoError(err)
	require.Equal(uint64(1), nonce)

	nonce, err = ap.GetPendingNonce(_addr1)
	require.NoError(err)
	require.Equal(uint64(2), nonce)

	require.NoError(ap.Add(ctx, tsf2))
	nonce, err = ap.GetPendingNonce(_addr1)
	require.NoError(err)
	require.Equal(uint64(5), nonce)
}

func TestActPool_GetUnconfirmedActs(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	// Create actpool
	apConfig := getActPoolCfg()
	Ap, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))

	tsf1, err := action.SignedTransfer(_addr1, _priKey1, uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf3, err := action.SignedTransfer(_addr1, _priKey1, uint64(3), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf4, err := action.SignedTransfer(_addr1, _priKey1, uint64(4), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf5, err := action.SignedTransfer(_addr1, _priKey2, uint64(1), big.NewInt(30), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)

	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := account.(*state.Account)
		require.True(ok)
		require.NoError(acct.AddBalance(big.NewInt(100000000000000000)))

		return 0, nil
	}).Times(6)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	require.NoError(ap.Add(ctx, tsf1))
	require.NoError(ap.Add(ctx, tsf3))
	require.NoError(ap.Add(ctx, tsf4))
	require.NoError(ap.Add(ctx, tsf5))

	acts := ap.GetUnconfirmedActs(_addr3)
	require.Equal([]*action.SealedEnvelope(nil), acts)

	acts = ap.GetUnconfirmedActs(_addr1)
	validated := []*action.SealedEnvelope{tsf1, tsf3, tsf4, tsf5}
	require.Equal(len(acts), len(validated))
	for i := 0; i < len(acts); i++ {
		hashVal1, hashErr1 := validated[i].Hash()
		require.NoError(hashErr1)
		hashVal2, hashErr2 := acts[i].Hash()
		require.NoError(hashErr2)
		require.Equal(hashVal1, hashVal2)
	}
}

func TestActPool_GetActionByHash(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)

	sf := mock_chainmanager.NewMockStateReader(ctrl)
	// Create actpool
	apConfig := getActPoolCfg()
	Ap, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)

	tsf1, err := action.SignedTransfer(_addr1, _priKey1, uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	hash1, err := tsf1.Hash()
	require.NoError(err)
	tsf2, err := action.SignedTransfer(_addr1, _priKey1, uint64(2), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	hash2, err := tsf2.Hash()
	require.NoError(err)

	ap.allActions.Set(hash1, tsf1)
	act, err := ap.GetActionByHash(hash1)
	require.NoError(err)
	require.Equal(tsf1, act)
	act, err = ap.GetActionByHash(hash2)
	require.Equal(action.ErrNotFound, errors.Cause(err))
	require.Nil(act)

	ap.allActions.Set(hash2, tsf2)
	act, err = ap.GetActionByHash(hash2)
	require.NoError(err)
	require.Equal(tsf2, act)
}

func TestActPool_GetCapacity(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	// Create actpool
	apConfig := getActPoolCfg()
	Ap, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	require.Equal(uint64(_maxNumActsPerPool), ap.GetCapacity())
	require.Equal(uint64(_maxGasLimitPerPool), ap.GetGasCapacity())
}

func TestActPool_GetSize(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	// Create actpool
	apConfig := getActPoolCfg()
	Ap, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))
	require.Zero(ap.GetSize())
	require.Zero(ap.GetGasSize())

	tsf1, err := action.SignedTransfer(_addr1, _priKey1, uint64(1), big.NewInt(10), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf2, err := action.SignedTransfer(_addr1, _priKey1, uint64(2), big.NewInt(20), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf3, err := action.SignedTransfer(_addr1, _priKey1, uint64(3), big.NewInt(30), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)
	tsf4, err := action.SignedTransfer(_addr1, _priKey1, uint64(4), big.NewInt(30), []byte{}, uint64(20000), big.NewInt(0))
	require.NoError(err)

	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := account.(*state.Account)
		require.True(ok)
		require.NoError(acct.AddBalance(big.NewInt(100000000000000000)))

		return 0, nil
	}).Times(5)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	require.NoError(ap.Add(ctx, tsf1))
	require.NoError(ap.Add(ctx, tsf2))
	require.NoError(ap.Add(ctx, tsf3))
	require.NoError(ap.Add(ctx, tsf4))
	require.Equal(uint64(4), ap.GetSize())
	require.Equal(uint64(40000), ap.GetGasSize())
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := account.(*state.Account)
		require.True(ok)
		for i := uint64(1); i <= 4; i++ {
			require.NoError(acct.SetPendingNonce(i + 1))
		}
		require.NoError(acct.AddBalance(big.NewInt(100000000000000000)))

		return 0, nil
	}).Times(1)
	ap.Reset()
	require.Equal(uint64(0), ap.GetSize())
	require.Equal(uint64(0), ap.GetGasSize())
}

func TestActPool_AddActionNotEnoughGasPrice(t *testing.T) {
	ctrl := gomock.NewController(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().Height().Return(uint64(0), nil).Times(2)

	apConfig := DefaultConfig
	ap, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(t, err)
	tsf, err := action.SignedTransfer(
		identityset.Address(0).String(),
		identityset.PrivateKey(1),
		uint64(1),
		big.NewInt(10),
		[]byte{},
		uint64(20000),
		big.NewInt(0),
	)
	require.NoError(t, err)

	ctx := protocol.WithBlockchainCtx(context.Background(), protocol.BlockchainCtx{})
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(ctx, genesis.TestDefault()), protocol.BlockCtx{
			BlockHeight: 1,
		}))
	require.Error(t, ap.Add(ctx, tsf))
}

func TestActPool_SpeedUpAction(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := account.(*state.Account)
		require.True(ok)
		cfg := &protocol.StateConfig{}
		for _, opt := range opts {
			opt(cfg)
		}
		require.NoError(acct.AddBalance(big.NewInt(10000000)))
		return 0, nil
	}).AnyTimes()
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()

	// Create actpool
	apConfig := getActPoolCfg()
	Ap, err := NewActPool(genesis.TestDefault(), sf, apConfig)
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))

	tsf1, err := action.SignedTransfer(_addr1, _priKey1, uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
	require.NoError(err)
	tsf2, err := action.SignedTransfer(_addr2, _priKey2, uint64(1), big.NewInt(5), []byte{}, uint64(100000), big.NewInt(1))
	require.NoError(err)
	tsf3, err := action.SignedTransfer(_addr1, _priKey1, uint64(1), big.NewInt(10), []byte{}, uint64(100000), big.NewInt(3))
	require.NoError(err)

	// A send action tsf1 with nonce 1, B send action tsf2 with nonce 1
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	require.NoError(ap.Add(ctx, tsf1))
	require.NoError(ap.Add(ctx, tsf2))

	// check account and actpool status
	pBalance1, _ := getPendingBalance(ap, _addr1)
	require.Equal(uint64(10000000-10), pBalance1.Uint64())
	pNonce1, _ := ap.GetPendingNonce(_addr1)
	require.Equal(uint64(2), pNonce1)
	pBalance2, _ := getPendingBalance(ap, _addr2)
	require.Equal(uint64(10000000-5-10000), pBalance2.Uint64())
	pNonce2, _ := ap.GetPendingNonce(_addr2)
	require.Equal(uint64(2), pNonce2)

	// A send action tsf3 with nonce 1 and higher gas price
	require.NoError(ap.Add(ctx, tsf3))

	// check account and actpool status again after new action is inserted
	pNonce3, _ := ap.GetPendingNonce(_addr1)
	require.Equal(uint64(2), pNonce3)

	ai := actioniterator.NewActionIterator(ap.PendingActionMap())
	appliedActionList := make([]*action.SealedEnvelope, 0)
	for {
		bestAction, ok := ai.Next()
		if !ok {
			break
		}
		appliedActionList = append(appliedActionList, bestAction)
	}
	// tsf1 is replaced by tsf3 with higher gas price
	validated := []*action.SealedEnvelope{tsf3, tsf2}
	require.Equal(len(appliedActionList), len(validated))
	for i := 0; i < len(appliedActionList); i++ {
		hashVal1, hashErr1 := validated[i].Hash()
		require.NoError(hashErr1)
		hashVal2, hashErr2 := appliedActionList[i].Hash()
		require.NoError(hashErr2)
		require.Equal(hashVal1, hashVal2)
	}
}

// Helper function to return the correct pending balance just in case of empty queue
func getPendingBalance(ap *actPool, addrStr string) (*big.Int, error) {
	addr, err := address.FromString(addrStr)
	if err != nil {
		return nil, err
	}
	if queue := ap.worker[ap.allocatedWorker(addr)].accountActs.Account(addr.String()); queue != nil {
		q := queue.(*actQueue)
		return q.getPendingBalanceAtNonce(q.pendingNonce), nil
	}
	state, err := accountutil.AccountState(genesis.WithGenesisContext(context.Background(), genesis.TestDefault()), ap.sf, addr)
	if err != nil {
		return nil, err
	}
	return state.Balance, nil
}

func getActPoolCfg() Config {
	return Config{
		MaxNumActsPerPool:  _maxNumActsPerPool,
		MaxGasLimitPerPool: _maxGasLimitPerPool,
		MaxNumActsPerAcct:  _maxNumActsPerAcct,
		MinGasPriceStr:     "0",
		BlackList:          []string{_addr6},
		MaxNumBlobsPerAcct: _maxNumBlobTxPerAcct,
	}
}

func lenPendingActionMap(acts map[string][]*action.SealedEnvelope) int {
	l := 0
	for _, part := range acts {
		l += len(part)
	}
	return l
}

func TestValidateMinGasPrice(t *testing.T) {
	ap := Config{MinGasPriceStr: DefaultConfig.MinGasPriceStr}
	mgp := ap.MinGasPrice()
	require.IsType(t, &big.Int{}, mgp)
}

func TestBlackListActivationHeight(t *testing.T) {
	require := require.New(t)

	t.Run("before activation height, blacklist not enforced", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		g := genesis.TestDefault()
		sf := mock_chainmanager.NewMockStateReader(ctrl)
		sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
			acct, ok := account.(*state.Account)
			require.True(ok)
			require.NoError(acct.AddBalance(big.NewInt(100)))
			return 0, nil
		}).AnyTimes()
		sf.EXPECT().Height().Return(uint64(5), nil).AnyTimes()
		apConfig := Config{
			MaxNumActsPerPool:     _maxNumActsPerPool,
			MaxGasLimitPerPool:    _maxGasLimitPerPool,
			MaxNumActsPerAcct:     _maxNumActsPerAcct,
			MinGasPriceStr:        "0",
			BlackList:             []string{_addr6},
			BlackListActiveHeight: 100,
			MaxNumBlobsPerAcct:    _maxNumBlobTxPerAcct,
		}
		Ap, err := NewActPool(g, sf, apConfig)
		require.NoError(err)
		ap, ok := Ap.(*actPool)
		require.True(ok)
		ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))
		// tip height = 5, next block = 6 < 100, blacklist should NOT be enforced
		ctx := genesis.WithGenesisContext(context.Background(), g)
		bannedTsf, err := action.SignedTransfer(_addr1, _priKey6, uint64(1), big.NewInt(1), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		require.NoError(ap.Add(ctx, bannedTsf))
	})

	t.Run("at activation height, blacklist enforced", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		g := genesis.TestDefault()
		sf := mock_chainmanager.NewMockStateReader(ctrl)
		sf.EXPECT().Height().Return(uint64(99), nil).AnyTimes()
		apConfig := Config{
			MaxNumActsPerPool:     _maxNumActsPerPool,
			MaxGasLimitPerPool:    _maxGasLimitPerPool,
			MaxNumActsPerAcct:     _maxNumActsPerAcct,
			MinGasPriceStr:        "0",
			BlackList:             []string{_addr6},
			BlackListActiveHeight: 100,
			MaxNumBlobsPerAcct:    _maxNumBlobTxPerAcct,
		}
		Ap, err := NewActPool(g, sf, apConfig)
		require.NoError(err)
		ap, ok := Ap.(*actPool)
		require.True(ok)
		// tip height = 99, next block = 100 >= 100, blacklist should be enforced
		ctx := genesis.WithGenesisContext(context.Background(), g)
		bannedTsf, err := action.SignedTransfer(_addr1, _priKey6, uint64(1), big.NewInt(1), []byte{}, uint64(100000), big.NewInt(0))
		require.NoError(err)
		err = ap.Add(ctx, bannedTsf)
		require.Error(err)
		require.Contains(err.Error(), "action source address is blacklisted")
	})
}

func TestIsBlackListedFunc(t *testing.T) {
	require := require.New(t)

	t.Run("empty blacklist always returns false", func(t *testing.T) {
		cfg := Config{
			BlackList: []string{},
		}
		isBlackListed := cfg.IsBlackListedFunc(math.MaxUint64)
		require.False(isBlackListed("io1abc", 100))
		require.False(isBlackListed("io1xyz", 0))
	})

	t.Run("blacklist with zero activation height is always enforced", func(t *testing.T) {
		cfg := Config{
			BlackList:             []string{"io1abc", "io1xyz"},
			BlackListActiveHeight: 0,
		}
		isBlackListed := cfg.IsBlackListedFunc(math.MaxUint64)
		require.True(isBlackListed("io1abc", 0))
		require.True(isBlackListed("io1abc", 100))
		require.True(isBlackListed("io1xyz", 1))
		require.False(isBlackListed("io1other", 100))
	})

	t.Run("blacklist with activation height is enforced after height", func(t *testing.T) {
		cfg := Config{
			BlackList:             []string{"io1abc"},
			BlackListActiveHeight: 100,
		}
		isBlackListed := cfg.IsBlackListedFunc(math.MaxUint64)
		// Before activation height - not enforced
		require.False(isBlackListed("io1abc", 99))
		require.False(isBlackListed("io1abc", 50))
		// At and after activation height - enforced
		require.True(isBlackListed("io1abc", 100))
		require.True(isBlackListed("io1abc", 101))
		require.True(isBlackListed("io1abc", 1000))
		// Non-blacklisted address - never enforced
		require.False(isBlackListed("io1other", 100))
		require.False(isBlackListed("io1other", 1000))
	})

	t.Run("removal drops listed addresses from removalHeight onwards", func(t *testing.T) {
		cfg := Config{
			BlackList:             []string{"io1abc", "io1xyz"},
			BlackListActiveHeight: 100,
			BlackListRemoval:      []string{"io1abc"},
		}
		isBlackListed := cfg.IsBlackListedFunc(200)
		// Removal entry: enforced in [activeHeight, removalHeight), dropped at removalHeight
		require.False(isBlackListed("io1abc", 99))
		require.True(isBlackListed("io1abc", 100))
		require.True(isBlackListed("io1abc", 199))
		require.False(isBlackListed("io1abc", 200))
		require.False(isBlackListed("io1abc", 1000))
		// Non-removal entry: enforced from activeHeight onwards regardless of removalHeight
		require.True(isBlackListed("io1xyz", 100))
		require.True(isBlackListed("io1xyz", 200))
		require.True(isBlackListed("io1xyz", 1000))
	})

	t.Run("removalHeight=MaxUint64 keeps everyone blacklisted", func(t *testing.T) {
		cfg := Config{
			BlackList:             []string{"io1abc"},
			BlackListActiveHeight: 100,
			BlackListRemoval:      []string{"io1abc"},
		}
		isBlackListed := cfg.IsBlackListedFunc(math.MaxUint64)
		require.True(isBlackListed("io1abc", 100))
		require.True(isBlackListed("io1abc", math.MaxUint64-1))
	})
}

// TestBlackListRemovalTracksZanzibar pins the removal height to the genesis
// fork height. The predicate this builds is handed to the execution protocol
// and consulted by the EIP-7702 authorization check, so the height must come
// from genesis rather than node config -- two operators disagreeing on it
// would fork the chain.
func TestBlackListRemovalTracksZanzibar(t *testing.T) {
	require := require.New(t)

	g := genesis.Default
	g.ZanzibarBlockHeight = 46850041
	cfg := Config{
		BlackList:             []string{"io1abc", "io1xyz"},
		BlackListActiveHeight: 100,
		BlackListRemoval:      []string{"io1abc"},
	}
	isBlackListed := cfg.IsBlackListedFunc(g.ZanzibarBlockHeight)

	// Removal entry: blacklisted right up to the fork, dropped from it onwards.
	require.True(isBlackListed("io1abc", g.ZanzibarBlockHeight-1))
	require.False(isBlackListed("io1abc", g.ZanzibarBlockHeight))
	// Non-removal entry is unaffected by the fork.
	require.True(isBlackListed("io1xyz", g.ZanzibarBlockHeight))

	// An explicitly unscheduled fork keeps everyone blacklisted.
	require.True(Config{
		BlackList:        []string{"io1abc"},
		BlackListRemoval: []string{"io1abc"},
	}.IsBlackListedFunc(math.MaxUint64)("io1abc", 1<<62))
}

func TestDefaultBlackListRemoval(t *testing.T) {
	require := require.New(t)
	newlyRemoved := []string{
		"io16zkt2tg3rv9wnunjdsffywdhw7ceyhpph7v3r5",
		"io14y3zwpnpd5uv8clanfr73xnkxz2mk2qgjcgngu",
		"io1rxzrf2q3letflu36p2w097ekkz4da4wuk7wnxw",
		"io147r62u9rf2szarfnn6pxse53vmkahlgk9s69ru",
		"io1va6umgyewzjatq8nrznyct9f2yp49rkpxtx3jj",
		"io1470pxq9qusz36pk4ljny446pwmkg9pvuzeshlj",
		"io15526y7w3n24dhjsk958ge23aprs9urrte3jlr3",
	}

	require.Len(DefaultConfig.BlackListRemoval, 20)
	unique := make(map[string]struct{}, len(DefaultConfig.BlackListRemoval))
	for _, addr := range DefaultConfig.BlackListRemoval {
		require.Contains(DefaultConfig.BlackList, addr)
		unique[addr] = struct{}{}
	}
	require.Len(unique, len(DefaultConfig.BlackListRemoval))
	for _, addr := range newlyRemoved {
		require.Contains(DefaultConfig.BlackListRemoval, addr)
	}
}

func TestActPool_ConcurrentPendingActionMapAndReset(t *testing.T) {
	ctrl := gomock.NewController(t)
	require := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	Ap, err := NewActPool(genesis.TestDefault(), sf, getActPoolCfg())
	require.NoError(err)
	ap, ok := Ap.(*actPool)
	require.True(ok)
	ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(account interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := account.(*state.Account)
		require.True(ok)
		require.NoError(acct.AddBalance(big.NewInt(100000000000000000)))
		return 0, nil
	}).AnyTimes()
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	// enough senders that every worker holds several accounts
	for i := 0; i < 64; i++ {
		key, err := crypto.GenerateKey()
		require.NoError(err)
		for n := uint64(1); n <= 3; n++ {
			tsf, err := action.SignedTransfer(_addr1, key, n, big.NewInt(10), []byte{}, uint64(100000), big.NewInt(0))
			require.NoError(err)
			require.NoError(ap.Add(ctx, tsf))
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				ap.PendingActionMap()
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				ap.Reset()
			}
		}()
	}
	wg.Wait()
}

// blobSunsetChain mocks the chain for the blob sunset tests: Vanuatu is at
// height 2 and the sunset at height 6. Every account holds 10000 IOTX and has
// the given pending nonce.
type blobSunsetChain struct {
	g            genesis.Genesis
	sf           *mock_chainmanager.MockStateReader
	height       uint64
	pendingNonce uint64
}

func newBlobSunsetChain(t *testing.T) *blobSunsetChain {
	c := &blobSunsetChain{g: genesis.TestDefault(), height: 4, pendingNonce: 1}
	c.g.VanuatuBlockHeight = 2
	c.g.ToBeEnabledBlockHeight = 6
	c.sf = mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	c.sf.EXPECT().Height().DoAndReturn(func() (uint64, error) { return c.height, nil }).AnyTimes()
	c.sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(acc interface{}, opts ...protocol.StateOption) (uint64, error) {
		account := acc.(*state.Account)
		require.NoError(t, account.AddBalance(unit.ConvertIotxToRau(10000)))
		for account.PendingNonce() < c.pendingNonce {
			require.NoError(t, account.SetPendingNonce(account.PendingNonce()+1))
		}
		return c.height, nil
	}).AnyTimes()
	return c
}

func (c *blobSunsetChain) newPool(t *testing.T, opts ...Option) *actPool {
	return c.newPoolWithCfg(t, getActPoolCfg(), opts...)
}

func (c *blobSunsetChain) newPoolWithCfg(t *testing.T, cfg Config, opts ...Option) *actPool {
	pool, err := NewActPool(c.g, c.sf, cfg, opts...)
	require.NoError(t, err)
	ap := pool.(*actPool)
	require.NoError(t, ap.Start(context.Background()))
	return ap
}

func blobSunsetStoreOption(t *testing.T) Option {
	return WithStore(StoreConfig{Datadir: t.TempDir()},
		func(act *action.SealedEnvelope) ([]byte, error) { return proto.Marshal(act.Proto()) },
		func(data []byte) (*action.SealedEnvelope, error) {
			pb := new(iotextypes.Action)
			if err := proto.Unmarshal(data, pb); err != nil {
				return nil, err
			}
			return (&action.Deserializer{}).ActionToSealedEnvelope(pb)
		})
}

func signSunsetTransfer(t *testing.T, sk crypto.PrivateKey, nonce uint64) *action.SealedEnvelope {
	act, err := action.SignedTransfer(identityset.Address(2).String(), sk, nonce, big.NewInt(1), nil, 100000, big.NewInt(1))
	require.NoError(t, err)
	return act
}

func signSunsetBlob(t *testing.T, sk crypto.PrivateKey, nonce uint64) *action.SealedEnvelope {
	tx := action.NewBlobTx(0, nonce, 100000, big.NewInt(1), big.NewInt(1), nil,
		action.NewBlobTxData(uint256.NewInt(1), []common.Hash{{1}}, nil))
	act, err := action.Sign(action.NewEnvelope(tx, action.NewTransfer(big.NewInt(1), identityset.Address(2).String(), nil)), sk)
	require.NoError(t, err)
	return act
}

func unconfirmedNonces(ap *actPool, addr string) []uint64 {
	var nonces []uint64
	for _, act := range ap.GetUnconfirmedActs(addr) {
		nonces = append(nonces, act.Nonce())
	}
	slices.Sort(nonces)
	return nonces
}

func TestBlobTxSunsetPool(t *testing.T) {
	r := require.New(t)
	c := newBlobSunsetChain(t)
	storeOption := blobSunsetStoreOption(t)
	ap := c.newPool(t, storeOption)
	t.Cleanup(func() { r.NoError(ap.Stop(context.Background())) })
	sk := identityset.PrivateKey(1)
	sender := sk.PublicKey().Address().String()
	act := signSunsetBlob(t, sk, 1)
	r.NoError(ap.Add(context.Background(), act))
	r.NoError(ap.Validate(ap.context(context.Background()), act))
	r.Len(ap.GetUnconfirmedActs(sender), 1)
	r.Len(ap.store.lookup, 1)
	r.Equal(uint64(1), uint64(len(ap.blobValidator.blobNoncesPerAcc[sender])))
	r.NoError(ap.Add(context.Background(), signSunsetTransfer(t, sk, 2)))
	// The same hash is still in allActions: this must reject before cache lookup.
	c.height = 5
	r.ErrorIs(ap.Validate(ap.context(context.Background()), act), action.ErrInvalidAct)
	ap.Reset()
	r.Empty(ap.GetUnconfirmedActs(sender))
	r.Zero(ap.GetSize())
	r.Empty(ap.store.lookup)
	r.Zero(uint64(len(ap.blobValidator.blobNoncesPerAcc[sender])))
	r.ErrorIs(ap.Add(context.Background(), signSunsetBlob(t, sk, 2)), action.ErrInvalidAct)
	// A node restarting at the boundary must delete persisted pre-fork blobs.
	r.NoError(ap.store.Put(act))
	r.NoError(ap.Stop(context.Background()))
	ap = c.newPool(t, storeOption)
	r.Empty(ap.store.lookup)
	r.Zero(ap.GetSize())
}

func TestBlobTxSunsetResetKeepsLowerNonces(t *testing.T) {
	r := require.New(t)
	c := newBlobSunsetChain(t)
	ap := c.newPool(t)
	t.Cleanup(func() { r.NoError(ap.Stop(context.Background())) })
	sk, other := identityset.PrivateKey(1), identityset.PrivateKey(3)
	sender, otherSender := sk.PublicKey().Address().String(), other.PublicKey().Address().String()
	// sender: plain 1, blob 2, plain 3; other sender: plain 1, 2
	blobAct, high := signSunsetBlob(t, sk, 2), signSunsetTransfer(t, sk, 3)
	for _, act := range []*action.SealedEnvelope{signSunsetTransfer(t, sk, 1), blobAct, high,
		signSunsetTransfer(t, other, 1), signSunsetTransfer(t, other, 2)} {
		r.NoError(ap.Add(context.Background(), act))
	}
	// before the sunset, Reset keeps the blob action
	ap.Reset()
	r.Equal([]uint64{1, 2, 3}, unconfirmedNonces(ap, sender))
	r.Equal(uint64(5), ap.GetSize())
	pending, err := ap.GetPendingNonce(sender)
	r.NoError(err)
	r.Equal(uint64(4), pending)

	// at the sunset, only the blob action and the ones after it are evicted
	c.height = 5
	ap.Reset()
	r.Equal([]uint64{1}, unconfirmedNonces(ap, sender))
	r.Equal([]uint64{1, 2}, unconfirmedNonces(ap, otherSender))
	r.Equal(uint64(3), ap.GetSize())
	r.Zero(uint64(len(ap.blobValidator.blobNoncesPerAcc[sender])))
	pending, err = ap.GetPendingNonce(sender)
	r.NoError(err)
	r.Equal(uint64(2), pending)
	for _, act := range []*action.SealedEnvelope{blobAct, high} {
		h, err := act.Hash()
		r.NoError(err)
		_, err = ap.GetActionByHash(h)
		r.Error(err)
	}
	// the evicted plain action and the gap can be filled again
	r.NoError(ap.Add(context.Background(), signSunsetTransfer(t, sk, 2)))
	r.NoError(ap.Add(context.Background(), high))
	r.Equal([]uint64{1, 2, 3}, unconfirmedNonces(ap, sender))
	pending, err = ap.GetPendingNonce(sender)
	r.NoError(err)
	r.Equal(uint64(4), pending)
}

func TestBlobTxSunsetResetAfterConfirmedBlob(t *testing.T) {
	r := require.New(t)
	c := newBlobSunsetChain(t)
	ap := c.newPool(t)
	t.Cleanup(func() { r.NoError(ap.Stop(context.Background())) })
	sk := identityset.PrivateKey(1)
	sender := sk.PublicKey().Address().String()
	// plain 1, blob 2, plain 3, blob 4, plain 5
	for _, act := range []*action.SealedEnvelope{signSunsetTransfer(t, sk, 1), signSunsetBlob(t, sk, 2),
		signSunsetTransfer(t, sk, 3), signSunsetBlob(t, sk, 4), signSunsetTransfer(t, sk, 5)} {
		r.NoError(ap.Add(context.Background(), act))
	}
	// the last pre-sunset block (height 5) confirms nonces 1 and 2, including
	// the blob at nonce 2; the next block is the sunset
	c.height, c.pendingNonce = 5, 3
	ap.Reset()
	// the confirmed blob does not evict plain 3; the unconfirmed blob 4
	// evicts itself and plain 5
	r.Equal([]uint64{3}, unconfirmedNonces(ap, sender))
	r.Equal(uint64(1), ap.GetSize())
	r.Zero(uint64(len(ap.blobValidator.blobNoncesPerAcc[sender])))
	pending, err := ap.GetPendingNonce(sender)
	r.NoError(err)
	r.Equal(uint64(4), pending)
}

// TestBlobTxSunsetWithRejectBlobTx checks that the forkless rejectBlobTx
// admission policy and the blob sunset compose at both sides of the fork:
// before the sunset the policy alone decides local admission and block
// validation still accepts blob txs; from the sunset on blob txs are refused
// at admission, block validation and store reload whatever the policy says.
func TestBlobTxSunsetWithRejectBlobTx(t *testing.T) {
	for _, tc := range []struct {
		name        string
		chainHeight uint64 // the pool validates against block chainHeight+1
		postFork    bool
	}{
		{"fork-1", 4, false},
		{"fork", 5, true},
	} {
		for _, reject := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/rejectBlobTx=%v", tc.name, reject), func(t *testing.T) {
				r := require.New(t)
				c := newBlobSunsetChain(t)
				c.height = tc.chainHeight
				if tc.postFork {
					r.Equal(c.g.ToBeEnabledBlockHeight, c.height+1)
				} else {
					r.Equal(c.g.ToBeEnabledBlockHeight-1, c.height+1)
				}
				cfg := getActPoolCfg()
				cfg.RejectBlobTx = reject
				storeOption := blobSunsetStoreOption(t)
				ap := c.newPoolWithCfg(t, cfg, storeOption)
				admitted := !reject && !tc.postFork

				sk, other := identityset.PrivateKey(1), identityset.PrivateKey(3)
				sender := sk.PublicKey().Address().String()
				blob := signSunsetBlob(t, sk, 1)
				blobHash, err := blob.Hash()
				r.NoError(err)

				// local admission
				if admitted {
					r.NoError(ap.Add(context.Background(), blob))
					r.Equal([]uint64{1}, unconfirmedNonces(ap, sender))
				} else {
					r.ErrorIs(ap.Add(context.Background(), blob), action.ErrInvalidAct)
					r.Empty(ap.GetUnconfirmedActs(sender))
				}
				// non-blob txs are unaffected by either gate
				r.NoError(ap.Add(context.Background(), signSunsetTransfer(t, other, 1)))

				// block validation ignores the local policy and follows the fork
				fresh := signSunsetBlob(t, identityset.PrivateKey(4), 1)
				if tc.postFork {
					r.ErrorIs(ap.Validate(ap.context(context.Background()), fresh), action.ErrInvalidAct)
				} else {
					r.NoError(ap.Validate(ap.context(context.Background()), fresh))
				}

				// a blob persisted by an earlier run is reloaded only when admitted
				if !admitted {
					r.NoError(ap.store.Put(blob))
				}
				r.NoError(ap.Stop(context.Background()))
				ap = c.newPoolWithCfg(t, cfg, storeOption)
				t.Cleanup(func() { r.NoError(ap.Stop(context.Background())) })
				_, err = ap.GetActionByHash(blobHash)
				if admitted {
					r.NoError(err)
					r.Len(ap.store.lookup, 1)
					r.Equal([]uint64{1}, unconfirmedNonces(ap, sender))
				} else {
					r.ErrorIs(err, action.ErrNotFound)
					r.Empty(ap.store.lookup)
					r.Empty(ap.GetUnconfirmedActs(sender))
				}
			})
		}
	}
}

func TestBlobTxSunsetStoreLookupAndWorkerRecheck(t *testing.T) {
	r := require.New(t)
	c := newBlobSunsetChain(t)
	cfg := getActPoolCfg()
	ap := c.newPoolWithCfg(t, cfg, blobSunsetStoreOption(t))
	t.Cleanup(func() { r.NoError(ap.Stop(context.Background())) })

	sk := identityset.PrivateKey(1)
	blob := signSunsetBlob(t, sk, 1)
	blobHash, err := blob.Hash()
	r.NoError(err)

	// Persist blob directly in store to simulate a failed store delete during eviction.
	r.NoError(ap.store.Put(blob))
	// Pre-sunset: still retrievable from store.
	c.height = 4
	got, err := ap.GetActionByHash(blobHash)
	r.NoError(err)
	r.NotNil(got)

	// At sunset (next block == 6): GetActionByHash hides the stored blob.
	c.height = 5
	_, err = ap.GetActionByHash(blobHash)
	r.ErrorIs(err, action.ErrNotFound)

	// Under worker lock, putAction re-checks live sunset gate even if passed a stale pre-sunset ctx.
	staleCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), c.g),
		protocol.BlockCtx{BlockHeight: 5},
	))
	r.False(protocol.MustGetFeatureCtx(staleCtx).DisableBlobAndKZG)
	w := ap.worker[ap.allocatedWorker(blob.SenderAddress())]
	err = w.putAction(staleCtx, blob.SenderAddress().String(), blob, 1, big.NewInt(1e18))
	r.ErrorIs(err, action.ErrInvalidAct)
}
