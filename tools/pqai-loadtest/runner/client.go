// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	yaml "gopkg.in/yaml.v2"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// EndpointPool manages gRPC connections to one or more iotex-server nodes.
type EndpointPool struct {
	Endpoints    []string
	Conns        []*grpc.ClientConn
	Clients      []iotexapi.APIServiceClient
	ChainID      uint32
	EVMNetworkID uint32
	GenesisHash  [32]byte
	rr           atomic.Uint64
}

// DialEndpoints connects to every configured gRPC endpoint and fetches chain metadata.
func DialEndpoints(ctx context.Context, endpoints []string, insecureConn bool, evmNetworkID uint32) (*EndpointPool, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no gRPC endpoints configured")
	}
	pool := &EndpointPool{
		Endpoints:    append([]string(nil), endpoints...),
		Conns:        make([]*grpc.ClientConn, 0, len(endpoints)),
		Clients:      make([]iotexapi.APIServiceClient, 0, len(endpoints)),
		EVMNetworkID: evmNetworkID,
	}
	for _, ep := range endpoints {
		dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		var opt grpc.DialOption
		if insecureConn {
			opt = grpc.WithTransportCredentials(insecure.NewCredentials())
		} else {
			opt = grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12}))
		}
		conn, err := grpc.DialContext(dctx, ep, grpc.WithBlock(), opt)
		cancel()
		if err != nil {
			pool.Close()
			return nil, fmt.Errorf("dial endpoint %s: %w", ep, err)
		}
		pool.Conns = append(pool.Conns, conn)
		pool.Clients = append(pool.Clients, iotexapi.NewAPIServiceClient(conn))
	}

	meta, err := pool.Clients[0].GetChainMeta(ctx, &iotexapi.GetChainMetaRequest{})
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("get chain meta: %w", err)
	}
	pool.ChainID = meta.GetChainMeta().GetChainID()
	if pool.EVMNetworkID == 0 {
		switch pool.ChainID {
		case 1:
			pool.EVMNetworkID = 4689
		case 2:
			pool.EVMNetworkID = 4690
		default:
			pool.EVMNetworkID = uint32(bunkernet.BunkerNetEVMChainID)
		}
	}
	gh, err := pool.GetGenesisHash(ctx)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("get genesis hash: %w", err)
	}
	pool.GenesisHash = gh
	return pool, nil
}

// Close closes all underlying gRPC connections.
func (p *EndpointPool) Close() {
	for _, c := range p.Conns {
		if c != nil {
			_ = c.Close()
		}
	}
}

// Next returns the next APIServiceClient round-robin.
func (p *EndpointPool) Next() iotexapi.APIServiceClient {
	idx := int((p.rr.Add(1) - 1) % uint64(len(p.Clients)))
	return p.Clients[idx]
}

// GetChainMeta queries GetChainMeta on client 0.
func (p *EndpointPool) GetChainMeta(ctx context.Context) (*iotextypes.ChainMeta, error) {
	resp, err := p.Next().GetChainMeta(ctx, &iotexapi.GetChainMetaRequest{})
	if err != nil {
		return nil, err
	}
	return resp.GetChainMeta(), nil
}

// GetGenesisHash returns the genesis hash via block 1's previous block hash.
func (p *EndpointPool) GetGenesisHash(ctx context.Context) ([32]byte, error) {
	resp, err := p.Clients[0].GetBlockMetas(ctx, &iotexapi.GetBlockMetasRequest{
		Lookup: &iotexapi.GetBlockMetasRequest_ByIndex{
			ByIndex: &iotexapi.GetBlockMetasByIndexRequest{Start: 1, Count: 1},
		},
	})
	if err != nil {
		return [32]byte{}, err
	}
	if len(resp.GetBlkMetas()) == 0 {
		return [32]byte{}, fmt.Errorf("block 1 metadata unavailable")
	}
	return parseHexHash32(resp.GetBlkMetas()[0].GetPreviousBlockHash())
}

// GetBlockHash returns the block hash at height.
func (p *EndpointPool) GetBlockHash(ctx context.Context, height uint64) ([32]byte, error) {
	resp, err := p.Next().GetBlockMetas(ctx, &iotexapi.GetBlockMetasRequest{
		Lookup: &iotexapi.GetBlockMetasRequest_ByIndex{
			ByIndex: &iotexapi.GetBlockMetasByIndexRequest{Start: height, Count: 1},
		},
	})
	if err != nil {
		return [32]byte{}, err
	}
	if len(resp.GetBlkMetas()) == 0 || resp.GetBlkMetas()[0].GetHeight() != height {
		return [32]byte{}, fmt.Errorf("block %d metadata not found", height)
	}
	return parseHexHash32(resp.GetBlkMetas()[0].GetHash())
}

// GetAccount queries account metadata.
func (p *EndpointPool) GetAccount(ctx context.Context, addr string) (*iotextypes.AccountMeta, error) {
	resp, err := p.Next().GetAccount(ctx, &iotexapi.GetAccountRequest{Address: addr})
	if err != nil {
		return nil, err
	}
	return resp.GetAccountMeta(), nil
}

// GetAccountBalance returns the big.Int balance of addr.
func (p *EndpointPool) GetAccountBalance(ctx context.Context, addr string) (*big.Int, error) {
	meta, err := p.GetAccount(ctx, addr)
	if err != nil {
		return nil, err
	}
	bal, ok := new(big.Int).SetString(meta.GetBalance(), 10)
	if !ok {
		return nil, fmt.Errorf("invalid balance %q for %s", meta.GetBalance(), addr)
	}
	return bal, nil
}

// ReadStakingState reads protobuf-encoded staking data via ReadState.
func (p *EndpointPool) ReadStakingState(ctx context.Context, method iotexapi.ReadStakingDataMethod_Name, req *iotexapi.ReadStakingDataRequest, out proto.Message) (uint64, error) {
	return p.ReadStakingStateAtHeight(ctx, method, req, out, 0)
}

// ReadStakingStateAtHeight reads protobuf-encoded staking data from an endpoint
// whose block height is at least minHeight (ignoring minHeight when zero).
func (p *EndpointPool) ReadStakingStateAtHeight(ctx context.Context, method iotexapi.ReadStakingDataMethod_Name, req *iotexapi.ReadStakingDataRequest, out proto.Message, minHeight uint64) (uint64, error) {
	mBytes, err := proto.Marshal(&iotexapi.ReadStakingDataMethod{Method: method})
	if err != nil {
		return 0, err
	}
	rBytes, err := proto.Marshal(req)
	if err != nil {
		return 0, err
	}
	data, h, err := p.readStakingBytesAtHeight(ctx, mBytes, rBytes, minHeight)
	if err != nil {
		return h, err
	}
	if out != nil {
		if err := proto.Unmarshal(data, out); err != nil {
			return 0, err
		}
	}
	return h, nil
}

// ReadStakingRaw reads raw state from staking protocol (e.g. CandidateGuard, EpochCheckpoint).
func (p *EndpointPool) ReadStakingRaw(ctx context.Context, method string, arg []byte) ([]byte, uint64, error) {
	return p.ReadStakingRawAtHeight(ctx, method, arg, 0)
}

// ReadStakingRawAtHeight reads raw staking state from an endpoint whose block
// height is at least minHeight (ignoring minHeight when zero).
func (p *EndpointPool) ReadStakingRawAtHeight(ctx context.Context, method string, arg []byte, minHeight uint64) ([]byte, uint64, error) {
	return p.readStakingBytesAtHeight(ctx, []byte(method), arg, minHeight)
}

func (p *EndpointPool) readStakingBytesAtHeight(ctx context.Context, methodName, arg []byte, minHeight uint64) ([]byte, uint64, error) {
	req := &iotexapi.ReadStateRequest{
		ProtocolID: []byte("staking"),
		MethodName: methodName,
		Arguments:  [][]byte{arg},
	}
	extractHeight := func(resp *iotexapi.ReadStateResponse) uint64 {
		if resp.GetBlockIdentifier() != nil {
			return resp.GetBlockIdentifier().GetHeight()
		}
		return 0
	}
	if minHeight == 0 || len(p.Clients) == 0 {
		resp, err := p.Next().ReadState(ctx, req)
		if err != nil {
			return nil, 0, err
		}
		return resp.GetData(), extractHeight(resp), nil
	}

	start := int(p.rr.Add(1)-1) % len(p.Clients)
	deadline := time.Now().Add(5 * time.Second)
	var bestH uint64
	var lastErr error
	for {
		for i := 0; i < len(p.Clients); i++ {
			c := p.Clients[(start+i)%len(p.Clients)]
			resp, err := c.ReadState(ctx, req)
			if err != nil {
				lastErr = err
				continue
			}
			h := extractHeight(resp)
			if h > bestH {
				bestH = h
			}
			if h >= minHeight {
				return resp.GetData(), h, nil
			}
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return nil, bestH, lastErr
			}
			return nil, bestH, fmt.Errorf("staking read height %d below required %d", bestH, minHeight)
		}
		select {
		case <-ctx.Done():
			return nil, bestH, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ReadContract calls a view method / EVM simulation on an endpoint.
func (p *EndpointPool) ReadContract(ctx context.Context, callerAddr string, to common.Address, data []byte) ([]byte, *iotextypes.Receipt, error) {
	toIo, err := address.FromBytes(to.Bytes())
	if err != nil {
		return nil, nil, err
	}
	if callerAddr == "" {
		callerAddr = address.ZeroAddress
	}
	resp, err := p.Next().ReadContract(ctx, &iotexapi.ReadContractRequest{
		CallerAddress: callerAddr,
		GasLimit:      25_000_000,
		Execution: &iotextypes.Execution{
			Contract: toIo.String(),
			Amount:   "0",
			Data:     data,
		},
	})
	if err != nil {
		return nil, nil, err
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(resp.GetData(), "0x"))
	if err != nil {
		return nil, resp.GetReceipt(), err
	}
	return raw, resp.GetReceipt(), nil
}

// SendSealed submits a pre-signed SealedEnvelope to a specific or round-robin endpoint.
func (p *EndpointPool) SendSealed(ctx context.Context, client iotexapi.APIServiceClient, selp *action.SealedEnvelope) (string, error) {
	if client == nil {
		client = p.Next()
	}
	resp, err := client.SendAction(ctx, &iotexapi.SendActionRequest{Action: selp.Proto()})
	if err != nil {
		return "", err
	}
	return resp.GetActionHash(), nil
}

// WaitReceipt polls GetReceiptByAction until confirmed or timeout.
func (p *EndpointPool) WaitReceipt(ctx context.Context, actHash string, timeout time.Duration) (*iotextypes.Receipt, string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	perCall := min(timeout, 3*time.Second)
	for {
		for _, c := range p.Clients {
			callCtx, callCancel := context.WithTimeout(waitCtx, perCall)
			resp, err := c.GetReceiptByAction(callCtx, &iotexapi.GetReceiptByActionRequest{ActionHash: actHash})
			callCancel()
			if err == nil && resp.GetReceiptInfo() != nil && resp.GetReceiptInfo().GetReceipt() != nil {
				return resp.GetReceiptInfo().GetReceipt(), resp.GetReceiptInfo().GetBlkHash(), nil
			}
			if waitCtx.Err() != nil {
				break
			}
		}
		if waitCtx.Err() != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			return nil, "", fmt.Errorf("receipt timeout for action %s", actHash)
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			return nil, "", fmt.Errorf("receipt timeout for action %s", actHash)
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// FormatTimeoutDiag inspects each endpoint's PendingNonce and actpool membership for a timed-out tx.
func FormatTimeoutDiag(diagCtx context.Context, pool *EndpointPool, addrStr string, nonce uint64, actHash string, epClient iotexapi.APIServiceClient) string {
	if diagCtx.Err() != nil {
		return ""
	}
	var pns []string
	for idx, c := range pool.Clients {
		if diagCtx.Err() != nil {
			break
		}
		dCtx, dCancel := context.WithTimeout(diagCtx, 2*time.Second)
		resp, derr := c.GetAccount(dCtx, &iotexapi.GetAccountRequest{Address: addrStr})
		_, aerr := c.GetActions(dCtx, &iotexapi.GetActionsRequest{
			Lookup: &iotexapi.GetActionsRequest_ByHash{
				ByHash: &iotexapi.GetActionByHashRequest{ActionHash: actHash, CheckPending: true},
			},
		})
		dCancel()
		pn := "?"
		if derr == nil && resp.GetAccountMeta() != nil {
			pn = fmt.Sprintf("%d", resp.GetAccountMeta().GetPendingNonce())
		}
		inPool := "no"
		if aerr == nil {
			inPool = "yes"
		}
		star := ""
		if c == epClient {
			star = "*"
		}
		pns = append(pns, fmt.Sprintf("n%d%s=%s(%s)", idx, star, pn, inPool))
	}
	return fmt.Sprintf("[sender=%s txNonce=%d nodes=%s]", addrStr, nonce, strings.Join(pns, ","))
}

// WaitAllNodesHeight waits until every endpoint in the pool reaches at least minHeight.
func (p *EndpointPool) WaitAllNodesHeight(ctx context.Context, minHeight uint64) error {
	if minHeight == 0 || len(p.Clients) <= 1 {
		return nil
	}
	for {
		allReady := true
		for _, c := range p.Clients {
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			resp, err := c.GetChainMeta(callCtx, &iotexapi.GetChainMetaRequest{})
			cancel()
			if err != nil || resp.GetChainMeta().GetHeight() < minHeight {
				allReady = false
				break
			}
		}
		if allReady {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// CheckConvergence waits for every endpoint to reach at least the highest observed tip
// (and minTargetHeight) and verifies exact block hash & state root agreement there.
func (p *EndpointPool) CheckConvergence(ctx context.Context, minTargetHeight uint64) (ok bool, height uint64, consensusHash string, tips []NodeTip, err error) {
	tips = make([]NodeTip, len(p.Clients))
	targetH := minTargetHeight
	for i, c := range p.Clients {
		metaResp, merr := c.GetChainMeta(ctx, &iotexapi.GetChainMetaRequest{})
		if merr != nil {
			return false, 0, "", tips, fmt.Errorf("endpoint %s GetChainMeta: %w", p.Endpoints[i], merr)
		}
		h := metaResp.GetChainMeta().GetHeight()
		tips[i] = NodeTip{Endpoint: p.Endpoints[i], Height: h}
		if h > targetH {
			targetH = h
		}
	}
	if targetH == 0 {
		return false, 0, "", tips, fmt.Errorf("target cluster height is 0")
	}

	// Wait within ctx for any lagging node to catch up to targetH.
	for {
		allCaughtUp := true
		for i, c := range p.Clients {
			if tips[i].Height >= targetH {
				continue
			}
			metaResp, merr := c.GetChainMeta(ctx, &iotexapi.GetChainMetaRequest{})
			if merr == nil {
				tips[i].Height = metaResp.GetChainMeta().GetHeight()
			}
			if tips[i].Height < targetH {
				allCaughtUp = false
			}
		}
		if allCaughtUp {
			break
		}
		select {
		case <-ctx.Done():
			var lagging []string
			for _, nt := range tips {
				if nt.Height < targetH {
					lagging = append(lagging, fmt.Sprintf("%s@%d", nt.Endpoint, nt.Height))
				}
			}
			return false, targetH, "", tips, fmt.Errorf("lagging nodes failed to reach target height %d: %s", targetH, strings.Join(lagging, ", "))
		case <-time.After(200 * time.Millisecond):
		}
	}

	// Check block hash and state root digest at targetH across every node.
	var refHash, refState string
	allMatch := true
	for i, c := range p.Clients {
		bmResp, berr := c.GetBlockMetas(ctx, &iotexapi.GetBlockMetasRequest{
			Lookup: &iotexapi.GetBlockMetasRequest_ByIndex{
				ByIndex: &iotexapi.GetBlockMetasByIndexRequest{Start: targetH, Count: 1},
			},
		})
		if berr != nil || len(bmResp.GetBlkMetas()) == 0 {
			allMatch = false
			continue
		}
		bm := bmResp.GetBlkMetas()[0]
		tips[i].BlockHash = bm.GetHash()
		tips[i].StateRoot = bm.GetDeltaStateDigest()
		if i == 0 {
			refHash = bm.GetHash()
			refState = bm.GetDeltaStateDigest()
		} else if bm.GetHash() != refHash || bm.GetDeltaStateDigest() != refState {
			allMatch = false
		}
	}
	return allMatch && refHash != "", targetH, refHash, tips, nil
}

// Wallet tracks an ECDSA sender key and thread-safe pending nonce.
type Wallet struct {
	PriKey  crypto.PrivateKey
	Addr    address.Address
	AddrStr string
	EVMAddr common.Address

	mu     sync.Mutex
	sendMu sync.Mutex
	nonce  uint64
}

// NewWallet creates a Wallet from a private key.
func NewWallet(sk crypto.PrivateKey) (*Wallet, error) {
	addr := sk.PublicKey().Address()
	if addr == nil {
		return nil, fmt.Errorf("failed to derive address")
	}
	return &Wallet{
		PriKey:  sk,
		Addr:    addr,
		AddrStr: addr.String(),
		EVMAddr: common.BytesToAddress(addr.Bytes()),
	}, nil
}

// Sync refreshes the wallet's nonce from the highest PendingNonce across cluster endpoints.
func (w *Wallet) Sync(ctx context.Context, p *EndpointPool) error {
	var best uint64
	var lastErr error
	got := false
	for _, c := range p.Clients {
		resp, err := c.GetAccount(ctx, &iotexapi.GetAccountRequest{Address: w.AddrStr})
		if err != nil {
			lastErr = err
			continue
		}
		if pn := resp.GetAccountMeta().GetPendingNonce(); !got || pn > best {
			best = pn
			got = true
		}
	}
	if !got {
		return lastErr
	}
	w.mu.Lock()
	w.nonce = best
	w.mu.Unlock()
	return nil
}

// PopNonce returns the current nonce and increments it under lock.
func (w *Wallet) PopNonce() uint64 {
	w.mu.Lock()
	n := w.nonce
	w.nonce++
	w.mu.Unlock()
	return n
}

// PeekNonce returns the next nonce without advancing it.
func (w *Wallet) PeekNonce() uint64 {
	w.mu.Lock()
	n := w.nonce
	w.mu.Unlock()
	return n
}

// RollbackNonce decrements nonce by 1 if it matches expected+1.
func (w *Wallet) RollbackNonce(used uint64) {
	w.mu.Lock()
	if w.nonce == used+1 {
		w.nonce = used
	}
	w.mu.Unlock()
}

// ActionPayload is satisfied by every concrete action type accepted by EnvelopeBuilder.
type ActionPayload interface {
	IntrinsicGas() (uint64, error)
	SanityCheck() error
	FillAction(*iotextypes.ActionCore)
}

// LockSend serializes PopNonce+Sign+SendSealed per wallet across goroutines.
func (w *Wallet) LockSend()   { w.sendMu.Lock() }
func (w *Wallet) UnlockSend() { w.sendMu.Unlock() }

// SignAndSend builds, signs, submits, and optionally awaits receipt for an action payload.
func SignAndSend(
	ctx context.Context,
	p *EndpointPool,
	w *Wallet,
	act ActionPayload,
	gasLimit uint64,
	gasPrice *big.Int,
	waitReceipt bool,
) (string, *iotextypes.Receipt, time.Duration, error) {
	w.sendMu.Lock()
	nonce := w.PopNonce()
	elp := (&action.EnvelopeBuilder{}).
		SetChainID(p.ChainID).
		SetNonce(nonce).
		SetGasLimit(gasLimit).
		SetGasPrice(gasPrice).
		SetAction(act).
		Build()
	selp, err := action.Sign(elp, w.PriKey)
	if err != nil {
		w.RollbackNonce(nonce)
		w.sendMu.Unlock()
		return "", nil, 0, err
	}
	start := time.Now()
	actHash, err := p.SendSealed(ctx, nil, selp)
	if err != nil {
		// Resync nonce if out of sync; keep rollback for deterministic rejections.
		if strings.Contains(err.Error(), "nonce") || strings.Contains(err.Error(), "Nonce") {
			_ = w.Sync(ctx, p)
		} else {
			w.RollbackNonce(nonce)
		}
		w.sendMu.Unlock()
		return "", nil, time.Since(start), err
	}
	w.sendMu.Unlock()
	if !waitReceipt {
		return actHash, nil, time.Since(start), nil
	}
	rcpt, _, err := p.WaitReceipt(ctx, actHash, 25*time.Second)
	return actHash, rcpt, time.Since(start), err
}

// AdvSettleDuration computes a bounded receipt settlement timeout from BlockInterval.
func AdvSettleDuration(blockInterval time.Duration) time.Duration {
	return max(min(blockInterval*30, 30*time.Second), 20*time.Second)
}

// SubmitValid submits an expected-valid action payload and awaits receipt settlement
// under a bounded timeout once broadcast starts, failing stats on any rejection or
// unresolved receipt.
func SubmitValid(
	ctx context.Context,
	pool *EndpointPool,
	w *Wallet,
	act ActionPayload,
	gas uint64,
	gasPrice *big.Int,
	settleDur time.Duration,
	stats *WorkloadStats,
	label string,
) (*iotextypes.Receipt, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	w.LockSend()
	nonce := w.PopNonce()
	elp := (&action.EnvelopeBuilder{}).
		SetChainID(pool.ChainID).
		SetNonce(nonce).
		SetGasLimit(gas).
		SetGasPrice(gasPrice).
		SetAction(act).
		Build()
	selp, err := action.Sign(elp, w.PriKey)
	if err != nil {
		w.RollbackNonce(nonce)
		w.UnlockSend()
		stats.TxFailed.Add(1)
		stats.RecordError(fmt.Errorf("%s sign: %w", label, err))
		return nil, err
	}
	return submitSealedValidLocked(ctx, pool, w, nonce, selp, settleDur, stats, label)
}

func submitSealedValidLocked(
	ctx context.Context,
	pool *EndpointPool,
	w *Wallet,
	nonce uint64,
	selp *action.SealedEnvelope,
	settleDur time.Duration,
	stats *WorkloadStats,
	label string,
) (*iotextypes.Receipt, error) {
	if ctx.Err() != nil {
		w.RollbackNonce(nonce)
		w.UnlockSend()
		return nil, ctx.Err()
	}
	stats.TxCreated.Add(1)
	start := time.Now()
	epClient := pool.Next()
	rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 5*time.Second)
	actHash, err := pool.SendSealed(rpcCtx, epClient, selp)
	rpcCancel()
	if err != nil {
		if strings.Contains(err.Error(), "nonce") || strings.Contains(err.Error(), "Nonce") {
			syncCtx, syncCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = w.Sync(syncCtx, pool)
			syncCancel()
		} else {
			w.RollbackNonce(nonce)
		}
		w.UnlockSend()
		stats.TxFailed.Add(1)
		stats.RecordError(fmt.Errorf("%s send: %w", label, err))
		return nil, err
	}
	w.UnlockSend()
	stats.TxAccepted.Add(1)
	if settleDur <= 0 {
		settleDur = 20 * time.Second
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), settleDur)
	rcpt, _, rerr := pool.WaitReceipt(waitCtx, actHash, settleDur)
	waitCancel()
	lat := time.Since(start)
	if rerr != nil || rcpt == nil {
		stats.TxFailed.Add(1)
		stats.InvariantFailures.Add(1)
		dCtx, dCancel := context.WithTimeout(context.Background(), 4*time.Second)
		diag := FormatTimeoutDiag(dCtx, pool, w.AddrStr, nonce, actHash, epClient)
		dCancel()
		errOut := fmt.Errorf("%s unresolved receipt (%s) %s: %v", label, actHash, diag, rerr)
		stats.RecordError(errOut)
		return nil, errOut
	}
	stats.TotalGasConsumed.Add(rcpt.GetGasConsumed())
	stats.RecordLatency(lat)
	if rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
		stats.TxConfirmed.Add(1)
		return rcpt, nil
	}
	stats.TxFailed.Add(1)
	stats.RecordError(fmt.Errorf("%s failed status %d: %s", label, rcpt.GetStatus(), rcpt.GetExecutionRevertMsg()))
	return rcpt, nil
}

// isTransportOrCancelErr reports whether err came from context cancellation,
// deadline expiration, or endpoint unavailability rather than deterministic
// validation or execution rejection.
func isTransportOrCancelErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch status.Code(err) {
	case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable:
		return true
	}
	return false
}

// SubmitAdversarial submits an adversarial action expected to reject at ingress
// or fail on-chain. Any accepted or transport-ambiguous submission is tracked
// separately from deterministic validation rejections.
func SubmitAdversarial(
	ctx context.Context,
	pool *EndpointPool,
	w *Wallet,
	act ActionPayload,
	gas uint64,
	gasPrice *big.Int,
	settleDur time.Duration,
	stats *WorkloadStats,
	unexpectedMsg string,
) {
	if ctx.Err() != nil {
		return
	}
	stats.AdversarialSent.Add(1)
	rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 5*time.Second)
	actHash, _, _, err := SignAndSend(rpcCtx, pool, w, act, gas, gasPrice, false)
	rpcCancel()
	if err != nil {
		if isTransportOrCancelErr(err) {
			stats.AdversarialUnresolved.Add(1)
			stats.InvariantFailures.Add(1)
			stats.RecordError(fmt.Errorf("ambiguous transport failure for adversarial %T: %v", act, err))
			return
		}
		stats.AdversarialRejected.Add(1)
		return
	}
	if settleDur <= 0 {
		settleDur = 10 * time.Second
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), settleDur)
	rcpt, _, rerr := pool.WaitReceipt(waitCtx, actHash, settleDur)
	waitCancel()
	if rerr != nil || rcpt == nil {
		stats.AdversarialUnresolved.Add(1)
		stats.InvariantFailures.Add(1)
		stats.RecordError(fmt.Errorf("unresolved adversarial tx %s: %v", actHash, rerr))
		return
	}
	if rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
		stats.AdversarialFailedOnChain.Add(1)
		return
	}
	stats.AdversarialUnexpectedPass.Add(1)
	stats.RecordError(fmt.Errorf("%s (height %d)", unexpectedMsg, rcpt.GetBlkHeight()))
}

// KeyPairsYAML mirrors gentsfaddrs.yaml format.
type KeyPairsYAML struct {
	Pairs []struct {
		PK string `yaml:"pubKey"`
		SK string `yaml:"priKey"`
	} `yaml:"pkPairs"`
}

// LoadWalletsFromFile loads ECDSA wallets from a pkPairs YAML file.
func LoadWalletsFromFile(path string) ([]*Wallet, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var kp KeyPairsYAML
	if err := yaml.Unmarshal(raw, &kp); err != nil {
		return nil, err
	}
	out := make([]*Wallet, 0, len(kp.Pairs))
	for _, pair := range kp.Pairs {
		sk, err := crypto.HexStringToPrivateKey(pair.SK)
		if err != nil {
			return nil, err
		}
		w, err := NewWallet(sk)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, nil
}

// DefaultIdentityWallets builds wallets from identityset indices [start, end).
func DefaultIdentityWallets(start, end int) ([]*Wallet, error) {
	out := make([]*Wallet, 0, end-start)
	for i := start; i < end; i++ {
		w, err := NewWallet(identityset.PrivateKey(i))
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, nil
}

func parseHexHash32(s string) ([32]byte, error) {
	var out [32]byte
	s = strings.TrimPrefix(strings.TrimSpace(s), "0x")
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		h, herr := hash.HexStringToHash256(s)
		if herr == nil {
			return [32]byte(h), nil
		}
		return out, fmt.Errorf("invalid 32-byte hash %q", s)
	}
	copy(out[:], b)
	return out, nil
}
