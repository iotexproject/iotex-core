// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package execution_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestAtlanticCreatePreStatesDeploysFrameTxExpiryVerifier(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	const fork = uint64(10)
	g.YapBlockHeight = 2
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.AtlanticBlockHeight = fork

	p := execution.NewProtocol(nil, nil, nil, nil)
	reg := protocol.NewRegistry()
	r.NoError(p.Register(reg))

	baseCtx := protocol.WithBlockchainCtx(
		protocol.WithRegistry(genesis.WithGenesisContext(context.Background(), g), reg),
		protocol.BlockchainCtx{EvmNetworkID: 4689},
	)
	sf, err := factory.NewStateDB(factory.DefaultConfig, db.NewMemKVStore(), factory.SkipBlockValidationStateDBOption())
	r.NoError(err)
	r.NoError(sf.Start(baseCtx))
	defer func() { r.NoError(sf.Stop(baseCtx)) }()

	expiryAddr, err := address.FromBytes(execution.FrameTxExpiryVerifierAddress.Bytes())
	r.NoError(err)

	mkCtx := func(h uint64) context.Context {
		return protocol.WithFeatureCtx(protocol.WithBlockCtx(baseCtx, protocol.BlockCtx{
			BlockHeight:    h,
			BlockTimeStamp: time.Unix(1_760_000_000+int64(h)*3, 0),
			Producer:       identityset.Address(1),
			GasLimit:       50_000_000,
		}))
	}

	// At H-1: CreatePreStates MUST NOT deploy FrameTxExpiryVerifier.
	preCtx := mkCtx(fork - 1)
	wsPre, err := sf.WorkingSet(preCtx)
	r.NoError(err)
	r.NoError(p.CreatePreStates(preCtx, wsPre))
	codePre, err := evm.ReadContractCode(preCtx, wsPre, expiryAddr)
	r.NoError(err)
	r.Empty(codePre)
	wsPre.Close()

	// At H (AtlanticBlockHeight): CreatePreStates MUST deploy FrameTxExpiryVerifier.
	postCtx := mkCtx(fork)
	wsPost, err := sf.WorkingSet(postCtx)
	r.NoError(err)
	r.NoError(p.CreatePreStates(postCtx, wsPost))
	codePost, err := evm.ReadContractCode(postCtx, wsPost, expiryAddr)
	r.NoError(err)
	r.Equal(execution.FrameTxExpiryVerifierCode, codePost)
	wsPost.Close()
}
