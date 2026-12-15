// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blockchain

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
)

type waitingSubscriber struct {
	entered chan struct{}
	release chan struct{}
}

func (s *waitingSubscriber) ReceiveBlock(*block.Block) error {
	close(s.entered)
	<-s.release
	return nil
}

func TestPubSubStopWaitsForHandlers(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(map[bool]string{false: "registered", true: "removed"}[remove], func(t *testing.T) {
			ps := NewPubSub(1).(*pubSub)
			s := &waitingSubscriber{make(chan struct{}), make(chan struct{})}
			require.NoError(t, ps.AddBlockListener(s))
			ps.SendBlockToSubscribers(&block.Block{})
			<-s.entered
			ps.lock.RLock()
			cancel := ps.blocklisteners[0].cancel
			ps.lock.RUnlock()
			if remove {
				require.NoError(t, ps.RemoveBlockListener(s))
			}
			done := make(chan error, 1)
			go func() { done <- ps.Stop(context.Background()) }()
			require.Eventually(t, func() bool {
				ps.lock.RLock()
				defer ps.lock.RUnlock()
				return ps.stopped
			}, time.Second, time.Millisecond)
			<-cancel
			require.Error(t, ps.AddBlockListener(noopSubscriber{}))
			select {
			case <-done:
				t.Fatal("Stop returned before the handler completed")
			default:
			}
			close(s.release)
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(time.Second):
				t.Fatal("Stop did not join the handler")
			}
			require.NoError(t, ps.Stop(context.Background()))
		})
	}
}

func TestBlockchainStopCancelsDeliveryBeforeLock(t *testing.T) {
	ps := NewPubSub(0).(*pubSub)
	elem := ps.newSubscriber(noopSubscriber{})
	ps.blocklisteners = append(ps.blocklisteners, elem)
	bc := &blockchain{pubSubManager: ps}
	bc.mu.Lock()
	sending := make(chan struct{})
	go func() {
		defer close(sending)
		defer bc.mu.Unlock()
		ps.SendBlockToSubscribers(&block.Block{})
	}()
	stopped := make(chan error, 1)
	go func() { stopped <- bc.Stop(context.Background()) }()
	select {
	case <-sending:
	case <-time.After(time.Second):
		t.Fatal("delivery did not finish")
	}
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Stop did not finish")
	}
}
