// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package execution_test

import (
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/blockindex"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func newPQRegistryTestChain(t *testing.T, forkHeight uint64) (context.Context, blockchain.Blockchain, factory.Factory, func(int64), func() []byte) {
	t.Helper()
	r := require.New(t)

	cfg := config.Default
	cfg.Genesis = genesis.TestDefault()
	cfg.Genesis.ToBeEnabledBlockHeight = forkHeight
	cfg.Genesis.InitBalanceMap[identityset.Address(27).String()] = unit.ConvertIotxToRau(1000000000).String()
	cfg.Chain.ProducerPrivKey = identityset.PrivateKey(27).HexString()

	registry := protocol.NewRegistry()
	r.NoError(account.NewProtocol(rewarding.DepositGas).Register(registry))
	r.NoError(rolldpos.NewProtocol(cfg.Genesis.NumCandidateDelegates, cfg.Genesis.NumDelegates, cfg.Genesis.NumSubEpochs).Register(registry))

	factoryCfg := factory.GenerateConfig(cfg.Chain, cfg.Genesis)
	sf, err := factory.NewStateDB(factoryCfg, db.NewMemKVStore(), factory.RegistryStateDBOption(registry))
	r.NoError(err)
	ap, err := actpool.NewActPool(cfg.Genesis, sf, cfg.ActPool)
	r.NoError(err)
	indexer, err := blockindex.NewIndexer(db.NewMemKVStore(), hash.ZeroHash256)
	r.NoError(err)
	store, err := filedao.NewFileDAOInMemForTest()
	r.NoError(err)
	dao := blockdao.NewBlockDAOWithIndexersAndCache(store, []blockdao.BlockIndexer{sf, indexer}, cfg.DB.MaxCacheSize)

	ep := execution.NewProtocol(
		dao.GetBlockHash,
		rewarding.DepositGas,
		func(uint64) (time.Time, error) { return time.Now(), nil },
		nil,
	)
	r.NoError(ep.Register(registry))

	bc := blockchain.NewBlockchain(
		cfg.Chain,
		cfg.Genesis,
		dao,
		factory.NewMinter(sf, ap),
		blockchain.BlockValidatorOption(block.NewValidator(
			sf,
			protocol.NewGenericValidator(sf, accountutil.AccountState),
		)),
	)

	ctx := genesis.WithGenesisContext(context.Background(), cfg.Genesis)
	r.NoError(bc.Start(ctx))
	t.Cleanup(func() { r.NoError(bc.Stop(ctx)) })

	pqRegAddr, err := address.FromBytes(evm.PQKeyRegistryAddr.Bytes())
	r.NoError(err)

	readCodeHash := func() []byte {
		accState, err := accountutil.AccountState(ctx, sf, pqRegAddr)
		r.NoError(err)
		return accState.CodeHash
	}
	mintOne := func(ts int64) {
		blk, err := bc.MintNewBlock(time.Unix(ts, 0))
		r.NoError(err)
		r.NoError(bc.CommitBlock(blk))
	}
	return ctx, bc, sf, mintOne, readCodeHash
}

func TestCreatePreStates_DeploysPQKeyRegistryAtForkHeight(t *testing.T) {
	r := require.New(t)
	const forkHeight = uint64(3)
	_, bc, _, mintOne, readCodeHash := newPQRegistryTestChain(t, forkHeight)
	wantCodeHash := crypto.Keccak256(systemcontracts.PQKeyRegistryRuntimeCode)

	// Height 1 & Height 2 (fork - 1): PQKeyRegistry must NOT be deployed.
	mintOne(1000)
	r.Empty(readCodeHash())
	mintOne(1003)
	r.Equal(forkHeight-1, bc.TipHeight())
	r.Empty(readCodeHash())

	// Height 3 (fork): PQKeyRegistry MUST be deployed with exact runtime bytecode.
	mintOne(1006)
	r.Equal(forkHeight, bc.TipHeight())
	r.Equal(wantCodeHash, readCodeHash())

	// Height 4 (fork + 1): PQKeyRegistry remains deployed unchanged.
	mintOne(1009)
	r.Equal(forkHeight+1, bc.TipHeight())
	r.Equal(wantCodeHash, readCodeHash())
}

func TestCreatePreStates_DeploysPQKeyRegistryAtGenesisZero(t *testing.T) {
	r := require.New(t)
	_, bc, _, mintOne, readCodeHash := newPQRegistryTestChain(t, 0)
	wantCodeHash := crypto.Keccak256(systemcontracts.PQKeyRegistryRuntimeCode)

	mintOne(1000)
	r.Equal(uint64(1), bc.TipHeight())
	r.Equal(wantCodeHash, readCodeHash())
}
