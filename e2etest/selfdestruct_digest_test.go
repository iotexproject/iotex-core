package e2etest

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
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

// TestSelfDestructDeltaStateDigest guards the delta state digest (the hash of
// the block's state writes, checked by ValidateBlock) and the receipt root of
// blocks with SELFDESTRUCT and a few control transactions, in every mainnet
// fork regime. The golden values were produced by the node before the
// go-ethereum v1.17 upgrade, so a mismatch means that nodes before and after
// the upgrade would reject each other's blocks.
//
// To regenerate the golden file, copy this file into a checkout of master
// 9be6ff390 (go-ethereum v1.15 base) and run there:
//
//	IOTEX_SELFDESTRUCT_DIGEST_GOLDEN=update go test ./e2etest -run TestSelfDestructDeltaStateDigest -count=1
//
// then copy e2etest/testdata/selfdestruct_digest_golden.txt back. The file is
// written in the same format that the test compares.
func TestSelfDestructDeltaStateDigest(t *testing.T) {
	goldenPath := filepath.Join("testdata", "selfdestruct_digest_golden.txt")
	update := os.Getenv("IOTEX_SELFDESTRUCT_DIGEST_GOLDEN") == "update"
	var want map[string]string
	if !update {
		want = sdReadGolden(t, goldenPath)
	}
	results := make([][]string, len(sdRegimes))
	t.Run("regimes", func(t *testing.T) {
		for i, rg := range sdRegimes {
			i, rg := i, rg
			t.Run(rg.name, func(t *testing.T) {
				t.Parallel()
				got := sdRunRegime(t, rg)
				results[i] = got
				if update {
					return
				}
				diffs := 0
				for _, l := range got {
					key := strings.SplitN(l, "\t", 2)[0]
					if exp := want[key]; exp != l {
						diffs++
						t.Errorf("block differs from the pre-upgrade node\n got: %s\nwant: %s", l, exp)
					}
				}
				if diffs > 0 {
					t.Errorf("%d of %d blocks differ", diffs, len(got))
				}
			})
		}
	})
	var lines []string
	for _, r := range results {
		lines = append(lines, r...)
	}
	if update {
		require.NoError(t, os.MkdirAll(filepath.Dir(goldenPath), 0o755))
		require.NoError(t, os.WriteFile(goldenPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
		return
	}
	require.Len(t, lines, len(want), "number of blocks differs from the golden file")
}

func sdReadGolden(t *testing.T, path string) map[string]string {
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	want := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := sc.Text(); l != "" {
			want[strings.SplitN(l, "\t", 2)[0]] = l
		}
	}
	require.NoError(t, sc.Err())
	return want
}

// sdRegime enables every mainnet hardfork up to and including last.
type sdRegime struct{ name, last string }

var sdRegimes = []sdRegime{
	{"01pacific", "Aleutian"}, {"02bering", "Fairbank"}, {"03greenland", "Greenland"}, {"04hawaii", "Hawaii"},
	{"05iceland", "Newfoundland"}, {"06okhotsk", "Redsea"}, {"07sumatra", "Tsunami"}, {"08upernavik", "Upernavik"},
	{"09vanuatu", "Vanuatu"}, {"10wake", "XinguBeta"}, {"11yap", "YapBeta"}, {"12zanzibar", "ZanzibarGamma"},
}

func sdGenesis(last string) genesis.Genesis {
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
	for k := 24; k <= 28; k++ {
		g.InitBalanceMap[identityset.Address(k).String()] = "100000000000000000000000000"
	}
	return g
}

func sdNewNode(t *testing.T, g genesis.Genesis) *chainservice.ChainService {
	r := require.New(t)
	dir := t.TempDir()
	cfg := deepcopy.Copy(config.Default).(config.Config)
	cfg.Consensus.Scheme = config.NOOPScheme
	cfg.Chain.ID = 1
	cfg.Chain.EVMNetworkID = 4689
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
	cfg.Chain.RejectSetCodeTx = false
	cfg.ActPool.Store = nil
	cfg.ActPool.MinGasPriceStr = "0"
	cfg.Genesis = g
	cs, err := chainservice.NewBuilder(cfg, chainservice.WithFactoryOptions(factory.DisableMintGasDebitRiskCheckOption())).Build()
	r.NoError(err)
	r.NoError(cs.Start(context.Background()))
	t.Cleanup(func() { _ = cs.Stop(context.Background()) })
	return cs
}

// sdRunRegime runs all scenarios on one chain and returns one line per block.
func sdRunRegime(t *testing.T, rg sdRegime) []string {
	g := sdGenesis(rg.last)
	e := &sdEnv{t: t, r: require.New(t), cs: sdNewNode(t, g), g: g, ts: time.Unix(g.Timestamp, 0)}
	var lines []string
	for _, sc := range sdScenarios() {
		e.scenario, e.blocks = sc.name, nil
		sc.run(e)
		for i, b := range e.blocks {
			lines = append(lines, sdBlockLine(fmt.Sprintf("%s/%s/%d", rg.name, sc.name, i), b))
		}
	}
	return lines
}

func sdBlockLine(key string, b *block.Block) string {
	var rcs []string
	for _, rc := range b.Receipts {
		rcs = append(rcs, fmt.Sprintf("%d/%d", rc.Status, rc.GasConsumed))
	}
	var txLogs hash.Hash256
	if l := b.TransactionLog(); l != nil {
		txLogs = hash.Hash256b(l.Serialize())
	}
	digest, receiptRoot := b.DeltaStateDigest(), b.ReceiptRoot()
	return fmt.Sprintf("%s\tdigest=%x\treceiptRoot=%x\ttxLogs=%x\treceipts=%s",
		key, digest[:], receiptRoot[:], txLogs[:8], strings.Join(rcs, ","))
}

type sdEnv struct {
	t        *testing.T
	r        *require.Assertions
	cs       *chainservice.ChainService
	g        genesis.Genesis
	ts       time.Time
	scenario string
	blocks   []*block.Block
	all      []*block.Block
}

var sdGasPrice = big.NewInt(1_000_000_000_000)

func (e *sdEnv) add(selp *action.SealedEnvelope) *action.SealedEnvelope {
	e.r.NoError(e.cs.ActionPool().Add(context.Background(), selp), e.scenario)
	return selp
}

func (e *sdEnv) nonce(k int) uint64 {
	n, err := e.cs.ActionPool().GetPendingNonce(identityset.Address(k).String())
	e.r.NoError(err)
	return n
}

func (e *sdEnv) sign(k int, elp action.Envelope) *action.SealedEnvelope {
	selp, err := action.Sign(elp, identityset.PrivateKey(k))
	e.r.NoError(err)
	return selp
}

// exec sends an execution from identityset key k; to == "" deploys a contract.
func (e *sdEnv) exec(k int, to string, value int64, data []byte) *action.SealedEnvelope {
	return e.add(e.sign(k, (&action.EnvelopeBuilder{}).SetNonce(e.nonce(k)).SetGasLimit(3_000_000).
		SetGasPrice(sdGasPrice).SetChainID(1).SetAction(action.NewExecution(to, big.NewInt(value), data)).Build()))
}

func (e *sdEnv) transfer(k int, to string, value int64) *action.SealedEnvelope {
	return e.add(e.sign(k, (&action.EnvelopeBuilder{}).SetNonce(e.nonce(k)).SetGasLimit(100_000).
		SetGasPrice(sdGasPrice).SetChainID(1).SetAction(action.NewTransfer(big.NewInt(value), to, nil)).Build()))
}

func (e *sdEnv) mint() {
	e.ts = e.ts.Add(5 * time.Second)
	blk, err := e.cs.Blockchain().MintNewBlock(e.ts)
	e.r.NoError(err)
	e.r.NoError(e.cs.Blockchain().CommitBlock(blk))
	e.cs.ActionPool().Reset()
	e.blocks = append(e.blocks, blk)
	e.all = append(e.all, blk)
}

// deploy deploys runtime code with the given balance in its own block and
// returns the contract address.
func (e *sdEnv) deploy(runtime []byte, balance int64) string {
	selp := e.exec(28, "", balance, sdInitCode(runtime))
	e.mint()
	return e.contractOf(selp)
}

func (e *sdEnv) contractOf(selp *action.SealedEnvelope) string {
	h, err := selp.Hash()
	e.r.NoError(err)
	for i := len(e.all) - 1; i >= 0; i-- {
		for _, rc := range e.all[i].Receipts {
			if rc.ActionHash == h {
				e.r.Equal(uint64(iotextypes.ReceiptStatus_Success), rc.Status, "deploy failed in %s", e.scenario)
				return rc.ContractAddress
			}
		}
	}
	e.r.FailNow("deployment not found", e.scenario)
	return ""
}

// ---- bytecode helpers ----

func sdAddr(s string) []byte {
	a, err := address.FromString(s)
	if err != nil {
		panic(err)
	}
	return a.Bytes()
}

// sdFresh returns an address that has never been used, derived from tag.
func sdFresh(tag string) string {
	a, err := address.FromBytes(crypto.Keccak256([]byte("selfdestruct-digest/" + tag))[:20])
	if err != nil {
		panic(err)
	}
	return a.String()
}

func sdOps(ops ...vm.OpCode) []byte {
	b := make([]byte, len(ops))
	for i, op := range ops {
		b[i] = byte(op)
	}
	return b
}

func sdCat(parts ...[]byte) []byte {
	var b []byte
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

func sdPush1(v byte) []byte            { return []byte{byte(vm.PUSH1), v} }
func sdPushAddr(s string) []byte       { return append([]byte{byte(vm.PUSH20)}, sdAddr(s)...) }
func sdSelfdestructTo(s string) []byte { return sdCat(sdPushAddr(s), sdOps(vm.SELFDESTRUCT)) }

var (
	sdSelfdestructSelf     = sdOps(vm.ADDRESS, vm.SELFDESTRUCT)
	sdSelfdestructCaller   = sdOps(vm.CALLER, vm.SELFDESTRUCT)
	sdSelfdestructCalldata = sdCat(sdPush1(0), sdOps(vm.CALLDATALOAD, vm.SELFDESTRUCT))
	sdStop                 = sdOps(vm.STOP)
	sdRevert               = sdCat(sdPush1(0), sdOps(vm.DUP1, vm.REVERT))
	sdInvalid              = sdOps(vm.INVALID)
)

// sdInitCode returns init code that deploys runtime.
func sdInitCode(runtime []byte) []byte {
	return sdCat(sdPush1(byte(len(runtime))), sdOps(vm.DUP1), sdPush1(0x0b), sdPush1(0), sdOps(vm.CODECOPY),
		sdPush1(0), sdOps(vm.RETURN), runtime)
}

// sdCall returns CALL/CALLCODE(target, value) with all gas and no data; the
// value is CALLVALUE when value < 0. The result is popped.
func sdCall(op vm.OpCode, target string, value int) []byte {
	v := sdOps(vm.CALLVALUE)
	if value >= 0 {
		v = sdPush1(byte(value))
	}
	return sdCat(sdPush1(0), sdPush1(0), sdPush1(0), sdPush1(0), v, sdPushAddr(target), sdOps(vm.GAS, op, vm.POP))
}

// sdCallGas is CALL(target, 0) with a fixed gas allowance.
func sdCallGas(target string, gas byte) []byte {
	return sdCat(sdPush1(0), sdPush1(0), sdPush1(0), sdPush1(0), sdPush1(0), sdPushAddr(target), sdPush1(gas), sdOps(vm.CALL, vm.POP))
}

func sdDelegateCall(target string) []byte {
	return sdCat(sdPush1(0), sdPush1(0), sdPush1(0), sdPush1(0), sdPushAddr(target), sdOps(vm.GAS, vm.DELEGATECALL, vm.POP))
}

func sdStaticCall(target string) []byte {
	return sdCat(sdPush1(0), sdPush1(0), sdPush1(0), sdPush1(0), sdPushAddr(target), sdOps(vm.GAS, vm.STATICCALL, vm.POP))
}

func sdSstore(key, value byte) []byte { return sdCat(sdPush1(value), sdPush1(key), sdOps(vm.SSTORE)) }

// sdLog0 emits LOG0 with empty data.
var sdLog0 = sdCat(sdPush1(0), sdPush1(0), sdOps(vm.LOG0))

// sdOutOfGas loops until all gas is used.
func sdOutOfGas(offset int) []byte {
	return sdCat(sdOps(vm.JUMPDEST), sdPush1(byte(offset)), sdOps(vm.JUMP))
}

// sdFactory creates a child from childInit with value = CALLVALUE (CREATE, or
// CREATE2 with salt 0), calls the child once, then stops or reverts.
func sdFactory(childInit []byte, create2, revert bool) []byte {
	l := byte(len(childInit))
	create := sdCat(sdPush1(l), sdPush1(0), sdOps(vm.CALLVALUE, vm.CREATE))
	if create2 {
		create = sdCat(sdPush1(0), sdPush1(l), sdPush1(0), sdOps(vm.CALLVALUE, vm.CREATE2))
	}
	// stack after create: [child]; CALL(gas, child, 0, 0, 0, 0, 0)
	call := sdCat(sdPush1(0), sdPush1(0), sdPush1(0), sdPush1(0), sdPush1(0), sdOps(vm.DUP6, vm.GAS, vm.CALL, vm.POP, vm.POP))
	tail := sdStop
	if revert {
		tail = sdRevert
	}
	head := func(off byte) []byte { return sdCat(sdPush1(l), sdPush1(off), sdPush1(0), sdOps(vm.CODECOPY)) }
	n := len(head(0)) + len(create) + len(call) + len(tail)
	return sdCat(head(byte(n)), create, call, tail, childInit)
}

// ---- scenarios ----

type sdScenario struct {
	name string
	run  func(e *sdEnv)
}

func sdScenarios() []sdScenario {
	benef := identityset.Address(11).String()
	prec, _ := address.FromBytes(common.HexToAddress("0x0000000000000000000000000000000000000004").Bytes())
	var s []sdScenario
	add := func(name string, f func(e *sdEnv)) { s = append(s, sdScenario{name, f}) }

	// existing contract with balance bal self-destructs when called with value v
	existing := func(runtime func(e *sdEnv) []byte, bal, v int64, data func(c string) []byte) func(e *sdEnv) {
		return func(e *sdEnv) {
			c := e.deploy(runtime(e), bal)
			var cd []byte
			if data != nil {
				cd = data(c)
			}
			e.exec(27, c, v, cd)
			e.mint()
		}
	}
	code := func(b []byte) func(*sdEnv) []byte { return func(*sdEnv) []byte { return b } }
	pad := func(c string) []byte { return common.LeftPadBytes(sdAddr(c), 32) }

	add("sd01_existing_self_balance", existing(code(sdSelfdestructSelf), 1000, 0, nil))
	add("sd02_existing_self_balance_callvalue", existing(code(sdSelfdestructSelf), 1000, 100, nil))
	add("sd03_existing_self_zero", existing(code(sdSelfdestructSelf), 0, 0, nil))
	add("sd04_existing_self_zero_callvalue", existing(code(sdSelfdestructSelf), 0, 100, nil))
	add("sd05_existing_to_eoa_balance", existing(code(sdSelfdestructTo(benef)), 1000, 0, nil))
	add("sd06_existing_to_eoa_zero", existing(code(sdSelfdestructTo(benef)), 0, 0, nil))
	add("sd07_existing_to_caller_callvalue", existing(code(sdSelfdestructCaller), 1000, 100, nil))
	add("sd08_existing_to_self_via_calldata", existing(code(sdSelfdestructCalldata), 1000, 0, pad))
	add("sd09_existing_to_fresh_balance", existing(func(*sdEnv) []byte { return sdSelfdestructTo(sdFresh("sd09")) }, 1000, 0, nil))
	add("sd10_existing_to_contract", func(e *sdEnv) {
		target := e.deploy(sdStop, 0)
		c := e.deploy(sdSelfdestructCalldata, 1000)
		e.exec(27, c, 0, pad(target))
		e.mint()
	})

	ctor := func(init func() []byte, v int64) func(e *sdEnv) {
		return func(e *sdEnv) { e.exec(28, "", v, init()); e.mint() }
	}
	add("sd11_ctor_self_balance", ctor(func() []byte { return sdSelfdestructSelf }, 1000))
	add("sd12_ctor_self_zero", ctor(func() []byte { return sdSelfdestructSelf }, 0))
	add("sd13_ctor_to_eoa_balance", ctor(func() []byte { return sdSelfdestructTo(benef) }, 1000))
	add("sd14_ctor_to_eoa_zero", ctor(func() []byte { return sdSelfdestructTo(benef) }, 0))
	add("sd15_ctor_to_fresh_balance", ctor(func() []byte { return sdSelfdestructTo(sdFresh("sd15")) }, 1000))
	add("sd16_ctor_to_precompile_balance", ctor(func() []byte { return sdSelfdestructTo(prec.String()) }, 1000))
	add("sd17_ctor_to_caller_balance", ctor(func() []byte { return sdSelfdestructCaller }, 1000))

	// factory creates a child and calls it in the same transaction
	factory := func(childInit []byte, v int64, create2, revert bool) func(e *sdEnv) {
		return func(e *sdEnv) {
			f := e.deploy(sdFactory(childInit, create2, revert), 0)
			e.exec(27, f, v, nil)
			e.mint()
		}
	}
	add("sd20_factory_child_runtime_self", factory(sdInitCode(sdSelfdestructSelf), 1000, false, false))
	add("sd21_factory_child_runtime_to_factory", factory(sdInitCode(sdSelfdestructCaller), 1000, false, false))
	add("sd22_factory_child_runtime_to_eoa", factory(sdInitCode(sdSelfdestructTo(benef)), 1000, false, false))
	add("sd23_factory_child_runtime_self_zero", factory(sdInitCode(sdSelfdestructSelf), 0, false, false))
	add("sd24_factory_child_ctor_self", factory(sdSelfdestructSelf, 1000, false, false))
	add("sd25_factory_child_ctor_to_eoa", factory(sdSelfdestructTo(benef), 1000, false, false))
	add("sd26_factory_child_to_eoa_then_revert", factory(sdInitCode(sdSelfdestructTo(benef)), 1000, false, true))
	add("sd27_factory_child_self_then_revert", factory(sdInitCode(sdSelfdestructSelf), 1000, false, true))
	add("sd28_create2_child_runtime_self", factory(sdInitCode(sdSelfdestructSelf), 1000, true, false))

	add("sd30_two_txs_same_block_to_caller", func(e *sdEnv) {
		c := e.deploy(sdSelfdestructCaller, 1000)
		e.exec(27, c, 0, nil)
		e.exec(26, c, 50, nil)
		e.mint()
	})
	// wrapper calls the target twice in one transaction (value then 0)
	twice := func(runtime func() []byte) func(e *sdEnv) {
		return func(e *sdEnv) {
			c := e.deploy(runtime(), 1000)
			w := e.deploy(sdCat(sdCall(vm.CALL, c, -1), sdCall(vm.CALL, c, 0), sdStop), 0)
			e.exec(27, w, 70, nil)
			e.mint()
		}
	}
	add("sd31_twice_in_one_tx_self", twice(func() []byte { return sdSelfdestructSelf }))
	add("sd32_twice_in_one_tx_to_eoa", twice(func() []byte { return sdSelfdestructTo(benef) }))
	add("sd33_self_in_two_blocks", func(e *sdEnv) {
		c := e.deploy(sdSelfdestructSelf, 1000)
		e.exec(27, c, 0, nil)
		e.mint()
		e.exec(27, c, 0, nil)
		e.mint()
	})
	// wrapper calls the target, then the wrapper reverts, runs out of gas or
	// hits an invalid opcode
	wrapped := func(runtime func() []byte, v int64, tail func(prefix int) []byte) func(e *sdEnv) {
		return func(e *sdEnv) {
			c := e.deploy(runtime(), 1000)
			call := sdCall(vm.CALL, c, -1)
			w := e.deploy(sdCat(call, tail(len(call))), 0)
			e.exec(27, w, v, nil)
			e.mint()
		}
	}
	revert := func(int) []byte { return sdRevert }
	oog := func(prefix int) []byte { return sdOutOfGas(prefix) }
	invalid := func(int) []byte { return sdInvalid }
	add("sd40_to_eoa_then_outer_revert", wrapped(func() []byte { return sdSelfdestructTo(benef) }, 0, revert))
	add("sd41_self_then_outer_revert", wrapped(func() []byte { return sdSelfdestructSelf }, 30, revert))
	add("sd42_self_then_outer_out_of_gas", wrapped(func() []byte { return sdSelfdestructSelf }, 30, oog))
	add("sd43_to_eoa_then_outer_out_of_gas", wrapped(func() []byte { return sdSelfdestructTo(benef) }, 0, oog))
	add("sd44_self_then_outer_invalid", wrapped(func() []byte { return sdSelfdestructSelf }, 0, invalid))
	add("sd45_self_out_of_gas_in_frame", func(e *sdEnv) {
		// too little gas for SELFDESTRUCT after EIP-150; the caller continues
		c := e.deploy(sdSelfdestructSelf, 1000)
		w := e.deploy(sdCat(sdCallGas(c, 200), sdSstore(1, 1), sdStop), 0)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	// the caller keeps changing state after an existing contract
	// self-destructed to itself
	add("sd50_self_then_caller_writes", func(e *sdEnv) {
		c := e.deploy(sdSelfdestructSelf, 1000)
		w := e.deploy(sdCat(sdCall(vm.CALL, c, 0), sdSstore(1, 2), sdLog0, sdCall(vm.CALL, benef, 3), sdStop), 100)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	add("sd51_self_then_value_to_it_same_tx", func(e *sdEnv) {
		c := e.deploy(sdSelfdestructSelf, 1000)
		w := e.deploy(sdCat(sdCall(vm.CALL, c, 0), sdCall(vm.CALL, c, 7), sdStop), 100)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	add("sd52_self_then_create", func(e *sdEnv) {
		c := e.deploy(sdSelfdestructSelf, 1000)
		child := sdInitCode(sdStop)
		l := byte(len(child))
		pre := sdCall(vm.CALL, c, 0)
		body := func(off byte) []byte {
			return sdCat(sdPush1(l), sdPush1(off), sdPush1(0), sdOps(vm.CODECOPY), sdPush1(l), sdPush1(0), sdPush1(0), sdOps(vm.CREATE, vm.POP, vm.STOP))
		}
		w := e.deploy(sdCat(pre, body(byte(len(pre)+len(body(0)))), child), 0)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	add("sd53_to_eoa_then_transfer_and_call_next_txs", func(e *sdEnv) {
		c := e.deploy(sdSelfdestructTo(benef), 1000)
		e.exec(27, c, 0, nil)
		e.transfer(26, c, 9)
		e.exec(25, c, 4, nil)
		e.mint()
	})
	// SELFDESTRUCT in a DELEGATECALL/CALLCODE destroys the caller, whose
	// frame continues afterwards
	add("sd60_delegatecall_self_then_writes", func(e *sdEnv) {
		lib := e.deploy(sdSelfdestructSelf, 0)
		w := e.deploy(sdCat(sdDelegateCall(lib), sdSstore(1, 3), sdLog0, sdCall(vm.CALL, benef, 2), sdStop), 500)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	add("sd61_delegatecall_to_eoa_then_writes", func(e *sdEnv) {
		lib := e.deploy(sdSelfdestructTo(benef), 0)
		w := e.deploy(sdCat(sdDelegateCall(lib), sdSstore(1, 3), sdStop), 500)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	add("sd62_callcode_self", func(e *sdEnv) {
		lib := e.deploy(sdSelfdestructSelf, 0)
		w := e.deploy(sdCat(sdCall(vm.CALLCODE, lib, 0), sdSstore(1, 4), sdStop), 500)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	add("sd63_to_eoa_then_delegatecall_self_same_balance", func(e *sdEnv) {
		// a contract self-destructs to an EOA, then the caller self-destructs
		// to itself through DELEGATECALL with the same balance and no value
		// transfer in between
		x := e.deploy(sdSelfdestructTo(benef), 500)
		lib := e.deploy(sdSelfdestructSelf, 0)
		w := e.deploy(sdCat(sdCall(vm.CALL, x, 0), sdDelegateCall(lib), sdStop), 500)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	// a zero-balance contract self-destructs to itself after a non-zero
	// credit earlier in the transaction (before Cancun, the previous base's
	// AddBalance(this, 0) resets the amount SuicideTxLogMismatchPanic compares)
	add("sd64_zero_balance_forward_then_self", func(e *sdEnv) {
		c := e.deploy(sdCat(sdCall(vm.CALL, benef, -1), sdSelfdestructSelf), 0)
		e.exec(27, c, 5, nil)
		e.mint()
		e.transfer(26, benef, 1)
		e.mint()
	})
	add("sd65_ctor_zero_balance_forward_then_self", func(e *sdEnv) {
		e.exec(28, "", 5, sdCat(sdCall(vm.CALL, benef, -1), sdSelfdestructSelf))
		e.mint()
	})
	add("sd66_to_eoa_then_delegatecall_self_zero_balance", func(e *sdEnv) {
		x := e.deploy(sdSelfdestructTo(benef), 500)
		lib := e.deploy(sdSelfdestructSelf, 0)
		w := e.deploy(sdCat(sdCall(vm.CALL, x, 0), sdDelegateCall(lib), sdStop), 0)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	// after an existing contract self-destructed to itself, the caller starts
	// a frame that reverts: the contract's writes come before that frame's
	// snapshot and are not reverted with it
	add("sd67_self_then_call_reverting", func(e *sdEnv) {
		c := e.deploy(sdSelfdestructSelf, 1000)
		r := e.deploy(sdRevert, 0)
		w := e.deploy(sdCat(sdCall(vm.CALL, c, 0), sdCall(vm.CALL, r, 0), sdSstore(1, 1), sdStop), 10)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	add("sd68_self_then_create_reverting", func(e *sdEnv) {
		c := e.deploy(sdSelfdestructSelf, 1000)
		// CREATE with init code PUSH1 0 DUP1 REVERT, written with MSTORE8
		body := sdCat(sdPush1(0x60), sdPush1(0), sdOps(vm.MSTORE8), sdPush1(0), sdPush1(1), sdOps(vm.MSTORE8),
			sdPush1(0x80), sdPush1(2), sdOps(vm.MSTORE8), sdPush1(0xfd), sdPush1(3), sdOps(vm.MSTORE8),
			sdPush1(4), sdPush1(0), sdPush1(0), sdOps(vm.CREATE, vm.POP), sdSstore(1, 1), sdStop)
		w := e.deploy(sdCat(sdCall(vm.CALL, c, 0), body), 10)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	add("sd69_self_then_staticcall_then_call_reverting_with_value", func(e *sdEnv) {
		c := e.deploy(sdSelfdestructSelf, 1000)
		r := e.deploy(sdRevert, 0)
		w := e.deploy(sdCat(sdCall(vm.CALL, c, 0), sdStaticCall(c), sdCall(vm.CALL, r, 5), sdStop), 10)
		e.exec(27, w, 0, nil)
		e.mint()
	})
	// nested: V calls W, W calls C (an existing contract self-destructs to
	// itself), then W self-destructs right away, to itself or to an EOA,
	// with no state change in between; V continues afterwards
	nested := func(wTail func() []byte) func(e *sdEnv) {
		return func(e *sdEnv) {
			c := e.deploy(sdSelfdestructSelf, 1000)
			w := e.deploy(sdCat(sdCall(vm.CALL, c, 0), wTail()), 500)
			v := e.deploy(sdCat(sdCall(vm.CALL, w, 0), sdSstore(1, 1), sdCall(vm.CALL, c, 3), sdStop), 100)
			e.exec(27, v, 0, nil)
			e.mint()
		}
	}
	add("sd70_nested_self_then_caller_self", nested(func() []byte { return sdSelfdestructSelf }))
	add("sd71_nested_self_then_caller_to_eoa", nested(func() []byte { return sdSelfdestructTo(benef) }))

	// ---- controls without SELFDESTRUCT ----
	add("c01_transfers", func(e *sdEnv) {
		e.transfer(28, benef, 5)
		e.transfer(27, identityset.Address(17).String(), 7)
		e.mint()
	})
	add("c02_value_call_to_contract", func(e *sdEnv) {
		c := e.deploy(sdStop, 0)
		e.exec(27, c, 33, nil)
		e.mint()
	})
	add("c03_contract_sends_value_to_eoa", func(e *sdEnv) {
		c := e.deploy(sdCat(sdCall(vm.CALL, benef, -1), sdStop), 0)
		e.exec(27, c, 44, nil)
		e.mint()
	})
	add("c04_create_ok_fail_empty", func(e *sdEnv) {
		e.exec(28, "", 10, sdInitCode(sdStop))
		e.exec(28, "", 10, sdRevert)
		e.exec(28, "", 10, sdStop)
		e.mint()
	})
	add("c05_create2_and_collision", func(e *sdEnv) {
		f := e.deploy(sdCat(sdPush1(byte(len(sdInitCode(sdStop)))), sdPush1(0x11), sdPush1(0), sdOps(vm.CODECOPY),
			sdPush1(0), sdPush1(byte(len(sdInitCode(sdStop)))), sdPush1(0), sdOps(vm.CALLVALUE, vm.CREATE2, vm.POP, vm.STOP), sdInitCode(sdStop)), 0)
		e.exec(27, f, 5, nil)
		e.mint()
		e.exec(27, f, 5, nil)
		e.mint()
	})
	add("c06_sstore_set_clear", func(e *sdEnv) {
		c := e.deploy(sdCat(sdPush1(0), sdOps(vm.CALLDATALOAD), sdPush1(0), sdOps(vm.SSTORE, vm.STOP)), 0)
		e.exec(27, c, 0, common.LeftPadBytes([]byte{1}, 32))
		e.mint()
		e.exec(27, c, 0, common.LeftPadBytes([]byte{0}, 32))
		e.mint()
	})
	add("c07_revert_with_value", func(e *sdEnv) {
		c := e.deploy(sdRevert, 0)
		e.exec(27, c, 12, nil)
		e.mint()
	})
	add("c08_precompiles", func(e *sdEnv) {
		e.exec(27, prec.String(), 3, []byte("hello"))
		p2, _ := address.FromBytes(common.HexToAddress("0x0000000000000000000000000000000000000002").Bytes())
		e.exec(26, p2.String(), 0, []byte("abc"))
		e.mint()
	})
	add("c09_setcode_7702", func(e *sdEnv) {
		if e.g.YapBlockHeight == math.MaxUint64 {
			return
		}
		impl := e.deploy(sdStop, 0)
		e.add(sdSetCodeTx(e, 26, 25, common.BytesToAddress(sdAddr(impl))))
		e.mint()
		e.transfer(24, identityset.Address(25).String(), 3)
		e.mint()
	})
	for seed := int64(1); seed <= 3; seed++ {
		seed := seed
		add(fmt.Sprintf("r%02d_random_block", seed), func(e *sdEnv) { sdRandom(e, seed) })
	}
	return s
}

func sdSetCodeTx(e *sdEnv, senderK, authK int, impl common.Address) *action.SealedEnvelope {
	sk := identityset.PrivateKey(senderK).EcdsaPrivateKey().(*ecdsa.PrivateKey)
	ak := identityset.PrivateKey(authK).EcdsaPrivateKey().(*ecdsa.PrivateKey)
	auth, err := types.SignSetCode(ak, types.SetCodeAuthorization{ChainID: *uint256.NewInt(4689), Address: impl, Nonce: e.nonce(authK)})
	e.r.NoError(err)
	to := common.BytesToAddress(identityset.Address(23).Bytes())
	tx := types.MustSignNewTx(sk, types.LatestSignerForChainID(big.NewInt(4689)), &types.SetCodeTx{
		ChainID: uint256.NewInt(4689), Nonce: e.nonce(senderK), GasTipCap: uint256.NewInt(1_000_000_000_000),
		GasFeeCap: uint256.NewInt(2_000_000_000_000), Gas: 200000, To: to, Value: uint256.NewInt(0),
		AuthList: []types.SetCodeAuthorization{auth},
	})
	raw, err := tx.MarshalBinary()
	e.r.NoError(err)
	_, sig, pubkey, err := action.ExtractTypeSigPubkey(tx)
	e.r.NoError(err)
	pb := &iotextypes.Action{
		Core:         &iotextypes.ActionCore{ChainID: 1, Action: &iotextypes.ActionCore_TxContainer{TxContainer: &iotextypes.TxContainer{Raw: raw}}},
		SenderPubKey: pubkey.Bytes(), Signature: sig, Encoding: iotextypes.Encoding_TX_CONTAINER,
	}
	selp, err := (&action.Deserializer{}).SetEvmNetworkID(4689).ActionToSealedEnvelope(pb)
	e.r.NoError(err)
	return selp
}

// sdRandom mints blocks with a random mix of self-destructs and other
// transactions from several senders.
func sdRandom(e *sdEnv, seed int64) {
	rnd := rand.New(rand.NewSource(seed))
	benef := identityset.Address(11).String()
	sdAny := e.exec(28, "", 5000, sdInitCode(sdSelfdestructCalldata))
	sdSelf := e.exec(28, "", 5000, sdInitCode(sdSelfdestructSelf))
	store := e.exec(28, "", 0, sdInitCode(sdCat(sdPush1(0), sdOps(vm.CALLDATALOAD), sdPush1(0), sdOps(vm.SSTORE, vm.STOP))))
	fac := e.exec(28, "", 0, sdInitCode(sdFactory(sdInitCode(sdSelfdestructCaller), false, false)))
	fwd := e.exec(28, "", 0, sdInitCode(sdCat(sdCall(vm.CALL, benef, -1), sdStop)))
	stop := e.exec(28, "", 0, sdInitCode(sdStop))
	e.mint()
	cAny, cSelf, cStore, cFac, cFwd, cStop := e.contractOf(sdAny), e.contractOf(sdSelf), e.contractOf(store), e.contractOf(fac), e.contractOf(fwd), e.contractOf(stop)
	keys := []int{27, 26, 25, 24}
	for b := 0; b < 3; b++ {
		n := 6 + rnd.Intn(6)
		for i := 0; i < n; i++ {
			k := keys[rnd.Intn(len(keys))]
			switch rnd.Intn(9) {
			case 0:
				e.transfer(k, identityset.Address(10+rnd.Intn(8)).String(), int64(rnd.Intn(100)))
			case 1:
				e.exec(k, cStore, 0, common.LeftPadBytes([]byte{byte(rnd.Intn(3))}, 32))
			case 2:
				tgt := []string{benef, cStop, cAny, cFwd}[rnd.Intn(4)]
				e.exec(k, cAny, int64(rnd.Intn(50)), common.LeftPadBytes(sdAddr(tgt), 32))
			case 3:
				e.exec(k, cSelf, int64(rnd.Intn(50)), nil)
			case 4:
				e.exec(k, cFac, int64(rnd.Intn(50)), nil)
			case 5:
				e.exec(k, cFwd, int64(rnd.Intn(50)), nil)
			case 6:
				e.exec(k, "", int64(rnd.Intn(20)), sdInitCode(sdCat(sdSstore(0, 1), sdSelfdestructSelf)))
			case 7:
				e.exec(k, "", 0, sdRevert)
			case 8:
				e.exec(k, cStop, int64(rnd.Intn(50)), nil)
			}
		}
		e.mint()
	}
}
