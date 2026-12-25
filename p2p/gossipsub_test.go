// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"crypto/rand"
	"math"
	"net"
	"strconv"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/hash"

	"github.com/iotexproject/iotex-core/v2/testutil"
)

func gsInt(v int) *int                      { return &v }
func gsDur(v time.Duration) *time.Duration  { return &v }
func gsConfig(p p2p.GossipSubParams) Config { cfg := DefaultConfig; cfg.GossipSub = p; return cfg }

// Without gossipSub in the config, go-p2p gets no GossipSub option, so the
// router keeps exactly the parameters it had before.
func TestGossipSubDefaultUnchanged(t *testing.T) {
	r := require.New(t)
	r.False(DefaultConfig.GossipSub.IsSet())
	r.NoError(ValidateGossipSub(DefaultConfig))
	a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, nil, nil, nil).(*agent)
	withDefault := a.hostOptions()
	cfg := applyHostOptions(t, a.hostOptions())
	r.False(cfg.GossipSub.IsSet())
	r.Equal(p2p.DefaultConfig.GossipSub, cfg.GossipSub)

	// with overrides, exactly one more option, carrying exactly those values
	a = NewAgent(gsConfig(p2p.GossipSubParams{D: gsInt(6), Dlo: gsInt(4), Dhi: gsInt(8)}), 1, hash.ZeroHash256, nil, nil, nil).(*agent)
	r.Len(a.hostOptions(), len(withDefault)+1)
	cfg = applyHostOptions(t, a.hostOptions())
	r.Equal(6, *cfg.GossipSub.D)
	r.Equal(4, *cfg.GossipSub.Dlo)
	r.Equal(8, *cfg.GossipSub.Dhi)
	r.Nil(cfg.GossipSub.Dout)
	r.Nil(cfg.GossipSub.Dlazy)
	r.Nil(cfg.GossipSub.HeartbeatInterval)
}

func TestValidateGossipSubAccepts(t *testing.T) {
	for _, p := range []p2p.GossipSubParams{
		{},
		{D: gsInt(6), Dlo: gsInt(4), Dhi: gsInt(8)},
		{D: gsInt(4), Dlo: gsInt(3), Dhi: gsInt(6), Dout: gsInt(1), Dlazy: gsInt(3)},
		{D: gsInt(16), Dlo: gsInt(16), Dhi: gsInt(16), Dout: gsInt(7), Dlazy: gsInt(16)},
		{HeartbeatInterval: gsDur(500 * time.Millisecond)},
		{HeartbeatInterval: gsDur(2 * time.Second)},
		{Dlazy: gsInt(1)},
	} {
		require.NoError(t, ValidateGossipSub(gsConfig(p)), "%+v", p)
	}
}

func TestValidateGossipSubRejects(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params p2p.GossipSubParams
		errMsg string
	}{
		{"d zero", p2p.GossipSubParams{D: gsInt(0)}, "network.gossipSub.d=0 is out of range [1, 16]"},
		{"d negative", p2p.GossipSubParams{D: gsInt(-6)}, "network.gossipSub.d=-6 is out of range [1, 16]"},
		{"dlo zero", p2p.GossipSubParams{Dlo: gsInt(0)}, "network.gossipSub.dlo=0 is out of range"},
		{"dhi negative", p2p.GossipSubParams{Dhi: gsInt(-1)}, "network.gossipSub.dhi=-1 is out of range"},
		{"dout negative", p2p.GossipSubParams{Dout: gsInt(-1)}, "network.gossipSub.dout=-1 is out of range [0, 16]"},
		{"dlazy zero", p2p.GossipSubParams{Dlazy: gsInt(0)}, "network.gossipSub.dlazy=0 is out of range [1, 16]"},
		{"dlo above d", p2p.GossipSubParams{D: gsInt(6), Dlo: gsInt(7), Dhi: gsInt(8)}, "Dlo=7 must not exceed D=6"},
		{"dlo above default d", p2p.GossipSubParams{Dlo: gsInt(7)}, "Dlo=7 must not exceed D=6"},
		{"d above dhi", p2p.GossipSubParams{D: gsInt(9), Dlo: gsInt(4), Dhi: gsInt(8)}, "D=9 must not exceed Dhi=8"},
		{"d above default dhi", p2p.GossipSubParams{D: gsInt(13)}, "D=13 must not exceed Dhi=12"},
		{"dhi below dscore", p2p.GossipSubParams{D: gsInt(3), Dlo: gsInt(2), Dhi: gsInt(3), Dout: gsInt(0)}, "Dhi=3 must be at least Dscore=4"},
		{"dout not below dlo", p2p.GossipSubParams{D: gsInt(10), Dlo: gsInt(3), Dhi: gsInt(12), Dout: gsInt(3)}, "Dout=3 must be less than Dlo=3"},
		{"dout not below d/2", p2p.GossipSubParams{D: gsInt(4), Dlo: gsInt(3), Dhi: gsInt(8)}, "Dout=2 must be less than D/2=2"},
		{"dout above cap", p2p.GossipSubParams{Dout: gsInt(17)}, "network.gossipSub.dout=17 is out of range"},
		{"d above cap", p2p.GossipSubParams{D: gsInt(17), Dhi: gsInt(17)}, "network.gossipSub.d=17 is out of range [1, 16]"},
		{"dhi above cap", p2p.GossipSubParams{Dhi: gsInt(17)}, "network.gossipSub.dhi=17 is out of range [1, 16]"},
		{"d huge", p2p.GossipSubParams{D: gsInt(1000), Dhi: gsInt(1000)}, "network.gossipSub.d=1000 is out of range [1, 16]"},
		{"dhi max int", p2p.GossipSubParams{Dhi: gsInt(math.MaxInt)}, "network.gossipSub.dhi=" + strconv.Itoa(math.MaxInt) + " is out of range"},
		{"dlazy above cap", p2p.GossipSubParams{Dlazy: gsInt(17)}, "network.gossipSub.dlazy=17 is out of range"},
		{"heartbeat zero", p2p.GossipSubParams{HeartbeatInterval: gsDur(0)}, "network.gossipSub.heartbeatInterval=0s is out of range [500ms, 2s]"},
		{"heartbeat negative", p2p.GossipSubParams{HeartbeatInterval: gsDur(-time.Second)}, "heartbeatInterval=-1s is out of range"},
		{"heartbeat 1ns", p2p.GossipSubParams{HeartbeatInterval: gsDur(time.Nanosecond)}, "heartbeatInterval=1ns is out of range"},
		{"heartbeat too short", p2p.GossipSubParams{HeartbeatInterval: gsDur(499 * time.Millisecond)}, "heartbeatInterval=499ms is out of range"},
		{"heartbeat too long", p2p.GossipSubParams{HeartbeatInterval: gsDur(2*time.Second + 1)}, "heartbeatInterval=2.000000001s is out of range"},
		{"heartbeat max", p2p.GossipSubParams{HeartbeatInterval: gsDur(math.MaxInt64)}, "is out of range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, ValidateGossipSub(gsConfig(tc.params)), tc.errMsg)
		})
	}
}

// The degree cap keeps go-libp2p-pubsub's advice for IDONTWANT: the
// threshold must exceed Dhi times the message ID size, here an Ed25519 peer
// ID (what go-p2p hosts use) plus an 8-byte sequence number.
func TestGossipSubDegreeCapIDontWant(t *testing.T) {
	r := require.New(t)
	_, pub, err := crypto.GenerateEd25519Key(rand.Reader)
	r.NoError(err)
	id, err := peer.IDFromPublicKey(pub)
	r.NoError(err)
	msgIDSize := len(id) + 8
	r.Equal(46, msgIDSize)
	r.Less(_maxGossipSubDegree*msgIDSize, pubsub.GossipSubIDontWantMessageThreshold)
}

// The agent refuses to start with invalid overrides even when config
// validation was skipped, and it does so before binding its port.
func TestAgentStartRejectsInvalidGossipSub(t *testing.T) {
	r := require.New(t)
	cfg := gsConfig(p2p.GossipSubParams{D: gsInt(9), Dlo: gsInt(4), Dhi: gsInt(8)})
	cfg.Host = "127.0.0.1"
	cfg.Port = testutil.RandomPort()
	a := NewAgent(cfg, 1, hash.ZeroHash256, func(proto.Message) (bool, error) { return false, nil }, nil, nil)
	r.ErrorContains(a.Start(context.Background()), "D=9 must not exceed Dhi=8")
	l, err := net.Listen("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	r.NoError(err)
	r.NoError(l.Close())
	r.ErrorIs(a.Stop(context.Background()), ErrAgentNotStarted)
}

// A node with valid overrides starts.
func TestAgentStartWithGossipSubOverrides(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	cfg := gsConfig(p2p.GossipSubParams{D: gsInt(6), Dlo: gsInt(4), Dhi: gsInt(8), HeartbeatInterval: gsDur(500 * time.Millisecond)})
	cfg.Host = "127.0.0.1"
	cfg.Port = testutil.RandomPort()
	a := NewAgent(cfg, 1, hash.ZeroHash256, func(proto.Message) (bool, error) { return false, nil }, nil, nil)
	r.NoError(a.Start(ctx))
	defer func() { r.NoError(a.Stop(ctx)) }()
}
