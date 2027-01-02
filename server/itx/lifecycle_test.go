// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/chainservice"
	"github.com/iotexproject/iotex-core/v2/dispatcher"
	"github.com/iotexproject/iotex-core/v2/p2p"
	"github.com/iotexproject/iotex-core/v2/server/itx/nodestats"
)

type lifecycleAgent struct {
	p2p.Agent
	start func(context.Context) error
	stop  func(context.Context) error
}

func (a *lifecycleAgent) Start(ctx context.Context) error { return a.start(ctx) }
func (a *lifecycleAgent) Stop(ctx context.Context) error  { return a.stop(ctx) }

type lifecycleDispatcher struct {
	dispatcher.Dispatcher
	start func(context.Context) error
	stop  func(context.Context) error
}

func (d *lifecycleDispatcher) Start(ctx context.Context) error { return d.start(ctx) }
func (d *lifecycleDispatcher) Stop(ctx context.Context) error  { return d.stop(ctx) }

func TestStartUnwindsCompletedComponents(t *testing.T) {
	ctx := context.Background()
	want := errors.New("start error")
	cs := &chainservice.ChainService{}
	var componentCtx context.Context
	stops := 0
	s := &Server{
		chainservices: map[uint32]*chainservice.ChainService{1: cs},
		p2pAgent: &lifecycleAgent{
			start: func(ctx context.Context) error { componentCtx = ctx; return nil },
			stop:  func(ctx context.Context) error { require.NoError(t, ctx.Err()); stops++; return nil },
		},
		dispatcher: &lifecycleDispatcher{
			start: func(context.Context) error { return want },
			stop:  func(context.Context) error { t.Fatal("stopped an unstarted dispatcher"); return nil },
		},
	}
	require.ErrorIs(t, s.Start(ctx), want)
	require.Equal(t, 1, stops)
	require.ErrorIs(t, componentCtx.Err(), context.Canceled)
	require.NoError(t, cs.Start(ctx))
	require.NoError(t, cs.Stop(ctx))
}

func TestStopWithUnstartedNodeStats(t *testing.T) {
	for _, stats := range []*nodestats.NodeStats{nil, nodestats.NewNodeStats()} {
		stops := 0
		stop := func(context.Context) error { stops++; return nil }
		s := &Server{
			nodeStats:  stats,
			p2pAgent:   &lifecycleAgent{stop: stop},
			dispatcher: &lifecycleDispatcher{stop: stop},
		}
		require.NoError(t, s.Stop(context.Background()))
		require.Equal(t, 2, stops)
	}
}

func TestStopAggregatesErrorsAndStopsAllComponents(t *testing.T) {
	p2pErr := errors.New("p2p stop error")
	dispErr := errors.New("dispatcher stop error")
	dispStopped := false
	cs := &chainservice.ChainService{}
	s := &Server{
		chainservices: map[uint32]*chainservice.ChainService{1: cs},
		p2pAgent: &lifecycleAgent{
			stop: func(context.Context) error { return p2pErr },
		},
		dispatcher: &lifecycleDispatcher{
			stop: func(context.Context) error { dispStopped = true; return dispErr },
		},
	}
	err := s.Stop(context.Background())
	require.ErrorIs(t, err, p2pErr)
	require.ErrorIs(t, err, dispErr)
	require.True(t, dispStopped, "dispatcher must still be stopped when p2pAgent.Stop fails")
}

func TestChainServicesSnapshot(t *testing.T) {
	cs := &chainservice.ChainService{}
	s := &Server{chainservices: map[uint32]*chainservice.ChainService{1: cs}}
	snapshot := s.chainServicesSnapshot()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			s.mutex.Lock()
			s.chainservices[2] = cs
			delete(s.chainservices, 2)
			s.mutex.Unlock()
		}
	}()
	for range 100 {
		require.Same(t, cs, s.chainServicesSnapshot()[1])
		require.Len(t, snapshot, 1)
	}
	wg.Wait()
}
