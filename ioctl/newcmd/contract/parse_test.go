// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contract

import (
	"encoding/json"
	"math/big"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func Test_parseOutputArgument(t *testing.T) {
	require := require.New(t)

	bigInt, _ := new(big.Int).SetString("2346783498523230921101011", 10)
	var bytes31 [31]byte
	var bytes24 [24]byte
	copy(bytes31[:], "test byte31313131313131313131")
	copy(bytes24[:], "test function (=24-byte)")

	tests := []struct {
		v          interface{}
		t          string
		components []abi.ArgumentMarshaling
		expect     string
	}{
		{
			int16(-3),
			"int16",
			nil,
			"-3",
		},
		{
			uint64(98237478346),
			"uint64",
			nil,
			"98237478346",
		},
		{
			bigInt,
			"uint233",
			nil,
			"2346783498523230921101011",
		},
		{
			common.HexToAddress("c7F43FaB2ca353d29cE0DA04851aB74f45B09593"),
			"address",
			nil,
			"io1cl6rl2ev5dfa988qmgzg2x4hfazmp9vn2g66ng",
		},
		{
			[]byte("test bytes"),
			"bytes",
			nil,
			"0x74657374206279746573",
		},
		{
			bytes31,
			"bytes31",
			nil,
			"0x74657374206279746533313331333133313331333133313331333133310000",
		},
		{
			[5]string{"IoTeX blockchain", "Raullen", "MenloPark", "2020/06/13", "Frank-is-testing!"},
			"string[5]",
			nil,
			"[IoTeX blockchain Raullen MenloPark 2020/06/13 Frank-is-testing!]",
		},
		{
			[][31]byte{bytes31, bytes31},
			"bytes31[]",
			nil,
			"[0x74657374206279746533313331333133313331333133313331333133310000 0x74657374206279746533313331333133313331333133313331333133310000]",
		},
		{
			struct {
				A string
				B [24]byte
				C []*big.Int
			}{"tuple test!", bytes24, []*big.Int{big.NewInt(-123), bigInt, big.NewInt(0)}},
			"tuple",
			[]abi.ArgumentMarshaling{{Name: "a", Type: "string"}, {Name: "b", Type: "bytes24"}, {Name: "c", Type: "int256[]"}},
			"{a:tuple test! b:0x746573742066756e6374696f6e20283d32342d6279746529 c:[-123 2346783498523230921101011 0]}",
		},
	}

	for _, test := range tests {
		t, err := abi.NewType(test.t, "", test.components)
		require.NoError(err)
		result, ok := parseOutputArgument(test.v, &t)
		require.True(ok)
		require.Equal(test.expect, result)
	}
}

func Test_parseAbi(t *testing.T) {
	require := require.New(t)

	abiBytes := []byte(`[
{
	"constant": false,
    "inputs": [
      {
        "name": "recipients",
        "type": "address[]"
      },
      {
        "name": "amounts",
        "type": "uint256[]"
      },
      {
        "name": "payload",
        "type": "string"
      }
    ],
    "name": "multiSend",
    "outputs": [],
    "payable": true,
    "stateMutability": "payable",
    "type": "function"
}
]`)

	abi, err := parseAbi(abiBytes)
	require.NoError(err)

	require.Len(abi.Methods, 1)
	method, ok := abi.Methods["multiSend"]
	require.True(ok)
	require.False(method.IsConstant())
	require.True(method.IsPayable())
	require.Equal("payable", method.StateMutability)
	require.Len(method.Inputs, 3)
	require.Equal("recipients", method.Inputs[0].Name)
	require.Equal("amounts", method.Inputs[1].Name)
	require.Equal("payload", method.Inputs[2].Name)
	require.Len(method.Outputs, 0)
}

func Test_parseInput(t *testing.T) {
	require := require.New(t)

	tests := []struct {
		rowInput string
		want     map[string]interface{}
	}{
		{
			`{"name": "Marry"}`,
			map[string]interface{}{
				"name": "Marry",
			},
		},
		{
			`{"age": 12}`,
			map[string]interface{}{
				"age": json.Number("12"),
			},
		},
		{
			`{"big": 9007199254740993}`,
			map[string]interface{}{
				"big": json.Number("9007199254740993"),
			},
		},
		{
			`{"names": ["marry", "alice"]}`,
			map[string]interface{}{
				"names": []interface{}{"marry", "alice"},
			},
		},
	}
	for i, tt := range tests {
		t.Run(strconv.FormatInt(int64(i), 10), func(t *testing.T) {
			got, err := parseInput(tt.rowInput)
			require.NoError(err)
			require.Equal(tt.want, got)
		})
	}
}

func Test_parseInputArgument(t *testing.T) {
	require := require.New(t)

	abiType, err := abi.NewType("string[]", "", nil)
	require.NoError(err)

	tests := []struct {
		t    *abi.Type
		arg  interface{}
		want interface{}
	}{
		{
			&abiType,
			[]interface{}{"hello world", "happy holidays"},
			[]string{"hello world", "happy holidays"},
		},
	}
	for i, tt := range tests {
		t.Run(strconv.FormatInt(int64(i), 10), func(t *testing.T) {
			got, err := parseInputArgument(tt.t, tt.arg)
			require.NoError(err)
			require.Equal(tt.want, got)
		})
	}
}

func Test_parseInputArgument_Hardening(t *testing.T) {
	maxUint256 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	overUint256 := new(big.Int).Lsh(big.NewInt(1), 256)
	minInt256 := new(big.Int).Neg(new(big.Int).Lsh(big.NewInt(1), 255))
	maxInt256 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(1))
	overInt256 := new(big.Int).Lsh(big.NewInt(1), 255)
	underInt256 := new(big.Int).Sub(minInt256, big.NewInt(1))

	tests := []struct {
		name    string
		abiType string
		arg     interface{}
		want    interface{}
		wantErr bool
	}{
		{"nil arg rejected", "uint256", nil, nil, true},
		{"nil bool rejected", "bool", nil, nil, true},
		{"array exact length", "uint8[2]", []interface{}{json.Number("1"), json.Number("2")}, [2]uint8{1, 2}, false},
		{"array too short", "uint8[2]", []interface{}{json.Number("1")}, nil, true},
		{"array too long", "uint8[2]", []interface{}{json.Number("1"), json.Number("2"), json.Number("3")}, nil, true},
		{"uint8 max", "uint8", json.Number("255"), uint8(255), false},
		{"uint8 overflow", "uint8", json.Number("256"), nil, true},
		{"uint8 negative", "uint8", json.Number("-1"), nil, true},
		{"int8 min", "int8", json.Number("-128"), int8(-128), false},
		{"int8 max", "int8", json.Number("127"), int8(127), false},
		{"int8 overflow", "int8", json.Number("128"), nil, true},
		{"int8 underflow", "int8", json.Number("-129"), nil, true},
		{"uint64 >2^53 precision", "uint64", json.Number("9007199254740993"), uint64(9007199254740993), false},
		{"uint24 max", "uint24", json.Number("16777215"), big.NewInt(16777215), false},
		{"uint24 overflow", "uint24", json.Number("16777216"), nil, true},
		{"uint256 max", "uint256", json.Number(maxUint256.String()), maxUint256, false},
		{"uint256 overflow", "uint256", json.Number(overUint256.String()), nil, true},
		{"uint256 negative", "uint256", "-1", nil, true},
		{"int256 min", "int256", json.Number(minInt256.String()), minInt256, false},
		{"int256 max", "int256", json.Number(maxInt256.String()), maxInt256, false},
		{"int256 overflow", "int256", json.Number(overInt256.String()), nil, true},
		{"int256 underflow", "int256", json.Number(underInt256.String()), nil, true},
		{"fractional json.Number rejected", "uint256", json.Number("1.5"), nil, true},
		{"float64 rejected", "uint256", float64(42), nil, true},
		{"json.Number rejected for string", "string", json.Number("123"), nil, true},
		{"json.Number rejected for string slice", "string[]", []interface{}{json.Number("123")}, nil, true},
		{"json.Number rejected for bytes", "bytes", json.Number("123"), nil, true},
		{"json.Number rejected for bytes32", "bytes32", json.Number("123"), nil, true},
		{"json.Number rejected for function", "function", json.Number("123"), nil, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			abiT, err := abi.NewType(tc.abiType, "", nil)
			require.NoError(t, err)
			got, err := parseInputArgument(&abiT, tc.arg)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrInvalidArg)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("decoded JSON numbers do not panic for string or bytes ABI types", func(t *testing.T) {
		for _, tc := range []struct {
			abiType string
			rawJSON string
		}{
			{"string", `{"arg": 123}`},
			{"string[]", `{"arg": [123]}`},
			{"bytes", `{"arg": 123}`},
			{"bytes32", `{"arg": 123}`},
		} {
			t.Run(tc.abiType, func(t *testing.T) {
				parsed, err := parseInput(tc.rawJSON)
				require.NoError(t, err)
				abiT, err := abi.NewType(tc.abiType, "", nil)
				require.NoError(t, err)
				require.NotPanics(t, func() {
					_, err = parseInputArgument(&abiT, parsed["arg"])
				})
				require.ErrorIs(t, err, ErrInvalidArg)
			})
		}
	})
}
