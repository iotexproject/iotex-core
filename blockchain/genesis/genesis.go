// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package genesis

import (
	"encoding/hex"
	"math"
	"math/big"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/pkg/errors"
	"go.uber.org/config"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// _mainnetGenesisHash is Hash() of the mainnet genesis config. TestnetGrants is
// not among the fields Hash() covers, so a mainnet file still hashes to this
// after grants are appended to it and ValidateTestnetGrants still recognises it.
const _mainnetGenesisHash = "b337983730981c2d50f114eed5da9dd20b83c8c5e130beefdb3001dc858cfe8b"

// BunkerNet network chain IDs (IIP-67).
const (
	BunkerNetEVMChainID    uint32 = 4691
	BunkerNetNativeChainID uint32 = 3
)

// MaxBalanceBits is the width of the balance field in the Erigon secondary
// store, which holds it as a uint256. Every other path that moves balance
// conserves supply, so no account can approach the bound; a grant mints, so it
// is the one place a configured number can cross it. Past the bound the write
// panics in uint256.MustFromBig rather than failing, which takes the node down
// instead of rejecting the block -- hence the check here and the one in
// account.Protocol.CreatePreStates for the sum.
const MaxBalanceBits = 256

var (
	// Default contains the default genesis config
	Default = defaultConfig()

	_genesisTs     int64
	_loadGenesisTs sync.Once
)

func defaultConfig() Genesis {
	return Genesis{
		Blockchain: Blockchain{
			Timestamp:                 1553558500,
			BlockGasLimit:             20000000,
			TsunamiBlockGasLimit:      50000000,
			WakeBlockGasLimit:         25000000,
			ActionGasLimit:            5000000,
			BlockInterval:             10 * time.Second,
			NumSubEpochs:              15,
			DardanellesNumSubEpochs:   30,
			WakeNumSubEpochs:          60,
			NumDelegates:              24,
			NumCandidateDelegates:     36,
			TimeBasedRotation:         true,
			MinBlocksForBlobRetention: 345600,
			PacificBlockHeight:        432001,
			AleutianBlockHeight:       864001,
			BeringBlockHeight:         1512001,
			CookBlockHeight:           1641601,
			DardanellesBlockHeight:    1816201,
			DaytonaBlockHeight:        3238921,
			EasterBlockHeight:         4478761,
			FbkMigrationBlockHeight:   5157001,
			FairbankBlockHeight:       5165641,
			GreenlandBlockHeight:      6544441,
			HawaiiBlockHeight:         11267641,
			IcelandBlockHeight:        12289321,
			JutlandBlockHeight:        13685401,
			KamchatkaBlockHeight:      13816441,
			LordHoweBlockHeight:       13979161,
			MidwayBlockHeight:         16509241,
			NewfoundlandBlockHeight:   17662681,
			OkhotskBlockHeight:        21542761,
			PalauBlockHeight:          22991401,
			QuebecBlockHeight:         24838201,
			RedseaBlockHeight:         26704441,
			SumatraBlockHeight:        28516681,
			TsunamiBlockHeight:        29275561,
			UpernavikBlockHeight:      31174201,
			VanuatuBlockHeight:        33730921,
			WakeBlockHeight:           36893881,
			XinguBlockHeight:          41648761,
			XinguBetaBlockHeight:      41648761,
			YapBlockHeight:            48985561,
			YapBetaBlockHeight:        48985561,
			ZanzibarBlockHeight:       53533081,
			ZanzibarBetaBlockHeight:   53533081,
			ZanzibarGammaBlockHeight:  53533081,
			// The AutoDepositRegister iotex-hub writes compound registrations to, so
			// a preference set through the hub is the one the protocol acts on. Its
			// runtime is byte-identical to e2etest/autodeposit_bytecode, which is what
			// the slot constants in action/protocol/rewarding/autodeposit were derived
			// against -- IIP-59 reads those slots directly rather than calling
			// bucket(), so the address and that layout travel together.
			AutoDepositContractAddress: "io108ckwzlzpkhva7cnfceajlu7wu6ql5kq95uat9",
			ToBeEnabledBlockHeight:     math.MaxUint64,
			QConStageABlockHeight:      math.MaxUint64,
			QConDualBlockHeight:        math.MaxUint64,
			QConPureBlockHeight:        math.MaxUint64,
			BunkerNetBlockHeight:       math.MaxUint64,
			PairingSunsetBlockHeight:   math.MaxUint64,
			// empty, not nil, for the same reason as TestnetGrants below
			SetCodeAuthorityBlackList:        []string{},
			SetCodeAuthorityBlackListRemoval: []string{},
			PersistStakingPatchBlock:         19778037,
			FixAliasForNonStopHeight:         19778036,
		},
		Account: Account{
			InitBalanceMap:          map[string]string{},
			ReplayDeployerWhitelist: []string{"0x3fab184622dc19b6109349b94811493bf2a45362"},
			// empty, not nil: the YAML loader materialises an absent sequence as
			// an empty slice, and config equality checks compare against this
			TestnetGrants: []TestnetGrant{},
		},
		Poll: Poll{
			PollMode:                         "nativeMix",
			EnableGravityChainVoting:         true,
			GravityChainCeilingHeight:        10199000,
			ProbationEpochPeriod:             6,
			ProbationIntensityRate:           90,
			UnproductiveDelegateMaxCacheSize: 20,
			SystemStakingContractAddress:     "io1drde9f483guaetl3w3w6n6y7yv80f8fael7qme", // https://iotexscout.io/tx/8b899515d180d631abe8596b091380b0f42117122415393fa459c74c2bc5b6af
			SystemStakingContractHeight:      24486464,
			SystemStakingContractV2Address:   "io13mjjr5shj4mte39axwsqjp8fdggk0qzjhatprp", // https://iotexscan.io/tx/b838b7a7c95e511fd8b256c5cbafde0547a72215d682eb60668d1b475a1beb70
			SystemStakingContractV2Height:    30934838,
			SystemStakingContractV3Address:   "io1vkcvq4ywarvfj4u9zwlqedfsttalq55jmtmqcu", // https://iotexscan.io/tx/0261599524be26cd0a5bdfffc4df1316b244306b4d31488bf60d3f6cbfa6722e
			SystemStakingContractV3Height:    36726575,
			// Deployed on MainNet well before Zanzibar; IIP-59 reads each delegate's
			// voter-take portions from it at the era freeze. Scheduling zanzibarHeight
			// without this address is rejected by validate(), because an empty address
			// does not switch commission routing off -- it pins every opted-in delegate
			// at 100% commission, paying no voter and logging nothing.
			DelegateProfileContractAddress: "io1lfl4ppn2c3wcft04f0rk0jy9lyn4pcjcm7638u",
			NativeStakingContractAddress:   "io1xpq62aw85uqzrccg9y5hnryv8ld2nkpycc3gza",
			VoteThreshold:                  "100000000000000000000",
			StakingContractAddress:         "0x87c9dbff0016af23f5b1ab9b8e072124ab729193",
			SelfStakingThreshold:           "1200000000000000000000000",
			ScoreThreshold:                 "2000000000000000000000000",
			RegisterContractAddress:        "0x95724986563028deb58f15c5fac19fa09304f32d",
			GravityChainStartHeight:        7614500,
			GravityChainHeightInterval:     100,
			Delegates:                      []Delegate{},
		},
		Rewarding: Rewarding{
			InitBalanceStr:             unit.ConvertIotxToRau(200000000).String(),
			BlockRewardStr:             unit.ConvertIotxToRau(16).String(),
			DardanellesBlockRewardStr:  unit.ConvertIotxToRau(8).String(),
			EpochRewardStr:             unit.ConvertIotxToRau(12500).String(),
			AleutianEpochRewardStr:     unit.ConvertIotxToRau(18750).String(),
			NumDelegatesForEpochReward: 100,
			ExemptAddrStrsFromEpochReward: []string{
				"io15fqav3tugm96ge7anckx0k4gukz5m4mqf0jpv3",
				"io1x9kjkr0qv2fa7j4t2as8lrj223xxsqt4tl7xp7",
				"io1ar5l5s268rtgzshltnqv88mua06ucm58dx678y",
				"io1xsx5n94kg2zv64r7tm8vyz9mh86amfak9ka9xx",
				"io1vtm2zgn830pn6auc2cvnchgwdaefa9gr4z0s86",
				"io159fv8mu9d5djk8u2t0flgw4yqmt6fg98uqjka8",
				"io1c3r4th3zrk4uhv83a9gr4gvn3y6pzaj6mc84ea",
				"io14vmhs9c75r2ptxdaqrtk0dz7skct30pxmt69d9",
				"io1gf08snppu2a2wfd50pjas2j6q2kcxjzqph3pep",
				"io1u5ff879gg2dw9vfpxr2tsmuaz07e2rea6gvl7s",
				"io1du4eq4f88n4wyc026l3gamjwetlgsg4jz7j884",
				"io12yxdwewry70gr9fs6fphyfaky9c7gurmzk8f4f",
				"io1lx53nfgq2dnzrz5ecz2ecs7vvl6qll0mkn970w",
				"io1u5xy0ecnrjrdkzyctfqh37lgr5pcfzphgqrdwt",
				"io1aj8arp07xw6s9rgh42af5xf98csyuehnnwlk52",
				"io18gdmv5g0xhkuj2cdyvp8076uwhl7h3gesmzh8u",
				"io1td5fvamm3qf22r5h93gay6ggqdh9z0edeqx63u",
				"io1qs785af9k9xf3xgd6vut7um9zcthtrvsn2xap2",
				"io127ftn4ry6wgxdrw4hcd6gdwqlq70ujk98dvtw5",
				"io1wv5m0xyermvr2n0wjx2cjsqwyk863drdl5qfyn",
				"io1v0q5g2f8z6l3v25krl677chdx7g5pwt9kvqfpc",
				"io1xsdegzr2hdj5sv5ad4nr0yfgpsd98e40u6svem",
				"io1fks575kklxafq4fwjccmz5d3pmq5ynxk5h6h0v",
				"io15npzu93ug8r3zdeysppnyrcdu2xssz0lcam9l9",
				"io1gh7xfrsnj6p5uqgjpk9xq6jg9na28aewgp7a9v",
				"io1nyjs526mnqcsx4twa7nptkg08eclsw5c2dywp4",
				"io1jafqlvntcxgyp6e0uxctt3tljzc3vyv5hg4ukh",
				"io1z7mjef7w528nasnsafan0rp6yuvkvq405l6r8j",
				"io1cup9k8hl8fp40vrj29ex8djc346780dk223end",
				"io1scs89jur7qklzh5vfrmha3c40u8yajjx6kvzg9",
				"io10kyvvzu08pjeylymq4umknjal25ea3ptfknrpf",
				"io18mvepyxkcd5jkyplfqn27ydkpsendrey3xe2l8",
				"io1nz40npqa3yvek4zdasmqaetl2j4h6urejfkera",
				"io1m7p9yrejngxyvxhvn7p9g9uwlvd7uuamg8wcjd",
				"io1cwwm08dwv9phh3wt5vsdhu9gcypw9q2sc7pl9s",
				"io14aj46jjmtt83vts9syhrs9st80czumg40cjasl",
			},
			FoundationBonusStr:             unit.ConvertIotxToRau(80).String(),
			NumDelegatesForFoundationBonus: 36,
			FoundationBonusLastEpoch:       8760,
			FoundationBonusP2StartEpoch:    9698,
			FoundationBonusP2EndEpoch:      18458,
			ProductivityThreshold:          85,
			WakeBlockRewardStr:             "4000000000000000000",
			EpochsPerRewardEra:             24,
			VoterBudgetPerBlock:            256,
			HermesRewardVaultAddresses: []string{
				"io19604a05s2p3mecam2zz7d27hcr6ndyw80wvkmh",
				"io12mgttmfa2ffn9uqvn0yn37f4nz43d248l2ga85",
			},
		},
		Staking: Staking{
			VoteWeightCalConsts: VoteWeightCalConsts{
				DurationLg: 1.2,
				AutoStake:  1,
				SelfStake:  1.06,
			},
			RegistrationConsts: RegistrationConsts{
				Fee:          unit.ConvertIotxToRau(100).String(),
				MinSelfStake: unit.ConvertIotxToRau(1200000).String(),
			},
			WithdrawWaitingPeriod:            3 * 24 * time.Hour,
			MinStakeAmount:                   unit.ConvertIotxToRau(100).String(),
			BootstrapCandidates:              []BootstrapCandidate{},
			EndorsementWithdrawWaitingBlocks: 24 * 60 * 60 / 5,
			MinSelfStakeToBeActive:           unit.ConvertIotxToRau(1000000).String(),
			ExitAdmissionInterval:            24,
			ExitUnboundingDuration:           2,
		},
	}
}

// MainnetSetCodeAuthorityBlackListActiveHeight is the height from which
// MainNet enforces MainnetSetCodeAuthorityBlackList.
const MainnetSetCodeAuthorityBlackListActiveHeight uint64 = 45404174

// MainnetSetCodeAuthorityBlackList returns the accounts MainNet refuses as the
// authority of an EIP-7702 authorization.
func MainnetSetCodeAuthorityBlackList() []string {
	return []string{
		"io10epxv6w4he9pgx0qtagm7lc78aw9jsm7s8t0tw",
		"io10jr2hh4xcm3s3yhq98zudxh08e9uume6e0ekee",
		"io126e8lcld9ucl6nxm55s6hxmq9velxw9u9t8ps5",
		"io13pgqh3dhd63sen5clvt2cvqflshf0swxzq4utt",
		"io1470pxq9qusz36pk4ljny446pwmkg9pvuzeshlj",
		"io147r62u9rf2szarfnn6pxse53vmkahlgk9s69ru",
		"io14y3zwpnpd5uv8clanfr73xnkxz2mk2qgjcgngu",
		"io153n6d37236qjaxtmlegvunnejx4dqz5gdeq889",
		"io15526y7w3n24dhjsk958ge23aprs9urrte3jlr3",
		"io16zkt2tg3rv9wnunjdsffywdhw7ceyhpph7v3r5",
		"io17n3utl90flcnn9wlskx8c7lk8rmcrf5th86273",
		"io19rw6y85rh4d78az0s7w5dknp6j06cst5wtwnt3",
		"io1aj8u2a0tr2mjumcxy4zrnecszr8mh6wkrmjrxq",
		"io1d97phgd9uvrcw9yylucx5drwuwl8s7eef8mh0p",
		"io1e3uf73n3vfyev3hhhkwx6phnatduqtp7l2hvjr",
		"io1fp748ue6tsssn3z9q5cxcpyewjvcptkrtryju3",
		"io1fqv56nlmr2fnuex66j09k0qn5962yeezkp688n",
		"io1frcfdlrtrk0kk354sl703e2v7qwd3rclajhg5r",
		"io1fseuvqpg8gchcnc4sz3e2z73h8q837ult8yjv6",
		"io1fsrrc02mldtwhjjncngvf58yxw2emmgsz9gk0p",
		"io1ft54ueh2qn0nfep6xf92nm60n5sqlj0d9uzksg",
		"io1ftl20mky24k43yp06zcjx653ktas9xmvzvtasz",
		"io1g0k4e2km87l0vyx6mz4wvg23nvstxn0x6vddn7",
		"io1jyclx2jhdpe0ljn38683ga26hnpucx03v9elmn",
		"io1llaf2w7kpek7zv2gqe6u9mkvfmd20h3ael6c2u",
		"io1rvfvt9hdyu6fe3f7z5cj8a4vqhn8yk5eync2jp",
		"io1rxzrf2q3letflu36p2w097ekkz4da4wuk7wnxw",
		"io1va6umgyewzjatq8nrznyct9f2yp49rkpxtx3jj",
		"io1zh88jlem8vvzp9z6t73rs4qd72jnzpm8pv8ndu",
	}
}

// MainnetSetCodeAuthorityBlackListRemoval returns the accounts of
// MainnetSetCodeAuthorityBlackList that MainNet stops refusing at Zanzibar.
func MainnetSetCodeAuthorityBlackListRemoval() []string {
	return []string{
		"io10epxv6w4he9pgx0qtagm7lc78aw9jsm7s8t0tw",
		"io10jr2hh4xcm3s3yhq98zudxh08e9uume6e0ekee",
		"io126e8lcld9ucl6nxm55s6hxmq9velxw9u9t8ps5",
		"io13pgqh3dhd63sen5clvt2cvqflshf0swxzq4utt",
		"io1470pxq9qusz36pk4ljny446pwmkg9pvuzeshlj",
		"io147r62u9rf2szarfnn6pxse53vmkahlgk9s69ru",
		"io14y3zwpnpd5uv8clanfr73xnkxz2mk2qgjcgngu",
		"io15526y7w3n24dhjsk958ge23aprs9urrte3jlr3",
		"io16zkt2tg3rv9wnunjdsffywdhw7ceyhpph7v3r5",
		"io19rw6y85rh4d78az0s7w5dknp6j06cst5wtwnt3",
		"io1aj8u2a0tr2mjumcxy4zrnecszr8mh6wkrmjrxq",
		"io1fp748ue6tsssn3z9q5cxcpyewjvcptkrtryju3",
		"io1fqv56nlmr2fnuex66j09k0qn5962yeezkp688n",
		"io1frcfdlrtrk0kk354sl703e2v7qwd3rclajhg5r",
		"io1fseuvqpg8gchcnc4sz3e2z73h8q837ult8yjv6",
		"io1fsrrc02mldtwhjjncngvf58yxw2emmgsz9gk0p",
		"io1ft54ueh2qn0nfep6xf92nm60n5sqlj0d9uzksg",
		"io1ftl20mky24k43yp06zcjx653ktas9xmvzvtasz",
		"io1rxzrf2q3letflu36p2w097ekkz4da4wuk7wnxw",
		"io1va6umgyewzjatq8nrznyct9f2yp49rkpxtx3jj",
	}
}

func defaultInitBalanceMap() map[string]string {
	return map[string]string{
		"io1uqhmnttmv0pg8prugxxn7d8ex9angrvfjfthxa": "9800000000000000000000000000",
		"io1v3gkc49d5vwtdfdka2ekjl3h468egun8e43r7z": "100000000000000000000000000",
		"io1vrl48nsdm8jaujccd9cx4ve23cskr0ys6urx92": "100000000000000000000000000",
		"io1llupp3n8q5x8usnr5w08j6hc6hn55x64l46rr7": "100000000000000000000000000",
		"io1ns7y0pxmklk8ceattty6n7makpw76u770u5avy": "100000000000000000000000000",
		"io1xuavja5dwde8pvy4yms06yyncad4yavghjhwra": "100000000000000000000000000",
		"io1cdqx6p5rquudxuewflfndpcl0l8t5aezen9slr": "100000000000000000000000000",
		"io1hh97f273nhxcq8ajzcpujtt7p9pqyndfmavn9r": "100000000000000000000000000",
		"io1yhvu38epz5vmkjaclp45a7t08r27slmcc0zjzh": "100000000000000000000000000",
		"io1cl6rl2ev5dfa988qmgzg2x4hfazmp9vn2g66ng": "100000000000000000000000000",
		"io1skmqp33qme8knyw0fzgt9takwrc2nvz4sevk5c": "100000000000000000000000000",
		"io1fxzh50pa6qc6x5cprgmgw4qrp5vw97zk5pxt3q": "100000000000000000000000000",
		"io1jh0ekmccywfkmj7e8qsuzsupnlk3w5337hjjg2": "100000000000000000000000000",
		"io1juvx5g063eu4ts832nukp4vgcwk2gnc5cu9ayd": "100000000000000000000000000",
		"io19d0p3ah4g8ww9d7kcxfq87yxe7fnr8rpth5shj": "100000000000000000000000000",
		"io1ed52svvdun2qv8sf2m0xnynuxfaulv6jlww7ur": "100000000000000000000000000",
		"io158hyzrmf4a8xll7gfc8xnwlv70jgp44tzy5nvd": "100000000000000000000000000",
		"io19kshh892255x4h5ularvr3q3al2v8cgl80fqrt": "100000000000000000000000000",
		"io1ph0u2psnd7muq5xv9623rmxdsxc4uapxhzpg02": "100000000000000000000000000",
		"io1znka733xefxjjw2wqddegplwtefun0mfdmz7dw": "100000000000000000000000000",
		"io13sj9mzpewn25ymheukte4v39hvjdtrfp00mlyv": "100000000000000000000000000",
		"io14gnqxf9dpkn05g337rl7eyt2nxasphf5m6n0rd": "100000000000000000000000000",
		"io1l3wc0smczyay8xq747e2hw63mzg3ctp6uf8wsg": "100000000000000000000000000",
		"io1q4tdrahguffdu4e9j9aj4f38p2nee0r9vlhx7s": "100000000000000000000000000",
		"io1k9y4a9juk45zaqwvjmhtz6yjc68twqds4qcvzv": "100000000000000000000000000",
		"io15flratm0nhh5xpxz2lznrrpmnwteyd86hxdtj0": "100000000000000000000000000",
		"io1eq4ehs6xx6zj9gcsax7h3qydwlxut9xcfcjras": "100000000000000000000000000",
		"io10a298zmzvrt4guq79a9f4x7qedj59y7ery84he": "100000000000000000000000000",
	}
}

// TestDefault is the default genesis config for testing
func TestDefault() Genesis {
	cfg := defaultConfig()
	cfg.InitBalanceMap = map[string]string{}
	cfg.NumSubEpochs = 2
	cfg.Timestamp = 1546329600
	cfg.TimeBasedRotation = false
	cfg.PacificBlockHeight = 0
	cfg.NumSubEpochs = 2
	cfg.EnableGravityChainVoting = false
	// A test chain does not inherit MainNet's Zanzibar schedule. It never reaches
	// that height, and carrying it would make validate() enforce the IIP-59
	// contract requirements on every genesis a unit test builds.
	cfg.ZanzibarBlockHeight = math.MaxUint64
	cfg.ZanzibarBetaBlockHeight = math.MaxUint64
	cfg.ZanzibarGammaBlockHeight = math.MaxUint64
	cfg.DelegateProfileContractAddress = ""
	cfg.AutoDepositContractAddress = ""
	for i := 0; i < identityset.Size(); i++ {
		addr := identityset.Address(i).String()
		value := unit.ConvertIotxToRau(100000000).String()
		cfg.InitBalanceMap[addr] = value
		if uint64(i) < cfg.NumDelegates {
			cfg.Delegates = append(cfg.Delegates, Delegate{
				OperatorAddrStr: addr,
				RewardAddrStr:   addr,
				VotesStr:        value,
			})
		}
	}

	return cfg
}

type (
	// Genesis is the root level of genesis config. Genesis config is the network-wide blockchain config. All the nodes
	// participating into the same network should use EXACTLY SAME genesis config.
	Genesis struct {
		Blockchain `yaml:"blockchain"`
		Account    `yaml:"account"`
		Poll       `yaml:"poll"`
		Rewarding  `yaml:"rewarding"`
		Staking    `yaml:"staking"`
	}
	// Blockchain contains blockchain level configs
	Blockchain struct {
		// Timestamp is the timestamp of the genesis block
		Timestamp int64
		// BlockGasLimit is the total gas limit could be consumed in a block
		BlockGasLimit uint64 `yaml:"blockGasLimit"`
		// TsunamiBlockGasLimit is the block gas limit starting Tsunami height (raised to 50M by default)
		TsunamiBlockGasLimit uint64 `yaml:"tsunamiBlockGasLimit"`
		// WakeBlockGasLimit is the block gas limit starting Wake height (reduced to 30M by default)
		WakeBlockGasLimit uint64 `yaml:"wakeBlockGasLimit"`
		// ActionGasLimit is the per action gas limit cap
		ActionGasLimit uint64 `yaml:"actionGasLimit"`
		// BlockInterval is the interval between two blocks
		BlockInterval time.Duration `yaml:"blockInterval"`
		// NumSubEpochs is the number of sub epochs in one epoch of block production
		NumSubEpochs uint64 `yaml:"numSubEpochs"`
		// DardanellesNumSubEpochs is the number of sub epochs starts from dardanelles height in one epoch of block production
		DardanellesNumSubEpochs uint64 `yaml:"dardanellesNumSubEpochs"`
		// WakeNumSubEpochs is the number of sub epochs starts from wake height in one epoch of block production
		WakeNumSubEpochs uint64 `yaml:"wakeNumSubEpochs"`
		// NumDelegates is the number of delegates that participate into one epoch of block production
		NumDelegates uint64 `yaml:"numDelegates"`
		// NumCandidateDelegates is the number of candidate delegates, who may be selected as a delegate via roll dpos
		NumCandidateDelegates uint64 `yaml:"numCandidateDelegates"`
		// TimeBasedRotation is the flag to enable rotating delegates' time slots on a block height
		TimeBasedRotation bool `yaml:"timeBasedRotation"`
		// MinBlocksForBlobRetention is the minimum number of blocks for blob retention
		MinBlocksForBlobRetention uint64 `yaml:"minBlocksForBlobRetention"`
		// PacificBlockHeight is the start height of using the logic of Pacific version
		// TODO: PacificBlockHeight is not added into protobuf definition for backward compatibility
		PacificBlockHeight uint64 `yaml:"pacificHeight"`
		// AleutianBlockHeight is the start height of adding bloom filter of all events into block header
		AleutianBlockHeight uint64 `yaml:"aleutianHeight"`
		// BeringBlockHeight is the start height of evm upgrade
		BeringBlockHeight uint64 `yaml:"beringHeight"`
		// CookBlockHeight is the start height of native staking
		CookBlockHeight uint64 `yaml:"cookHeight"`
		// DardanellesBlockHeight is the start height of 5s block internal
		DardanellesBlockHeight uint64 `yaml:"dardanellesHeight"`
		// DaytonaBlockHeight is the height to fix low gas for read native staking contract
		DaytonaBlockHeight uint64 `yaml:"daytonaBlockHeight"`
		// EasterBlockHeight is the start height of probation for slashing
		EasterBlockHeight uint64 `yaml:"easterHeight"`
		// FbkMigrationBlockHeight is the start height for fairbank migration
		FbkMigrationBlockHeight uint64 `yaml:"fbkMigrationHeight"`
		// FairbankBlockHeight is the start height to switch to native staking V2
		FairbankBlockHeight uint64 `yaml:"fairbankHeight"`
		// GreenlandBlockHeight is the start height of storing latest 720 block meta and rewarding/staking bucket pool
		GreenlandBlockHeight uint64 `yaml:"greenlandHeight"`
		// HawaiiBlockHeight is the start height to
		// 1. fix GetBlockHash in EVM
		// 2. add revert message to log
		// 3. fix change to same candidate in staking protocol
		// 4. fix sorted map in StateDBAdapter
		// 5. use pending nonce in EVM
		HawaiiBlockHeight uint64 `yaml:"hawaiiHeight"`
		// IcelandBlockHeight is the start height to support chainID opcode and EVM Istanbul
		IcelandBlockHeight uint64 `yaml:"icelandHeight"`
		// JutlandBlockHeight is the start height to
		// 1. report more EVM error codes
		// 2. enable the opCall fix
		JutlandBlockHeight uint64 `yaml:"jutlandHeight"`
		// KamchatkaBlockHeight is the start height to
		// 1. fix EVM snapshot order
		// 2. extend foundation bonus
		KamchatkaBlockHeight uint64 `yaml:"kamchatkaHeight"`
		// LordHoweBlockHeight is the start height to
		// 1. recover the smart contracts affected by snapshot order
		// 2. clear snapshots in Revert()
		LordHoweBlockHeight uint64 `yaml:"lordHoweHeight"`
		// MidwayBlockHeight is the start height to
		// 1. allow correct and default ChainID
		// 2. fix GetHashFunc in EVM
		// 3. correct tx/log index for transaction receipt and EVM log
		// 4. revert logs upon tx reversion in EVM
		MidwayBlockHeight uint64 `yaml:"midwayHeight"`
		// NewfoundlandBlockHeight is the start height to
		// 1. use correct chainID
		// 2. check legacy address
		// 3. enable web3 staking transaction
		NewfoundlandBlockHeight uint64 `yaml:"newfoundlandHeight"`
		// OkhotskBlockHeight is the start height to
		// 1. enable London EVM
		// 2. create zero-nonce account
		// 3. fix gas and nonce update
		// 4. fix unproductive delegates in staking protocol
		OkhotskBlockHeight uint64 `yaml:"okhotskHeight"`
		// PalauBlockHeight is the start height to
		// 1. enable rewarding action via web3
		// 2. broadcast node info into the p2p network
		PalauBlockHeight uint64 `yaml:"palauHeight"`
		// QuebecBlockHeight is the start height to
		// 1. enforce using correct chainID only
		// 2. enable IIP-13 liquidity staking
		// 3. valiate system action layout
		QuebecBlockHeight uint64 `yaml:"quebecHeight"`
		// RedseaBlockHeight is the start height to
		// 1. upgrade go-ethereum to Bellatrix release
		// 2. correct weighted votes for contract staking bucket
		RedseaBlockHeight uint64 `yaml:"redseaHeight"`
		// SumatraBlockHeight is the start height to enable Shanghai EVM
		SumatraBlockHeight uint64 `yaml:"sumatraHeight"`
		// TsunamiBlockHeight is the start height to
		// 1. enable delegate endorsement
		// 2. raise block gas limit to 50M
		TsunamiBlockHeight uint64 `yaml:"tsunamiHeight"`
		// UpernavikBlockHeight is the start height to
		// 1. enable new NFT staking contract
		// 2. migrate native staking bucket to NFT staking
		// 3. delegate ownership transfer
		// 4. send EVM transaction in general container format
		// 5. generate transaction log for SelfDestruct() call in EVM
		// 6. add address in claim reward action
		UpernavikBlockHeight uint64 `yaml:"upernavikHeight"`
		// VanuatuBlockHeight is the start height to
		// 1. enable Cancun EVM
		// 2. enable dynamic fee tx
		VanuatuBlockHeight uint64 `yaml:"vanuatuHeight"`
		// WakeBlockHeight is the start height to
		// 1. enable 3s block interval
		WakeBlockHeight uint64 `yaml:"wakeHeight"`
		// XinguBlockHeight is the start height to
		// 1. enable IIP-50 slash delegates
		// 2. enable candidate BLS pubkey registration and update
		// 3. enable contract staking buckets storage in trie
		XinguBlockHeight uint64 `yaml:"xinguHeight"`
		// XinguBetaBlockHeight is the start height to
		// 1. slash candidate by operator
		XinguBetaBlockHeight uint64 `yaml:"xinguBetaHeight"`
		// YapBlockHeight is the start height of Yap hardfork
		// 1. enable evm Prague upgrade
		// 2. enable state candidate with identity
		// 3. enable candidate exit queue
		YapBlockHeight uint64 `yaml:"yapHeight"`
		// YapBetaBlockHeight is the start height to enable slashing candidate by identity
		YapBetaBlockHeight uint64 `yaml:"yapBetaHeight"`
		// ZanzibarBlockHeight is the start height of IIP-59 protocol-native
		// voter reward distribution and of the BLS proof-of-possession
		// requirement at candidate register / update.
		ZanzibarBlockHeight uint64 `yaml:"zanzibarHeight"`
		// ZanzibarBetaBlockHeight is the start height of the corrections to
		// what Zanzibar turned on. They need a height of their own because a
		// chain that has already activated Zanzibar is running the
		// pre-correction behaviour, and changing what Zanzibar selects would
		// rewrite the semantics of blocks that chain has already committed.
		//
		// Set this EQUAL to ZanzibarBlockHeight on any chain that has not
		// activated Zanzibar yet. A later height is only for a chain that has,
		// where it is forced, and it costs something real: it schedules a
		// window in which the chain knowingly runs behaviour already found to
		// be wrong, and one of the corrections cannot take effect at all.
		//
		// RequireProfileForHermesMigration guards migrateHermesRewardOptIn,
		// which runs in exactly one block -- the one at ZanzibarBlockHeight --
		// and never again. If this height is later than that block, the guard
		// reads false there, the migration runs unguarded, and no later height
		// brings it back. On such a chain the flag is permanently inert.
		ZanzibarBetaBlockHeight uint64 `yaml:"zanzibarBetaHeight"`
		// ZanzibarGammaBlockHeight is the start height of the corrections found
		// after Zanzibar Beta was scheduled. It exists for the same reason Beta
		// does, one level up: a chain that has already activated Beta is running
		// the pre-correction behaviour, and folding these into Beta would
		// rewrite the semantics of blocks that chain has committed.
		//
		// Set this EQUAL to ZanzibarBetaBlockHeight on any chain that has not
		// activated Beta yet. A later height is only for a chain that has, and
		// it carries the same cost: a window in which the chain knowingly runs
		// behaviour already found to be wrong.
		//
		// One such window is not avoidable. EnforceBLSPoP rides Zanzibar, and
		// candidate register writes its self-stake bucket before it verifies the
		// proof, so on a chain where Gamma trails Zanzibar a rejected proof
		// leaves that bucket behind until Gamma activates.
		ZanzibarGammaBlockHeight uint64 `yaml:"zanzibarGammaHeight"`
		// IIP-66 activation stages; disabled until explicitly scheduled.
		QConStageABlockHeight uint64 `yaml:"qConStageAHeight"`
		QConDualBlockHeight   uint64 `yaml:"qConDualHeight"`
		QConPureBlockHeight   uint64 `yaml:"qConPureHeight"`
		// ToBeEnabledBlockHeight is a fake height that acts as a gating factor for WIP features
		// upon next release, change IsToBeEnabled() to IsNextHeight() for features to be released
		ToBeEnabledBlockHeight uint64 `yaml:"toBeEnabledHeight"`
		// BunkerNetBlockHeight activates the IIP-67 RV64IM cipher sandbox,
		// CipherRegistry, BountyVaultRegistry, and IIP-64 modular verifier.
		BunkerNetBlockHeight uint64 `yaml:"bunkerNetHeight"`
		// PairingSunsetBlockHeight disables BN254 (0x06..0x08) and BLS12-381
		// (0x0b..0x11) elliptic curve pairing precompiles.
		PairingSunsetBlockHeight uint64 `yaml:"pairingSunsetHeight"`
		// PersistStakingPatchBlock is the height from which the candidate center's name/operator
		// maps are persisted to (and read back from) the staking patch file
		PersistStakingPatchBlock uint64 `yaml:"persistStakingPatchBlock"`
		// FixAliasForNonStopHeight is the height at which the candidate center's name/operator maps
		// are rebuilt, so a node that never restarted ends up with the same maps as one that did
		FixAliasForNonStopHeight uint64 `yaml:"fixAliasForNonStopHeight"`
		// AutoDepositContractAddress is the IoTeX bech32 address of the
		// AutoDeposit contract from which IIP-59 reads per-voter compound
		// preferences at epoch reward distribution time. Empty means
		// compound routing is inactive and every voter share is credited
		// to the voter's unclaimed balance for pull-claim.
		AutoDepositContractAddress string `yaml:"autoDepositContractAddress"`
		// SetCodeAuthorityBlackList lists the accounts that cannot be the authority
		// of an EIP-7702 authorization on a chain other than MainNet, whose list
		// is fixed in code. See SetCodeAuthorityBlackListParams.
		SetCodeAuthorityBlackList []string `yaml:"setCodeAuthorityBlackList"`
		// SetCodeAuthorityBlackListActiveHeight is the height from which
		// SetCodeAuthorityBlackList is enforced (0 means always enforced)
		SetCodeAuthorityBlackListActiveHeight uint64 `yaml:"setCodeAuthorityBlackListActiveHeight"`
		// SetCodeAuthorityBlackListRemoval lists the accounts of
		// SetCodeAuthorityBlackList that stop being blacklisted from
		// ZanzibarBlockHeight onwards
		SetCodeAuthorityBlackListRemoval []string `yaml:"setCodeAuthorityBlackListRemoval"`
	}
	// Account contains the configs for account protocol
	Account struct {
		// InitBalanceMap is the address and initial balance mapping before the first block.
		InitBalanceMap map[string]string `yaml:"initBalances"`
		// ReplayDeployerWhitelist is the whitelist address for unprotected (pre-EIP155) transaction
		ReplayDeployerWhitelist []string `yaml:"replayDeployerWhitelist"`
		// TestnetGrants credits balance to a set of addresses at a given height
		// on a chain that is already running, so a test network that has lost
		// its delegate owner keys can fund a replacement set without restarting
		// the chain. Rejected on mainnet, see ValidateTestnetGrants.
		//
		// A scheduled grant is consensus state: every node needs the same
		// genesis file before the activation height, or it will fail the delta
		// state digest check on that block and stop. Roll one out as a hard fork.
		TestnetGrants []TestnetGrant `yaml:"testnetGrants"`
	}
	// TestnetGrant is one scheduled batch of balance credits. Recipients is a
	// list rather than a map because the apply order is part of consensus.
	TestnetGrant struct {
		// Height is applied before any action in that block. Must be non-zero;
		// balances that exist from the start of the chain go in InitBalanceMap.
		Height     uint64           `yaml:"height"`
		Recipients []GrantRecipient `yaml:"recipients"`
	}
	// GrantRecipient is one address/amount pair of a TestnetGrant. Amount is in
	// Rau and is added to whatever the address already holds.
	GrantRecipient struct {
		Address string `yaml:"address"`
		Amount  string `yaml:"amount"`
	}
	// Poll contains the configs for poll protocol
	Poll struct {
		// PollMode is different based on chain type or poll input data source
		PollMode string `yaml:"pollMode"`
		// EnableGravityChainVoting is a flag whether read voting from gravity chain
		EnableGravityChainVoting bool `yaml:"enableGravityChainVoting"`
		// GravityChainStartHeight is the height in gravity chain where the init poll result stored
		GravityChainStartHeight uint64 `yaml:"gravityChainStartHeight"`
		// GravityChainCeilingHeight is the height in gravity chain where the poll is no longer needed
		GravityChainCeilingHeight uint64 `yaml:"gravityChainCeilingHeight"`
		// GravityChainHeightInterval the height interval on gravity chain to pull delegate information
		GravityChainHeightInterval uint64 `yaml:"gravityChainHeightInterval"`
		// RegisterContractAddress is the address of register contract
		RegisterContractAddress string `yaml:"registerContractAddress"`
		// StakingContractAddress is the address of staking contract
		StakingContractAddress string `yaml:"stakingContractAddress"`
		// NativeStakingContractAddress is the address of native staking contract
		NativeStakingContractAddress string `yaml:"nativeStakingContractAddress"`
		// NativeStakingContractCode is the code of native staking contract
		NativeStakingContractCode string `yaml:"nativeStakingContractCode"`
		// ConsortiumCommitteeContractCode is the code of consortiumCommittee contract
		ConsortiumCommitteeContractCode string `yaml:"consortiumCommitteeContractCode"`
		// VoteThreshold is the vote threshold amount in decimal string format
		VoteThreshold string `yaml:"voteThreshold"`
		// ScoreThreshold is the score threshold amount in decimal string format
		ScoreThreshold string `yaml:"scoreThreshold"`
		// SelfStakingThreshold is self-staking vote threshold amount in decimal string format
		SelfStakingThreshold string `yaml:"selfStakingThreshold"`
		// Delegates is a list of delegates with votes
		Delegates []Delegate `yaml:"delegates"`
		// ProbationEpochPeriod is a duration of probation after delegate's productivity is lower than threshold
		ProbationEpochPeriod uint64 `yaml:"probationEpochPeriod"`
		// ProbationIntensityRate is a intensity rate of probation range from [0, 100], where 100 is hard-probation
		ProbationIntensityRate uint32 `yaml:"probationIntensityRate"`
		// UnproductiveDelegateMaxCacheSize is a max cache size of upd which is stored into state DB (probationEpochPeriod <= UnproductiveDelegateMaxCacheSize)
		UnproductiveDelegateMaxCacheSize uint64 `yaml:"unproductiveDelegateMaxCacheSize"`
		// SystemStakingContractAddress is the address of system staking contract
		SystemStakingContractAddress string `yaml:"systemStakingContractAddress"`
		// SystemStakingContractHeight is the height of system staking contract
		SystemStakingContractHeight uint64 `yaml:"systemStakingContractHeight"`
		// deprecated
		SystemSGDContractAddress string `yaml:"systemSGDContractAddress"`
		// deprecated
		SystemSGDContractHeight uint64 `yaml:"systemSGDContractHeight"`
		// SystemStakingContractV2Address is the address of system staking contract
		SystemStakingContractV2Address string `yaml:"systemStakingContractV2Address"`
		// SystemStakingContractV2Height is the height of system staking contract
		SystemStakingContractV2Height uint64 `yaml:"systemStakingContractV2Height"`
		// SystemStakingContractV3Address is the address of system staking contract
		SystemStakingContractV3Address string `yaml:"systemStakingContractV3Address"`
		// SystemStakingContractV3Height is the height of system staking contract
		SystemStakingContractV3Height uint64 `yaml:"systemStakingContractV3Height"`
		// DelegateProfileContractAddress is the bech32 address of the on-chain
		// DelegateProfile contract from which IIP-59 reads per-delegate voter-take
		// portions at PutPollResult. Empty ⇒ IIP-59 commission-rate freeze is
		// inactive and the rewarding protocol falls back to the legacy Hermes
		// distribution path. Populated per-network in the mainnet/testnet YAML.
		DelegateProfileContractAddress string `yaml:"delegateProfileContractAddress"`
	}
	// Delegate defines a delegate with address and votes
	Delegate struct {
		// OperatorAddrStr is the address who will operate the node
		OperatorAddrStr string `yaml:"operatorAddr"`
		// RewardAddrStr is the address who will get the reward when operator produces blocks
		RewardAddrStr string `yaml:"rewardAddr"`
		// VotesStr is the score for the operator to rank and weight for rewardee to split epoch reward
		VotesStr string `yaml:"votes"`
	}
	// Rewarding contains the configs for rewarding protocol
	Rewarding struct {
		// InitBalanceStr is the initial balance of the rewarding protocol in decimal string format
		InitBalanceStr string `yaml:"initBalance"`
		// BlockRewardStr is the block reward amount in decimal string format
		BlockRewardStr string `yaml:"blockReward"`
		// DardanellesBlockRewardStr is the block reward amount starts from dardanelles height in decimal string format
		DardanellesBlockRewardStr string `yaml:"dardanellesBlockReward"`
		// EpochRewardStr is the epoch reward amount in decimal string format
		EpochRewardStr string `yaml:"epochReward"`
		// AleutianEpochRewardStr is the epoch reward amount in decimal string format after aleutian fork
		AleutianEpochRewardStr string `yaml:"aleutianEpochReward"`
		// NumDelegatesForEpochReward is the number of top candidates that will share a epoch reward
		NumDelegatesForEpochReward uint64 `yaml:"numDelegatesForEpochReward"`
		// ExemptAddrStrsFromEpochReward is the list of addresses in encoded string format that exempt from epoch reward
		ExemptAddrStrsFromEpochReward []string `yaml:"exemptAddrsFromEpochReward"`
		// FoundationBonusStr is the bootstrap bonus in decimal string format
		FoundationBonusStr string `yaml:"foundationBonus"`
		// NumDelegatesForFoundationBonus is the number of top candidate that will get the bootstrap bonus
		NumDelegatesForFoundationBonus uint64 `yaml:"numDelegatesForFoundationBonus"`
		// FoundationBonusLastEpoch is the last epoch number that bootstrap bonus will be granted
		FoundationBonusLastEpoch uint64 `yaml:"foundationBonusLastEpoch"`
		// FoundationBonusP2StartEpoch is the start epoch number for part 2 foundation bonus
		FoundationBonusP2StartEpoch uint64 `yaml:"foundationBonusP2StartEpoch"`
		// FoundationBonusP2EndEpoch is the end epoch number for part 2 foundation bonus
		FoundationBonusP2EndEpoch uint64 `yaml:"foundationBonusP2EndEpoch"`
		// ProductivityThreshold is the percentage number that a delegate's productivity needs to reach not to get probation
		ProductivityThreshold uint64 `yaml:"productivityThreshold"`
		// WakeBlockRewardStr is the block reward amount, in decimal string format, effective from the Wake height
		WakeBlockRewardStr string `yaml:"wakeBlockRewardStr"`
		// EpochsPerRewardEra is the number of epochs per IIP-59 voter reward era. Era boundaries are epochs where
		// epochNum%EpochsPerRewardEra==0. Only consulted when the IIP-59 voter reward distribution feature is active.
		EpochsPerRewardEra uint64 `yaml:"epochsPerRewardEra"`
		// VoterBudgetPerBlock is the maximum number of voters credited per block during the era-boundary chunked
		// credit path (IIP-59 Phase 2). 0 falls back to a single-block drain, preserving pre-IIP-59 behavior for
		// tests that never touch the field.
		VoterBudgetPerBlock uint64 `yaml:"voterBudgetPerBlock"`
		// HermesRewardVaultAddresses lists legacy reward addresses whose delegates are
		// automatically migrated to protocol-native reward distribution at IIP-59 activation.
		HermesRewardVaultAddresses []string `yaml:"hermesRewardVaultAddresses"`
	}
	// Staking contains the configs for staking protocol
	Staking struct {
		VoteWeightCalConsts              VoteWeightCalConsts  `yaml:"voteWeightCalConsts"`
		RegistrationConsts               RegistrationConsts   `yaml:"registrationConsts"`
		WithdrawWaitingPeriod            time.Duration        `yaml:"withdrawWaitingPeriod"`
		MinStakeAmount                   string               `yaml:"minStakeAmount"`
		BootstrapCandidates              []BootstrapCandidate `yaml:"bootstrapCandidates"`
		EndorsementWithdrawWaitingBlocks uint64               `yaml:"endorsementWithdrawWaitingBlocks"`
		MinSelfStakeToBeActive           string               `yaml:"minSelfStakeToBeActive"`
		ExitAdmissionInterval            uint64               `yaml:"exitAdmissionInterval"`
		ExitUnboundingDuration           uint64               `yaml:"exitUnbondingDuration"`
	}

	// VoteWeightCalConsts contains the configs for calculating vote weight
	VoteWeightCalConsts struct {
		DurationLg float64 `yaml:"durationLg"`
		AutoStake  float64 `yaml:"autoStake"`
		SelfStake  float64 `yaml:"selfStake"`
	}

	// RegistrationConsts contains the configs for candidate registration
	RegistrationConsts struct {
		Fee          string `yaml:"fee"`
		MinSelfStake string `yaml:"minSelfStake"`
	}

	// BootstrapCandidate is the candidate data need to be provided to bootstrap candidate.
	BootstrapCandidate struct {
		OwnerAddress      string `yaml:"ownerAddress"`
		OperatorAddress   string `yaml:"operatorAddress"`
		RewardAddress     string `yaml:"rewardAddress"`
		Name              string `yaml:"name"`
		SelfStakingTokens string `yaml:"selfStakingTokens"`
	}
)

// New constructs a genesis config. It loads the default values, and could be overwritten by values defined in the yaml
// config files
func New(genesisPath string) (Genesis, error) {
	def := defaultConfig()

	opts := make([]config.YAMLOption, 0)
	opts = append(opts, config.Static(def))
	if genesisPath != "" {
		opts = append(opts, config.File(genesisPath))
	}
	yaml, err := config.NewYAML(opts...)
	if err != nil {
		return Genesis{}, errors.Wrap(err, "error when constructing a genesis in yaml")
	}

	var genesis Genesis
	if err := yaml.Get(config.Root).Populate(&genesis); err != nil {
		return Genesis{}, errors.Wrap(err, "failed to unmarshal yaml genesis to struct")
	}
	if len(genesis.InitBalanceMap) == 0 {
		genesis.InitBalanceMap = defaultInitBalanceMap()
	}
	if err := genesis.validate(); err != nil {
		return Genesis{}, err
	}
	return genesis, nil
}

// validate rejects genesis values that would leave a scheduled feature silently
// inert rather than failing loudly. It runs on the YAML load path only: callers
// that build a Genesis literal (tests, defaultConfig) are trusted.
func (g *Genesis) validate() error {
	if g.QConDualBlockHeight != math.MaxUint64 && g.QConDualBlockHeight < g.QConStageABlockHeight {
		return errors.New("genesis: qConDualHeight must not precede qConStageAHeight")
	}
	if g.QConPureBlockHeight != math.MaxUint64 && g.QConPureBlockHeight < g.QConDualBlockHeight {
		return errors.New("genesis: qConPureHeight must not precede qConDualHeight")
	}
	// The testnet grants are their own schedule and are read whether or not
	// IIP-59 is on, so they are checked before anything below returns early.
	if err := g.ValidateTestnetGrants(); err != nil {
		return err
	}
	if g.IsMainnet() && (len(g.SetCodeAuthorityBlackList) != 0 ||
		g.SetCodeAuthorityBlackListActiveHeight != 0 ||
		len(g.SetCodeAuthorityBlackListRemoval) != 0) {
		return errors.New("genesis: setCodeAuthorityBlackList* must not be set on mainnet, its blacklist is fixed in code")
	}
	// Everything below is IIP-59, which Zanzibar turns on -- it no longer
	// shares ToBeEnabledBlockHeight with the other WIP features. Until that
	// height is scheduled the era length and the contract addresses are never
	// read, so any value is acceptable and a node must still be able to start.
	if g.ZanzibarBlockHeight == math.MaxUint64 {
		return nil
	}
	// Zanzibar Beta only corrects behaviour Zanzibar already turned on, so it
	// cannot precede it.
	if g.ZanzibarBetaBlockHeight < g.ZanzibarBlockHeight {
		return errors.Errorf(
			"genesis: zanzibarBetaHeight %d must not precede zanzibarHeight %d",
			g.ZanzibarBetaBlockHeight, g.ZanzibarBlockHeight,
		)
	}
	// Zanzibar Gamma only corrects behaviour Zanzibar Beta already turned on,
	// so it cannot precede it.
	if g.ZanzibarGammaBlockHeight < g.ZanzibarBetaBlockHeight {
		return errors.Errorf(
			"genesis: zanzibarGammaHeight %d must not precede zanzibarBetaHeight %d",
			g.ZanzibarGammaBlockHeight, g.ZanzibarBetaBlockHeight,
		)
	}
	// IIP-59 enumerates pending reward pools by their unhashed V2 state-key
	// prefix. Greenland activates that layout; allowing IIP-59 earlier would
	// make orphan-pool enumeration incomplete because legacy rewarding keys are
	// content-addressed and cannot be prefix-scanned.
	if g.ZanzibarBlockHeight < g.GreenlandBlockHeight {
		return errors.Errorf(
			"genesis: zanzibarHeight %d must not precede greenlandHeight %d",
			g.ZanzibarBlockHeight, g.GreenlandBlockHeight,
		)
	}
	// IIP-59 recomputes contract-staking voter weights from bucket state in the
	// trie. Xingu migrates those buckets from the Erigon-only mirror into the
	// trie, so activating IIP-59 before Xingu would silently omit them.
	if g.ZanzibarBlockHeight < g.XinguBlockHeight {
		return errors.Errorf(
			"genesis: zanzibarHeight %d must not precede xinguHeight %d",
			g.ZanzibarBlockHeight, g.XinguBlockHeight,
		)
	}
	// IsEraBoundary returns false for every epoch when EpochsPerRewardEra is 0,
	// so a zero would activate IIP-59 and then never settle a single era -- the
	// rewards accrue and no voter is ever paid, with nothing in the logs saying
	// why. One is rejected for a subtler reason: the era window a settlement
	// reads is superseded at the next freeze height, which lands roughly one and
	// a half epochs before the next era boundary, so a one-epoch era leaves no
	// room between the two. See IIP-59 section 14.
	if g.Rewarding.EpochsPerRewardEra < 2 {
		return errors.Errorf(
			"genesis: epochsPerRewardEra must be at least 2 once zanzibarHeight is scheduled, got %d",
			g.Rewarding.EpochsPerRewardEra,
		)
	}
	// An unset DelegateProfile address does not switch commission routing off,
	// it silently pins it at the maximum. FreezeCandidateRewardSnapshots writes
	// a snapshot for every opted-in candidate whether or not a bridge exists,
	// defaulting the rate to 100%, and the presence of a snapshot is what turns
	// onchainRewardEnabled on. So each opted-in delegate takes the whole epoch
	// reward at its owner address, no voter is paid on chain, and the payout
	// stops arriving at the reward address an off-chain distributor watches --
	// with nothing logged and no error raised.
	if g.DelegateProfileContractAddress == "" {
		return errors.New(
			"genesis: delegateProfileContractAddress must be set once zanzibarHeight is scheduled; " +
				"leaving it empty freezes every opted-in delegate at 100% commission")
	}
	if _, err := address.FromString(g.DelegateProfileContractAddress); err != nil {
		return errors.Wrapf(err,
			"genesis: delegateProfileContractAddress %q is not a valid address",
			g.DelegateProfileContractAddress)
	}
	// Empty is a supported mode here, unlike above: it routes every voter share
	// to a pull-claim credit, which pays the same voter the same amount. Only a
	// malformed value is rejected, so a typo cannot silently select that mode.
	if g.AutoDepositContractAddress != "" {
		if _, err := address.FromString(g.AutoDepositContractAddress); err != nil {
			return errors.Wrapf(err,
				"genesis: autoDepositContractAddress %q is not a valid address",
				g.AutoDepositContractAddress)
		}
	}
	return nil
}

// SetCodeAuthorityBlackListParams returns the blacklist that the EIP-7702
// authority check in block execution enforces: the accounts, the height from
// which they are refused, and the subset no longer refused from
// ZanzibarBlockHeight onwards.
//
// The check decides whether an authorization is applied, so every node must
// see the same values. MainNet's are therefore fixed in code rather than read
// from node or genesis config, and validate() rejects a MainNet genesis that
// tries to set them. Other chains take them from genesis, empty by default.
func (g *Genesis) SetCodeAuthorityBlackListParams() (blackList []string, activeHeight uint64, removal []string) {
	if g.IsMainnet() {
		return MainnetSetCodeAuthorityBlackList(), MainnetSetCodeAuthorityBlackListActiveHeight, MainnetSetCodeAuthorityBlackListRemoval()
	}
	return g.SetCodeAuthorityBlackList, g.SetCodeAuthorityBlackListActiveHeight, g.SetCodeAuthorityBlackListRemoval
}

// IsMainnet reports whether this is the mainnet genesis config.
func (g *Genesis) IsMainnet() bool {
	h := g.Hash()
	return hex.EncodeToString(h[:]) == _mainnetGenesisHash
}

// ValidateTestnetGrants rejects a grant list that is unusable or does not belong
// on this network. It is separate from validate() because a Genesis built as a
// literal never reaches validate(), so chainservice re-runs it at build time.
func (g *Genesis) ValidateTestnetGrants() error {
	if len(g.TestnetGrants) == 0 {
		return nil
	}
	if g.IsMainnet() {
		return errors.New("genesis: testnetGrants must not be used on mainnet")
	}
	var prevHeight uint64
	for i, grant := range g.TestnetGrants {
		if grant.Height == 0 {
			return errors.Errorf(
				"genesis: testnetGrants[%d] height must be non-zero, use initBalances for balances that exist at genesis", i)
		}
		if i > 0 && grant.Height <= prevHeight {
			return errors.Errorf(
				"genesis: testnetGrants heights must be strictly increasing, got %d after %d", grant.Height, prevHeight)
		}
		prevHeight = grant.Height
		if len(grant.Recipients) == 0 {
			return errors.Errorf("genesis: testnetGrants[%d] at height %d has no recipients", i, grant.Height)
		}
		seen := make(map[string]struct{}, len(grant.Recipients))
		for j, r := range grant.Recipients {
			addr, err := address.FromString(r.Address)
			if err != nil {
				return errors.Wrapf(err, "genesis: testnetGrants[%d].recipients[%d] has an invalid address %q", i, j, r.Address)
			}
			if _, dup := seen[addr.String()]; dup {
				return errors.Errorf("genesis: testnetGrants[%d] credits %s more than once", i, addr.String())
			}
			seen[addr.String()] = struct{}{}
			amount, ok := new(big.Int).SetString(r.Amount, 10)
			if !ok {
				return errors.Errorf("genesis: testnetGrants[%d].recipients[%d] has an unparsable amount %q", i, j, r.Amount)
			}
			if amount.Sign() <= 0 {
				return errors.Errorf("genesis: testnetGrants[%d].recipients[%d] amount %q must be positive", i, j, r.Amount)
			}
			if amount.BitLen() > MaxBalanceBits {
				return errors.Errorf(
					"genesis: testnetGrants[%d].recipients[%d] amount %q does not fit in %d bits",
					i, j, r.Amount, MaxBalanceBits)
			}
		}
	}
	return nil
}

// GrantsAtHeight returns the grant scheduled at the given height in configured
// order, or nil when there is none. It returns an error rather than panicking on
// unparsable values -- ValidateTestnetGrants has already walked them, but this
// runs mid-block, where a panic takes the node down instead of rejecting a block.
func (a *Account) GrantsAtHeight(height uint64) ([]address.Address, []*big.Int, error) {
	if height == 0 || len(a.TestnetGrants) == 0 {
		return nil, nil, nil
	}
	for _, grant := range a.TestnetGrants {
		if grant.Height != height {
			continue
		}
		addrs := make([]address.Address, 0, len(grant.Recipients))
		amounts := make([]*big.Int, 0, len(grant.Recipients))
		for _, r := range grant.Recipients {
			addr, err := address.FromString(r.Address)
			if err != nil {
				return nil, nil, errors.Wrapf(err, "invalid testnet grant address %q at height %d", r.Address, height)
			}
			amount, ok := new(big.Int).SetString(r.Amount, 10)
			if !ok {
				return nil, nil, errors.Errorf(
					"invalid testnet grant amount %q for %s at height %d", r.Amount, r.Address, height)
			}
			addrs = append(addrs, addr)
			amounts = append(amounts, amount)
		}
		return addrs, amounts, nil
	}
	return nil, nil, nil
}

// SetGenesisTimestamp sets the genesis timestamp
func SetGenesisTimestamp(ts int64) {
	_loadGenesisTs.Do(func() {
		_genesisTs = ts
	})
}

// Timestamp returns the genesis timestamp
func Timestamp() int64 {
	return atomic.LoadInt64(&_genesisTs)
}

// Hash is the hash of genesis config
func (g *Genesis) Hash() hash.Hash256 {
	gbProto := iotextypes.GenesisBlockchain{
		Timestamp:             g.Timestamp,
		BlockGasLimit:         g.BlockGasLimit,
		ActionGasLimit:        g.ActionGasLimit,
		BlockInterval:         g.BlockInterval.Nanoseconds(),
		NumSubEpochs:          g.NumSubEpochs,
		NumDelegates:          g.NumDelegates,
		NumCandidateDelegates: g.NumCandidateDelegates,
		TimeBasedRotation:     g.TimeBasedRotation,
	}

	initBalanceAddrs := make([]string, 0)
	for initBalanceAddr := range g.InitBalanceMap {
		initBalanceAddrs = append(initBalanceAddrs, initBalanceAddr)
	}
	sort.Strings(initBalanceAddrs)
	initBalances := make([]string, 0)
	for _, initBalanceAddr := range initBalanceAddrs {
		initBalances = append(initBalances, g.InitBalanceMap[initBalanceAddr])
	}
	aProto := iotextypes.GenesisAccount{
		InitBalanceAddrs: initBalanceAddrs,
		InitBalances:     initBalances,
	}

	dProtos := make([]*iotextypes.GenesisDelegate, 0)
	for _, d := range g.Delegates {
		dProto := iotextypes.GenesisDelegate{
			OperatorAddr: d.OperatorAddrStr,
			RewardAddr:   d.RewardAddrStr,
			Votes:        d.VotesStr,
		}
		dProtos = append(dProtos, &dProto)
	}
	pProto := iotextypes.GenesisPoll{
		EnableGravityChainVoting: g.EnableGravityChainVoting,
		GravityChainStartHeight:  g.GravityChainStartHeight,
		RegisterContractAddress:  g.RegisterContractAddress,
		StakingContractAddress:   g.StakingContractAddress,
		VoteThreshold:            g.VoteThreshold,
		ScoreThreshold:           g.ScoreThreshold,
		SelfStakingThreshold:     g.SelfStakingThreshold,
		Delegates:                dProtos,
	}

	rProto := iotextypes.GenesisRewarding{
		InitBalance:                    g.InitBalanceStr,
		BlockReward:                    g.BlockRewardStr,
		EpochReward:                    g.EpochRewardStr,
		NumDelegatesForEpochReward:     g.NumDelegatesForEpochReward,
		FoundationBonus:                g.FoundationBonusStr,
		NumDelegatesForFoundationBonus: g.NumDelegatesForFoundationBonus,
		FoundationBonusLastEpoch:       g.FoundationBonusLastEpoch,
		ProductivityThreshold:          g.ProductivityThreshold,
	}

	gProto := iotextypes.Genesis{
		Blockchain: &gbProto,
		Account:    &aProto,
		Poll:       &pProto,
		Rewarding:  &rProto,
	}
	b, err := proto.Marshal(&gProto)
	if err != nil {
		log.L().Panic("Error when marshaling genesis proto", zap.Error(err))
	}
	return hash.Hash256b(b)
}

func (g *Blockchain) isPost(targetHeight, height uint64) bool {
	return height >= targetHeight
}

// IsPacific checks whether height is equal to or larger than pacific height
func (g *Blockchain) IsPacific(height uint64) bool {
	return g.isPost(g.PacificBlockHeight, height)
}

// IsAleutian checks whether height is equal to or larger than aleutian height
func (g *Blockchain) IsAleutian(height uint64) bool {
	return g.isPost(g.AleutianBlockHeight, height)
}

// IsBering checks whether height is equal to or larger than bering height
func (g *Blockchain) IsBering(height uint64) bool {
	return g.isPost(g.BeringBlockHeight, height)
}

// IsCook checks whether height is equal to or larger than cook height
func (g *Blockchain) IsCook(height uint64) bool {
	return g.isPost(g.CookBlockHeight, height)
}

// IsDardanelles checks whether height is equal to or larger than dardanelles height
func (g *Blockchain) IsDardanelles(height uint64) bool {
	return g.isPost(g.DardanellesBlockHeight, height)
}

// IsDaytona checks whether height is equal to or larger than daytona height
func (g *Blockchain) IsDaytona(height uint64) bool {
	return g.isPost(g.DaytonaBlockHeight, height)
}

// IsEaster checks whether height is equal to or larger than easter height
func (g *Blockchain) IsEaster(height uint64) bool {
	return g.isPost(g.EasterBlockHeight, height)
}

// IsFairbank checks whether height is equal to or larger than fairbank height
func (g *Blockchain) IsFairbank(height uint64) bool {
	return g.isPost(g.FairbankBlockHeight, height)
}

// IsFbkMigration checks whether height is equal to or larger than fbk migration height
func (g *Blockchain) IsFbkMigration(height uint64) bool {
	return g.isPost(g.FbkMigrationBlockHeight, height)
}

// IsGreenland checks whether height is equal to or larger than greenland height
func (g *Blockchain) IsGreenland(height uint64) bool {
	return g.isPost(g.GreenlandBlockHeight, height)
}

// IsHawaii checks whether height is equal to or larger than hawaii height
func (g *Blockchain) IsHawaii(height uint64) bool {
	return g.isPost(g.HawaiiBlockHeight, height)
}

// IsIceland checks whether height is equal to or larger than iceland height
func (g *Blockchain) IsIceland(height uint64) bool {
	return g.isPost(g.IcelandBlockHeight, height)
}

// IsJutland checks whether height is equal to or larger than jutland height
func (g *Blockchain) IsJutland(height uint64) bool {
	return g.isPost(g.JutlandBlockHeight, height)
}

// IsKamchatka checks whether height is equal to or larger than kamchatka height
func (g *Blockchain) IsKamchatka(height uint64) bool {
	return g.isPost(g.KamchatkaBlockHeight, height)
}

// IsLordHowe checks whether height is equal to or larger than lordHowe height
func (g *Blockchain) IsLordHowe(height uint64) bool {
	return g.isPost(g.LordHoweBlockHeight, height)
}

// IsMidway checks whether height is equal to or larger than midway height
func (g *Blockchain) IsMidway(height uint64) bool {
	return g.isPost(g.MidwayBlockHeight, height)
}

// IsNewfoundland checks whether height is equal to or larger than newfoundland height
func (g *Blockchain) IsNewfoundland(height uint64) bool {
	return g.isPost(g.NewfoundlandBlockHeight, height)
}

// IsOkhotsk checks whether height is equal to or larger than okhotsk height
func (g *Blockchain) IsOkhotsk(height uint64) bool {
	return g.isPost(g.OkhotskBlockHeight, height)
}

// IsPalau checks whether height is equal to or larger than palau height
func (g *Blockchain) IsPalau(height uint64) bool {
	return g.isPost(g.PalauBlockHeight, height)
}

// IsQuebec checks whether height is equal to or larger than quebec height
func (g *Blockchain) IsQuebec(height uint64) bool {
	return g.isPost(g.QuebecBlockHeight, height)
}

// IsRedsea checks whether height is equal to or larger than redsea height
func (g *Blockchain) IsRedsea(height uint64) bool {
	return g.isPost(g.RedseaBlockHeight, height)
}

// IsSumatra checks whether height is equal to or larger than sumatra height
func (g *Blockchain) IsSumatra(height uint64) bool {
	return g.isPost(g.SumatraBlockHeight, height)
}

// IsTsunami checks whether height is equal to or larger than tsunami height
func (g *Blockchain) IsTsunami(height uint64) bool {
	return g.isPost(g.TsunamiBlockHeight, height)
}

// IsUpernavik checks whether height is equal to or larger than upernavik height
func (g *Blockchain) IsUpernavik(height uint64) bool {
	return g.isPost(g.UpernavikBlockHeight, height)
}

// IsVanuatu checks whether height is equal to or larger than vanuatu height
func (g *Blockchain) IsVanuatu(height uint64) bool {
	return g.isPost(g.VanuatuBlockHeight, height)
}

// IsWake checks whether height is equal to or larger than wake height
func (g *Blockchain) IsWake(height uint64) bool {
	return g.isPost(g.WakeBlockHeight, height)
}

// IsXingu checks whether height is equal to or larger than xingu height
func (g *Blockchain) IsXingu(height uint64) bool {
	return g.isPost(g.XinguBlockHeight, height)
}

// IsXinguBeta checks whether height is equal to or larger than xingu beta height
func (g *Blockchain) IsXinguBeta(height uint64) bool {
	return g.isPost(g.XinguBetaBlockHeight, height)
}

// IsYap checks whether height is equal to or larger than yap height
func (g *Blockchain) IsYap(height uint64) bool {
	return g.isPost(g.YapBlockHeight, height)
}

// IsYapBeta checks whether height is equal to or larger than yap beta height
func (g *Blockchain) IsYapBeta(height uint64) bool {
	return g.isPost(g.YapBetaBlockHeight, height)
}

// IsZanzibar checks whether height is equal to or larger than zanzibar height
func (g *Blockchain) IsZanzibar(height uint64) bool {
	return g.isPost(g.ZanzibarBlockHeight, height)
}

// IsZanzibarBeta checks whether height is equal to or larger than zanzibar beta height
func (g *Blockchain) IsZanzibarBeta(height uint64) bool {
	return g.isPost(g.ZanzibarBetaBlockHeight, height)
}

// IsZanzibarGamma checks whether height is equal to or larger than zanzibar gamma height
func (g *Blockchain) IsZanzibarGamma(height uint64) bool {
	return g.isPost(g.ZanzibarGammaBlockHeight, height)
}

// IsQConStageA reports whether IIP-66 candidate control is active.
func (g *Blockchain) IsQConStageA(height uint64) bool {
	return g.isPost(g.QConStageABlockHeight, height)
}

// IsQConDual reports whether IIP-66 dual consensus is active.
func (g *Blockchain) IsQConDual(height uint64) bool { return g.isPost(g.QConDualBlockHeight, height) }

// IsQConPure reports whether IIP-66 pure hash consensus is active.
func (g *Blockchain) IsQConPure(height uint64) bool { return g.isPost(g.QConPureBlockHeight, height) }

// IsToBeEnabled checks whether height is equal to or larger than toBeEnabled height
func (g *Blockchain) IsToBeEnabled(height uint64) bool {
	return g.isPost(g.ToBeEnabledBlockHeight, height)
}

// IsBunkerNet checks whether height is equal to or larger than bunkerNet height
func (g *Blockchain) IsBunkerNet(height uint64) bool {
	return g.isPost(g.BunkerNetBlockHeight, height)
}

// IsPairingSunset checks whether height is equal to or larger than pairingSunset height
func (g *Blockchain) IsPairingSunset(height uint64) bool {
	return g.isPost(g.PairingSunsetBlockHeight, height)
}

// BlockGasLimitByHeight returns the block gas limit by height
func (g *Blockchain) BlockGasLimitByHeight(height uint64) uint64 {
	if g.isPost(g.WakeBlockHeight, height) {
		return g.WakeBlockGasLimit
	}
	if g.isPost(g.TsunamiBlockHeight, height) {
		// block gas limit raised to 50M after Tsunami block height
		return g.TsunamiBlockGasLimit
	}
	return g.BlockGasLimit
}

// IsDeployerWhitelisted returns if the replay deployer is whitelisted
func (a *Account) IsDeployerWhitelisted(deployer address.Address) bool {
	for _, v := range a.ReplayDeployerWhitelist {
		if v[:3] == "io1" {
			if addr, err := address.FromString(v); err == nil {
				if address.Equal(deployer, addr) {
					return true
				}
			}
		} else if common.IsHexAddress(v) {
			if addr, err := address.FromHex(v); err == nil {
				if address.Equal(deployer, addr) {
					return true
				}
			}
		}
	}
	return false
}

// InitBalances returns the address that have initial balances and the corresponding amounts. The i-th amount is the
// i-th address' balance.
func (a *Account) InitBalances() ([]address.Address, []*big.Int) {
	// Make the list always be ordered
	addrStrs := make([]string, 0)
	for addrStr := range a.InitBalanceMap {
		addrStrs = append(addrStrs, addrStr)
	}
	sort.Strings(addrStrs)
	addrs := make([]address.Address, 0)
	amounts := make([]*big.Int, 0)
	for _, addrStr := range addrStrs {
		addr, err := address.FromString(addrStr)
		if err != nil {
			log.L().Panic("Error when decoding the account protocol init balance address from string.", zap.Error(err))
		}
		addrs = append(addrs, addr)
		amount, ok := new(big.Int).SetString(a.InitBalanceMap[addrStr], 10)
		if !ok {
			log.S().Panicf("Error when casting init balance string %s into big int", a.InitBalanceMap[addrStr])
		}
		amounts = append(amounts, amount)
	}
	return addrs, amounts
}

// OperatorAddr is the address of operator
func (d *Delegate) OperatorAddr() address.Address {
	addr, err := address.FromString(d.OperatorAddrStr)
	if err != nil {
		log.L().Panic("Error when decoding the poll protocol operator address from string.", zap.Error(err))
	}
	return addr
}

// RewardAddr is the address of rewardee, which is allowed to be nil
func (d *Delegate) RewardAddr() address.Address {
	if d.RewardAddrStr == "" {
		return nil
	}
	addr, err := address.FromString(d.RewardAddrStr)
	if err != nil {
		log.L().Panic("Error when decoding the poll protocol rewardee address from string.", zap.Error(err))
	}
	return addr
}

// Votes returns the votes
func (d *Delegate) Votes() *big.Int {
	val, ok := new(big.Int).SetString(d.VotesStr, 10)
	if !ok {
		log.S().Panicf("Error when casting votes string %s into big int", d.VotesStr)
	}
	return val
}

// InitBalance returns the init balance of the rewarding fund
func (r *Rewarding) InitBalance() *big.Int {
	val, ok := new(big.Int).SetString(r.InitBalanceStr, 10)
	if !ok {
		log.S().Panicf("Error when casting init balance string %s into big int", r.InitBalanceStr)
	}
	return val
}

// BlockReward returns the block reward amount
func (r *Rewarding) BlockReward() *big.Int {
	val, ok := new(big.Int).SetString(r.BlockRewardStr, 10)
	if !ok {
		log.S().Panicf("Error when casting block reward string %s into big int", r.BlockRewardStr)
	}
	return val
}

// EpochReward returns the epoch reward amount
func (r *Rewarding) EpochReward() *big.Int {
	val, ok := new(big.Int).SetString(r.EpochRewardStr, 10)
	if !ok {
		log.S().Panicf("Error when casting epoch reward string %s into big int", r.EpochRewardStr)
	}
	return val
}

// AleutianEpochReward returns the epoch reward amount after Aleutian fork
func (r *Rewarding) AleutianEpochReward() *big.Int {
	val, ok := new(big.Int).SetString(r.AleutianEpochRewardStr, 10)
	if !ok {
		log.S().Panicf("Error when casting epoch reward string %s into big int", r.AleutianEpochRewardStr)
	}
	return val
}

// DardanellesBlockReward returns the block reward amount after dardanelles fork
func (r *Rewarding) DardanellesBlockReward() *big.Int {
	val, ok := new(big.Int).SetString(r.DardanellesBlockRewardStr, 10)
	if !ok {
		log.S().Panicf("Error when casting block reward string %s into big int", r.DardanellesBlockRewardStr)
	}
	return val
}

// WakeBlockReward returns the block reward amount after wake fork
func (r *Rewarding) WakeBlockReward() *big.Int {
	val, ok := new(big.Int).SetString(r.WakeBlockRewardStr, 10)
	if !ok {
		log.S().Panicf("Error when casting block reward string %s into big int", r.WakeBlockRewardStr)
	}
	return val
}

// ExemptAddrsFromEpochReward returns the list of addresses that exempt from epoch reward
func (r *Rewarding) ExemptAddrsFromEpochReward() []address.Address {
	addrs := make([]address.Address, 0)
	for _, addrStr := range r.ExemptAddrStrsFromEpochReward {
		addr, err := address.FromString(addrStr)
		if err != nil {
			log.L().Panic("Error when decoding the rewarding protocol exempt address from string.", zap.Error(err))
		}
		addrs = append(addrs, addr)
	}
	return addrs
}

// FoundationBonus returns the bootstrap bonus amount rewarded per epoch
func (r *Rewarding) FoundationBonus() *big.Int {
	val, ok := new(big.Int).SetString(r.FoundationBonusStr, 10)
	if !ok {
		log.S().Panicf("Error when casting bootstrap bonus string %s into big int", r.EpochRewardStr)
	}
	return val
}
