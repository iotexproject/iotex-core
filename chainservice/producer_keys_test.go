// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/consensus"
	"github.com/iotexproject/iotex-core/v2/nodeinfo"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_nodeinfo"
)

type keyUpdateConsensus struct {
	consensus.Consensus
	updated chan crypto.PrivateKey
}

func (c *keyUpdateConsensus) UpdateProducerKeys(keys []crypto.PrivateKey) error {
	c.updated <- keys[0]
	return nil
}

type waitingPrivateKey struct {
	crypto.PrivateKey
	once             sync.Once
	entered, release chan struct{}
}

func (k *waitingPrivateKey) PublicKey() crypto.PublicKey {
	k.once.Do(func() {
		close(k.entered)
		<-k.release
	})
	return k.PrivateKey.PublicKey()
}

func TestProducerKeyUpdatesAreSerialized(t *testing.T) {
	cfg := nodeinfo.DefaultConfig
	cfg.DisableBroadcastNodeInfo = true
	ctrl := gomock.NewController(t)
	chain := mock_nodeinfo.NewMockchain(ctrl)
	transmitter := mock_nodeinfo.NewMocktransmitter(ctrl)
	dm := nodeinfo.NewInfoManager(&cfg, transmitter, chain, time.Second)
	c := &keyUpdateConsensus{updated: make(chan crypto.PrivateKey, 2)}
	cs := &ChainService{consensus: c, nodeInfoManager: dm}
	first := &waitingPrivateKey{
		PrivateKey: identityset.PrivateKey(0),
		entered:    make(chan struct{}), release: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(first.release) })
	defer release()
	second := identityset.PrivateKey(1)
	done := make(chan error, 2)
	go func() { done <- cs.UpdateProducerKeys([]crypto.PrivateKey{first}) }()
	<-first.entered
	require.Same(t, first, <-c.updated)
	go func() { done <- cs.UpdateProducerKeys([]crypto.PrivateKey{second}) }()
	select {
	case <-c.updated:
		t.Fatal("second update ran before the first completed")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	require.Equal(t, second, <-c.updated)
	chain.EXPECT().TipHeight().Return(uint64(0))
	transmitter.EXPECT().UnicastOutbound(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ peer.AddrInfo, msg proto.Message) error {
			require.Equal(t, second.PublicKey().Address().String(), msg.(*iotextypes.NodeInfo).Info.Address)
			return nil
		},
	)
	require.NoError(t, dm.HandleNodeInfoRequest(context.Background(), peer.AddrInfo{}))
}
