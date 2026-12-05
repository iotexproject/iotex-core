// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"context"
	"math/big"
	"testing"

	"github.com/iotexproject/iotex-address/address"
	"github.com/mohae/deepcopy"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// The action pool built for a node refuses a transfer to a special address
// constant at admission.
func TestActPoolRejectsSpecialAddressAtAdmission(t *testing.T) {
	r := require.New(t)
	cfg := deepcopy.Copy(config.Default).(config.Config)
	cfg.Genesis = genesis.TestDefault()
	builder := NewBuilder(cfg)
	builder.cs.registry = protocol.NewRegistry()
	r.NoError(builder.buildFactory(true))
	// Protocol checks can compare the address as 20 bytes, which a special
	// address does not have; the special-address check must come first.
	r.NoError(builder.cs.registry.Register("panicking", panickingValidator{}))
	r.NoError(builder.buildActionPool())
	t.Cleanup(func() { _ = builder.cs.actpool.Stop(context.Background()) })

	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(100000).SetGasPrice(big.NewInt(1_000_000_000_000)).
		SetAction(action.NewTransfer(big.NewInt(0), address.StakingBucketPoolAddr, nil)).Build()
	selp, err := action.Sign(elp, identityset.PrivateKey(1))
	r.NoError(err)
	ctx := genesis.WithGenesisContext(context.Background(), cfg.Genesis)
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 1})
	ctx = protocol.WithFeatureCtx(ctx)
	r.NotPanics(func() { err = builder.cs.actpool.Add(ctx, selp) })
	r.ErrorIs(err, action.ErrInvalidAct)
	r.ErrorContains(err, "special address")
}

type panickingValidator struct{ protocol.Protocol }

func (panickingValidator) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	panic("protocol validator ran before the special-address check")
}
