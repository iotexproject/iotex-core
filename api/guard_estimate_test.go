// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestEstimateGasBucketGuardPreflight(t *testing.T) {
	bindAct := action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: 7,
		AlgID:       bucketguard.AlgSLHDSA192s,
		PublicKey:   make([]byte, 48),
		AcceptSig:   make([]byte, 16224),
	})
	opAct := action.NewGuardedBucketOp(&bucketguard.GuardedBucketOp{
		BucketIndex:  7,
		Generation:   1,
		Nonce:        0,
		Deadline:     100,
		Op:           bucketguard.OpUnstake,
		AnchorHeight: 10,
		AnchorHash:   make([]byte, 32),
		Sig:          make([]byte, 16224),
		CoSignerSig:  make([]byte, 16224),
	})

	for _, act := range []action.EthCompatibleAction{bindAct, opAct} {
		for _, failure := range []error{nil, bucketguard.ErrGuardSignature, bucketguard.ErrGuardScope, bucketguard.ErrGuardMismatch} {
			t.Run(fmt.Sprintf("%T/%v", act, failure), func(t *testing.T) {
				core := NewMockCoreService(gomock.NewController(t))
				core.EXPECT().ChainID().Return(uint32(1)).AnyTimes()
				core.EXPECT().EVMNetworkID().Return(uint32(1)).AnyTimes()
				gas, err := act.(intrinsicGasCalculator).IntrinsicGas()
				require.NoError(t, err)
				core.EXPECT().EstimateBucketGuardGas(gomock.Any(), gomock.Any(), identityset.Address(3)).DoAndReturn(
					func(_ context.Context, elp action.Envelope, _ address.Address) (uint64, error) {
						require.IsType(t, act, elp.Action())
						require.EqualValues(t, 9, elp.Nonce())
						return gas, failure
					},
				)
				to, err := act.EthTo()
				require.NoError(t, err)
				data, err := act.EthData()
				require.NoError(t, err)
				in := gjson.Parse(fmt.Sprintf(`{"params":[{"from":%q,"to":%q,"nonce":"0x9","data":"0x%s"}]}`,
					identityset.Address(3).Hex(), to.Hex(), hex.EncodeToString(data)))
				handler := &web3Handler{coreService: core}
				result, err := handler.estimateGas(context.Background(), &in)
				if failure != nil {
					require.True(t, errors.Is(err, failure))
				} else {
					require.NoError(t, err)
					require.Equal(t, uint64ToHex(gas), result)
				}
			})
		}
	}
}
