package api

import (
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/go-pkgs/cache/ttl"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestParseCallObject(t *testing.T) {
	require := require.New(t)

	testData := []struct {
		name  string
		input string

		from      string
		to        string
		gasLimit  uint64
		gasPrice  *big.Int
		gasTipCap *big.Int
		gasFeeCap *big.Int
		value     *big.Int
		data      []byte
		acl       types.AccessList
		err       error
	}{
		{
			name: "legacy",
			input: `{"params":[{
				"from":     "",
				"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
				"gas":      "0x4e20",
				"gasPrice": "0xe8d4a51000",
				"value":    "0x1",
				"data":     "0x6d4ce63c"
			   }, "0x1"]}`,
			from:     address.ZeroAddress,
			to:       "io10sfcvmuj2000083qqd8d6qg7r457vll9gly090",
			gasLimit: 20000,
			gasPrice: new(big.Int).SetInt64(1000000000000),
			value:    new(big.Int).SetInt64(1),
			data:     []byte{0x6d, 0x4c, 0xe6, 0x3c},
		},
		{
			name: "input instead of data",
			input: `{"params":[{
				"from":     "",
				"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
				"gas":      "0x4e20",
				"gasPrice": "0xe8d4a51000",
				"value":    "0x1",
				"input":     "0x6d4ce63c"
			   }, "0x1"]}`,
			from:     address.ZeroAddress,
			to:       "io10sfcvmuj2000083qqd8d6qg7r457vll9gly090",
			gasLimit: 20000,
			gasPrice: new(big.Int).SetInt64(1000000000000),
			value:    new(big.Int).SetInt64(1),
			data:     []byte{0x6d, 0x4c, 0xe6, 0x3c},
		},
		{
			name: "dynamicfee",
			input: `{"params":[{
				"from":     "0x1a2f3b98e2f5a0f9f9f3f3f3f3f3f3f3f3f3f3f3",
				"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
				"gas":      "0x4e20",
				"maxFeePerGas": "0xe8d4a51000",
				"maxPriorityFeePerGas": "0xd4a51000",
				"value":    "0x1",
				"input":    "0x6d4ce63c",
				"accessList": [
					{
						"address": "0x1a2f3b98e2f5a0f9f9f3f3f3f3f3f3f3f3f3f3f3",
						"storageKeys": ["0x0000000000000000000000001a2f3b98e2f5a0f9f9f3f3f3f3f3f3f3f3f3f3f3"]
					}
				]
			   }, "0x1"]}`,
			from:      "io1rghnhx8z7ks0n70n70el8uln70el8ulnp8hq9l",
			to:        "io10sfcvmuj2000083qqd8d6qg7r457vll9gly090",
			gasLimit:  20000,
			gasPrice:  new(big.Int).SetInt64(0),
			gasTipCap: new(big.Int).SetInt64(0xd4a51000),
			gasFeeCap: new(big.Int).SetInt64(0xe8d4a51000),
			value:     new(big.Int).SetInt64(1),
			data:      []byte{0x6d, 0x4c, 0xe6, 0x3c},
			acl: types.AccessList{
				{
					Address:     common.HexToAddress("0x1a2f3b98e2f5a0f9f9f3f3f3f3f3f3f3f3f3f3f3"),
					StorageKeys: []common.Hash{common.HexToHash("0x0000000000000000000000001a2f3b98e2f5a0f9f9f3f3f3f3f3f3f3f3f3f3f3")},
				},
			},
		},
	}

	for _, test := range testData {
		t.Run(test.name, func(t *testing.T) {
			in := gjson.Parse(test.input)
			callMsg, err := parseCallObject(&in)
			require.Equal(test.from, callMsg.From.String())
			require.Equal(test.to, callMsg.To)
			require.Equal(test.gasLimit, callMsg.Gas)
			require.Equal(test.gasPrice, callMsg.GasPrice)
			require.Equal(test.gasTipCap, callMsg.GasTipCap)
			require.Equal(test.gasFeeCap, callMsg.GasFeeCap)
			require.Equal(test.value, callMsg.Value)
			require.Equal(test.data, callMsg.Data)
			require.Equal(test.acl, callMsg.AccessList)
			require.Equal(test.err, err)
		})
	}

	t.Run("parse gas price", func(t *testing.T) {
		input := `{"params":[{
				"from":     "",
				"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
				"gas":      "0x4e20",
				"gasPrice": "unknown",
				"value":    "0x1",
				"input":     "0x6d4ce63c"
			   },
			   1]}`
		in := gjson.Parse(input)
		_, err := parseCallObject(&in)
		require.EqualError(err, "gasPrice: unknown: wrong type of params")
	})

	t.Run("parse value", func(t *testing.T) {
		input := `{"params":[{
				"from":     "",
				"to":       "0x7c13866F9253DEf79e20034eDD011e1d69E67fe5",
				"gas":      "0x4e20",
				"gasPrice": "0xe8d4a51000",
				"value":    "unknown",
				"input":     "0x6d4ce63c"
			   },
			   1]}`
		in := gjson.Parse(input)
		_, err := parseCallObject(&in)
		require.EqualError(err, "value: unknown: wrong type of params")
	})

}

func TestParseBlockNumber(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	core := NewMockCoreService(ctrl)
	web3svr := &web3Handler{core, nil, _defaultBatchRequestLimit}

	t.Run("earliest block number", func(t *testing.T) {
		num, _ := web3svr.parseBlockNumber("earliest")
		require.Equal(num, uint64(0x1))
	})

	t.Run("pending block number", func(t *testing.T) {
		core.EXPECT().TipHeight().Return(uint64(0x1))
		num, _ := web3svr.parseBlockNumber("pending")
		require.Equal(num, uint64(0x1))
	})

	t.Run("latest block number", func(t *testing.T) {
		core.EXPECT().TipHeight().Return(uint64(0x1))
		num, _ := web3svr.parseBlockNumber("latest")
		require.Equal(num, uint64(0x1))
	})

	t.Run("nil block number", func(t *testing.T) {
		core.EXPECT().TipHeight().Return(uint64(0x1))
		num, _ := web3svr.parseBlockNumber("")
		require.Equal(num, uint64(0x1))
	})

	t.Run("safe block number", func(t *testing.T) {
		core.EXPECT().TipHeight().Return(uint64(0x1))
		num, _ := web3svr.parseBlockNumber("safe")
		require.Equal(num, uint64(0x1))
	})

	t.Run("finalized block number", func(t *testing.T) {
		core.EXPECT().TipHeight().Return(uint64(0x1))
		num, _ := web3svr.parseBlockNumber("finalized")
		require.Equal(num, uint64(0x1))
	})
}

func TestHexOrDecimalToNumber(t *testing.T) {
	require := require.New(t)

	for _, test := range []struct {
		input    string
		expected uint64
	}{
		// bare decimal keeps its decimal meaning, as it did before hex was accepted
		{"0", 0},
		{"10", 10},
		{"1024", 1024},
		{"18446744073709551615", math.MaxUint64},
		// 0x-prefixed hex quantity, per the eth JSON-RPC spec
		{"0x0", 0},
		{"0xa", 10},
		{"0xA", 10},
		{"0X10", 16},
		{"0xffffffffffffffff", math.MaxUint64},
	} {
		num, err := hexOrDecimalToNumber(test.input)
		require.NoError(err, test.input)
		require.Equal(test.expected, num, test.input)
	}

	for _, input := range []string{
		"",                     // missing value
		"0x",                   // prefix without digits
		"-1",                   // negative
		"1.5",                  // not an integer
		"a",                    // hex digits without the 0x prefix
		"latest",               // block tag, not a count
		"18446744073709551616", // decimal overflow
		"0x10000000000000000",  // hex overflow
	} {
		_, err := hexOrDecimalToNumber(input)
		require.ErrorIs(err, errUnkownType, input)
	}
}

func TestParseLogRequestLimits(t *testing.T) {
	r := require.New(t)
	topic := "0x" + strings.Repeat("ab", 32)
	addr := `"0x0000000000000000000000000000000000000001"`
	list := func(item string, n int) string {
		return "[" + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + "]"
	}
	parse := func(filter string) (*filterObject, error) {
		return parseLogRequest(gjson.Parse(`[` + filter + `]`))
	}

	for _, ok := range []string{
		`{"fromBlock":"0x1"}`,
		`{"address":` + addr + `,"topics":["` + topic + `"]}`,
		`{"address":` + list(addr, _maxFilterAddresses) + `}`,
		`{"topics":[null,"` + topic + `",[],` + list(`"`+topic+`"`, _maxFilterSubTopics) + `]}`,
		`{"topics":["",["` + strings.ToUpper(topic[2:]) + `",null]]}`,
	} {
		_, err := parse(ok)
		r.NoError(err, ok[:min(len(ok), 120)])
	}
	f, err := parse(`{"topics":[null,["` + topic + `",null]]}`)
	r.NoError(err)
	r.Equal([][]string{nil, {topic[2:], ""}}, f.Topics)

	for name, bad := range map[string]string{
		"long topic":       `{"topics":["` + topic + strings.Repeat("ab", 1<<16) + `"]}`,
		"short topic":      `{"topics":["0x5f746f70696331"]}`,
		"odd topic":        `{"topics":[["` + topic[:len(topic)-1] + `"]]}`,
		"non-hex topic":    `{"topics":["0x` + strings.Repeat("zz", 32) + `"]}`,
		"non-string topic": `{"topics":[[1]]}`,
		"empty sub-topic":  `{"topics":[[""]]}`,
		"5 positions":      `{"topics":` + list(`"`+topic+`"`, _maxFilterTopics+1) + `}`,
		"1001 sub-topics":  `{"topics":[` + list(`"`+topic+`"`, _maxFilterSubTopics+1) + `]}`,
		"1001 addresses":   `{"address":` + list(addr, _maxFilterAddresses+1) + `}`,
	} {
		_, err := parse(bad)
		r.Error(err, name)
		r.Equal(codes.InvalidArgument, status.Code(err), name)
	}
}

func TestParseLogRequestBlockNumbers(t *testing.T) {
	r := require.New(t)
	parse := func(from, to string) (*filterObject, error) {
		return parseLogRequest(gjson.Parse(`[{"fromBlock":"` + from + `","toBlock":"` + to + `"}]`))
	}
	for _, tag := range []string{"", "earliest", "latest", "pending", "safe", "finalized"} {
		f, err := parse(tag, tag)
		r.NoError(err)
		r.Equal(tag, f.FromBlock)
		r.Equal(tag, f.ToBlock)
	}
	// explicit numbers are kept in their shortest form
	f, err := parse("0x0000000000000001", "0x"+strings.Repeat("0", 62)+"ff")
	r.NoError(err)
	r.Equal("0x1", f.FromBlock)
	r.Equal("0xff", f.ToBlock)
	// unparsable values are left for parseBlockNumber to reject
	f, err = parse("0xzz", "0x1")
	r.NoError(err)
	r.Equal("0xzz", f.FromBlock)

	long := "0x" + strings.Repeat("0", 1<<20) + "1"
	for _, c := range [][2]string{{long, "0x1"}, {"0x1", long}, {strings.Repeat("a", _maxFilterBlockLen+1), ""}} {
		_, err := parse(c[0], c[1])
		r.Equal(codes.InvalidArgument, status.Code(err))
	}
}

func TestNewFilterSizeLimit(t *testing.T) {
	r := require.New(t)
	backend, err := ttl.NewCache()
	r.NoError(err)
	cache := newFilterCache(&localCache{ttlCache: backend}, time.Minute)
	svr := &web3Handler{cache: cache}
	topic := strings.Repeat("ab", 32)
	addr := "0x" + strings.Repeat("1", 40)
	full := &filterObject{FromBlock: "0x1", ToBlock: "0x2"}
	for i := 0; i < _maxFilterAddresses; i++ {
		full.Address = append(full.Address, addr)
	}
	for i := 0; i < _maxFilterTopics; i++ {
		var alts []string
		for j := 0; j < _maxFilterSubTopics; j++ {
			alts = append(alts, topic)
		}
		full.Topics = append(full.Topics, alts)
	}
	// the largest filter parseLogRequest accepts is cached
	id, err := svr.newFilter(full)
	r.NoError(err)
	_, ok := cache.Get(strings.TrimPrefix(id.(string), "0x"))
	r.True(ok)

	// anything that slips past the per-field limits is refused before caching
	full.Topics = append(full.Topics, full.Topics[0])
	_, err = svr.newFilter(full)
	r.Equal(codes.InvalidArgument, status.Code(err))
}
