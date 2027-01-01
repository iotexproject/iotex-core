package evm

import (
	"context"

	"github.com/ethereum/go-ethereum/common"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

type (
	helperContextKey struct{}

	tracerContextKey struct{}

	// IsBlackListedFunc is the callback function to check if an address is blacklisted
	IsBlackListedFunc func(addr string, height uint64) bool

	// CanSetDelegationFunc validates whether sender may install an EIP-7851
	// permanent delegation (0xef0101) to target (e.g., blocking accounts that
	// own native staking buckets, hold candidate roles, or hold unclaimed rewards).
	CanSetDelegationFunc func(ctx context.Context, sr protocol.StateReader, sender, target common.Address) error

	// HelperContext is the context for EVM helper
	HelperContext struct {
		GetBlockHash     GetBlockHash
		GetBlockTime     GetBlockTime
		DepositGasFunc   protocol.DepositGas
		IsBlackListed    IsBlackListedFunc
		CanSetDelegation CanSetDelegationFunc
	}
	// TracerContext is the context for EVM tracer
	TracerContext struct {
		CaptureTx func([]byte, *action.Receipt)
	}
)

// WithHelperCtx returns a new context with helper context
func WithHelperCtx(ctx context.Context, hctx HelperContext) context.Context {
	return context.WithValue(ctx, helperContextKey{}, hctx)
}

// mustGetHelperCtx returns the helper context from the context
func mustGetHelperCtx(ctx context.Context) HelperContext {
	hc, ok := ctx.Value(helperContextKey{}).(HelperContext)
	if !ok {
		log.S().Panic("Miss evm helper context")
	}
	return hc
}

// WithTracerCtx returns a new context with tracer context
func WithTracerCtx(ctx context.Context, tctx TracerContext) context.Context {
	return context.WithValue(ctx, tracerContextKey{}, tctx)
}

// GetTracerCtx returns the tracer context from the context
func GetTracerCtx(ctx context.Context) (TracerContext, bool) {
	tc, ok := ctx.Value(tracerContextKey{}).(TracerContext)
	return tc, ok
}
