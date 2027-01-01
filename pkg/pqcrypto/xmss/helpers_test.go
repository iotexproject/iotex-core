// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// testParams returns a test-only parameter set: the XMSS-SHA2_16_192 hash
// functions with tree height h and OID 0 (not a registered OID, and never
// reachable through lookup). Most tests use small heights so that they do
// not build a full 65,536-leaf tree; the reference vectors include h = 4.
func testParams(h int, standby uint64) *params {
	return &params{
		algID:   0xffff,
		oid:     0,
		name:    fmt.Sprintf("test-SHA2_%d_192", h),
		h:       h,
		standby: standby,
	}
}

// seq72 is the reference vectors' seed: byte i is i.
func seq72() []byte {
	s := make([]byte, 3*n)
	for i := range s {
		s[i] = byte(i)
	}
	return s
}

// newTestKey builds a key of p from seed (crypto/rand if nil).
func newTestKey(t testing.TB, p *params, seed []byte, opts *Options) *PrivateKey {
	t.Helper()
	var src io.Reader = rand.Reader
	if seed != nil {
		src = bytes.NewReader(seed)
	}
	k, err := newKey(context.Background(), p, src, opts)
	require.NoError(t, err)
	t.Cleanup(k.Zeroize)
	return k
}

// Reference vector files (testdata/README.md).
type vectorHeader struct {
	Set    string `json:"set"`
	OID    uint32 `json:"oid"`
	Height int    `json:"height"`
	Seed   string `json:"seed"`
	PK     string `json:"pk"`
}

type vectorNeg struct {
	Kind string `json:"kind"`
	Off  int    `json:"off"`
	Xor  byte   `json:"xor"`
	Ref  int    `json:"ref"`
}

type vectorSig struct {
	Idx uint32      `json:"idx"`
	Msg string      `json:"msg"`
	Sig string      `json:"sig"`
	OK  int         `json:"ok"`
	Neg []vectorNeg `json:"neg"`
}

type vectorSet struct {
	vectorHeader
	seed, pk []byte
	sigs     []vectorSig
}

func mustHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

func loadVectors(t testing.TB, file string) *vectorSet {
	t.Helper()
	f, err := os.Open(file)
	require.NoError(t, err)
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	require.True(t, sc.Scan(), "empty vector file")
	var vs vectorSet
	require.NoError(t, json.Unmarshal(sc.Bytes(), &vs.vectorHeader))
	vs.seed = mustHex(t, vs.Seed)
	vs.pk = mustHex(t, vs.PK)
	for sc.Scan() {
		var s vectorSig
		require.NoError(t, json.Unmarshal(sc.Bytes(), &s))
		vs.sigs = append(vs.sigs, s)
	}
	require.NoError(t, sc.Err())
	require.NotEmpty(t, vs.sigs)
	return &vs
}

var (
	full16Once sync.Once
	full16Key  *PrivateKey
	full16Err  error
)

// full16 returns the XMSS-SHA2_16_192 key of the reference seed, building
// the full tree once per test binary. Callers must not Zeroize it and must
// restore its counter if they move it.
func full16(t testing.TB) *PrivateKey {
	t.Helper()
	full16Once.Do(func() {
		full16Key, full16Err = newKey(context.Background(), sha2_16_192, bytes.NewReader(seq72()), nil)
	})
	require.NoError(t, full16Err)
	return full16Key
}

// skipFullTree skips tests that build the full h = 16 tree (65,536 leaves,
// several CPU-seconds, far more under -race or -gcflags=all=-l) in -short
// mode, which is what `ci flow` and `make test` use. The h = 16
// known-answer verification and the small-tree tests still run there, and
// the `xmss` CI job runs the full-tree tests with default flags.
func skipFullTree(t testing.TB) {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a full h = 16 tree; run without -short")
	}
}

// setNext moves the key's leaf counter (and clears the retired flag), so
// tests can sign at chosen leaves of the shared full tree.
func setNext(k *PrivateKey, v uint64) { k.st().state.Store(v) }

// nextLeaf returns the key's next unreserved leaf.
func nextLeaf(k *PrivateKey) uint64 { return k.st().state.Load() & stateCounter }

// testWait bounds every wait for a goroutine a test started, so a
// regression fails that test instead of hanging the package until the
// go test timeout.
const testWait = 10 * time.Second

// barrier holds a Sign call inside testHookBeforeRelease (while it holds
// the key's read lock) until open is called. open is idempotent; tests
// defer it so that a failing test still releases the held call before its
// cleanup zeroizes the key (Zeroize waits for the read lock).
type barrier struct {
	held, release      chan struct{}
	heldOnce, openOnce sync.Once
}

func newBarrier() *barrier {
	return &barrier{held: make(chan struct{}), release: make(chan struct{})}
}

// hold marks the call as held and blocks until open.
func (b *barrier) hold() {
	b.heldOnce.Do(func() { close(b.held) })
	<-b.release
}

func (b *barrier) open() { b.openOnce.Do(func() { close(b.release) }) }

// signResult is the outcome of one Sign call run in a goroutine.
type signResult struct {
	sig []byte
	err error
}

// signAsync runs k.Sign(msg) in a goroutine; the result channel is
// buffered, so the goroutine never blocks on an abandoned test.
func signAsync(k *PrivateKey, msg string) <-chan signResult {
	ch := make(chan signResult, 1)
	go func() {
		sig, err := k.Sign([]byte(msg))
		ch <- signResult{sig, err}
	}()
	return ch
}

// waitFor receives from ch, failing the test after testWait.
func waitFor[T any](t testing.TB, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testWait):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}
