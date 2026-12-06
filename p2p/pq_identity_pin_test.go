// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	p2plib "github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func testPeerID(t *testing.T, fill byte) peer.ID {
	t.Helper()
	seed := bytes.Repeat([]byte{fill}, 32)
	_, pub, err := crypto.GenerateEd25519Key(bytes.NewReader(seed))
	if err != nil {
		// Fallback to CSPRNG if fixed seed reader is rejected.
		_, pub, err = crypto.GenerateEd25519Key(rand.Reader)
	}
	require.NoError(t, err)
	pid, err := peer.IDFromPublicKey(pub)
	require.NoError(t, err)
	return pid
}

func TestPQPeerVerifierPinsAndTOFUPersistence(t *testing.T) {
	r := require.New(t)
	tmpDir := t.TempDir()
	knownFile := filepath.Join(tmpDir, "pq_known_peers.json")

	pidPinnedPub := testPeerID(t, 0x01)
	pidPinnedFP := testPeerID(t, 0x02)
	pidTOFU := testPeerID(t, 0x03)
	pidUnknown := testPeerID(t, 0x04)

	skPub := newTestSLHDSAKey(t, 0x11)
	skFP := newTestSLHDSAKey(t, 0x22)
	skTOFU := newTestSLHDSAKey(t, 0x33)
	skAttacker := newTestSLHDSAKey(t, 0x44)

	fpPinned := pqKeyFingerprint(uint32(pqcrypto.AlgSLHDSA192s), skFP.PublicKey().Bytes())
	staticPins := map[string]string{
		pidPinnedPub.String(): hex.EncodeToString(skPub.PublicKey().Bytes()),
		pidPinnedFP.String():  "0x" + hex.EncodeToString(fpPinned[:]),
	}

	// Malformed pin rejects at construction.
	_, err := newPQPeerVerifier(map[string]string{"not-a-peer-id": "00"}, false, "")
	r.Error(err)
	_, err = newPQPeerVerifier(map[string]string{pidTOFU.String(): "abcd"}, false, "")
	r.Error(err)

	v, err := newPQPeerVerifier(staticPins, false, knownFile)
	r.NoError(err)

	ekm := bytes.Repeat([]byte{0x77}, pqExporterBindingLen)
	sign := func(sk interface {
		Sign([]byte, []byte) ([]byte, error)
	}) []byte {
		sig, e := sk.Sign([]byte(PQExporterAuthContext), ekm)
		r.NoError(e)
		return sig
	}

	// Matching static pubkey & fingerprint pins succeed.
	r.NoError(v.verify(pidPinnedPub, uint32(pqcrypto.AlgSLHDSA192s), skPub.PublicKey().Bytes(), ekm, sign(skPub)))
	r.NoError(v.verify(pidPinnedFP, uint32(pqcrypto.AlgSLHDSA192s), skFP.PublicKey().Bytes(), ekm, sign(skFP)))

	// Wrong SLH-DSA keypair for pinned peer (even with valid signature!) is rejected.
	r.ErrorContains(
		v.verify(pidPinnedPub, uint32(pqcrypto.AlgSLHDSA192s), skAttacker.PublicKey().Bytes(), ekm, sign(skAttacker)),
		"does not match configured pin",
	)

	// Invalid signature must NOT record a TOFU pin.
	badSig := sign(skAttacker)
	badSig[0] ^= 0xff
	r.Error(v.verify(pidTOFU, uint32(pqcrypto.AlgSLHDSA192s), skAttacker.PublicKey().Bytes(), ekm, badSig))

	// Legitimate first-seen handshake for pidTOFU records & persists pin with 0600 mode.
	r.NoError(v.verify(pidTOFU, uint32(pqcrypto.AlgSLHDSA192s), skTOFU.PublicKey().Bytes(), ekm, sign(skTOFU)))
	st, err := os.Stat(knownFile)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), st.Mode().Perm())

	// Reload verifier from disk: TOFU pin survives restart and blocks classical-key impersonator with attacker PQ key.
	reloaded, err := newPQPeerVerifier(staticPins, false, knownFile)
	r.NoError(err)
	r.NoError(reloaded.verify(pidTOFU, uint32(pqcrypto.AlgSLHDSA192s), skTOFU.PublicKey().Bytes(), ekm, sign(skTOFU)))
	r.ErrorContains(
		reloaded.verify(pidTOFU, uint32(pqcrypto.AlgSLHDSA192s), skAttacker.PublicKey().Bytes(), ekm, sign(skAttacker)),
		"pinned key mismatch",
	)

	// Strict pin allowlist rejects unpinned peers even with valid self-signed SLH-DSA key.
	strictVerifier, err := newPQPeerVerifier(staticPins, true, "")
	r.NoError(err)
	r.NoError(strictVerifier.verify(pidPinnedPub, uint32(pqcrypto.AlgSLHDSA192s), skPub.PublicKey().Bytes(), ekm, sign(skPub)))
	r.ErrorContains(
		strictVerifier.verify(pidUnknown, uint32(pqcrypto.AlgSLHDSA192s), skAttacker.PublicKey().Bytes(), ekm, sign(skAttacker)),
		"not in trusted PQ peer allowlist",
	)

	// Bounded TOFU store preserves existing pins and stops admitting new ones at cap.
	capKnownFile := filepath.Join(tmpDir, "cap_known.json")
	capVerifier, err := newPQPeerVerifier(staticPins, false, capKnownFile)
	r.NoError(err)
	capVerifier.maxTOFUPeers = 2
	pidCap1 := testPeerID(t, 0x05)
	pidCap2 := testPeerID(t, 0x06)
	pidCap3 := testPeerID(t, 0x07)
	// Static pins do not consume TOFU slots.
	r.NoError(capVerifier.verify(pidPinnedPub, uint32(pqcrypto.AlgSLHDSA192s), skPub.PublicKey().Bytes(), ekm, sign(skPub)))
	r.NoError(capVerifier.verify(pidTOFU, uint32(pqcrypto.AlgSLHDSA192s), skTOFU.PublicKey().Bytes(), ekm, sign(skTOFU)))
	r.NoError(capVerifier.verify(pidCap1, uint32(pqcrypto.AlgSLHDSA192s), skAttacker.PublicKey().Bytes(), ekm, sign(skAttacker)))
	// Beyond cap (2), new peers succeed without evicting pidTOFU or growing knownPeers.
	r.NoError(capVerifier.verify(pidCap2, uint32(pqcrypto.AlgSLHDSA192s), skAttacker.PublicKey().Bytes(), ekm, sign(skAttacker)))
	r.NoError(capVerifier.verify(pidCap3, uint32(pqcrypto.AlgSLHDSA192s), skAttacker.PublicKey().Bytes(), ekm, sign(skAttacker)))
	r.Len(capVerifier.knownPeers, 2)
	r.ErrorContains(
		capVerifier.verify(pidTOFU, uint32(pqcrypto.AlgSLHDSA192s), skAttacker.PublicKey().Bytes(), ekm, sign(skAttacker)),
		"pinned key mismatch",
	)
}

func TestP2PPeerPinBlocksClassicalKeyTheft(t *testing.T) {
	r := require.New(t)
	tmpDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	noopValidate := func(proto.Message) (bool, error) { return false, nil }
	noopBroadcast := func(context.Context, uint32, string, proto.Message) {}
	noopUnicast := func(context.Context, uint32, peer.AddrInfo, proto.Message) {}

	keyFileA := filepath.Join(tmpDir, "nodeA", "a.pqkey")
	keyFileB := filepath.Join(tmpDir, "nodeB", "b.pqkey")

	makeAgent := func(masterKey, pqKeyFile string, bootstrap []string, pins map[string]string, strict bool) Agent {
		var opts []Option
		if len(pins) > 0 || strict {
			opts = append(opts, WithPQPeerPins(pins, strict))
		}
		return NewAgent(
			Config{
				Host:              "127.0.0.1",
				Port:              0,
				BootstrapNodes:    bootstrap,
				MasterKey:         masterKey,
				ReconnectInterval: 150 * time.Second,
				MaxPeers:          10,
				MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
				RpcMsgCacheSize:   100,
				RpcDedupCacheSize: 100,
				EnablePQTLS:       true,
				StrictPQTLS:       true,
				PQIdentityKeyFile: pqKeyFile,
			},
			7,
			hash.ZeroHash256,
			noopValidate,
			noopBroadcast,
			noopUnicast,
			opts...,
		)
	}

	// 1. Honest pair A <-> B establishes mutual PQTLS session and persists TOFU pins alongside keyfiles.
	agentA := makeAgent("pin-node-a", keyFileA, nil, nil, false)
	r.NoError(agentA.Start(ctx))
	addrsA, err := agentA.Self()
	r.NoError(err)

	agentB := makeAgent("pin-node-b-victim", keyFileB, []string{addrsA[0].String()}, nil, false)
	r.NoError(agentB.Start(ctx))

	infoB, err := agentB.Info()
	r.NoError(err)
	r.NoError(testutil.WaitUntil(50*time.Millisecond, 10*time.Second, func() (bool, error) {
		info, ok := agentA.PeerPQIdentity(infoB.ID)
		return ok && info.PQAuthenticated, nil
	}))
	r.NoError(agentB.Stop(ctx))
	r.NoError(agentA.Stop(ctx))

	// Known peers pin file was persisted next to keyFileA with 0600 permissions.
	knownFileA := filepath.Join(tmpDir, "nodeA", "pq_known_peers.json")
	st, err := os.Stat(knownFileA)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), st.Mode().Perm())
	rawKnownA, err := os.ReadFile(knownFileA)
	r.NoError(err)
	r.Contains(string(rawKnownA), infoB.ID.String())

	// 2. Restart honest agent A (reloads pq_known_peers.json).
	agentARestarted := makeAgent("pin-node-a", keyFileA, nil, nil, false)
	r.NoError(agentARestarted.Start(ctx))
	t.Cleanup(func() { _ = agentARestarted.Stop(ctx) })
	infoARestarted, err := agentARestarted.Info()
	r.NoError(err)

	// 3. Attacker compromises agentB's classical MasterKey ("pin-node-b-victim")
	// and presents an attacker-generated SLH-DSA keypair: must be REJECTED!
	skEvil := newTestSLHDSAKey(t, 0xEE)
	evilAgent := NewAgent(
		Config{
			Host:              "127.0.0.1",
			Port:              0,
			MasterKey:         "pin-node-b-victim",
			ReconnectInterval: 150 * time.Second,
			MaxPeers:          10,
			MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
			RpcMsgCacheSize:   100,
			RpcDedupCacheSize: 100,
			EnablePQTLS:       true,
			StrictPQTLS:       true,
		},
		7,
		hash.ZeroHash256,
		noopValidate,
		noopBroadcast,
		noopUnicast,
		WithPQIdentityKey(skEvil),
	)
	r.NoError(evilAgent.Start(ctx))
	t.Cleanup(func() { _ = evilAgent.Stop(ctx) })
	evilInfo, err := evilAgent.Info()
	r.NoError(err)
	r.Equal(infoB.ID, evilInfo.ID)

	dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
	defer dialCancel()
	err = evilAgent.UnicastOutbound(dialCtx, infoARestarted, &iotextypes.ConsensusMessage{Height: 1})
	r.Error(err)
	err = agentARestarted.UnicastOutbound(dialCtx, evilInfo, &iotextypes.ConsensusMessage{Height: 2})
	r.Error(err)

	_, ok := agentARestarted.PeerPQIdentity(infoB.ID)
	r.False(ok, "attacker with stolen classical key and rogue SLH-DSA key must not authenticate")
	peers, err := agentARestarted.ConnectedPeers()
	r.NoError(err)
	for _, p := range peers {
		r.NotEqual(infoB.ID, p.ID, "impersonator must not remain connected")
	}

	// 4. StrictPQPeerPins allows static pin of legitimate key while rejecting unpinned peer.
	skVictim, err := loadOrGeneratePQIdentityKey(keyFileB)
	r.NoError(err)
	strictA := makeAgent(
		"pin-strict-a",
		filepath.Join(tmpDir, "strictA", "strict_a.pqkey"),
		nil,
		map[string]string{infoB.ID.String(): hex.EncodeToString(skVictim.PublicKey().Bytes())},
		true,
	)
	r.NoError(strictA.Start(ctx))
	t.Cleanup(func() { _ = strictA.Stop(ctx) })
	strictInfoA, err := strictA.Info()
	r.NoError(err)

	// Unpinned peer fails handshake against strictA.
	unpinnedB := NewAgent(
		Config{
			Host:              "127.0.0.1",
			Port:              0,
			MasterKey:         "pin-unpinned-peer",
			ReconnectInterval: 150 * time.Second,
			MaxPeers:          10,
			MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
			RpcMsgCacheSize:   100,
			RpcDedupCacheSize: 100,
			EnablePQTLS:       true,
			StrictPQTLS:       true,
		},
		7,
		hash.ZeroHash256,
		noopValidate,
		noopBroadcast,
		noopUnicast,
		WithPQIdentityKey(skEvil),
	)
	r.NoError(unpinnedB.Start(ctx))
	t.Cleanup(func() { _ = unpinnedB.Stop(ctx) })
	unpinnedInfo, err := unpinnedB.Info()
	r.NoError(err)

	unpinnedDialCtx, unpinnedCancel := context.WithTimeout(ctx, 2*time.Second)
	defer unpinnedCancel()
	err = unpinnedB.UnicastOutbound(unpinnedDialCtx, strictInfoA, &iotextypes.ConsensusMessage{Height: 3})
	r.Error(err)
	_, okUnpinned := strictA.PeerPQIdentity(unpinnedInfo.ID)
	r.False(okUnpinned)

	// Strict peer pinning without a PQ identity key must fail closed at Start().
	misconfigured := NewAgent(
		Config{
			Host:             "127.0.0.1",
			Port:             0,
			MasterKey:        "pin-no-pq-key",
			MaxPeers:         10,
			MaxMessageSize:   p2plib.DefaultConfig.MaxMessageSize,
			EnablePQTLS:      true,
			StrictPQPeerPins: true,
		},
		7,
		hash.ZeroHash256,
		noopValidate,
		noopBroadcast,
		noopUnicast,
	)
	err = misconfigured.Start(ctx)
	r.ErrorContains(err, "requires a PQ identity key")
}
