// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
)

// ChainInfo describes the target chain height and IDs.
type ChainInfo struct {
	NativeChainID   uint32 `json:"nativeChainId"`
	EVMChainID      uint64 `json:"evmChainId"`
	BlockHeight     uint64 `json:"blockHeight"`
	FinalizedHeight uint64 `json:"finalizedHeight"`
}

// EventLog represents a single EVM log emitted by a BunkerNet precompile.
type EventLog struct {
	Address common.Address
	Topics  []common.Hash
	Data    []byte
}

// TxResult captures the outcome of a sent execution action.
type TxResult struct {
	TxHash          string     `json:"txHash"`
	ContractAddress string     `json:"contractAddress,omitempty"`
	ReturnData      []byte     `json:"returnData,omitempty"`
	GasUsed         uint64     `json:"gasUsed,omitempty"`
	BlockHeight     uint64     `json:"blockHeight,omitempty"`
	Logs            []EventLog `json:"logs,omitempty"`
}

// ActionPayload represents an encoded contract invocation for offline/dry-run output.
type ActionPayload struct {
	ContractEVM   string `json:"contractEvm"`
	ContractIoTeX string `json:"contractIotex"`
	Method        string `json:"method"`
	ValueRau      string `json:"valueRau"`
	ValueIOTX     string `json:"valueIotx"`
	CalldataHex   string `json:"calldata"`
	Offline       bool   `json:"offline"`
}

// Client abstracts RPC and local simulation backends for BunkerNet CLI operations.
type Client interface {
	ReadContract(to common.Address, calldata []byte) ([]byte, error)
	SendExecution(to common.Address, amountRau *big.Int, calldata []byte) (*TxResult, error)
	ContractCode(addr common.Address) ([]byte, error)
	ChainInfo() (ChainInfo, error)
	BlockHash(height uint64) ([32]byte, error)
	CallerAddress() (common.Address, error)
}

func buildActionPayload(to common.Address, method string, valueRau *big.Int, calldata []byte, offline bool) ActionPayload {
	if valueRau == nil {
		valueRau = big.NewInt(0)
	}
	return ActionPayload{
		ContractEVM:   to.Hex(),
		ContractIoTeX: IoAddress(to),
		Method:        method,
		ValueRau:      valueRau.String(),
		ValueIOTX:     FormatRauToIOTX(valueRau),
		CalldataHex:   EncodeHex(calldata),
		Offline:       offline,
	}
}

type stateKey struct {
	Addr common.Address
	Key  common.Hash
}

// LocalBackend is an in-memory pkg/bunkernet StateBackend implementing Client for testing and dry-run verification.
type LocalBackend struct {
	State       map[stateKey]common.Hash
	Balances    map[common.Address]*big.Int
	Logs        []EventLog
	Height      uint64
	Finalized   uint64
	ChainIDVal  uint64
	NativeID    uint32
	Caller      common.Address
	IsBunkerNet bool
	TxNonce     uint64
	Cache       *bn.SandboxCache
}

// NewLocalBackend constructs a deterministic in-memory BunkerNet backend on BunkerNetEVMChainID (4691).
func NewLocalBackend(caller common.Address, initialBalanceIOTX int64) *LocalBackend {
	b := &LocalBackend{
		State:       make(map[stateKey]common.Hash),
		Balances:    make(map[common.Address]*big.Int),
		Height:      100,
		Finalized:   100,
		ChainIDVal:  bn.BunkerNetEVMChainID,
		NativeID:    bn.BunkerNetNativeChainID,
		Caller:      caller,
		IsBunkerNet: true,
		Cache:       &bn.SandboxCache{},
	}
	if initialBalanceIOTX > 0 {
		unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
		b.Balances[caller] = new(big.Int).Mul(big.NewInt(initialBalanceIOTX), unit)
	}
	return b
}

func (b *LocalBackend) GetState(a common.Address, k common.Hash) common.Hash {
	return b.State[stateKey{a, k}]
}

func (b *LocalBackend) SetState(a common.Address, k, v common.Hash) {
	b.State[stateKey{a, k}] = v
}

func (b *LocalBackend) GetBalance(a common.Address) *big.Int {
	if v := b.Balances[a]; v != nil {
		return new(big.Int).Set(v)
	}
	return big.NewInt(0)
}

func (b *LocalBackend) Transfer(from, to common.Address, amount *big.Int) error {
	if amount == nil || amount.Sign() == 0 {
		return nil
	}
	if amount.Sign() < 0 || b.GetBalance(from).Cmp(amount) < 0 {
		return bn.ErrInvalidInput
	}
	b.Balances[from] = new(big.Int).Sub(b.GetBalance(from), amount)
	b.Balances[to] = new(big.Int).Add(b.GetBalance(to), amount)
	return nil
}

func (b *LocalBackend) AddLog(a common.Address, topics []common.Hash, data []byte) {
	b.Logs = append(b.Logs, EventLog{
		Address: a,
		Topics:  append([]common.Hash(nil), topics...),
		Data:    bytes.Clone(data),
	})
}

func (b *LocalBackend) BlockNumber() uint64 { return b.Height }

func (b *LocalBackend) BlockHash(h uint64) ([32]byte, error) {
	if h >= b.Height || b.Height-h > 256 {
		return [32]byte{}, nil
	}
	var raw [8]byte
	for i := 0; i < 8; i++ {
		raw[7-i] = byte(h >> (i * 8))
	}
	return crypto.Keccak256Hash(raw[:]), nil
}

var _ Client = (*LocalBackend)(nil)

func (b *LocalBackend) blockHashValue(h uint64) common.Hash {
	out, _ := b.BlockHash(h)
	return out
}

// localStateAdapter satisfies bunkernet.StateBackend without colliding with Client.BlockHash signature.
type localStateAdapter struct {
	*LocalBackend
}

func (a localStateAdapter) BlockHash(h uint64) common.Hash {
	return a.LocalBackend.blockHashValue(h)
}

func (b *LocalBackend) ChainID() uint64         { return b.ChainIDVal }
func (b *LocalBackend) FinalizedHeight() uint64 { return b.Finalized }
func (b *LocalBackend) ActiveDelegateSnapshot() (uint64, [32]byte, [24]bn.DelegateKeyInfo, bool) {
	return 0, [32]byte{}, [24]bn.DelegateKeyInfo{}, false
}

// AdvanceBlocks advances Height and FinalizedHeight by n blocks.
func (b *LocalBackend) AdvanceBlocks(n uint64) {
	b.Height += n
	b.Finalized = b.Height
}

func (b *LocalBackend) clone() *LocalBackend {
	cp := *b
	cp.State = make(map[stateKey]common.Hash, len(b.State))
	for k, v := range b.State {
		cp.State[k] = v
	}
	cp.Balances = make(map[common.Address]*big.Int, len(b.Balances))
	for k, v := range b.Balances {
		cp.Balances[k] = new(big.Int).Set(v)
	}
	cp.Logs = append([]EventLog(nil), b.Logs...)
	return &cp
}

// ChainInfo implements Client.
func (b *LocalBackend) ChainInfo() (ChainInfo, error) {
	return ChainInfo{
		NativeChainID:   b.NativeID,
		EVMChainID:      b.ChainIDVal,
		BlockHeight:     b.Height,
		FinalizedHeight: b.Finalized,
	}, nil
}

// CallerAddress implements Client.
func (b *LocalBackend) CallerAddress() (common.Address, error) {
	return b.Caller, nil
}

// ContractCode implements Client for in-memory precompile simulation.
func (b *LocalBackend) ContractCode(addr common.Address) ([]byte, error) {
	if bn.IsPrecompileAddress(addr) {
		return []byte{0xfe}, nil
	}
	return nil, nil
}

// ReadContract implements Client by invoking the corresponding pkg/bunkernet precompile in ReadOnly mode.
func (b *LocalBackend) ReadContract(to common.Address, calldata []byte) ([]byte, error) {
	adapter := localStateAdapter{b}
	switch to {
	case bn.AddrSandbox:
		p := &bn.SandboxPrecompile{
			MaxVerifyGas: bn.MaxVerifyGasForChain(b.ChainIDVal, b.IsBunkerNet),
			Cache:        b.Cache,
		}
		return p.Run(calldata)
	case bn.AddrCipherRegistry:
		p := &bn.CipherRegistry{
			Backend:     adapter,
			Context:     bn.CallContext{Caller: b.Caller, To: to, ReadOnly: true},
			IsBunkerNet: b.IsBunkerNet,
			Cache:       b.Cache,
		}
		return p.Run(calldata)
	case bn.AddrBountyVault:
		p := &bn.BountyVaultRegistry{
			Backend:     adapter,
			Context:     bn.CallContext{Caller: b.Caller, To: to, ReadOnly: true},
			IsBunkerNet: b.IsBunkerNet,
			Cache:       b.Cache,
		}
		return p.Run(calldata)
	case bn.AddrPQVerifier:
		p := &bn.PQVerifier{
			Backend:     adapter,
			IsBunkerNet: b.IsBunkerNet,
			Cache:       b.Cache,
		}
		return p.Run(calldata)
	default:
		return nil, fmt.Errorf("unknown BunkerNet contract %s", to.Hex())
	}
}

// SendExecution implements Client with full transaction snapshot/rollback semantics.
func (b *LocalBackend) SendExecution(to common.Address, amountRau *big.Int, calldata []byte) (*TxResult, error) {
	if amountRau == nil {
		amountRau = big.NewInt(0)
	}
	before := b.clone()
	if amountRau.Sign() > 0 {
		if err := b.Transfer(b.Caller, to, amountRau); err != nil {
			*b = *before
			return nil, err
		}
	}
	startLogs := len(b.Logs)
	adapter := localStateAdapter{b}
	ctx := bn.CallContext{Caller: b.Caller, To: to, Value: amountRau}
	var (
		ret []byte
		gas uint64
		err error
	)
	switch to {
	case bn.AddrCipherRegistry:
		p := &bn.CipherRegistry{
			Backend:     adapter,
			Context:     ctx,
			IsBunkerNet: b.IsBunkerNet,
			Cache:       b.Cache,
		}
		gas = p.RequiredGas(calldata)
		ret, err = p.Run(calldata)
	case bn.AddrBountyVault:
		p := &bn.BountyVaultRegistry{
			Backend:     adapter,
			Context:     ctx,
			IsBunkerNet: b.IsBunkerNet,
			Cache:       b.Cache,
		}
		gas = p.RequiredGas(calldata)
		ret, err = p.Run(calldata)
	default:
		*b = *before
		return nil, fmt.Errorf("unsupported execution target %s", to.Hex())
	}
	if err != nil {
		*b = *before
		return nil, err
	}
	if err := bn.VerifyConservation(adapter); err != nil {
		*b = *before
		return nil, err
	}
	b.TxNonce++
	txHash := crypto.Keccak256Hash(b.Caller[:], to[:], calldata, []byte{byte(b.TxNonce)})
	return &TxResult{
		TxHash:      txHash.Hex(),
		ReturnData:  ret,
		GasUsed:     gas,
		BlockHeight: b.Height,
		Logs:        append([]EventLog(nil), b.Logs[startLogs:]...),
	}, nil
}
