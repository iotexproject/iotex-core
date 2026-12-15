// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"

	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	mock_apitypes "github.com/iotexproject/iotex-core/v2/test/mock/mock_apiresponder"
)

// eth_unsubscribe cancels only the caller's own subscriptions: not one made
// on another connection, and nothing over plain HTTP.
func TestUnsubscribeOnlyOwnSubscription(t *testing.T) {
	ctrl := gomock.NewController(t)
	core := NewMockCoreService(ctrl)
	core.EXPECT().Track(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return().AnyTimes()
	listener := mock_apitypes.NewMockListener(ctrl)
	core.EXPECT().ChainListener().Return(listener).AnyTimes()
	svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	const id = "0x00112233445566778899aabbccddeeff"
	owner := WithStreamContext(context.Background())
	ownerSC, _ := StreamFromContext(owner)
	ownerSC.AddListener(id)
	req := gjson.Parse(`{"jsonrpc":"2.0","id":1,"method":"eth_unsubscribe","params":["` + id + `"]}`)
	send := func(ctx context.Context) (gjson.Result, error) {
		var out []byte
		w := apitypes.NewResponseWriter(func(resp interface{}) (int, error) {
			var err error
			out, err = json.Marshal(resp)
			return len(out), err
		})
		err := svr.handleWeb3Req(ctx, &req, w)
		return gjson.ParseBytes(out), err
	}

	// over HTTP: an error response for this request only
	resp, err := send(context.Background())
	require.NoError(t, err)
	require.Contains(t, resp.Get("error.message").String(), errHTTPNotSupported.Error())
	// from another WebSocket connection
	resp, err = send(WithStreamContext(context.Background()))
	require.NoError(t, err)
	require.Contains(t, resp.Get("error.message").String(), errListenerNotFound.Error())
	require.True(t, ownerSC.HasListener(id))
	// from the connection that subscribed
	listener.EXPECT().RemoveResponder(id).Return(true, nil).Times(1)
	resp, err = send(owner)
	require.NoError(t, err)
	require.True(t, resp.Get("result").Bool())
	require.False(t, ownerSC.HasListener(id))
}

func TestSubscriptionIDsAreUnpredictable(t *testing.T) {
	gen := newIDGenerator(_idSize)
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := gen.newID()
		require.Len(t, id, 2+2*_idSize)
		require.False(t, seen[id])
		seen[id] = true
	}
}

// Over HTTP, eth_unsubscribe in a batch fails alone; the other requests of
// the batch are still served.
func TestUnsubscribeOverHTTPInBatch(t *testing.T) {
	ctrl := gomock.NewController(t)
	core := NewMockCoreService(ctrl)
	core.EXPECT().Track(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return().AnyTimes()
	core.EXPECT().EVMNetworkID().Return(uint32(4689)).AnyTimes()
	core.EXPECT().ChainListener().Times(0)
	svr := NewWeb3Handler(core, "", _defaultBatchRequestLimit)
	var out []byte
	w := apitypes.NewResponseWriter(func(resp interface{}) (int, error) {
		var err error
		out, err = json.Marshal(resp)
		return len(out), err
	})
	req := `[{"jsonrpc":"2.0","id":1,"method":"net_version","params":[]},` +
		`{"jsonrpc":"2.0","id":2,"method":"eth_unsubscribe","params":["0x01"]},` +
		`{"jsonrpc":"2.0","id":3,"method":"net_version","params":[]}]`
	require.NoError(t, svr.HandlePOSTReq(context.Background(), strings.NewReader(req), w))
	resps := gjson.ParseBytes(out).Array()
	require.Len(t, resps, 3)
	require.Equal(t, "4689", resps[0].Get("result").String())
	require.Contains(t, resps[1].Get("error.message").String(), errHTTPNotSupported.Error())
	require.Equal(t, "4689", resps[2].Get("result").String())
}
