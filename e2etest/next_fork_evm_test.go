// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package e2etest

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/mohae/deepcopy"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/chainservice"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// The three next-fork EVM changes (SettleFloorDataGasShortfall,
// UseEffectiveGasPriceInEVM, CompareFullAuthorizationChainID) must leave every
// block before the fork exactly as master builds it: the same state writes in
// the same order and number (the delta state digest hashes them), the same
// receipts and the same gas.
//
// TestNextForkEVMPreForkDigest runs one batch of transactions that touch all
// three changes (GASPRICE from legacy, access-list and dynamic-fee txs, EIP-7702
// authorizations with assorted chain IDs, an execution below the data floor)
// with the fork unscheduled, and compares every block with golden values
// produced by master. To regenerate the golden file, copy this file into a
// checkout of master and run there:
//
//	IOTEX_NEXT_FORK_EVM_GOLDEN=update go test ./e2etest -run TestNextForkEVMPreForkDigest -count=1
//
// then copy e2etest/testdata/next_fork_evm_digest_golden.txt back.
//
// Each block is also validated and committed by a second, statedb-only node
// and by a third node with the Erigon history store, so mint, validation and
// both state backends agree.
func TestNextForkEVMPreForkDigest(t *testing.T) {
	goldenPath := filepath.Join("testdata", "next_fork_evm_digest_golden.txt")
	update := os.Getenv("IOTEX_NEXT_FORK_EVM_GOLDEN") == "update"
	var want map[string]string
	if !update {
		want = nfReadGolden(t, goldenPath)
	}
	var lines []string
	for _, rg := range []struct{ name, last string }{
		{"vanuatu", "Vanuatu"},
		{"zanzibar", "ZanzibarGamma"},
	} {
		t.Run(rg.name, func(t *testing.T) {
			g := nfGenesis(rg.last, math.MaxUint64)
			e := nfNewEnv(t, g)
			e.runBatch(rg.name)
			if rg.last == "ZanzibarGamma" {
				e.runMigrate()
			}
			for i, b := range e.blocks {
				l := nfBlockLine(fmt.Sprintf("%s/%d", rg.name, i), b)
				lines = append(lines, l)
				if !update {
					key := strings.SplitN(l, "\t", 2)[0]
					require.Equal(t, want[key], l, "block differs from master")
				}
			}
			for _, l := range e.notes {
				lines = append(lines, l)
				if !update {
					key := strings.SplitN(l, "\t", 2)[0]
					require.Equal(t, want[key], l, "admission differs from master")
				}
			}
		})
	}
	if update {
		require.NoError(t, os.MkdirAll(filepath.Dir(goldenPath), 0o755))
		require.NoError(t, os.WriteFile(goldenPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
		return
	}
	require.Len(t, lines, len(want), "number of lines differs from the golden file")
}

// TestNextForkEVMActivation runs the same batch three times on a chain whose
// next hardfork activates at the second run: the run before the fork, the run
// in the activation block and the run after it. GASPRICE reports the fee cap
// of a dynamic-fee tx before the fork and its effective gas price from the
// activation block on; legacy and access-list txs see their gas price
// throughout. A second statedb node and an Erigon node validate and commit
// every block.
func TestNextForkEVMActivation(t *testing.T) {
	r := require.New(t)
	g := nfGenesis("ZanzibarGamma", math.MaxUint64)
	e := nfNewEnv(t, g)
	// the deploy and fund blocks, then each run is one block of calls and one
	// block calling the delegated EOA
	gate := e.tipHeight() + 2 + 2 + 1
	e.setGate(gate)
	for i := 0; i < 3; i++ {
		e.runBatch(fmt.Sprintf("run%d", i))
	}
	r.Len(e.callBlocks, 3)
	for i, cb := range e.callBlocks {
		blk := cb.blk
		active := blk.Height() >= gate
		switch i {
		case 0:
			r.False(active)
		case 1:
			r.Equal(gate, blk.Height(), "the second run must land in the activation block")
		}
		r.NotNil(blk.BaseFee())
		for _, c := range cb.calls {
			rc := e.receiptOf(blk, c.selp)
			r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status, c.name)
			want := c.selp.GasPrice()
			if active && c.dynamic {
				want = c.selp.EffectiveGasPrice(blk.BaseFee())
			}
			logs := rc.Logs()
			r.Len(logs, 1, c.name)
			r.Equal(want, new(big.Int).SetBytes(logs[0].Data), "run %d %s", i, c.name)
			// what the sender pays never changes
			r.Equal(c.selp.EffectiveGasPrice(blk.BaseFee()), rc.EffectiveGasPrice, "run %d %s", i, c.name)
		}
		if c := cb.capped; c != nil {
			// a fee cap below baseFee+tip: the effective price is the fee cap
			r.Equal(c.selp.GasFeeCap(), c.selp.EffectiveGasPrice(blk.BaseFee()))
		}
	}
	// EIP-7702: the authorizations with chain ID 0 and with the chain's own ID
	// apply and the one with another chain ID is skipped, on both sides of
	// the fork; the delegated code sees GASPRICE like any other callee
	r.Len(e.delegatedBlocks, 3)
	for i, db := range e.delegatedBlocks {
		active := db.blk.Height() >= gate
		for j, c := range db.calls {
			rc := e.receiptOf(db.blk, c.selp)
			r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status, c.name)
			if !db.applied[j] {
				r.Empty(rc.Logs(), "run %d %s", i, c.name)
				continue
			}
			want := c.selp.GasFeeCap()
			if active {
				want = c.selp.EffectiveGasPrice(db.blk.BaseFee())
			}
			r.Len(rc.Logs(), 1, "run %d %s", i, c.name)
			r.Equal(want, new(big.Int).SetBytes(rc.Logs()[0].Data), "run %d %s", i, c.name)
		}
	}
}

// TestNextForkEVMFloorDataGasShortfallMigrateStake covers the one way an
// outside sender reaches the EIP-7623 data floor check inside the EVM: a
// MigrateStake whose gas limit leaves the staking contract call above its
// intrinsic gas and below the data floor. Admission does not see the inner
// call, so the action gets into a block either way. Before the next hardfork
// the inner call is refused with ErrFloorDataGas and the migration settles a
// failed receipt for its own intrinsic gas; from the fork the EVM settles the
// inner call as a failed receipt consuming its gas, so the migration is charged
// its whole gas limit. A statedb node and an Erigon node validate every block.
func TestNextForkEVMFloorDataGasShortfallMigrateStake(t *testing.T) {
	r := require.New(t)
	e := nfNewEnv(t, nfGenesis("ZanzibarGamma", math.MaxUint64))
	// register and stake take one block each, then one migration per block
	gate := uint64(2 + 1 + 1)
	e.setGate(gate)
	for i := 0; i < 3; i++ {
		e.runMigrate()
	}
	r.Len(e.migrations, 3)
	for i, m := range e.migrations {
		rc := e.receiptOf(m.blk, m.selp)
		r.Equal(uint64(iotextypes.ReceiptStatus_ErrOutOfGas), rc.Status, "migration %d", i)
		want := action.MigrateStakeBaseIntrinsicGas
		if m.blk.Height() >= gate {
			want = m.selp.Gas()
		}
		r.Equal(want, rc.GasConsumed, "migration %d at height %d", i, m.blk.Height())
		r.Equal(i > 0, m.blk.Height() >= gate)
		// the sender pays for exactly the gas the receipt reports, and the
		// bucket withdrawal was reverted: the gas fee is the only
		// transaction log of the migration
		logs := rc.TransactionLogs()
		r.Len(logs, 1, "migration %d", i)
		r.Equal(iotextypes.TransactionLogType_GAS_FEE, logs[0].Type)
		r.Equal(new(big.Int).Mul(new(big.Int).SetUint64(rc.GasConsumed), m.selp.GasPrice()), logs[0].Amount, "migration %d", i)
	}
}

// ---- environment ----

type nfEnv struct {
	t      *testing.T
	r      *require.Assertions
	g      genesis.Genesis
	nodes  []*chainservice.ChainService // minter, statedb validator, erigon validator
	ts     time.Time
	blocks []*block.Block
	notes  []string
	// recorder is the contract that records GASPRICE
	recorder        string
	callBlocks      []nfCallBlock
	delegatedBlocks []nfDelegatedBlock
	gate            uint64
	// migrations are the MigrateStake actions runMigrate sent
	migrations []nfMigration
	buckets    []uint64
}

type nfMigration struct {
	blk    *block.Block
	selp   *action.SealedEnvelope
	bucket uint64
}

const (
	nfCandOwner = 19
	nfMigrator  = 18
)

type nfDelegatedBlock struct {
	blk     *block.Block
	calls   []nfCall
	applied []bool
}

type nfCall struct {
	name    string
	selp    *action.SealedEnvelope
	dynamic bool
}

type nfCallBlock struct {
	blk    *block.Block
	calls  []nfCall
	capped *nfCall
}

var (
	nfGasPrice = big.NewInt(1_000_000_000_000)
	// above the initial base fee (which the base fee never goes below) and
	// below the base fee plus itself
	nfCappedFee = big.NewInt(1_500_000_000_000)
)

const nfEvmNetworkID = 4689

// nfGenesis enables every mainnet hardfork up to and including last, from
// height 1, and puts the next hardfork at gate.
func nfGenesis(last string, gate uint64) genesis.Genesis {
	g := genesis.TestDefault()
	b := &g.Blockchain
	forks := []struct {
		name string
		h    *uint64
	}{
		{"Pacific", &b.PacificBlockHeight}, {"Aleutian", &b.AleutianBlockHeight}, {"Bering", &b.BeringBlockHeight},
		{"Cook", &b.CookBlockHeight}, {"Dardanelles", &b.DardanellesBlockHeight}, {"Daytona", &b.DaytonaBlockHeight},
		{"Easter", &b.EasterBlockHeight}, {"FbkMigration", &b.FbkMigrationBlockHeight}, {"Fairbank", &b.FairbankBlockHeight},
		{"Greenland", &b.GreenlandBlockHeight}, {"Hawaii", &b.HawaiiBlockHeight}, {"Iceland", &b.IcelandBlockHeight},
		{"Jutland", &b.JutlandBlockHeight}, {"Kamchatka", &b.KamchatkaBlockHeight}, {"LordHowe", &b.LordHoweBlockHeight},
		{"Midway", &b.MidwayBlockHeight}, {"Newfoundland", &b.NewfoundlandBlockHeight}, {"Okhotsk", &b.OkhotskBlockHeight},
		{"Palau", &b.PalauBlockHeight}, {"Quebec", &b.QuebecBlockHeight}, {"Redsea", &b.RedseaBlockHeight},
		{"Sumatra", &b.SumatraBlockHeight}, {"Tsunami", &b.TsunamiBlockHeight}, {"Upernavik", &b.UpernavikBlockHeight},
		{"Vanuatu", &b.VanuatuBlockHeight}, {"Wake", &b.WakeBlockHeight}, {"Xingu", &b.XinguBlockHeight},
		{"XinguBeta", &b.XinguBetaBlockHeight}, {"Yap", &b.YapBlockHeight}, {"YapBeta", &b.YapBetaBlockHeight},
		{"Zanzibar", &b.ZanzibarBlockHeight}, {"ZanzibarBeta", &b.ZanzibarBetaBlockHeight},
		{"ZanzibarGamma", &b.ZanzibarGammaBlockHeight},
	}
	on := true
	for _, f := range forks {
		if on {
			*f.h = 1
		} else {
			*f.h = math.MaxUint64
		}
		if f.name == last {
			on = false
		}
	}
	b.PacificBlockHeight = 0
	b.ToBeEnabledBlockHeight = gate
	for k := 18; k <= 28; k++ {
		g.InitBalanceMap[identityset.Address(k).String()] = "100000000000000000000000000"
	}
	return g
}

func nfNewNode(t *testing.T, g genesis.Genesis, erigon bool) *chainservice.ChainService {
	r := require.New(t)
	dir := t.TempDir()
	cfg := deepcopy.Copy(config.Default).(config.Config)
	cfg.Consensus.Scheme = config.NOOPScheme
	cfg.Chain.ID = 1
	cfg.Chain.EVMNetworkID = nfEvmNetworkID
	cfg.Chain.ProducerPrivKey = identityset.PrivateKey(0).HexString()
	cfg.Chain.ChainDBPath = filepath.Join(dir, "chain.db")
	cfg.Chain.TrieDBPath = filepath.Join(dir, "trie.db")
	cfg.Chain.TrieDBPatchFile = ""
	cfg.Chain.IndexDBPath = filepath.Join(dir, "index.db")
	cfg.Chain.BloomfilterIndexDBPath = filepath.Join(dir, "bloom.db")
	cfg.Chain.CandidateIndexDBPath = filepath.Join(dir, "cand.db")
	cfg.Chain.StakingIndexDBPath = filepath.Join(dir, "staking.db")
	cfg.Chain.ContractStakingIndexDBPath = filepath.Join(dir, "cstaking.db")
	cfg.Chain.SGDIndexDBPath = filepath.Join(dir, "sgd.db")
	cfg.Chain.BlobStoreDBPath = filepath.Join(dir, "blob.db")
	if erigon {
		cfg.Chain.HistoryIndexPath = filepath.Join(dir, "history")
	}
	cfg.Chain.EnableAsyncIndexWrite = false
	cfg.Chain.RejectSetCodeTx = false
	cfg.ActPool.Store = nil
	cfg.ActPool.MinGasPriceStr = "0"
	cfg.Genesis = g
	cs, err := chainservice.NewBuilder(cfg, chainservice.WithFactoryOptions(factory.DisableMintGasDebitRiskCheckOption())).Build()
	r.NoError(err)
	r.NoError(cs.Start(context.Background()))
	t.Cleanup(func() { _ = cs.Stop(context.Background()) })
	if erigon {
		// the node runs the EVM on the Erigon adapter only when it opened
		// the history store
		_, err := os.Stat(cfg.Chain.HistoryIndexPath)
		r.NoError(err)
	}
	return cs
}

func nfNewEnv(t *testing.T, g genesis.Genesis) *nfEnv {
	return &nfEnv{t: t, r: require.New(t), g: g, ts: time.Unix(g.Timestamp, 0), gate: g.ToBeEnabledBlockHeight}
}

// setGate schedules the next hardfork; it must be called before the first
// block, since the nodes are built on first use
func (e *nfEnv) setGate(h uint64) {
	e.r.Nil(e.nodes, "nodes already started")
	e.g.ToBeEnabledBlockHeight = h
	e.gate = h
}

func (e *nfEnv) node() *chainservice.ChainService {
	if e.nodes == nil {
		e.nodes = []*chainservice.ChainService{nfNewNode(e.t, e.g, false), nfNewNode(e.t, e.g, false), nfNewNode(e.t, e.g, true)}
	}
	return e.nodes[0]
}

func (e *nfEnv) tipHeight() uint64 {
	if e.nodes == nil {
		return 0
	}
	return e.node().Blockchain().TipHeight()
}

func (e *nfEnv) nonce(k int) uint64 {
	n, err := e.node().ActionPool().GetPendingNonce(identityset.Address(k).String())
	e.r.NoError(err)
	return n
}

func (e *nfEnv) add(selp *action.SealedEnvelope) *action.SealedEnvelope {
	e.r.NoError(e.node().ActionPool().Add(context.Background(), selp))
	return selp
}

// mint has the first node mint and commit a block, then the two others
// validate and commit it
func (e *nfEnv) mint() *block.Block {
	e.ts = e.ts.Add(5 * time.Second)
	blk, err := e.node().Blockchain().MintNewBlock(e.ts)
	e.r.NoError(err)
	e.r.NoError(e.node().Blockchain().CommitBlock(blk))
	e.node().ActionPool().Reset()
	for i, n := range e.nodes[1:] {
		e.r.NoError(n.Blockchain().ValidateBlock(blk), "validator %d at height %d", i+1, blk.Height())
		e.r.NoError(n.Blockchain().CommitBlock(blk), "validator %d at height %d", i+1, blk.Height())
	}
	e.blocks = append(e.blocks, blk)
	return blk
}

func (e *nfEnv) receiptOf(blk *block.Block, selp *action.SealedEnvelope) *action.Receipt {
	h, err := selp.Hash()
	e.r.NoError(err)
	for _, rc := range blk.Receipts {
		if rc.ActionHash == h {
			return rc
		}
	}
	e.r.FailNow("receipt not found")
	return nil
}

func nfEthAddr(k int) common.Address { return common.BytesToAddress(identityset.Address(k).Bytes()) }

func nfIoAddr(a common.Address) string {
	ioAddr, err := address.FromBytes(a.Bytes())
	if err != nil {
		panic(err)
	}
	return ioAddr.String()
}

func (e *nfEnv) native(k int, to string, gas uint64, data []byte) *action.SealedEnvelope {
	selp, err := action.Sign((&action.EnvelopeBuilder{}).SetNonce(e.nonce(k)).SetGasLimit(gas).
		SetGasPrice(nfGasPrice).SetChainID(1).SetAction(action.NewExecution(to, big.NewInt(0), data)).Build(),
		identityset.PrivateKey(k))
	e.r.NoError(err)
	return selp
}

// web3 signs an Ethereum tx from identityset key k and loads it as a node would
func (e *nfEnv) web3(k int, txdata types.TxData) (*action.SealedEnvelope, error) {
	tx, err := types.SignNewTx(identityset.PrivateKey(k).EcdsaPrivateKey().(*ecdsa.PrivateKey),
		types.LatestSignerForChainID(big.NewInt(nfEvmNetworkID)), txdata)
	e.r.NoError(err)
	raw, err := tx.MarshalBinary()
	e.r.NoError(err)
	_, sig, pubkey, err := action.ExtractTypeSigPubkey(tx)
	e.r.NoError(err)
	core, err := action.EthRawToContainer(1, hex.EncodeToString(raw))
	if err != nil {
		return nil, err
	}
	return (&action.Deserializer{}).SetEvmNetworkID(nfEvmNetworkID).ActionToSealedEnvelope(&iotextypes.Action{
		Core:         core,
		SenderPubKey: pubkey.Bytes(),
		Signature:    sig,
		Encoding:     iotextypes.Encoding_TX_CONTAINER,
	})
}

func (e *nfEnv) mustWeb3(k int, txdata types.TxData) *action.SealedEnvelope {
	selp, err := e.web3(k, txdata)
	e.r.NoError(err)
	return selp
}

// nfRecorderRuntime stores GASPRICE under the caller's address and logs it:
// GASPRICE CALLER SSTORE GASPRICE PUSH1 0 MSTORE PUSH1 32 PUSH1 0 LOG0 STOP
var nfRecorderRuntime = []byte{
	byte(vm.GASPRICE), byte(vm.CALLER), byte(vm.SSTORE),
	byte(vm.GASPRICE), byte(vm.PUSH1), 0, byte(vm.MSTORE),
	byte(vm.PUSH1), 32, byte(vm.PUSH1), 0, byte(vm.LOG0), byte(vm.STOP),
}

// nfInitCode returns init code that deploys runtime
func nfInitCode(runtime []byte) []byte {
	return append([]byte{byte(vm.PUSH1), byte(len(runtime)), byte(vm.DUP1), byte(vm.PUSH1), 0x0b, byte(vm.PUSH1), 0,
		byte(vm.CODECOPY), byte(vm.PUSH1), 0, byte(vm.RETURN)}, runtime...)
}

// runBatch sends the batch of transactions. The first run deploys the
// recorder; every run then sends one block of calls and one block calling the
// EOAs delegated to the recorder in it.
func (e *nfEnv) runBatch(tag string) {
	pragueEVM := e.g.IsYap(e.tipHeight() + 1)
	if e.recorder == "" {
		deploy := e.add(e.native(28, "", 1_000_000, nfInitCode(nfRecorderRuntime)))
		blk := e.mint()
		rc := e.receiptOf(blk, deploy)
		e.r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status)
		e.recorder = rc.ContractAddress
		// an empty block, so the calls below see a base fee that moved
		e.mint()
	}
	recorder := common.BytesToAddress(nfMustAddr(e.recorder).Bytes())
	tip := uint256.NewInt(1_000)
	var cb nfCallBlock
	call := func(name string, dynamic bool, selp *action.SealedEnvelope) {
		e.add(selp)
		cb.calls = append(cb.calls, nfCall{name, selp, dynamic})
	}
	// a legacy tx
	call("legacy", false, e.native(20, e.recorder, 100_000, nil))
	// an access-list tx
	call("accesslist", false, e.mustWeb3(21, &types.AccessListTx{
		ChainID: big.NewInt(nfEvmNetworkID), Nonce: e.nonce(21), GasPrice: nfGasPrice, Gas: 100_000, To: &recorder,
		AccessList: types.AccessList{{Address: recorder}},
	}))
	// a dynamic-fee tx with room under its fee cap: pays baseFee+tip
	call("dynamic", true, e.mustWeb3(22, &types.DynamicFeeTx{
		ChainID: big.NewInt(nfEvmNetworkID), Nonce: e.nonce(22), GasTipCap: tip.ToBig(),
		GasFeeCap: new(big.Int).Mul(nfGasPrice, big.NewInt(4)), Gas: 100_000, To: &recorder,
	}))
	// a dynamic-fee tx capped by its fee cap: pays the fee cap
	capped := e.mustWeb3(23, &types.DynamicFeeTx{
		ChainID: big.NewInt(nfEvmNetworkID), Nonce: e.nonce(23), GasTipCap: nfCappedFee,
		GasFeeCap: nfCappedFee, Gas: 100_000, To: &recorder,
	})
	call("capped", true, capped)
	cb.capped = &cb.calls[len(cb.calls)-1]

	var authorities []int
	if pragueEVM {
		// EIP-7702: keys 24, 25 and 26 delegate to the recorder with chain ID
		// 0, the chain's own ID and another ID; only the first two apply
		type authSpec struct {
			k       int
			chainID *uint256.Int
		}
		specs := []authSpec{{24, uint256.NewInt(0)}, {25, uint256.NewInt(nfEvmNetworkID)}, {26, uint256.NewInt(nfEvmNetworkID + 1)}}
		var auths []types.SetCodeAuthorization
		for _, s := range specs {
			// a fresh delegation each run: from the second run the authority
			// re-delegates to the same target
			auth, err := types.SignSetCode(identityset.PrivateKey(s.k).EcdsaPrivateKey().(*ecdsa.PrivateKey), types.SetCodeAuthorization{
				ChainID: *s.chainID, Address: recorder, Nonce: e.nonce(s.k),
			})
			e.r.NoError(err)
			auths = append(auths, auth)
			authorities = append(authorities, s.k)
		}
		e.add(e.mustWeb3(27, &types.SetCodeTx{
			ChainID: uint256.NewInt(nfEvmNetworkID), Nonce: e.nonce(27), GasTipCap: tip,
			GasFeeCap: uint256.MustFromBig(new(big.Int).Mul(nfGasPrice, big.NewInt(4))), Gas: 300_000,
			To: recorder, AuthList: auths,
		}))
		// an authorization whose chain ID equals the chain's only in its low
		// 64 bits never gets this far: the tx container refuses it at load
		aliased := new(uint256.Int).Lsh(uint256.NewInt(1), 64)
		aliased.Add(aliased, uint256.NewInt(nfEvmNetworkID))
		auth, err := types.SignSetCode(identityset.PrivateKey(26).EcdsaPrivateKey().(*ecdsa.PrivateKey), types.SetCodeAuthorization{
			ChainID: *aliased, Address: recorder, Nonce: 0,
		})
		e.r.NoError(err)
		_, err = e.web3(27, &types.SetCodeTx{
			ChainID: uint256.NewInt(nfEvmNetworkID), Nonce: e.nonce(27) + 1, GasTipCap: tip,
			GasFeeCap: uint256.MustFromBig(nfGasPrice), Gas: 300_000, To: recorder,
			AuthList: []types.SetCodeAuthorization{auth},
		})
		e.notes = append(e.notes, fmt.Sprintf("%s/aliased-auth-chain-id\trefused=%t", tag, err != nil))
		// an execution whose gas covers the intrinsic gas but not the
		// EIP-7623 data floor is refused at admission
		data := make([]byte, 100)
		floor, err := action.FloorDataGas(data)
		e.r.NoError(err)
		err = e.node().ActionPool().Add(context.Background(), e.native(28, e.recorder, floor-1, data))
		e.notes = append(e.notes, fmt.Sprintf("%s/below-floor\trefused=%t", tag, err != nil))
	}
	cb.blk = e.mint()
	e.callBlocks = append(e.callBlocks, cb)

	// call the EOAs that authorized a delegation to the recorder: those whose
	// authorization applied run the recorder and log GASPRICE
	var db nfDelegatedBlock
	for _, k := range authorities {
		to := nfEthAddr(k)
		db.calls = append(db.calls, nfCall{fmt.Sprintf("delegated%d", k), e.add(e.mustWeb3(20, &types.DynamicFeeTx{
			ChainID: big.NewInt(nfEvmNetworkID), Nonce: e.nonce(20), GasTipCap: tip.ToBig(),
			GasFeeCap: new(big.Int).Mul(nfGasPrice, big.NewInt(4)), Gas: 100_000, To: &to,
		})), true})
		db.applied = append(db.applied, k != 26)
	}
	db.blk = e.mint()
	if len(db.calls) > 0 {
		e.delegatedBlocks = append(e.delegatedBlocks, db)
	}
}

// runMigrate sends, in its own block, a MigrateStake whose staking contract
// call is handed more than its intrinsic gas and less than its data floor. The
// first call registers a candidate and stakes the buckets to migrate first.
func (e *nfEnv) runMigrate() {
	if e.buckets == nil {
		owner := identityset.Address(nfCandOwner).String()
		e.add(nfMust(action.SignedCandidateRegister(e.nonce(nfCandOwner), "nfcand", owner, owner, owner,
			"1200000000000000000000000", 1, true, nil, 1_000_000, nfGasPrice, identityset.PrivateKey(nfCandOwner), action.WithChainID(1))))
		// the stakes go in the next block, after the candidate exists
		e.mint()
		var stakes []*action.SealedEnvelope
		for i := 0; i < 3; i++ {
			stakes = append(stakes, e.add(nfMust(action.SignedCreateStake(e.nonce(nfMigrator), "nfcand", "1000000000000000000000", 1, true, nil,
				1_000_000, nfGasPrice, identityset.PrivateKey(nfMigrator), action.WithChainID(1)))))
		}
		blk := e.mint()
		for _, st := range stakes {
			rc := e.receiptOf(blk, st)
			e.r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status)
			for _, l := range rc.Logs() {
				if len(l.Topics) > 1 {
					e.buckets = append(e.buckets, new(big.Int).SetBytes(l.Topics[1][:]).Uint64())
				}
			}
		}
		e.r.Len(e.buckets, 3)
	}
	// the inner call packs 68 bytes: intrinsic gas 16,800 and data floor
	// 27,000; it is handed the limit less the migration's own 10,000
	bucket := e.buckets[len(e.migrations)]
	selp := e.add(nfMust(action.SignedMigrateStake(e.nonce(nfMigrator), bucket, 30_000, nfGasPrice,
		identityset.PrivateKey(nfMigrator), action.WithChainID(1))))
	e.migrations = append(e.migrations, nfMigration{e.mint(), selp, bucket})
}

func nfMust(selp *action.SealedEnvelope, err error) *action.SealedEnvelope {
	if err != nil {
		panic(err)
	}
	return selp
}

func nfMustAddr(s string) address.Address {
	a, err := address.FromString(s)
	if err != nil {
		panic(err)
	}
	return a
}

func nfBlockLine(key string, b *block.Block) string {
	var rcs []string
	for _, rc := range b.Receipts {
		var logs []string
		for _, l := range rc.Logs() {
			logs = append(logs, hex.EncodeToString(l.Data))
		}
		rcs = append(rcs, fmt.Sprintf("%d/%d/%s/[%s]", rc.Status, rc.GasConsumed, rc.EffectiveGasPrice, strings.Join(logs, ";")))
	}
	var txLogs hash.Hash256
	if l := b.TransactionLog(); l != nil {
		txLogs = hash.Hash256b(l.Serialize())
	}
	digest, receiptRoot := b.DeltaStateDigest(), b.ReceiptRoot()
	return fmt.Sprintf("%s\tdigest=%x\treceiptRoot=%x\ttxLogs=%x\tbaseFee=%s\treceipts=%s",
		key, digest[:], receiptRoot[:], txLogs[:8], b.BaseFee(), strings.Join(rcs, ","))
}

func nfReadGolden(t *testing.T, path string) map[string]string {
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	want := make(map[string]string)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if l := sc.Text(); l != "" {
			want[strings.SplitN(l, "\t", 2)[0]] = l
		}
	}
	require.NoError(t, sc.Err())
	return want
}
