// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

// ExecuteContract debits the sender's gas fee in the state manager through
// DepositGasFunc and then commits the contract cache. Every node reports,
// without changing any result, an execution whose sender is also committed
// from the contract cache. Block producers hold such actions back from their
// drafts (see the mint in state/factory).

var (
	_originWrittenBackMtc = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_evm_origin_written_back_total",
			Help: "Number of contract executions whose sender account is committed from the contract cache, by phase: mint (block production), process (block validation and sync), simulate (API calls)",
		},
		[]string{"phase"},
	)
	// count the executions above per logged phase, so that only the first
	// few, then every power of two, are logged; simulations are counted but
	// not logged
	_originWrittenBackMintLogs, _originWrittenBackProcessLogs atomic.Uint64
)

func init() {
	prometheus.MustRegister(_originWrittenBackMtc)
}

type blockProductionCtxKey struct{}

// WithBlockProductionCtx marks ctx as running an action for a draft block the
// node is producing. It enables local execution observations, including the
// gas charge for a FrameTx that the draft discards.
func WithBlockProductionCtx(ctx context.Context) context.Context {
	return context.WithValue(ctx, blockProductionCtxKey{}, struct{}{})
}

func isBlockProduction(ctx context.Context) bool {
	_, ok := ctx.Value(blockProductionCtxKey{}).(struct{})
	return ok
}

// cachedContractWrittenBack reports whether addr is in the contract cache
// and CommitContracts will write it back to the state.
func (stateDB *StateDBAdapter) cachedContractWrittenBack(addr common.Address) bool {
	c, ok := stateDB.cachedContract[addr]
	return ok && stateDB.writesBack(addr, c)
}

// observeOriginWrittenBack counts and logs, without changing any result, an
// execution whose sender CommitContracts is about to commit from the contract
// cache. On the block validation path this means a producer included such an
// action, which this node accepts unchanged: it is only reported.
func observeOriginWrittenBack(ctx context.Context, db stateDB, ps *Params) {
	c, ok := db.(interface {
		cachedContractWrittenBack(common.Address) bool
	})
	if !ok || !c.cachedContractWrittenBack(ps.txCtx.Origin) {
		return
	}
	var (
		phase string
		logs  *atomic.Uint64
	)
	switch {
	case isBlockProduction(ctx):
		phase, logs = "mint", &_originWrittenBackMintLogs
	case ps.actionCtx.ReadOnly || ps.blkCtx.Simulate:
		phase = "simulate"
	default:
		phase, logs = "process", &_originWrittenBackProcessLogs
	}
	_originWrittenBackMtc.WithLabelValues(phase).Inc()
	if logs == nil {
		return
	}
	n := logs.Add(1)
	if n > 16 && n&(n-1) != 0 {
		return
	}
	fields := []zap.Field{
		zap.String("phase", phase),
		zap.Uint64("height", ps.blkCtx.BlockHeight),
		log.Hex("action", ps.actionCtx.ActionHash[:]),
		zap.String("sender", ps.actionCtx.Caller.String()),
		zap.Uint64("occurrences", n),
	}
	if phase == "mint" {
		// the mint holds these actions back; reaching here means that check
		// missed one
		log.T(ctx).Error("draft action whose sender is committed from the contract cache", fields...)
		return
	}
	log.T(ctx).Error("block includes an action whose sender is committed from the contract cache", fields...)
}
