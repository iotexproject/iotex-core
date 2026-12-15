// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blockchain

import (
	"context"
	"testing"
	"time"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
)

type noopSubscriber struct{}

func (noopSubscriber) ReceiveBlock(*block.Block) error { return nil }

type blockingSubscriber struct {
	entered chan struct{}
	release chan struct{}
}

func (s *blockingSubscriber) ReceiveBlock(*block.Block) error {
	close(s.entered)
	<-s.release
	return nil
}

func TestPubSub_StopWithBlockedSubscriber(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{
		{name: "caller deadline", timeout: 50 * time.Millisecond},
		{name: "default timeout", timeout: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ps := NewPubSub(1).(*pubSub)
			sub := &blockingSubscriber{entered: make(chan struct{}), release: make(chan struct{})}
			t.Cleanup(func() {
				close(sub.release)
				if err := ps.Stop(context.Background()); err != nil {
					t.Error(err)
				}
				ps.wg.Wait()
			})
			if err := ps.AddBlockListener(sub); err != nil {
				t.Fatal(err)
			}
			ps.SendBlockToSubscribers(&block.Block{})
			select {
			case <-sub.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("subscriber did not enter ReceiveBlock")
			}

			ctx := context.Background()
			wait := _pubSubShutdownTimeout
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
				wait = tc.timeout
			}
			stopped := make(chan error, 1)
			go func() { stopped <- ps.Stop(ctx) }()
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(wait + 2*time.Second):
				t.Fatal("Stop did not return within the shutdown timeout")
			}
		})
	}
}

// Regression: a concurrent RemoveBlockListener/Stop closes elem.cancel and lets
// the handler goroutine exit, after which nothing drains pendingBlksBuffer. A
// send in SendBlockToSubscribers must then watch elem.cancel, or it blocks
// forever — and because the caller is commitBlock under the chain write lock,
// that wedges the whole node. This pins the cancel-aware send.
func TestPubSub_SendUnblocksOnCancel(t *testing.T) {
	ps := NewPubSub(1).(*pubSub)

	// an element whose buffer is already full and whose handler has gone away
	elem := &pubSubElem{
		listener:          noopSubscriber{},
		pendingBlksBuffer: make(chan *block.Block, 1),
		cancel:            make(chan interface{}),
	}
	elem.pendingBlksBuffer <- &block.Block{} // fill the (cap 1) buffer
	ps.blocklisteners = append(ps.blocklisteners, elem)

	done := make(chan struct{})
	go func() { defer close(done); ps.SendBlockToSubscribers(&block.Block{}) }()

	// nothing drains the buffer, so the send is parked
	select {
	case <-done:
		t.Fatal("SendBlockToSubscribers returned while the buffer was full and no cancel fired")
	case <-time.After(300 * time.Millisecond):
	}

	// RemoveBlockListener/Stop would close cancel; the parked send must then return
	close(elem.cancel)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("SendBlockToSubscribers did not return after cancel; commitBlock would wedge")
	}
}
