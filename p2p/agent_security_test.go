// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	yamux "github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	noise "github.com/libp2p/go-libp2p/p2p/security/noise"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	"github.com/multiformats/go-multiaddr"
	"github.com/multiformats/go-multistream"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	uconfig "go.uber.org/config"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/testingpb"

	"github.com/iotexproject/iotex-core/v2/testutil"
)

// applyHostOptions resolves the go-p2p options built by the agent into the
// go-p2p host config they produce.
func applyHostOptions(t *testing.T, opts []p2p.Option) p2p.Config {
	t.Helper()
	cfg := p2p.DefaultConfig
	for _, opt := range opts {
		require.NoError(t, opt(&cfg))
	}
	return cfg
}

func TestAgentSecurityOptionsWiring(t *testing.T) {
	newAgent := func(cfg Config, opts ...Option) *agent {
		return NewAgent(cfg, 1, hash.ZeroHash256, nil, nil, nil, opts...).(*agent)
	}
	identity := &p2p.PQPeerIdentityConfig{
		AlgID:  7,
		PubKey: []byte{1, 2, 3},
		Sign:   func([]byte) ([]byte, error) { return []byte{1}, nil },
		Verify: func(peer.ID, uint32, []byte, []byte, []byte) error { return nil },
	}

	t.Run("Default", func(t *testing.T) {
		require.False(t, DefaultConfig.DisableNoise)
		cfg := applyHostOptions(t, newAgent(DefaultConfig).hostOptions())
		require.True(t, cfg.SecureIO)
		require.True(t, cfg.Gossip)
		require.False(t, cfg.DisableNoise)
		require.Nil(t, cfg.PQTLS)
	})

	t.Run("DisableNoise", func(t *testing.T) {
		c := DefaultConfig
		c.DisableNoise = true
		cfg := applyHostOptions(t, newAgent(c).hostOptions())
		require.True(t, cfg.SecureIO)
		require.True(t, cfg.DisableNoise)
		require.Nil(t, cfg.PQTLS)
	})

	t.Run("NilPQTLSOptions", func(t *testing.T) {
		cfg := applyHostOptions(t, newAgent(DefaultConfig, WithPQTLSOptions(nil)).hostOptions())
		require.Nil(t, cfg.PQTLS)
	})

	t.Run("PQTLSOptions", func(t *testing.T) {
		opts := &p2p.PQTLSOptions{
			AllowClassicalFallback:   true,
			MaxConcurrentInboundAuth: 8,
			PeerIdentity:             identity,
		}
		a := newAgent(DefaultConfig, WithPQTLSOptions(opts))
		// later changes by the caller must not leak into the agent
		opts.AllowClassicalFallback = false
		opts.MaxConcurrentInboundAuth = 1

		cfg := applyHostOptions(t, a.hostOptions())
		require.True(t, cfg.SecureIO)
		require.False(t, cfg.DisableNoise)
		require.NotNil(t, cfg.PQTLS)
		require.True(t, cfg.PQTLS.AllowClassicalFallback)
		require.Equal(t, 8, cfg.PQTLS.MaxConcurrentInboundAuth)
		require.NotNil(t, cfg.PQTLS.PeerIdentity)
		require.Equal(t, identity.AlgID, cfg.PQTLS.PeerIdentity.AlgID)
		require.Equal(t, identity.PubKey, cfg.PQTLS.PeerIdentity.PubKey)
	})

	t.Run("DisableNoiseWithPQTLSOptions", func(t *testing.T) {
		c := DefaultConfig
		c.DisableNoise = true
		cfg := applyHostOptions(t, newAgent(c, WithPQTLSOptions(&p2p.PQTLSOptions{})).hostOptions())
		require.True(t, cfg.DisableNoise)
		require.NotNil(t, cfg.PQTLS)
		require.False(t, cfg.PQTLS.AllowClassicalFallback)
		require.Nil(t, cfg.PQTLS.PeerIdentity)
	})

	t.Run("InvalidPQTLSOptionsFailStart", func(t *testing.T) {
		c := DefaultConfig
		c.Host = "127.0.0.1"
		c.Port = testutil.RandomPort()
		a := newAgent(c, WithPQTLSOptions(&p2p.PQTLSOptions{MaxConcurrentInboundAuth: -1}))
		err := a.Start(context.Background())
		require.ErrorContains(t, err, "MaxConcurrentInboundAuth")
		require.ErrorIs(t, a.Stop(context.Background()), ErrAgentNotStarted)
	})
}

func TestConfigDisableNoiseYAML(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
		want bool
	}{
		{name: "Unset", yaml: "network:\n  maxPeers: 25\n", want: false},
		{name: "False", yaml: "network:\n  disableNoise: false\n", want: false},
		{name: "True", yaml: "network:\n  disableNoise: true\n", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// mirrors config.New: defaults first, then the operator's file
			provider, err := uconfig.NewYAML(
				uconfig.Static(struct {
					Network Config `yaml:"network"`
				}{DefaultConfig}),
				uconfig.Source(strings.NewReader(tc.yaml)),
			)
			require.NoError(t, err)
			var cfg Config
			require.NoError(t, provider.Get("network").Populate(&cfg))
			require.Equal(t, tc.want, cfg.DisableNoise)
			require.Equal(t, DefaultConfig.Port, cfg.Port)
			require.Equal(t, DefaultConfig.EnableRateLimit, cfg.EnableRateLimit)
		})
	}
}

// securityTestNode is an in-process agent that records the test payloads it receives.
type securityTestNode struct {
	a         *agent
	mu        sync.Mutex
	broadcast map[string]bool
	unicast   map[string]peer.ID
}

func newSecurityTestNode(chainID uint32, masterKey string, bootstrap []string, disableNoise bool, opts ...Option) *securityTestNode {
	cfg := DefaultConfig
	cfg.Host = "127.0.0.1"
	cfg.Port = testutil.RandomPort()
	cfg.MasterKey = masterKey
	cfg.BootstrapNodes = bootstrap
	cfg.DisableNoise = disableNoise
	n := &securityTestNode{
		broadcast: make(map[string]bool),
		unicast:   make(map[string]peer.ID),
	}
	n.a = NewAgent(cfg, chainID, hash.ZeroHash256,
		func(proto.Message) (bool, error) { return false, nil },
		func(_ context.Context, _ uint32, _ string, msg proto.Message) {
			if payload, ok := msg.(*testingpb.TestPayload); ok {
				n.mu.Lock()
				n.broadcast[string(payload.MsgBody)] = true
				n.mu.Unlock()
			}
		},
		func(_ context.Context, _ uint32, from peer.AddrInfo, msg proto.Message) {
			if payload, ok := msg.(*testingpb.TestPayload); ok {
				n.mu.Lock()
				n.unicast[string(payload.MsgBody)] = from.ID
				n.mu.Unlock()
			}
		},
		opts...,
	).(*agent)
	return n
}

func (n *securityTestNode) start(t *testing.T) *securityTestNode {
	t.Helper()
	require.NoError(t, n.a.Start(context.Background()))
	t.Cleanup(func() { require.NoError(t, n.a.Stop(context.Background())) })
	return n
}

func (n *securityTestNode) id() peer.ID { return n.a.host.Info().ID }

func (n *securityTestNode) bootstrapAddr(t *testing.T) []string {
	t.Helper()
	addrs, err := n.a.Self()
	require.NoError(t, err)
	require.NotEmpty(t, addrs)
	return []string{addrs[0].String()}
}

func (n *securityTestNode) tcpAddr(t *testing.T) string {
	t.Helper()
	addrs, err := n.a.Self()
	require.NoError(t, err)
	for _, ma := range addrs {
		ip, err := ma.ValueForProtocol(multiaddr.P_IP4)
		if err != nil {
			continue
		}
		port, err := ma.ValueForProtocol(multiaddr.P_TCP)
		if err != nil {
			continue
		}
		return net.JoinHostPort(ip, port)
	}
	t.Fatalf("no IPv4/TCP address in %v", addrs)
	return ""
}

// requireExchange checks that from reaches to with both a broadcast and a unicast message.
func requireExchange(t *testing.T, from, to *securityTestNode, tag string) {
	t.Helper()
	ctx := context.Background()
	bcast, ucast := "broadcast-"+tag, "unicast-"+tag

	// re-publish until the gossipsub subscriptions of both sides are known
	require.NoError(t, testutil.WaitUntil(200*time.Millisecond, 20*time.Second, func() (bool, error) {
		if err := from.a.BroadcastOutbound(ctx, &testingpb.TestPayload{MsgBody: []byte(bcast)}); err != nil {
			return false, err
		}
		to.mu.Lock()
		defer to.mu.Unlock()
		return to.broadcast[bcast], nil
	}), "broadcast %s not delivered", tag)

	require.NoError(t, from.a.UnicastOutbound(ctx, to.a.host.Info(), &testingpb.TestPayload{MsgBody: []byte(ucast)}))
	require.NoError(t, testutil.WaitUntil(100*time.Millisecond, 20*time.Second, func() (bool, error) {
		to.mu.Lock()
		defer to.mu.Unlock()
		src, ok := to.unicast[ucast]
		return ok && src == from.id(), nil
	}), "unicast %s not delivered", tag)
}

// dialSecurity opens a raw TCP connection to addr and runs multistream-select for proto.
func dialSecurity(addr string, proto protocol.ID) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	selected, err := multistream.SelectOneOf([]protocol.ID{proto}, conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if selected != proto {
		_ = conn.Close()
		return nil, errors.Errorf("unexpected security protocol %s", selected)
	}
	return conn, nil
}

// probeLibp2pTLS completes a libp2p /tls/1.0.0 client handshake against n with
// Go's default key exchange preferences and returns the negotiated TLS state.
func probeLibp2pTLS(t *testing.T, n *securityTestNode) tls.ConnectionState {
	t.Helper()
	conn, err := dialSecurity(n.tcpAddr(t), libp2ptls.ID)
	require.NoError(t, err)
	defer conn.Close()

	key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	identity, err := libp2ptls.NewIdentity(key)
	require.NoError(t, err)
	tlsCfg, _ := identity.ConfigForPeer(n.id())
	tlsCfg.NextProtos = []string{"/yamux/2.0.0", "libp2p"}
	tlsConn := tls.Client(conn, tlsCfg)
	require.NoError(t, tlsConn.HandshakeContext(context.Background()))
	return tlsConn.ConnectionState()
}

func requireHybridPQKeyExchange(t *testing.T, n *securityTestNode) {
	t.Helper()
	state := probeLibp2pTLS(t, n)
	require.Equal(t, uint16(tls.VersionTLS13), state.Version)
	require.Equal(t, tls.X25519MLKEM768, state.CurveID)
}

// newNoiseOnlyHost models a legacy peer that only speaks /noise.
func newNoiseOnlyHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2p.New(
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.Muxer("/yamux/2.0.0", yamux.DefaultTransport),
		libp2p.Security(noise.ID, noise.New),
		libp2p.DisableRelay(),
		libp2p.DisableMetrics(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func connectWithTimeout(h host.Host, info peer.AddrInfo) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return h.Connect(ctx, info)
}

// TestAgentDefaultSecurity covers the default (rolling upgrade) configuration:
// agents prefer /tls/1.0.0, which negotiates X25519MLKEM768, and keep offering
// /noise to peers that have not upgraded.
func TestAgentDefaultSecurity(t *testing.T) {
	const chainID = 4101
	a := newSecurityTestNode(chainID, "default-security-a", nil, false).start(t)
	b := newSecurityTestNode(chainID, "default-security-b", a.bootstrapAddr(t), false).start(t)

	requireExchange(t, b, a, "b-to-a")
	requireExchange(t, a, b, "a-to-b")

	requireHybridPQKeyExchange(t, a)
	requireHybridPQKeyExchange(t, b)
	// default agents do not run /iotex-pqtls/1.0.0
	_, ok := a.a.host.PeerPQIdentity(b.id())
	require.False(t, ok)

	// /noise is still offered for peers that do not speak /tls/1.0.0
	conn, err := dialSecurity(a.tcpAddr(t), noise.ID)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	require.NoError(t, connectWithTimeout(newNoiseOnlyHost(t), a.a.host.Info()))
}

// TestAgentDisableNoise covers network.disableNoise: the node stops offering
// /noise but keeps interoperating with default nodes over /tls/1.0.0.
func TestAgentDisableNoise(t *testing.T) {
	const chainID = 4102
	strict := newSecurityTestNode(chainID, "disable-noise-strict", nil, true).start(t)
	legacy := newSecurityTestNode(chainID, "disable-noise-default", strict.bootstrapAddr(t), false).start(t)

	// /tls/1.0.0 is the only security protocol the two agents have in common
	requireExchange(t, legacy, strict, "default-to-strict")
	requireExchange(t, strict, legacy, "strict-to-default")

	requireHybridPQKeyExchange(t, strict)

	_, err := dialSecurity(strict.tcpAddr(t), noise.ID)
	require.Error(t, err, "/noise must not be offered")
	require.Error(t, connectWithTimeout(newNoiseOnlyHost(t), strict.a.host.Info()))
}

// testPQIdentities maps peer IDs to the post-quantum keys authorized for them.
// ed25519 stands in for a post-quantum signature scheme (e.g. ML-DSA or
// SLH-DSA): go-p2p treats the scheme as opaque and only calls Sign/Verify.
type testPQIdentities struct {
	algID uint32
	pubs  map[peer.ID]ed25519.PublicKey
	privs map[peer.ID]ed25519.PrivateKey
}

func newTestPQIdentities(t *testing.T, masterKeys ...string) *testPQIdentities {
	t.Helper()
	ids := &testPQIdentities{
		algID: 0xED25,
		pubs:  make(map[peer.ID]ed25519.PublicKey),
		privs: make(map[peer.ID]ed25519.PrivateKey),
	}
	for _, mk := range masterKeys {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		id := peerIDForMasterKey(t, mk)
		ids.pubs[id] = pub
		ids.privs[id] = priv
	}
	return ids
}

// peerIDForMasterKey returns the libp2p peer ID go-p2p derives from masterKey.
func peerIDForMasterKey(t *testing.T, masterKey string) peer.ID {
	t.Helper()
	h, err := p2p.NewHost(context.Background(), p2p.HostName("127.0.0.1"), p2p.Port(0), p2p.SecureIO(), p2p.MasterKey(masterKey))
	require.NoError(t, err)
	defer func() { require.NoError(t, h.Close()) }()
	id, err := peer.Decode(h.HostIdentity())
	require.NoError(t, err)
	return id
}

func (ids *testPQIdentities) verify(peerID peer.ID, algID uint32, pubKey, msg, sig []byte) error {
	want, ok := ids.pubs[peerID]
	if !ok {
		return errors.Errorf("no post-quantum key authorized for %s", peerID)
	}
	if algID != ids.algID || !bytes.Equal(want, pubKey) {
		return errors.Errorf("unauthorized post-quantum key for %s", peerID)
	}
	if !ed25519.Verify(want, msg, sig) {
		return errors.New("invalid post-quantum signature")
	}
	return nil
}

func (ids *testPQIdentities) options(t *testing.T, masterKey string, fallback bool) *p2p.PQTLSOptions {
	t.Helper()
	id := peerIDForMasterKey(t, masterKey)
	priv := ids.privs[id]
	require.NotNil(t, priv)
	return &p2p.PQTLSOptions{
		AllowClassicalFallback: fallback,
		PeerIdentity: &p2p.PQPeerIdentityConfig{
			AlgID:  ids.algID,
			PubKey: ids.pubs[id],
			Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(priv, msg), nil },
			Verify: ids.verify,
		},
	}
}

func requirePQAuthenticated(t *testing.T, ids *testPQIdentities, local, remote *securityTestNode) {
	t.Helper()
	info, ok := local.a.host.PeerPQIdentity(remote.id())
	require.True(t, ok)
	require.Equal(t, p2p.PQTLSProtocolID, info.ProtocolID)
	require.Equal(t, tls.X25519MLKEM768, info.CurveID)
	require.True(t, info.PQAuthenticated)
	require.Equal(t, ids.algID, info.AlgID)
	require.Equal(t, []byte(ids.pubs[remote.id()]), info.PQPubKey)
}

// TestAgentPQTLS covers WithPQTLSOptions end to end: agents handshake over
// /iotex-pqtls/1.0.0 with mutual post-quantum peer authentication, in strict
// mode and in dual-stack mode next to a default agent.
func TestAgentPQTLS(t *testing.T) {
	t.Run("Strict", func(t *testing.T) {
		const chainID = 4103
		mkA, mkB := "pqtls-strict-a", "pqtls-strict-b"
		ids := newTestPQIdentities(t, mkA, mkB)
		a := newSecurityTestNode(chainID, mkA, nil, false, WithPQTLSOptions(ids.options(t, mkA, false))).start(t)
		b := newSecurityTestNode(chainID, mkB, a.bootstrapAddr(t), false, WithPQTLSOptions(ids.options(t, mkB, false))).start(t)

		requireExchange(t, b, a, "b-to-a")
		requireExchange(t, a, b, "a-to-b")
		requirePQAuthenticated(t, ids, a, b)
		requirePQAuthenticated(t, ids, b, a)

		// without classical fallback neither /tls/1.0.0 nor /noise is offered
		_, err := dialSecurity(a.tcpAddr(t), libp2ptls.ID)
		require.Error(t, err)
		_, err = dialSecurity(a.tcpAddr(t), noise.ID)
		require.Error(t, err)
		require.Error(t, connectWithTimeout(newNoiseOnlyHost(t), a.a.host.Info()))
	})

	t.Run("DualStackRollingUpgrade", func(t *testing.T) {
		const chainID = 4104
		mkA, mkB := "pqtls-dual-a", "pqtls-dual-b"
		ids := newTestPQIdentities(t, mkA, mkB)
		a := newSecurityTestNode(chainID, mkA, nil, true, WithPQTLSOptions(ids.options(t, mkA, true))).start(t)
		b := newSecurityTestNode(chainID, mkB, a.bootstrapAddr(t), true, WithPQTLSOptions(ids.options(t, mkB, true))).start(t)
		legacy := newSecurityTestNode(chainID, "pqtls-dual-default", a.bootstrapAddr(t), false).start(t)

		// upgraded agents authenticate each other over /iotex-pqtls/1.0.0
		requireExchange(t, b, a, "b-to-a")
		requireExchange(t, a, b, "a-to-b")
		requirePQAuthenticated(t, ids, a, b)
		requirePQAuthenticated(t, ids, b, a)

		// and keep talking to a default agent over /tls/1.0.0
		requireExchange(t, legacy, a, "default-to-a")
		requireExchange(t, a, legacy, "a-to-default")
		_, ok := a.a.host.PeerPQIdentity(legacy.id())
		require.False(t, ok)
		requireHybridPQKeyExchange(t, a)

		_, err := dialSecurity(a.tcpAddr(t), noise.ID)
		require.Error(t, err, "/noise must not be offered with disableNoise")
	})
}
