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

const (
	defaultStartupRPCTimeout    = 12 * time.Second
	defaultRPCCallTimeout       = 3 * time.Second
	defaultStakingReadBudget    = 5 * time.Second
	defaultStakingAttemptBudget = 1500 * time.Millisecond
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

	// Optional test overrides; zero selects production defaults.
	StartupRPCTimeout    time.Duration
	RPCCallTimeout       time.Duration
	StakingReadTimeout   time.Duration
	StakingAttemptBudget time.Duration

	healthMu sync.Mutex
	health   []endpointHealth
}

func (p *EndpointPool) startupTimeout() time.Duration {
	if p != nil && p.StartupRPCTimeout > 0 {
		return p.StartupRPCTimeout
	}
	return defaultStartupRPCTimeout
}

func (p *EndpointPool) rpcCallTimeout() time.Duration {
	if p != nil && p.RPCCallTimeout > 0 {
		return p.RPCCallTimeout
	}
	return defaultRPCCallTimeout
}

func (p *EndpointPool) stakingReadBudget() time.Duration {
	if p != nil && p.StakingReadTimeout > 0 {
		return p.StakingReadTimeout
	}
	return defaultStakingReadBudget
}

func (p *EndpointPool) stakingAttemptBudget() time.Duration {
	if p != nil && p.StakingAttemptBudget > 0 {
		return p.StakingAttemptBudget
	}
	return defaultStakingAttemptBudget
}

type endpointHealth struct {
	failures       uint32
	unhealthyUntil time.Time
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

	meta, err := pool.GetChainMeta(ctx)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("get chain meta: %w", err)
	}
	pool.ChainID = meta.GetChainID()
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

func (p *EndpointPool) ensureHealthLocked() {
	if len(p.health) != len(p.Clients) {
		p.health = make([]endpointHealth, len(p.Clients))
	}
}

func (p *EndpointPool) endpointIndex(client iotexapi.APIServiceClient) int {
	if client == nil {
		return -1
	}
	for i, c := range p.Clients {
		if c == client {
			return i
		}
	}
	return -1
}

func isEndpointHealthyRPCError(ctx context.Context, err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
		return true
	}
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return true
	}
	switch status.Code(err) {
	case codes.NotFound, codes.InvalidArgument, codes.FailedPrecondition, codes.AlreadyExists:
		return true
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted:
		return false
	}
	// Note: coreService.SendAction wraps actpool validation errors with codes.Internal,
	// so treat RPC/deadline timeouts (including expired per-call ctx deadlines) as
	// endpoint degradation while keeping caller cancellations healthy.
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return false
	}
	return true
}

func (p *EndpointPool) recordEndpointOutcome(idx int, healthy bool) {
	if idx < 0 || idx >= len(p.Clients) {
		return
	}
	p.healthMu.Lock()
	p.ensureHealthLocked()
	if healthy {
		p.health[idx].failures = 0
		p.health[idx].unhealthyUntil = time.Time{}
	} else {
		f := p.health[idx].failures + 1
		p.health[idx].failures = f
		shift := min(f-1, uint32(3))
		cooldown := min(30*time.Second, 3*time.Second<<shift)
		p.health[idx].unhealthyUntil = time.Now().Add(cooldown)
	}
	p.healthMu.Unlock()
}

// NextWithIndex returns the next healthy APIServiceClient round-robin along with
// its index, falling back to cooling-down endpoints only if all are degraded.
func (p *EndpointPool) NextWithIndex() (iotexapi.APIServiceClient, int) {
	n := len(p.Clients)
	if n == 0 {
		return nil, -1
	}
	start := int((p.rr.Add(1) - 1) % uint64(n))
	now := time.Now()
	p.healthMu.Lock()
	p.ensureHealthLocked()
	for off := 0; off < n; off++ {
		idx := (start + off) % n
		if !now.Before(p.health[idx].unhealthyUntil) {
			p.healthMu.Unlock()
			return p.Clients[idx], idx
		}
	}
	p.healthMu.Unlock()
	return p.Clients[start], start
}

// Next returns the next healthy APIServiceClient round-robin.
func (p *EndpointPool) Next() iotexapi.APIServiceClient {
	c, _ := p.NextWithIndex()
	return c
}

func (p *EndpointPool) orderedCandidateIndices(preferredIdx int) ([]int, int) {
	n := len(p.Clients)
	if n == 0 {
		return nil, 0
	}
	start := int((p.rr.Add(1) - 1) % uint64(n))
	now := time.Now()
	p.healthMu.Lock()
	p.ensureHealthLocked()
	healthy := make([]int, 0, n)
	unhealthy := make([]int, 0, n)
	prefAdded := false
	if preferredIdx >= 0 && preferredIdx < n {
		if !now.Before(p.health[preferredIdx].unhealthyUntil) {
			healthy = append(healthy, preferredIdx)
		} else {
			unhealthy = append(unhealthy, preferredIdx)
		}
		prefAdded = true
	}
	for off := 0; off < n; off++ {
		idx := (start + off) % n
		if prefAdded && idx == preferredIdx {
			continue
		}
		if !now.Before(p.health[idx].unhealthyUntil) {
			healthy = append(healthy, idx)
		} else {
			unhealthy = append(unhealthy, idx)
		}
	}
	p.healthMu.Unlock()
	return append(healthy, unhealthy...), len(healthy)
}

func cappedAttemptContext(parent context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	if budget <= 0 {
		return parent, func() {}
	}
	if dl, ok := parent.Deadline(); ok {
		if rem := time.Until(dl); rem <= budget {
			return context.WithCancel(parent)
		}
	}
	return context.WithTimeout(parent, budget)
}

// GetChainMeta queries GetChainMeta rotating across healthy endpoints within bounded per-attempt timeouts.
func (p *EndpointPool) GetChainMeta(ctx context.Context) (*iotextypes.ChainMeta, error) {
	if len(p.Clients) == 0 {
		return nil, fmt.Errorf("no gRPC endpoints configured")
	}
	opCtx, opCancel := cappedAttemptContext(ctx, p.startupTimeout())
	defer opCancel()

	ordered, _ := p.orderedCandidateIndices(-1)
	var lastErr error
	for _, idx := range ordered {
		if opCtx.Err() != nil {
			break
		}
		callCtx, cancel := cappedAttemptContext(opCtx, p.rpcCallTimeout())
		resp, err := p.Clients[idx].GetChainMeta(callCtx, &iotexapi.GetChainMetaRequest{})
		cancel()
		p.recordEndpointOutcome(idx, isEndpointHealthyRPCError(opCtx, err))
		if err != nil {
			lastErr = err
			continue
		}
		if resp.GetChainMeta() == nil {
			lastErr = fmt.Errorf("empty chain meta response")
			continue
		}
		return resp.GetChainMeta(), nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, opCtx.Err()
}

// GetGenesisHash returns the genesis hash via block 1's previous block hash, rotating on stall/failure.
func (p *EndpointPool) GetGenesisHash(ctx context.Context) ([32]byte, error) {
	if len(p.Clients) == 0 {
		return [32]byte{}, fmt.Errorf("no gRPC endpoints configured")
	}
	opCtx, opCancel := cappedAttemptContext(ctx, p.startupTimeout())
	defer opCancel()

	req := &iotexapi.GetBlockMetasRequest{
		Lookup: &iotexapi.GetBlockMetasRequest_ByIndex{
			ByIndex: &iotexapi.GetBlockMetasByIndexRequest{Start: 1, Count: 1},
		},
	}
	ordered, _ := p.orderedCandidateIndices(-1)
	var lastErr error
	for _, idx := range ordered {
		if opCtx.Err() != nil {
			break
		}
		callCtx, cancel := cappedAttemptContext(opCtx, p.rpcCallTimeout())
		resp, err := p.Clients[idx].GetBlockMetas(callCtx, req)
		cancel()
		p.recordEndpointOutcome(idx, isEndpointHealthyRPCError(opCtx, err))
		if err != nil {
			lastErr = err
			continue
		}
		if len(resp.GetBlkMetas()) == 0 {
			lastErr = fmt.Errorf("block 1 metadata unavailable")
			continue
		}
		return parseHexHash32(resp.GetBlkMetas()[0].GetPreviousBlockHash())
	}
	if lastErr != nil {
		return [32]byte{}, lastErr
	}
	return [32]byte{}, opCtx.Err()
}

// GetBlockHash returns the block hash at height, rotating across healthy endpoints cleanly.
func (p *EndpointPool) GetBlockHash(ctx context.Context, height uint64) ([32]byte, error) {
	if len(p.Clients) == 0 {
		return [32]byte{}, fmt.Errorf("no gRPC endpoints configured")
	}
	opCtx, opCancel := cappedAttemptContext(ctx, p.startupTimeout())
	defer opCancel()

	req := &iotexapi.GetBlockMetasRequest{
		Lookup: &iotexapi.GetBlockMetasRequest_ByIndex{
			ByIndex: &iotexapi.GetBlockMetasByIndexRequest{Start: height, Count: 1},
		},
	}
	ordered, _ := p.orderedCandidateIndices(-1)
	var lastErr error
	for _, idx := range ordered {
		if opCtx.Err() != nil {
			break
		}
		callCtx, cancel := cappedAttemptContext(opCtx, p.rpcCallTimeout())
		resp, err := p.Clients[idx].GetBlockMetas(callCtx, req)
		cancel()
		p.recordEndpointOutcome(idx, isEndpointHealthyRPCError(opCtx, err))
		if err != nil {
			lastErr = err
			continue
		}
		if len(resp.GetBlkMetas()) == 0 || resp.GetBlkMetas()[0].GetHeight() != height {
			lastErr = fmt.Errorf("block %d metadata not found", height)
			continue
		}
		return parseHexHash32(resp.GetBlkMetas()[0].GetHash())
	}
	if lastErr != nil {
		return [32]byte{}, lastErr
	}
	return [32]byte{}, opCtx.Err()
}

// GetAccount queries account metadata within bounded timeouts and rotates across healthy endpoints.
func (p *EndpointPool) GetAccount(ctx context.Context, addr string) (*iotextypes.AccountMeta, error) {
	if len(p.Clients) == 0 {
		return nil, fmt.Errorf("no gRPC endpoints configured")
	}
	opCtx, opCancel := cappedAttemptContext(ctx, p.startupTimeout())
	defer opCancel()

	ordered, _ := p.orderedCandidateIndices(-1)
	var lastErr error
	for _, idx := range ordered {
		if opCtx.Err() != nil {
			break
		}
		callCtx, cancel := cappedAttemptContext(opCtx, p.rpcCallTimeout())
		resp, err := p.Clients[idx].GetAccount(callCtx, &iotexapi.GetAccountRequest{Address: addr})
		cancel()
		p.recordEndpointOutcome(idx, isEndpointHealthyRPCError(opCtx, err))
		if err != nil {
			lastErr = err
			continue
		}
		return resp.GetAccountMeta(), nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, opCtx.Err()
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
	if len(p.Clients) == 0 {
		return nil, 0, fmt.Errorf("no gRPC endpoints configured")
	}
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

	budget := p.stakingReadBudget()
	attemptBudget := p.stakingAttemptBudget()
	opCtx, opCancel := cappedAttemptContext(ctx, budget)
	defer opCancel()

	if minHeight == 0 {
		ordered, _ := p.orderedCandidateIndices(-1)
		var lastErr error
		for _, idx := range ordered {
			if opCtx.Err() != nil {
				break
			}
			callCtx, cancel := cappedAttemptContext(opCtx, attemptBudget)
			resp, err := p.Clients[idx].ReadState(callCtx, req)
			cancel()
			p.recordEndpointOutcome(idx, isEndpointHealthyRPCError(opCtx, err))
			if err != nil {
				lastErr = err
				continue
			}
			return resp.GetData(), extractHeight(resp), nil
		}
		if lastErr != nil {
			return nil, 0, lastErr
		}
		return nil, 0, opCtx.Err()
	}

	var bestH uint64
	var lastErr error
	for {
		ordered, _ := p.orderedCandidateIndices(-1)
		for _, idx := range ordered {
			if opCtx.Err() != nil {
				break
			}
			callCtx, cancel := cappedAttemptContext(opCtx, attemptBudget)
			resp, err := p.Clients[idx].ReadState(callCtx, req)
			cancel()
			p.recordEndpointOutcome(idx, isEndpointHealthyRPCError(opCtx, err))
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
		if opCtx.Err() != nil {
			if lastErr != nil {
				return nil, bestH, lastErr
			}
			if ctx.Err() != nil {
				return nil, bestH, ctx.Err()
			}
			return nil, bestH, fmt.Errorf("staking read height %d below required %d", bestH, minHeight)
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-opCtx.Done():
			timer.Stop()
			if lastErr != nil {
				return nil, bestH, lastErr
			}
			if ctx.Err() != nil {
				return nil, bestH, ctx.Err()
			}
			return nil, bestH, fmt.Errorf("staking read height %d below required %d", bestH, minHeight)
		case <-timer.C:
		}
	}
}

// ReadContract calls a view method / EVM simulation on an endpoint with bounded RPC deadline.
func (p *EndpointPool) ReadContract(ctx context.Context, callerAddr string, to common.Address, data []byte) ([]byte, *iotextypes.Receipt, error) {
	toIo, err := address.FromBytes(to.Bytes())
	if err != nil {
		return nil, nil, err
	}
	if callerAddr == "" {
		callerAddr = address.ZeroAddress
	}
	opCtx, opCancel := cappedAttemptContext(ctx, p.startupTimeout())
	defer opCancel()

	resp, err := func() (*iotexapi.ReadContractResponse, error) {
		c, idx := p.NextWithIndex()
		callCtx, cancel := cappedAttemptContext(opCtx, p.rpcCallTimeout())
		defer cancel()
		r, rerr := c.ReadContract(callCtx, &iotexapi.ReadContractRequest{
			CallerAddress: callerAddr,
			GasLimit:      25_000_000,
			Execution: &iotextypes.Execution{
				Contract: toIo.String(),
				Amount:   "0",
				Data:     data,
			},
		})
		p.recordEndpointOutcome(idx, isEndpointHealthyRPCError(opCtx, rerr))
		return r, rerr
	}()
	if err != nil {
		return nil, nil, err
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(resp.GetData(), "0x"))
	if err != nil {
		return nil, resp.GetReceipt(), err
	}
	return raw, resp.GetReceipt(), nil
}

// SendSealed submits a pre-signed SealedEnvelope to a specific or healthy round-robin endpoint.
func (p *EndpointPool) SendSealed(ctx context.Context, client iotexapi.APIServiceClient, selp *action.SealedEnvelope) (string, error) {
	idx := p.endpointIndex(client)
	if client == nil {
		client, idx = p.NextWithIndex()
	}
	resp, err := client.SendAction(ctx, &iotexapi.SendActionRequest{Action: selp.Proto()})
	p.recordEndpointOutcome(idx, isEndpointHealthyRPCError(ctx, err))
	if err != nil {
		return "", err
	}
	return resp.GetActionHash(), nil
}

// WaitReceipt polls GetReceiptByAction across healthy endpoints until confirmed or timeout.
func (p *EndpointPool) WaitReceipt(ctx context.Context, actHash string, timeout time.Duration) (*iotextypes.Receipt, string, error) {
	return p.WaitReceiptFrom(ctx, nil, actHash, timeout)
}

// WaitReceiptFrom polls GetReceiptByAction preferring the submission endpoint when
// healthy, round-robining across healthy endpoints, deprioritizing stalled/failed
// endpoints, and issuing a single bounded hedge when the primary lookup stalls.
func (p *EndpointPool) WaitReceiptFrom(ctx context.Context, preferred iotexapi.APIServiceClient, actHash string, timeout time.Duration) (*iotextypes.Receipt, string, error) {
	if len(p.Clients) == 0 {
		return nil, "", fmt.Errorf("no gRPC endpoints configured")
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	perCall := min(timeout, 3*time.Second)
	if len(p.Clients) > 1 {
		perCall = min(timeout, 2*time.Second)
	}
	preferredIdx := p.endpointIndex(preferred)

	type lookupRes struct {
		idx     int
		rcpt    *iotextypes.Receipt
		blkHash string
		err     error
	}

	callOne := func(callParent context.Context, idx int) lookupRes {
		callCtx, callCancel := context.WithTimeout(callParent, perCall)
		resp, err := p.Clients[idx].GetReceiptByAction(callCtx, &iotexapi.GetReceiptByActionRequest{ActionHash: actHash})
		callCancel()
		if callParent.Err() == nil {
			p.recordEndpointOutcome(idx, isEndpointHealthyRPCError(callParent, err))
		}
		if err == nil && resp.GetReceiptInfo() != nil && resp.GetReceiptInfo().GetReceipt() != nil {
			return lookupRes{
				idx:     idx,
				rcpt:    resp.GetReceiptInfo().GetReceipt(),
				blkHash: resp.GetReceiptInfo().GetBlkHash(),
			}
		}
		return lookupRes{idx: idx, err: err}
	}

	for {
		ordered, numHealthy := p.orderedCandidateIndices(preferredIdx)
		startOffset := 0
		if len(ordered) >= 2 && (numHealthy >= 2 || len(p.Clients) >= 2) {
			roundCtx, roundCancel := context.WithCancel(waitCtx)
			resCh := make(chan lookupRes, 2)
			var roundWG sync.WaitGroup
			roundWG.Add(1)
			go func(idx int) {
				defer roundWG.Done()
				resCh <- callOne(roundCtx, idx)
			}(ordered[0])

			hedgeDelay := min(perCall/3, 350*time.Millisecond)
			hedgeTimer := time.NewTimer(hedgeDelay)
			hedged := false
			var primarySlow bool

		hedgeLoop:
			for {
				select {
				case res := <-resCh:
					hedgeTimer.Stop()
					if res.rcpt != nil {
						if hedged && res.idx != ordered[0] {
							p.recordEndpointOutcome(ordered[0], false)
						}
						roundCancel()
						roundWG.Wait()
						return res.rcpt, res.blkHash, nil
					}
					if !hedged {
						startOffset = 1
						break hedgeLoop
					}
					if res.idx == ordered[0] {
						// Primary returned (no receipt); wait for hedge result too.
						select {
						case res2 := <-resCh:
							if res2.rcpt != nil {
								roundCancel()
								roundWG.Wait()
								return res2.rcpt, res2.blkHash, nil
							}
						case <-waitCtx.Done():
						}
						startOffset = 2
						break hedgeLoop
					}
					// Hedge returned NotFound/err first while primary is still blocked.
					primarySlow = true
					startOffset = 2
					break hedgeLoop
				case <-hedgeTimer.C:
					hedged = true
					roundWG.Add(1)
					go func(idx int) {
						defer roundWG.Done()
						resCh <- callOne(roundCtx, idx)
					}(ordered[1])
				case <-waitCtx.Done():
					hedgeTimer.Stop()
					roundCancel()
					roundWG.Wait()
					if ctx.Err() != nil {
						return nil, "", ctx.Err()
					}
					return nil, "", fmt.Errorf("receipt timeout for action %s", actHash)
				}
			}
			if primarySlow {
				p.recordEndpointOutcome(ordered[0], false)
			}
			roundCancel()
			roundWG.Wait()
		}

		for _, idx := range ordered[startOffset:] {
			if waitCtx.Err() != nil {
				break
			}
			res := callOne(waitCtx, idx)
			if res.rcpt != nil {
				return res.rcpt, res.blkHash, nil
			}
		}

		if waitCtx.Err() != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			return nil, "", fmt.Errorf("receipt timeout for action %s", actHash)
		}
		pollTimer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-waitCtx.Done():
			pollTimer.Stop()
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			return nil, "", fmt.Errorf("receipt timeout for action %s", actHash)
		case <-pollTimer.C:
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
		callCtx, cancel := cappedAttemptContext(ctx, p.rpcCallTimeout())
		metaResp, merr := c.GetChainMeta(callCtx, &iotexapi.GetChainMetaRequest{})
		cancel()
		p.recordEndpointOutcome(i, isEndpointHealthyRPCError(ctx, merr))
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
			callCtx, cancel := cappedAttemptContext(ctx, p.rpcCallTimeout())
			metaResp, merr := c.GetChainMeta(callCtx, &iotexapi.GetChainMetaRequest{})
			cancel()
			p.recordEndpointOutcome(i, isEndpointHealthyRPCError(ctx, merr))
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
		callCtx, cancel := cappedAttemptContext(ctx, p.rpcCallTimeout())
		bmResp, berr := c.GetBlockMetas(callCtx, &iotexapi.GetBlockMetasRequest{
			Lookup: &iotexapi.GetBlockMetasRequest_ByIndex{
				ByIndex: &iotexapi.GetBlockMetasByIndexRequest{Start: targetH, Count: 1},
			},
		})
		cancel()
		p.recordEndpointOutcome(i, isEndpointHealthyRPCError(ctx, berr))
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

// Sync refreshes the wallet's nonce from the highest PendingNonce across all cluster endpoints
// concurrently within a single bounded per-call timeout so stalled prefix nodes, cooling-down
// recovering nodes, or stale nonces cannot hide fresher ones.
func (w *Wallet) Sync(ctx context.Context, p *EndpointPool) error {
	if p == nil || len(p.Clients) == 0 {
		return fmt.Errorf("no gRPC endpoints configured")
	}
	opCtx, opCancel := cappedAttemptContext(ctx, p.startupTimeout())
	defer opCancel()

	n := len(p.Clients)
	type syncRes struct {
		pendingNonce uint64
		hasMeta      bool
		err          error
	}
	results := make(chan syncRes, n)
	callBudget := p.rpcCallTimeout()

	for i, cli := range p.Clients {
		go func(idx int, c iotexapi.APIServiceClient) {
			if c == nil {
				results <- syncRes{err: fmt.Errorf("nil gRPC client at index %d", idx)}
				return
			}
			callCtx, cancel := cappedAttemptContext(opCtx, callBudget)
			resp, err := c.GetAccount(callCtx, &iotexapi.GetAccountRequest{Address: w.AddrStr})
			cancel()
			p.recordEndpointOutcome(idx, isEndpointHealthyRPCError(opCtx, err))
			var meta *iotextypes.AccountMeta
			if err == nil && resp != nil {
				meta = resp.GetAccountMeta()
				if meta == nil {
					err = fmt.Errorf("empty account metadata from endpoint %d", idx)
				}
			}
			results <- syncRes{
				pendingNonce: meta.GetPendingNonce(),
				hasMeta:      err == nil && meta != nil,
				err:          err,
			}
		}(i, cli)
	}

	var (
		best    uint64
		got     bool
		lastErr error
	)
	for completed := 0; completed < n; completed++ {
		select {
		case res := <-results:
			if res.err != nil {
				lastErr = res.err
			} else if res.hasMeta && (!got || res.pendingNonce > best) {
				best = res.pendingNonce
				got = true
			}
		case <-opCtx.Done():
			completed = n
		}
	}

	if !got {
		if lastErr != nil {
			return lastErr
		}
		return opCtx.Err()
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
	actHash, epClient, rcpt, lat, err := signAndSendWithEndpoint(ctx, p, w, act, gasLimit, gasPrice, waitReceipt)
	_ = epClient
	return actHash, rcpt, lat, err
}

func signAndSendWithEndpoint(
	ctx context.Context,
	p *EndpointPool,
	w *Wallet,
	act ActionPayload,
	gasLimit uint64,
	gasPrice *big.Int,
	waitReceipt bool,
) (string, iotexapi.APIServiceClient, *iotextypes.Receipt, time.Duration, error) {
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
		return "", nil, nil, 0, err
	}
	start := time.Now()
	epClient := p.Next()
	actHash, err := p.SendSealed(ctx, epClient, selp)
	if err != nil {
		// Resync nonce if out of sync; keep rollback for deterministic rejections.
		if strings.Contains(err.Error(), "nonce") || strings.Contains(err.Error(), "Nonce") {
			_ = w.Sync(ctx, p)
		} else {
			w.RollbackNonce(nonce)
		}
		w.sendMu.Unlock()
		return "", epClient, nil, time.Since(start), err
	}
	w.sendMu.Unlock()
	if !waitReceipt {
		return actHash, epClient, nil, time.Since(start), nil
	}
	rcpt, _, err := p.WaitReceiptFrom(ctx, epClient, actHash, 25*time.Second)
	return actHash, epClient, rcpt, time.Since(start), err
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
	rcpt, _, rerr := pool.WaitReceiptFrom(waitCtx, epClient, actHash, settleDur)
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

// AdversarialExpectation specifies the deterministic rejection reason or on-chain
// failure receipt status expected for an adversarial probe so unrelated failures
// (e.g. nonce drift, insufficient balance, transport faults) cannot pass as valid
// adversarial enforcement.
type AdversarialExpectation struct {
	AllowSendReject  bool
	RejectSubstrings []string
	AllowReceiptFail bool
	ReceiptStatuses  []iotextypes.ReceiptStatus
	RevertSubstrings []string
}

func isUnrelatedPreconditionErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, pat := range []string{
		"nonce too low",
		"nonce too high",
		"invalid nonce",
		"not enough balance",
		"insufficient funds",
		"insufficient balance",
		"existed in pool",
		"already exists",
		"txpool overflow",
		"replace underpriced",
		"underpriced",
		"intrinsic gas",
		"tip cap is too low",
		"cannot cover base fee",
		"failed to get account",
		"chainid does not match",
		"chain id",
	} {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

// MatchesSendError reports whether err satisfies the expected ingress rejection.
func (e AdversarialExpectation) MatchesSendError(err error) bool {
	if err == nil || !e.AllowSendReject || isTransportOrCancelErr(err) || isUnrelatedPreconditionErr(err) {
		return false
	}
	if len(e.RejectSubstrings) == 0 {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, sub := range e.RejectSubstrings {
		if sub != "" && strings.Contains(lower, strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

// MatchesReceipt reports whether a non-success receipt satisfies the expected on-chain failure.
func (e AdversarialExpectation) MatchesReceipt(rcpt *iotextypes.Receipt) bool {
	if rcpt == nil || rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) || !e.AllowReceiptFail {
		return false
	}
	st := iotextypes.ReceiptStatus(rcpt.GetStatus())
	if len(e.ReceiptStatuses) > 0 {
		matched := false
		for _, want := range e.ReceiptStatuses {
			if st == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	} else {
		switch st {
		case iotextypes.ReceiptStatus_ErrInsufficientBalance,
			iotextypes.ReceiptStatus_ErrNotEnoughBalance,
			iotextypes.ReceiptStatus_ErrOutOfGas:
			return false
		}
	}
	if len(e.RevertSubstrings) > 0 {
		msgLower := strings.ToLower(rcpt.GetExecutionRevertMsg())
		for _, sub := range e.RevertSubstrings {
			if sub != "" && strings.Contains(msgLower, strings.ToLower(sub)) {
				return true
			}
		}
		return false
	}
	return true
}

// ClassifySendRejection records an adversarial SendAction error according to expect.
// It returns true only if err == nil (the action was admitted into mempool).
func ClassifySendRejection(stats *WorkloadStats, expect AdversarialExpectation, probeName string, err error) bool {
	if err == nil {
		return true
	}
	if isTransportOrCancelErr(err) {
		stats.AdversarialUnresolved.Add(1)
		stats.InvariantFailures.Add(1)
		stats.RecordError(fmt.Errorf("ambiguous transport failure for adversarial %s: %v", probeName, err))
		return false
	}
	if !expect.MatchesSendError(err) {
		stats.AdversarialMismatched.Add(1)
		stats.InvariantFailures.Add(1)
		stats.RecordError(fmt.Errorf("adversarial %s rejected with unexpected reason (wantSendReject=%v wantSubstrs=%v): %v",
			probeName, expect.AllowSendReject, expect.RejectSubstrings, err))
		return false
	}
	stats.AdversarialRejected.Add(1)
	return false
}

// ClassifyReceiptFailure records a settled adversarial transaction receipt against expect.
func ClassifyReceiptFailure(stats *WorkloadStats, expect AdversarialExpectation, probeName string, rcpt *iotextypes.Receipt, unexpectedMsg string) {
	if rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
		stats.AdversarialUnexpectedPass.Add(1)
		stats.RecordError(fmt.Errorf("%s (height %d)", unexpectedMsg, rcpt.GetBlkHeight()))
		return
	}
	if !expect.MatchesReceipt(rcpt) {
		stats.AdversarialMismatched.Add(1)
		stats.InvariantFailures.Add(1)
		stats.RecordError(fmt.Errorf("adversarial %s failed on-chain with unexpected status=%d revert=%q (wantFail=%v wantStatuses=%v)",
			probeName, rcpt.GetStatus(), rcpt.GetExecutionRevertMsg(), expect.AllowReceiptFail, expect.ReceiptStatuses))
		return
	}
	stats.AdversarialFailedOnChain.Add(1)
}

// SubmitAdversarial submits an adversarial action expected to reject at ingress
// or fail on-chain while rejecting unrelated precondition or transport errors.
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
	SubmitAdversarialExpect(ctx, pool, w, act, gas, gasPrice, settleDur, stats, AdversarialExpectation{
		AllowSendReject:  true,
		AllowReceiptFail: true,
	}, unexpectedMsg)
}

// SubmitAdversarialExpect submits an adversarial action and requires any ingress
// rejection or on-chain failure to match expect.
func SubmitAdversarialExpect(
	ctx context.Context,
	pool *EndpointPool,
	w *Wallet,
	act ActionPayload,
	gas uint64,
	gasPrice *big.Int,
	settleDur time.Duration,
	stats *WorkloadStats,
	expect AdversarialExpectation,
	unexpectedMsg string,
) {
	if ctx.Err() != nil {
		return
	}
	stats.AdversarialSent.Add(1)
	rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 5*time.Second)
	actHash, epClient, _, _, err := signAndSendWithEndpoint(rpcCtx, pool, w, act, gas, gasPrice, false)
	rpcCancel()
	if !ClassifySendRejection(stats, expect, fmt.Sprintf("%T", act), err) {
		return
	}
	if settleDur <= 0 {
		settleDur = 10 * time.Second
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), settleDur)
	rcpt, _, rerr := pool.WaitReceiptFrom(waitCtx, epClient, actHash, settleDur)
	waitCancel()
	if rerr != nil || rcpt == nil {
		stats.AdversarialUnresolved.Add(1)
		stats.InvariantFailures.Add(1)
		stats.RecordError(fmt.Errorf("unresolved adversarial tx %s: %v", actHash, rerr))
		return
	}
	ClassifyReceiptFailure(stats, expect, fmt.Sprintf("%T", act), rcpt, unexpectedMsg)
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
