// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package e2etest

import (
	"context"
	"math"
	"math/big"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/action/protocol/poll"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/enc"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// TestBlockRewardIgnoresV1HistorySlotAccount stores an Account, with a real
// transfer, at the V1 rewarding slot of a future block's reward history
// sentinel, Hash160b(RewardingKeyPrefix || "brh" || height), and checks that
// the producer's block reward at that height is granted.
func TestBlockRewardIgnoresV1HistorySlotAccount(t *testing.T) {
	r := require.New(t)
	bc, ap, cfg := newRewardSlotChain(t, nil)
	r.Less(cfg.Genesis.GreenlandBlockHeight, uint64(2), "fixture must be post-Greenland")

	grantStatus := func(blk *block.Block) (uint64, int) {
		for i, act := range blk.Actions {
			if g, ok := act.Action().(*action.GrantReward); ok && g.RewardType() == action.BlockReward {
				return blk.Receipts[i].Status, len(blk.Receipts[i].Logs())
			}
		}
		r.FailNow("no block reward grant in block")
		return 0, 0
	}
	mint := func() *block.Block {
		blk, err := bc.MintNewBlock(testutil.TimestampNow())
		r.NoError(err)
		r.NoError(bc.CommitBlock(blk))
		return blk
	}

	control := mint()
	status, logs := grantStatus(control)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), status)
	r.NotZero(logs, "control: the producer is paid a block reward")

	target := bc.TipHeight() + 3
	var idx [8]byte
	enc.MachineEndian.PutUint64(idx[:], target)
	slot := hash.Hash160b(append(append(append([]byte{}, state.RewardingKeyPrefix[:]...), state.BlockRewardHistoryKeyPrefix...), idx[:]...))
	slotAddr, err := address.FromBytes(slot[:])
	r.NoError(err)
	elp := (&action.EnvelopeBuilder{}).
		SetAction(action.NewTransfer(big.NewInt(1), slotAddr.String(), nil)).
		SetNonce(0).SetGasLimit(100000).
		SetGasPrice(big.NewInt(action.InitialBaseFee)).
		SetChainID(cfg.Chain.ID).SetVersion(1).Build()
	selp, err := action.Sign(elp, identityset.PrivateKey(28))
	r.NoError(err)
	r.NoError(ap.Add(context.Background(), selp))

	funded := false
	for bc.TipHeight() < target {
		blk := mint()
		for i, act := range blk.Actions {
			if _, ok := act.Action().(*action.Transfer); ok {
				r.Equal(uint64(iotextypes.ReceiptStatus_Success), blk.Receipts[i].Status, "the transfer must land")
				funded = true
			}
		}
		status, logs = grantStatus(blk)
		t.Logf("height %d: block reward status=%d logs=%d", blk.Height(), status, logs)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), status, "height %d", blk.Height())
		r.NotZero(logs, "height %d: the producer must still be paid", blk.Height())
	}
	r.True(funded, "the slot must have been funded before the target height")
}

// TestBlockRewardIgnoresV1RewardAccountSlotAccount funds the V1 rewarding slot
// of the producer's reward account, Hash160b(RewardingKeyPrefix || "adm" ||
// rewardAddr), before that reward address has ever been paid, and checks that
// block rewards are granted.
func TestBlockRewardIgnoresV1RewardAccountSlotAccount(t *testing.T) {
	r := require.New(t)
	rewardAddr := identityset.Address(27)
	slot := hash.Hash160b(append(append(append([]byte{}, state.RewardingKeyPrefix[:]...), []byte("adm")...), rewardAddr.Bytes()...))
	slotAddr, err := address.FromBytes(slot[:])
	r.NoError(err)
	// a genesis balance leaves the same Account record a transfer would
	bc, _, _ := newRewardSlotChain(t, map[string]string{slotAddr.String(): "1"})

	for i := 0; i < 3; i++ {
		blk, err := bc.MintNewBlock(testutil.TimestampNow())
		r.NoError(err)
		r.NoError(bc.CommitBlock(blk))
		var status uint64
		found := false
		for j, act := range blk.Actions {
			if g, ok := act.Action().(*action.GrantReward); ok && g.RewardType() == action.BlockReward {
				status, found = blk.Receipts[j].Status, true
			}
		}
		r.True(found)
		t.Logf("height %d: block reward status=%d", blk.Height(), status)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), status, "height %d", blk.Height())
	}
}

// newRewardSlotChain is a single-producer chain on current rules (Greenland
// on, IIP-59 off) whose producer has a reward address, so every block pays a
// block reward and writes its history sentinel.
func newRewardSlotChain(t *testing.T, extraBalances map[string]string) (blockchain.Blockchain, actpool.ActPool, config.Config) {
	r := require.New(t)
	cfg := config.Default
	cfg.Chain.EnableAsyncIndexWrite = false
	cfg.Genesis.EnableGravityChainVoting = false
	cfg.Genesis.InitBalanceMap = map[string]string{identityset.Address(28).String(): "100000000000000000000000"}
	for addr, bal := range extraBalances {
		cfg.Genesis.InitBalanceMap[addr] = bal
	}
	// every fork up to Yap Beta from height 1, as on mainnet; IIP-59 off
	cfg.Genesis.YapBetaBlockHeight = 1
	cfg.Genesis.ZanzibarBlockHeight = math.MaxUint64
	cfg.Genesis.ZanzibarBetaBlockHeight = math.MaxUint64
	cfg.Genesis.ZanzibarGammaBlockHeight = math.MaxUint64
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)
	cfg.Genesis.Delegates = []genesis.Delegate{{
		OperatorAddrStr: cfg.Chain.ProducerAddress()[0].String(),
		RewardAddrStr:   identityset.Address(27).String(),
		VotesStr:        "10",
	}}

	registry := protocol.NewRegistry()
	r.NoError(account.NewProtocol(rewarding.DepositGas).Register(registry))
	r.NoError(rolldpos.NewProtocol(
		cfg.Genesis.NumCandidateDelegates, cfg.Genesis.NumDelegates, cfg.Genesis.NumSubEpochs,
	).Register(registry))
	factoryCfg := factory.GenerateConfig(cfg.Chain, cfg.Genesis)
	sf, err := factory.NewStateDB(factoryCfg, db.NewMemKVStore(), factory.RegistryStateDBOption(registry))
	r.NoError(err)
	genericValidator := protocol.NewGenericValidator(sf, accountutil.AccountState)
	ap, err := actpool.NewActPool(cfg.Genesis, sf, cfg.ActPool)
	r.NoError(err)
	t.Cleanup(func() { r.NoError(ap.Stop(context.Background())) })
	ap.AddActionEnvelopeValidators(genericValidator)
	store, err := filedao.NewFileDAOInMemForTest()
	r.NoError(err)
	dao := blockdao.NewBlockDAOWithIndexersAndCache(store, []blockdao.BlockIndexer{sf}, cfg.DB.MaxCacheSize)
	bc := blockchain.NewBlockchain(
		cfg.Chain, cfg.Genesis, dao, factory.NewMinter(sf, ap),
		blockchain.BlockValidatorOption(block.NewValidator(sf, genericValidator)),
	)
	r.NotNil(bc)
	r.NoError(rewarding.NewProtocol(cfg.Genesis.Rewarding).Register(registry))
	r.NoError(execution.NewProtocol(dao.GetBlockHash, rewarding.DepositGas, fakeGetBlockTime, nil).Register(registry))
	r.NoError(poll.NewLifeLongDelegatesProtocol(cfg.Genesis.Delegates).Register(registry))
	ctx := genesis.WithGenesisContext(context.Background(), cfg.Genesis)
	r.NoError(bc.Start(ctx))
	t.Cleanup(func() { r.NoError(bc.Stop(ctx)) })
	r.NoError(sf.Start(ctx))
	return bc, ap, cfg
}
