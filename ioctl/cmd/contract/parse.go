// Copyright (c) 2020 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contract

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"reflect"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/pkg/util/addrutil"
)

// ErrInvalidArg indicates argument is invalid
var (
	ErrInvalidArg = errors.New("invalid argument")
)

func parseAbi(abiBytes []byte) (*abi.ABI, error) {
	parsedAbi, err := abi.JSON(strings.NewReader(string(abiBytes)))
	if err != nil {
		return nil, output.NewError(output.SerializationError, "failed to unmarshal abi", err)
	}
	return &parsedAbi, nil
}

func parseInput(rowInput string) (map[string]interface{}, error) {
	var input map[string]interface{}
	dec := json.NewDecoder(strings.NewReader(rowInput))
	dec.UseNumber()
	if err := dec.Decode(&input); err != nil {
		return nil, output.NewError(output.SerializationError, "failed to unmarshal arguments", err)
	}
	var trailing interface{}
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, output.NewError(output.SerializationError, "failed to unmarshal arguments: trailing data", err)
	}
	return input, nil
}

// ParseOutput parse contract output data
func ParseOutput(targetAbi *abi.ABI, targetMethod string, result string) (string, error) {
	resultBytes, err := hex.DecodeString(result)
	if err != nil {
		return "", output.NewError(output.ConvertError, "failed to decode result", err)
	}

	var (
		outputArgs = targetAbi.Methods[targetMethod].Outputs
		tupleStr   = make([]string, 0, len(outputArgs))
	)

	v, err := targetAbi.Unpack(targetMethod, resultBytes)
	if err != nil {
		return "", output.NewError(output.SerializationError, "failed to parse output", err)
	}

	if len(outputArgs) == 1 {
		elemStr, _ := parseOutputArgument(v[0], &outputArgs[0].Type)
		return elemStr, nil
	}

	for i, field := range v {
		elemStr, _ := parseOutputArgument(field, &outputArgs[i].Type)
		tupleStr = append(tupleStr, outputArgs[i].Name+":"+elemStr)
	}
	return "{" + strings.Join(tupleStr, " ") + "}", nil
}

// parseIntegerArg parses a string or json.Number as a base-10 integer,
// enforcing exact bit-width and signedness bounds before converting to the
// concrete Go type expected by go-ethereum's ABI packer.
func parseIntegerArg(arg interface{}, bitSize int, signed bool) (interface{}, error) {
	var raw string
	switch v := arg.(type) {
	case string:
		raw = v
	case json.Number:
		raw = v.String()
	default:
		return nil, ErrInvalidArg
	}
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, ErrInvalidArg
	}
	bi, ok := new(big.Int).SetString(raw, 10)
	if !ok {
		return nil, ErrInvalidArg
	}
	if bitSize <= 0 || bitSize > 256 || bitSize%8 != 0 {
		return nil, ErrInvalidArg
	}

	if !signed {
		if bi.Sign() < 0 || bi.BitLen() > bitSize {
			return nil, ErrInvalidArg
		}
		switch bitSize {
		case 8:
			return uint8(bi.Uint64()), nil
		case 16:
			return uint16(bi.Uint64()), nil
		case 32:
			return uint32(bi.Uint64()), nil
		case 64:
			return bi.Uint64(), nil
		default:
			return bi, nil
		}
	}

	limit := new(big.Int).Lsh(big.NewInt(1), uint(bitSize-1))
	minVal := new(big.Int).Neg(limit)
	maxVal := new(big.Int).Sub(limit, big.NewInt(1))
	if bi.Cmp(minVal) < 0 || bi.Cmp(maxVal) > 0 {
		return nil, ErrInvalidArg
	}
	switch bitSize {
	case 8:
		return int8(bi.Int64()), nil
	case 16:
		return int16(bi.Int64()), nil
	case 32:
		return int32(bi.Int64()), nil
	case 64:
		return bi.Int64(), nil
	default:
		return bi, nil
	}
}

// parseInputArgument parses input's argument as golang variable
func parseInputArgument(t *abi.Type, arg interface{}) (interface{}, error) {
	if arg == nil {
		return nil, ErrInvalidArg
	}
	switch t.T {
	default:
		return nil, ErrInvalidArg

	case abi.BoolTy:
		if reflect.TypeOf(arg).Kind() != reflect.Bool {
			return nil, ErrInvalidArg
		}

	case abi.StringTy:
		if reflect.TypeOf(arg).Kind() != reflect.String {
			return nil, ErrInvalidArg
		}

	case abi.SliceTy:
		if reflect.TypeOf(arg).Kind() != reflect.Slice {
			return nil, ErrInvalidArg
		}

		slice := reflect.MakeSlice(t.GetType(), 0, t.Size)

		s := reflect.ValueOf(arg)
		for i := 0; i < s.Len(); i++ {
			ele, err := parseInputArgument(t.Elem, s.Index(i).Interface())
			if err != nil {
				return nil, err
			}
			slice = reflect.Append(slice, reflect.ValueOf(ele))
		}

		arg = slice.Interface()

	case abi.ArrayTy:
		if reflect.TypeOf(arg).Kind() != reflect.Slice {
			return nil, ErrInvalidArg
		}

		s := reflect.ValueOf(arg)
		if s.Len() != t.Size {
			return nil, ErrInvalidArg
		}

		arrayType := reflect.ArrayOf(t.Size, t.Elem.GetType())
		array := reflect.New(arrayType).Elem()

		for i := 0; i < s.Len(); i++ {
			ele, err := parseInputArgument(t.Elem, s.Index(i).Interface())
			if err != nil {
				return nil, err
			}
			array.Index(i).Set(reflect.ValueOf(ele))
		}

		arg = array.Interface()

	// support both of Ether address & IoTeX address input
	case abi.AddressTy:
		var err error
		addrString, ok := arg.(string)
		if !ok {
			return nil, ErrInvalidArg
		}

		if common.IsHexAddress(addrString) {
			arg = common.HexToAddress(addrString)
		} else {
			arg, err = addrutil.IoAddrToEvmAddr(addrString)
			if err != nil {
				return nil, err
			}
		}

	// support both number & string input
	case abi.IntTy:
		return parseIntegerArg(arg, t.Size, true)

	// support both number & string input
	case abi.UintTy:
		return parseIntegerArg(arg, t.Size, false)

	case abi.BytesTy:
		if reflect.TypeOf(arg).Kind() != reflect.String {
			return nil, ErrInvalidArg
		}

		bytecode, err := decodeBytecode(arg.(string))
		if err != nil {
			return nil, err
		}

		bytes := reflect.MakeSlice(t.GetType(), 0, len(bytecode))

		for _, oneByte := range bytecode {
			bytes = reflect.Append(bytes, reflect.ValueOf(oneByte))
		}

		arg = bytes.Interface()

	case abi.FixedBytesTy, abi.FunctionTy:
		if reflect.TypeOf(arg).Kind() != reflect.String {
			return nil, ErrInvalidArg
		}

		bytecode, err := decodeBytecode(arg.(string))
		if err != nil {
			return nil, err
		}

		if t.Size != len(bytecode) {
			return nil, ErrInvalidArg
		}

		bytesType := reflect.ArrayOf(t.Size, reflect.TypeFor[uint8]())
		bytes := reflect.New(bytesType).Elem()

		for i, oneByte := range bytecode {
			bytes.Index(i).Set(reflect.ValueOf(oneByte))
		}

		arg = bytes.Interface()

	}
	return arg, nil
}

// parseOutputArgument parses output's argument as human-readable string
func parseOutputArgument(v interface{}, t *abi.Type) (string, bool) {
	str := fmt.Sprint(v)
	ok := false

	switch t.T {
	case abi.StringTy, abi.BoolTy:
		// case abi.StringTy & abi.BoolTy can be handled by fmt.Sprint()
		ok = true

	case abi.TupleTy:
		if reflect.TypeOf(v).Kind() == reflect.Struct {
			ok = true

			tupleStr := make([]string, 0, len(t.TupleElems))
			for i, elem := range t.TupleElems {
				elemStr, elemOk := parseOutputArgument(reflect.ValueOf(v).Field(i).Interface(), elem)
				tupleStr = append(tupleStr, t.TupleRawNames[i]+":"+elemStr)
				ok = ok && elemOk
			}

			str = "{" + strings.Join(tupleStr, " ") + "}"
		}

	case abi.SliceTy, abi.ArrayTy:
		if reflect.TypeOf(v).Kind() == reflect.Slice || reflect.TypeOf(v).Kind() == reflect.Array {
			ok = true

			value := reflect.ValueOf(v)
			sliceStr := make([]string, 0, value.Len())
			for i := 0; i < value.Len(); i++ {
				elemStr, elemOk := parseOutputArgument(value.Index(i).Interface(), t.Elem)
				sliceStr = append(sliceStr, elemStr)
				ok = ok && elemOk
			}

			str = "[" + strings.Join(sliceStr, " ") + "]"
		}

	case abi.IntTy, abi.UintTy:
		if reflect.TypeOf(v) == reflect.TypeOf(big.NewInt(0)) {
			var bigInt *big.Int
			bigInt, ok = v.(*big.Int)
			if ok {
				str = bigInt.String()
			}
		} else if 2 <= reflect.TypeOf(v).Kind() && reflect.TypeOf(v).Kind() <= 11 {
			// other integer types (int8,uint16,...) can be handled by fmt.Sprint(v)
			ok = true
		}

	case abi.AddressTy:
		if reflect.TypeOf(v) == reflect.TypeFor[common.Address]() {
			var ethAddr common.Address
			ethAddr, ok = v.(common.Address)
			if ok {
				ioAddress, err := address.FromBytes(ethAddr.Bytes())
				if err == nil {
					str = ioAddress.String()
				}
			}
		}

	case abi.BytesTy:
		if reflect.TypeOf(v) == reflect.TypeFor[[]byte]() {
			var bytes []byte
			bytes, ok = v.([]byte)
			if ok {
				str = "0x" + hex.EncodeToString(bytes)
			}
		}

	case abi.FixedBytesTy, abi.FunctionTy:
		if reflect.TypeOf(v).Kind() == reflect.Array && reflect.TypeOf(v).Elem() == reflect.TypeFor[byte]() {
			bytesValue := reflect.ValueOf(v)
			byteSlice := reflect.MakeSlice(reflect.TypeFor[[]byte](), bytesValue.Len(), bytesValue.Len())
			reflect.Copy(byteSlice, bytesValue)

			str = "0x" + hex.EncodeToString(byteSlice.Bytes())
			ok = true
		}
	}

	return str, ok
}
