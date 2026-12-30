// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package e2etest

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestTraceMigrateStakeFloorDataGas traces blocks holding a MigrateStake whose
// staking contract call is handed more than its intrinsic gas and less than
// its data floor, one before the next hardfork and one in its activation
// block. TraceStart reports the migration's own top-level frame, so the inner
// call the EVM settles below the floor must not add a second one: the call
// tracer, the flat call tracer and the struct logger each report one failed
// transaction and the gas its receipt charged. The single-transaction trace
// does not serve native actions, before or after the fork.
func TestTraceMigrateStakeFloorDataGas(t *testing.T) {
	r := require.New(t)
	cfg, _, _, _ := traceBlockSetup(t)
	// the migration settlement rides Zanzibar Gamma; the next hardfork is
	// at height 4, where the second migration lands
	cfg.Genesis.ZanzibarBlockHeight = 1
	cfg.Genesis.ZanzibarBetaBlockHeight = 1
	cfg.Genesis.ZanzibarGammaBlockHeight = 1
	const gate = 4
	cfg.Genesis.ToBeEnabledBlockHeight = gate
	const owner, staker = 19, 18
	for _, k := range []int{owner, staker} {
		cfg.Genesis.InitBalanceMap[identityset.Address(k).String()] = unit.ConvertIotxToRau(100000000).String()
	}
	test := newE2ETest(t, cfg)
	defer test.teardown()
	var (
		ctx      = context.Background()
		bc       = test.cs.Blockchain()
		ap       = test.cs.ActionPool()
		gasPrice = big.NewInt(unit.Qev)
		ts       = time.Now()
		chainID  = action.WithChainID(cfg.Chain.ID)
	)
	mint := func(acts ...*action.SealedEnvelope) []*action.Receipt {
		ts = ts.Add(time.Second)
		txs := make([]*actionWithTime, len(acts))
		for i, a := range acts {
			txs[i] = &actionWithTime{a, ts}
		}
		_, receipts, _, err := runTxs(ctx, ap, bc, txs)
		r.NoError(err)
		return receipts
	}
	ownerAddr := identityset.Address(owner).String()
	rcs := mint(mustNoErr(action.SignedCandidateRegister(0, "cand", ownerAddr, ownerAddr, ownerAddr,
		"1200000000000000000000000", 1, true, nil, 1_000_000, gasPrice, identityset.PrivateKey(owner), chainID)))
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcs[0].Status)
	var stakes []*action.SealedEnvelope
	for i := uint64(0); i < 2; i++ {
		stakes = append(stakes, mustNoErr(action.SignedCreateStake(i, "cand", "1000000000000000000000", 1, true, nil,
			1_000_000, gasPrice, identityset.PrivateKey(staker), chainID)))
	}
	var buckets []uint64
	for _, rc := range mint(stakes...) {
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status)
		for _, l := range rc.Logs() {
			if len(l.Topics) > 1 {
				buckets = append(buckets, new(big.Int).SetBytes(l.Topics[1][:]).Uint64())
			}
		}
	}
	r.Len(buckets, 2)

	// the inner call packs 68 bytes: intrinsic gas 16,800, data floor 27,000;
	// it is handed the declared limit less the migration's own 10,000
	for i, bucket := range buckets {
		migrate := mustNoErr(action.SignedMigrateStake(uint64(2+i), bucket, 30_000, gasPrice, identityset.PrivateKey(staker), chainID))
		rc := mint(migrate)[0]
		height := bc.TipHeight()
		r.Equal(uint64(gate-1+i), height)
		r.Equal(uint64(iotextypes.ReceiptStatus_ErrOutOfGas), rc.Status)
		wantGas := action.MigrateStakeBaseIntrinsicGas
		if height >= gate {
			wantGas = migrate.Gas()
		}
		r.Equal(wantGas, rc.GasConsumed, "height %d", height)
		h := mustNoErr(migrate.Hash())
		name := fmt.Sprintf("height %d", height)

		_, err := rpcCall(cfg.API.HTTPPort, "debug_traceTransaction", fmt.Sprintf(`["0x%x",{"tracer":"callTracer"}]`, h[:]))
		r.ErrorContains(err, "the type of action is not supported", name)

		res, err := rpcTraceBlock(t, cfg.API.HTTPPort, height, "callTracer")
		r.NoError(err, name)
		var calls []struct {
			TxHash common.Hash `json:"txHash"`
			Result struct {
				GasUsed hexutil.Uint64 `json:"gasUsed"`
				Error   string         `json:"error"`
				Calls   []any          `json:"calls"`
			} `json:"result"`
		}
		r.NoError(json.Unmarshal(res, &calls), string(res))
		r.Len(calls, 1, string(res)) // system actions are not traced
		r.Equal(common.Hash(h), calls[0].TxHash, string(res))
		r.NotEmpty(calls[0].Result.Error, "%s: %s", name, res)
		r.Equal(wantGas, uint64(calls[0].Result.GasUsed), "%s: %s", name, res)

		res, err = rpcTraceBlock(t, cfg.API.HTTPPort, height, "flatCallTracer")
		r.NoError(err, name)
		var flat []struct {
			TxHash common.Hash `json:"txHash"`
			Result []struct {
				Error  string `json:"error"`
				Result *struct {
					GasUsed hexutil.Uint64 `json:"gasUsed"`
				} `json:"result"`
			} `json:"result"`
		}
		r.NoError(json.Unmarshal(res, &flat), string(res))
		r.Equal(common.Hash(h), flat[0].TxHash, string(res))
		r.NotEmpty(flat[0].Result, string(res))
		r.NotEmpty(flat[0].Result[0].Error, "%s: %s", name, res)

		res, err = rpcTraceBlockStructLogs(cfg.API.HTTPPort, height)
		r.NoError(err, name)
		var logs []struct {
			TxHash common.Hash `json:"txHash"`
			Result struct {
				Gas    uint64 `json:"gas"`
				Failed bool   `json:"failed"`
			} `json:"result"`
		}
		r.NoError(json.Unmarshal(res, &logs), string(res))
		r.Equal(common.Hash(h), logs[0].TxHash, string(res))
		r.True(logs[0].Result.Failed, "%s: %s", name, res)
		r.Equal(wantGas, logs[0].Result.Gas, "%s: %s", name, res)
	}
}
