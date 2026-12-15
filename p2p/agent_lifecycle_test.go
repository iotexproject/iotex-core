// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"errors"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestConnectBootNodeEmptyAddresses(t *testing.T) {
	p := &agent{cfg: Config{BootstrapNodes: []string{"local"}}}
	require.NoError(t, p.connectBootNode(context.Background()))
}

func TestWaitForBootNodes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		total     int
		connected int
		failed    int
		wantError bool
	}{
		{name: "single connection", total: 1, connected: 1},
		{name: "majority connected", total: 3, connected: 2},
		{name: "majority with failure", total: 4, connected: 3, failed: 1},
		{name: "single failure", total: 1, failed: 1, wantError: true},
		{name: "majority unavailable", total: 3, failed: 2, wantError: true},
		{name: "partial connections", total: 4, connected: 1, failed: 2, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			conn := make(chan struct{}, tc.total)
			connErr := make(chan error, tc.total)
			for i := 0; i < tc.connected; i++ {
				conn <- struct{}{}
			}
			for i := 0; i < tc.failed; i++ {
				connErr <- errors.New("connection failed")
			}
			err := waitForBootNodes(ctx, tc.total, conn, connErr)
			if tc.wantError {
				require.EqualError(t, err, "failed to connect to enough bootstrap nodes")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestWaitForBootNodesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, waitForBootNodes(ctx, 1, make(chan struct{}), make(chan error)), context.Canceled)
}

func TestExponentialRetryCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	err := exponentialRetry(ctx, func() error {
		calls++
		cancel()
		return errors.New("retry failed")
	}, time.Hour, 8)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)

	err = exponentialRetry(ctx, func() error {
		t.Fatal("unexpected retry")
		return nil
	}, time.Hour, 8)
	require.ErrorIs(t, err, context.Canceled)
}

func TestStartFailureClosesHost(t *testing.T) {
	cfg := DefaultConfig
	cfg.Host = "127.0.0.1"
	cfg.Port = testutil.RandomPort()
	cfg.BootstrapNodes = []string{"/ip4/127.0.0.1/tcp/1"}
	p := NewAgent(cfg, 1, hash.ZeroHash256, nil, nil, nil).(*agent)
	err := p.Start(context.Background())
	if err == nil {
		require.NoError(t, p.Stop(context.Background()))
		t.Fatal("expected bootstrap address error")
	}
	require.Nil(t, p.host)
	require.Nil(t, p.reconnectTask)
	require.Empty(t, p.bootNodeAddr)
	require.ErrorIs(t, p.Stop(context.Background()), ErrAgentNotStarted)

	listener, err := net.Listen("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	require.NoError(t, err)
	require.NoError(t, listener.Close())

	p.cfg.BootstrapNodes = nil
	require.NoError(t, p.Start(context.Background()))
	require.NoError(t, p.Stop(context.Background()))
}

func TestStopWithoutReconnectTask(t *testing.T) {
	require.ErrorIs(t, (&agent{}).Stop(context.Background()), ErrAgentNotStarted)
	host, err := p2p.NewHost(context.Background(), p2p.Port(testutil.RandomPort()), p2p.SecureIO())
	require.NoError(t, err)
	p := &agent{host: host}
	require.NoError(t, p.Stop(context.Background()))
}
