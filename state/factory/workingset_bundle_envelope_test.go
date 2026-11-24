// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestMintBundlePreservesContainer(t *testing.T) {
	for _, amount := range []string{"0", "1"} {
		t.Run(amount, func(t *testing.T) {
			proposer, validator, ctx := newPoisonMintEnv(t, &poisonProtocol{bad: map[string]bool{}}, false, context.Background(), withStaking)
			c := &capChain{t: t, cfg: proposer.(*stateDB).cfg}
			deposit, err := action.NewDepositToStake(1, amount, nil)
			require.NoError(t, err)
			selp := c.container(identityset.Address(26), 1, deposit)
			want := proto.Clone(selp.Proto())
			ap := bundleActPool(t, selp)
			for range 2 {
				blk, err := proposer.Mint(ctx, ap, identityset.PrivateKey(27))
				require.NoError(t, err)
				if amount == "0" {
					require.Empty(t, blk.Actions)
				} else {
					require.Len(t, blk.Actions, 1)
					require.NotSame(t, selp, blk.Actions[0])
					require.EqualValues(t, iotextypes.Encoding_ETHEREUM_EIP155, blk.Actions[0].Encoding())
				}
				require.EqualValues(t, iotextypes.Encoding_TX_CONTAINER, selp.Encoding())
				require.True(t, proto.Equal(want, selp.Proto()))
				require.NoError(t, validator.Validate(ctx, blk))
			}
		})
	}
}
