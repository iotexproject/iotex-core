// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"testing"

	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
)

type callCtxKey struct{}

// TestCallPassesRequestContext checks that eth_call simulates under the
// request's context, so a cancelled request stops its simulation instead of
// running until the simulation timeout.
func TestCallPassesRequestContext(t *testing.T) {
	ctrl := gomock.NewController(t)
	core := NewMockCoreService(ctrl)
	svr := &web3Handler{core, nil, _defaultBatchRequestLimit}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), callCtxKey{}, "request"))
	cancel()
	for _, block := range []string{"latest", "0x1"} {
		t.Run(block, func(t *testing.T) {
			check := func(got context.Context, _ address.Address, _ action.Envelope) (string, *iotextypes.Receipt, error) {
				require.Equal(t, "request", got.Value(callCtxKey{}))
				require.ErrorIs(t, got.Err(), context.Canceled)
				return "", nil, got.Err()
			}
			if block == "latest" {
				core.EXPECT().ReadContract(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(check)
			} else {
				coreWithHeight := NewMockCoreServiceReaderWithHeight(ctrl)
				core.EXPECT().WithHeight(uint64(1)).Return(coreWithHeight)
				coreWithHeight.EXPECT().ReadContract(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(check)
			}
			in := gjson.Parse(`{"params":[{"to":"0x7c13866F9253DEf79e20034eDD011e1d69E67fe5","data":"0x1"},"` + block + `"]}`)
			_, err := svr.call(ctx, &in)
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}
