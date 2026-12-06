// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"bytes"
	"context"
	"crypto/tls"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	p2plib "github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func newTestSLHDSAKey(t *testing.T, seedByte byte) *signer.PrivateKey {
	t.Helper()
	seeds := bytes.Repeat([]byte{seedByte}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	sk, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seeds)
	require.NoError(t, err)
	return sk
}

func TestStrictPQTLSWithSLHDSAExporterMutualAuth(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	skA := newTestSLHDSAKey(t, 0x11)
	skB := newTestSLHDSAKey(t, 0x22)
	pubA := skA.PublicKey().Bytes()
	pubB := skB.PublicKey().Bytes()

	var (
		mu         sync.Mutex
		bcRecvOnB  []*iotextypes.ConsensusMessage
		uniRecvOnA []*iotextypes.ConsensusMessage
		uniRecvOnB []*iotextypes.ConsensusMessage
	)

	noopValidate := func(proto.Message) (bool, error) { return false, nil }
	noopBroadcast := func(context.Context, uint32, string, proto.Message) {}
	noopUnicast := func(context.Context, uint32, peer.AddrInfo, proto.Message) {}

	agentA := NewAgent(
		Config{
			Host:              "127.0.0.1",
			Port:              0,
			MasterKey:         "pq-tls-validator-a",
			ReconnectInterval: 150 * time.Second,
			MaxPeers:          10,
			MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
			RpcMsgCacheSize:   100,
			RpcDedupCacheSize: 100,
			EnablePQTLS:       true,
			StrictPQTLS:       true,
		},
		1,
		hash.ZeroHash256,
		noopValidate,
		noopBroadcast,
		func(_ context.Context, _ uint32, _ peer.AddrInfo, msg proto.Message) {
			if cm, ok := msg.(*iotextypes.ConsensusMessage); ok {
				mu.Lock()
				uniRecvOnA = append(uniRecvOnA, cm)
				mu.Unlock()
			}
		},
		WithPQIdentityKey(skA),
	)

	// Calling PeerPQIdentity before Start must safely return false.
	_, okBeforeStart := agentA.PeerPQIdentity(peer.ID("12D3KooWNonExistent"))
	r.False(okBeforeStart)

	r.NoError(agentA.Start(ctx))
	t.Cleanup(func() { r.NoError(agentA.Stop(ctx)) })

	addrsA, err := agentA.Self()
	r.NoError(err)
	r.NotEmpty(addrsA)

	agentB := NewAgent(
		Config{
			Host:              "127.0.0.1",
			Port:              0,
			BootstrapNodes:    []string{addrsA[0].String()},
			MasterKey:         "pq-tls-validator-b",
			ReconnectInterval: 150 * time.Second,
			MaxPeers:          10,
			MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
			RpcMsgCacheSize:   100,
			RpcDedupCacheSize: 100,
			EnablePQTLS:       true,
			StrictPQTLS:       true,
		},
		1,
		hash.ZeroHash256,
		noopValidate,
		func(_ context.Context, _ uint32, _ string, msg proto.Message) {
			if cm, ok := msg.(*iotextypes.ConsensusMessage); ok {
				mu.Lock()
				bcRecvOnB = append(bcRecvOnB, cm)
				mu.Unlock()
			}
		},
		func(_ context.Context, _ uint32, _ peer.AddrInfo, msg proto.Message) {
			if cm, ok := msg.(*iotextypes.ConsensusMessage); ok {
				mu.Lock()
				uniRecvOnB = append(uniRecvOnB, cm)
				mu.Unlock()
			}
		},
		WithPQIdentityKey(skB),
	)
	r.NoError(agentB.Start(ctx))
	t.Cleanup(func() { r.NoError(agentB.Stop(ctx)) })

	infoA, err := agentA.Info()
	r.NoError(err)
	infoB, err := agentB.Info()
	r.NoError(err)

	// Verify peer discovery/connection succeeded over X25519MLKEM768 with SLH-DSA-SHA2-192s auth.
	// Note: ConnectedPeers excludes configured bootstrap nodes on the dialing peer, so check agentA.ConnectedPeers
	// and verify PeerPQIdentity on both sides.
	r.NoError(testutil.WaitUntil(50*time.Millisecond, 10*time.Second, func() (bool, error) {
		peersA, errA := agentA.ConnectedPeers()
		_, okA := agentA.PeerPQIdentity(infoB.ID)
		_, okB := agentB.PeerPQIdentity(infoA.ID)
		return errA == nil && len(peersA) >= 1 && okA && okB, nil
	}))

	pqInfoBOnA, ok := agentA.PeerPQIdentity(infoB.ID)
	r.True(ok)
	r.Equal(p2plib.PQTLSProtocolID, pqInfoBOnA.ProtocolID)
	r.Equal(tls.X25519MLKEM768, pqInfoBOnA.CurveID)
	r.True(pqInfoBOnA.PQAuthenticated)
	r.Equal(uint32(pqcrypto.AlgSLHDSA192s), pqInfoBOnA.AlgID)
	r.Equal(pubB, pqInfoBOnA.PQPubKey)
	r.False(pqInfoBOnA.VerifiedAt.IsZero())

	pqInfoAOnB, ok := agentB.PeerPQIdentity(infoA.ID)
	r.True(ok)
	r.Equal(p2plib.PQTLSProtocolID, pqInfoAOnB.ProtocolID)
	r.Equal(tls.X25519MLKEM768, pqInfoAOnB.CurveID)
	r.True(pqInfoAOnB.PQAuthenticated)
	r.Equal(uint32(pqcrypto.AlgSLHDSA192s), pqInfoAOnB.AlgID)
	r.Equal(pubA, pqInfoAOnB.PQPubKey)
	r.False(pqInfoAOnB.VerifiedAt.IsZero())

	// Ensure PQPubKey slice returned is defensively cloned.
	pqInfoBOnA.PQPubKey[0] ^= 0xff
	pqInfoBOnA2, ok := agentA.PeerPQIdentity(infoB.ID)
	r.True(ok)
	r.Equal(pubB, pqInfoBOnA2.PQPubKey)

	// Verify UnicastOutbound delivers real ConsensusMessage with PqEndorsement both ways.
	pqEndorsementUniAB := bytes.Repeat([]byte{0xAB}, 64)
	pqEndorsementUniBA := bytes.Repeat([]byte{0xCD}, 64)

	r.NoError(agentA.UnicastOutbound(ctx, infoB, &iotextypes.ConsensusMessage{
		Height:        101,
		Round:         1,
		PqEndorsement: pqEndorsementUniAB,
	}))
	r.NoError(agentB.UnicastOutbound(ctx, infoA, &iotextypes.ConsensusMessage{
		Height:        102,
		Round:         2,
		PqEndorsement: pqEndorsementUniBA,
	}))

	r.NoError(testutil.WaitUntil(50*time.Millisecond, 5*time.Second, func() (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return len(uniRecvOnB) == 1 && len(uniRecvOnA) == 1, nil
	}))
	mu.Lock()
	r.Equal(uint64(101), uniRecvOnB[0].GetHeight())
	r.Equal(pqEndorsementUniAB, uniRecvOnB[0].GetPqEndorsement())
	r.Equal(uint64(102), uniRecvOnA[0].GetHeight())
	r.Equal(pqEndorsementUniBA, uniRecvOnA[0].GetPqEndorsement())
	mu.Unlock()

	// Verify BroadcastOutbound delivers real ConsensusMessage with PqEndorsement.
	pqEndorsementBC := bytes.Repeat([]byte{0xEF}, 96)
	var round uint32 = 1
	r.NoError(testutil.WaitUntil(100*time.Millisecond, 10*time.Second, func() (bool, error) {
		err := agentA.BroadcastOutbound(ctx, &iotextypes.ConsensusMessage{
			Height:        200,
			Round:         round,
			PqEndorsement: pqEndorsementBC,
		})
		if err != nil {
			return false, err
		}
		round++
		mu.Lock()
		defer mu.Unlock()
		return len(bcRecvOnB) >= 1, nil
	}))

	mu.Lock()
	r.Equal(uint64(200), bcRecvOnB[0].GetHeight())
	r.Equal(pqEndorsementBC, bcRecvOnB[0].GetPqEndorsement())
	mu.Unlock()

	// Verify a classical-only agent (EnablePQTLS: false) is rejected by StrictPQTLS agent.
	classicalAgent := NewAgent(
		Config{
			Host:              "127.0.0.1",
			Port:              0,
			MasterKey:         "classical-only-peer",
			ReconnectInterval: 150 * time.Second,
			MaxPeers:          10,
			MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
			RpcMsgCacheSize:   100,
			RpcDedupCacheSize: 100,
			EnablePQTLS:       false,
			StrictPQTLS:       false,
		},
		1,
		hash.ZeroHash256,
		noopValidate,
		noopBroadcast,
		noopUnicast,
	)
	r.NoError(classicalAgent.Start(ctx))
	t.Cleanup(func() { r.NoError(classicalAgent.Stop(ctx)) })

	classicalInfo, err := classicalAgent.Info()
	r.NoError(err)

	dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
	defer dialCancel()
	err = classicalAgent.UnicastOutbound(dialCtx, infoA, &iotextypes.ConsensusMessage{Height: 300})
	r.Error(err)
	err = agentA.UnicastOutbound(dialCtx, classicalInfo, &iotextypes.ConsensusMessage{Height: 301})
	r.Error(err)

	_, okClassicalOnStrict := agentA.PeerPQIdentity(classicalInfo.ID)
	r.False(okClassicalOnStrict)
	_, okStrictOnClassical := classicalAgent.PeerPQIdentity(infoA.ID)
	r.False(okStrictOnClassical)
}

func TestHybridPQTLSAndDummyAgent(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	dummy := NewDummyAgent()
	_, ok := dummy.PeerPQIdentity(peer.ID("12D3KooWDummy"))
	r.False(ok)

	noopValidate := func(proto.Message) (bool, error) { return false, nil }
	noopBroadcast := func(context.Context, uint32, string, proto.Message) {}
	noopUnicast := func(context.Context, uint32, peer.AddrInfo, proto.Message) {}

	// Hybrid PQ TLS without PQIdentityKey allows fallback to classical peers.
	hybridA := NewAgent(
		Config{
			Host:              "127.0.0.1",
			Port:              0,
			MasterKey:         "hybrid-pq-a",
			ReconnectInterval: 150 * time.Second,
			MaxPeers:          10,
			MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
			RpcMsgCacheSize:   100,
			RpcDedupCacheSize: 100,
			EnablePQTLS:       true,
		},
		2,
		hash.ZeroHash256,
		noopValidate,
		noopBroadcast,
		noopUnicast,
	)
	r.NoError(hybridA.Start(ctx))
	t.Cleanup(func() { r.NoError(hybridA.Stop(ctx)) })

	addrsA, err := hybridA.Self()
	r.NoError(err)

	hybridB := NewAgent(
		Config{
			Host:              "127.0.0.1",
			Port:              0,
			BootstrapNodes:    []string{addrsA[0].String()},
			MasterKey:         "hybrid-pq-b",
			ReconnectInterval: 150 * time.Second,
			MaxPeers:          10,
			MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
			RpcMsgCacheSize:   100,
			RpcDedupCacheSize: 100,
			EnablePQTLS:       true,
		},
		2,
		hash.ZeroHash256,
		noopValidate,
		noopBroadcast,
		noopUnicast,
	)
	r.NoError(hybridB.Start(ctx))
	t.Cleanup(func() { r.NoError(hybridB.Stop(ctx)) })

	infoB, err := hybridB.Info()
	r.NoError(err)
	pqInfo, ok := hybridA.PeerPQIdentity(infoB.ID)
	r.True(ok)
	r.Equal(tls.X25519MLKEM768, pqInfo.CurveID)
	r.False(pqInfo.PQAuthenticated)

	// Classical peer can still communicate with hybridA when StrictPQTLS is false.
	classical := NewAgent(
		Config{
			Host:              "127.0.0.1",
			Port:              0,
			MasterKey:         "hybrid-classical-c",
			ReconnectInterval: 150 * time.Second,
			MaxPeers:          10,
			MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
			RpcMsgCacheSize:   100,
			RpcDedupCacheSize: 100,
			EnablePQTLS:       false,
		},
		2,
		hash.ZeroHash256,
		noopValidate,
		noopBroadcast,
		noopUnicast,
	)
	r.NoError(classical.Start(ctx))
	t.Cleanup(func() { r.NoError(classical.Stop(ctx)) })

	infoA, err := hybridA.Info()
	r.NoError(err)
	infoC, err := classical.Info()
	r.NoError(err)
	r.NoError(classical.UnicastOutbound(ctx, infoA, &iotextypes.ConsensusMessage{Height: 42}))
	_, okC := hybridA.PeerPQIdentity(infoC.ID)
	r.False(okC)
}

func TestPQIdentityKeyFileAndAgentIntegration(t *testing.T) {
	r := require.New(t)
	tmpDir := t.TempDir()

	// 1. Auto-generated with independent CSPRNG seeds and persisted with 0600 mode.
	path1 := filepath.Join(tmpDir, "nested", "val1.pqkey")
	path2 := filepath.Join(tmpDir, "val2.pqkey")

	sk1, err := loadOrGeneratePQIdentityKey(path1)
	r.NoError(err)
	sk2, err := loadOrGeneratePQIdentityKey(path2)
	r.NoError(err)
	r.False(sk1.PublicKey().Equal(sk2.PublicKey()))

	st, err := os.Stat(path1)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), st.Mode().Perm())

	// Reloading from path1 returns the exact same key.
	sk1Loaded, err := loadOrGeneratePQIdentityKey(path1)
	r.NoError(err)
	r.True(sk1.PublicKey().Equal(sk1Loaded.PublicKey()))

	// Concurrent first-time generation on the same path converges on one key.
	concurrentPath := filepath.Join(tmpDir, "concurrent.pqkey")
	const workers = 4
	pubs := make([][]byte, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			sk, loadErr := loadOrGeneratePQIdentityKey(concurrentPath)
			errs[idx] = loadErr
			if sk != nil {
				pubs[idx] = sk.PublicKey().Bytes()
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < workers; i++ {
		r.NoError(errs[i])
		r.Equal(pubs[0], pubs[i])
	}

	// Raw 72-byte seed file is also accepted.
	rawPath := filepath.Join(tmpDir, "raw.pqkey")
	rawSeeds := bytes.Repeat([]byte{0x5A}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	r.NoError(os.WriteFile(rawPath, rawSeeds, 0o600))
	skRaw, err := loadOrGeneratePQIdentityKey(rawPath)
	r.NoError(err)
	expectedRaw, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, rawSeeds)
	r.NoError(err)
	r.True(expectedRaw.PublicKey().Equal(skRaw.PublicKey()))

	// Malformed key file returns an error without overwriting.
	badPath := filepath.Join(tmpDir, "bad.pqkey")
	r.NoError(os.WriteFile(badPath, []byte("not-valid-seed"), 0o600))
	_, err = loadOrGeneratePQIdentityKey(badPath)
	r.Error(err)

	// 2. End-to-end 2-agent handshake driven purely by Config.PQIdentityKeyFile.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	noopValidate := func(proto.Message) (bool, error) { return false, nil }
	noopBroadcast := func(context.Context, uint32, string, proto.Message) {}
	noopUnicast := func(context.Context, uint32, peer.AddrInfo, proto.Message) {}

	keyFileA := filepath.Join(tmpDir, "agentA.pqkey")
	keyFileB := filepath.Join(tmpDir, "agentB.pqkey")

	agentA := NewAgent(
		Config{
			Host:              "127.0.0.1",
			Port:              0,
			MasterKey:         "keyfile-agent-a",
			ReconnectInterval: 150 * time.Second,
			MaxPeers:          10,
			MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
			RpcMsgCacheSize:   100,
			RpcDedupCacheSize: 100,
			EnablePQTLS:       true,
			StrictPQTLS:       true,
			PQIdentityKeyFile: keyFileA,
		},
		3,
		hash.ZeroHash256,
		noopValidate,
		noopBroadcast,
		noopUnicast,
	)
	r.NoError(agentA.Start(ctx))
	t.Cleanup(func() { r.NoError(agentA.Stop(ctx)) })

	addrsA, err := agentA.Self()
	r.NoError(err)

	agentB := NewAgent(
		Config{
			Host:              "127.0.0.1",
			Port:              0,
			BootstrapNodes:    []string{addrsA[0].String()},
			MasterKey:         "keyfile-agent-b",
			ReconnectInterval: 150 * time.Second,
			MaxPeers:          10,
			MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
			RpcMsgCacheSize:   100,
			RpcDedupCacheSize: 100,
			EnablePQTLS:       true,
			StrictPQTLS:       true,
			PQIdentityKeyFile: keyFileB,
		},
		3,
		hash.ZeroHash256,
		noopValidate,
		noopBroadcast,
		noopUnicast,
	)
	r.NoError(agentB.Start(ctx))
	t.Cleanup(func() { r.NoError(agentB.Stop(ctx)) })

	loadedB, err := loadOrGeneratePQIdentityKey(keyFileB)
	r.NoError(err)
	infoB, err := agentB.Info()
	r.NoError(err)

	pqInfo, ok := agentA.PeerPQIdentity(infoB.ID)
	r.True(ok)
	r.True(pqInfo.PQAuthenticated)
	r.Equal(tls.X25519MLKEM768, pqInfo.CurveID)
	r.Equal(loadedB.PublicKey().Bytes(), pqInfo.PQPubKey)
}

func TestVerifyPQPeerExporterSigNegativeCases(t *testing.T) {
	r := require.New(t)
	sk := newTestSLHDSAKey(t, 0x33)
	cfg, err := newPQPeerIdentityConfig(sk)
	r.NoError(err)

	ekm := bytes.Repeat([]byte{0x42}, pqExporterBindingLen)
	sig, err := cfg.Sign(ekm)
	r.NoError(err)

	pid := peer.ID("12D3KooWVerifyTest")
	r.NoError(cfg.Verify(pid, cfg.AlgID, cfg.PubKey, ekm, sig))

	// Empty peerID rejected
	r.Error(cfg.Verify("", cfg.AlgID, cfg.PubKey, ekm, sig))
	// Unsupported algID rejected
	r.Error(cfg.Verify(pid, uint32(pqcrypto.AlgXMSS16_192), cfg.PubKey, ekm, sig))
	// Wrong EKM length rejected
	r.Error(cfg.Verify(pid, cfg.AlgID, cfg.PubKey, ekm[:16], sig))
	// Tampered EKM rejected
	badEKM := bytes.Clone(ekm)
	badEKM[0] ^= 0x01
	r.Error(cfg.Verify(pid, cfg.AlgID, cfg.PubKey, badEKM, sig))
	// Tampered signature rejected
	badSig := bytes.Clone(sig)
	badSig[0] ^= 0x01
	r.Error(cfg.Verify(pid, cfg.AlgID, cfg.PubKey, ekm, badSig))
	// Invalid pubkey rejected
	r.Error(cfg.Verify(pid, cfg.AlgID, cfg.PubKey[:10], ekm, sig))
}
