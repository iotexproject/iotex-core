package ins

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/sha3"

	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/action"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

// Multi-language support
var (
	_registerUsages = map[config.Language]string{
		config.English: "register NAME",
		config.Chinese: "register 名称",
	}
	_registerShorts = map[config.Language]string{
		config.English: "Register INS name",
		config.Chinese: "注册 INS 域名",
	}
	_registerControllerUsages = map[config.Language]string{
		config.English: "controller contract address",
		config.Chinese: "控制器合约地址",
	}
	_registerResolverUsages = map[config.Language]string{
		config.English: "resolver contract address",
		config.Chinese: "解析器合约地址",
	}
	_registerOwnerUsages = map[config.Language]string{
		config.English: "name owner address",
		config.Chinese: "域名 Owner 地址",
	}
)

var (
	duration   = big.NewInt(365 * 24 * 60 * 60)
	controller string
	resolver   string
	owner      string

	setAddrABI = `[
		{
      "inputs": [
        {
          "internalType": "bytes32",
          "name": "node",
          "type": "bytes32"
        },
        {
          "internalType": "address",
          "name": "a",
          "type": "address"
        }
      ],
      "name": "setAddr",
      "outputs": [],
      "stateMutability": "nonpayable",
      "type": "function"
    }
	]`
	controllerABI = `[
		{
      "inputs": [
        {
          "internalType": "bytes32",
          "name": "commitment",
          "type": "bytes32"
        }
      ],
      "name": "commit",
      "outputs": [],
      "stateMutability": "nonpayable",
      "type": "function"
    },
		{
      "inputs": [
        {
          "internalType": "string",
          "name": "name",
          "type": "string"
        },
        {
          "internalType": "uint256",
          "name": "duration",
          "type": "uint256"
        }
      ],
      "name": "rentPrice",
      "outputs": [
        {
          "components": [
            {
              "internalType": "uint256",
              "name": "base",
              "type": "uint256"
            },
            {
              "internalType": "uint256",
              "name": "premium",
              "type": "uint256"
            }
          ],
          "internalType": "struct IPriceOracle.Price",
          "name": "price",
          "type": "tuple"
        }
      ],
      "stateMutability": "view",
      "type": "function"
    },
		{
      "inputs": [
        {
          "internalType": "string",
          "name": "name",
          "type": "string"
        },
        {
          "internalType": "address",
          "name": "owner",
          "type": "address"
        },
        {
          "internalType": "uint256",
          "name": "duration",
          "type": "uint256"
        },
        {
          "internalType": "bytes32",
          "name": "secret",
          "type": "bytes32"
        },
        {
          "internalType": "address",
          "name": "resolver",
          "type": "address"
        },
        {
          "internalType": "bytes[]",
          "name": "data",
          "type": "bytes[]"
        },
        {
          "internalType": "bool",
          "name": "reverseRecord",
          "type": "bool"
        },
        {
          "internalType": "uint16",
          "name": "ownerControlledFuses",
          "type": "uint16"
        }
      ],
      "name": "register",
      "outputs": [],
      "stateMutability": "payable",
      "type": "function"
    }
	]`
)

// _insRegisterCmd represents the action hash command
var _insRegisterCmd = &cobra.Command{
	Use:   config.TranslateInLang(_registerUsages, config.UILanguage),
	Short: config.TranslateInLang(_registerShorts, config.UILanguage),
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		err := register(args)
		return output.PrintError(err)
	},
}

func init() {
	_insRegisterCmd.Flags().StringVarP(
		&controller, "controller", "c",
		"0x8aA6acF9BFeEE0243578305706766065180E68d4",
		config.TranslateInLang(_registerControllerUsages, config.UILanguage),
	)
	_insRegisterCmd.Flags().StringVarP(
		&resolver, "resolver", "r",
		"0x41B9132D4661E016A09a61B314a1DFc0038CE3e8",
		config.TranslateInLang(_registerResolverUsages, config.UILanguage),
	)
	_insRegisterCmd.Flags().StringVarP(
		&owner, "owner", "w",
		"",
		config.TranslateInLang(_registerOwnerUsages, config.UILanguage),
	)
}

func generateRegisterSecret() ([32]byte, error) {
	var s [32]byte
	if _, err := rand.Read(s[:]); err != nil {
		return [32]byte{}, err
	}
	return s, nil
}

func parseINSAddress(raw string) (common.Address, address.Address, error) {
	ethAddr, err := util.ParseEVMAddress(raw)
	if err != nil {
		return common.Address{}, nil, err
	}
	ioAddr, err := address.FromBytes(ethAddr.Bytes())
	if err != nil {
		return common.Address{}, nil, output.NewError(output.AddressError, fmt.Sprintf("invalid address %q", raw), err)
	}
	return ethAddr, ioAddr, nil
}

func unpackRentPrice(controllerAbi abi.ABI, priceHex string) (*big.Int, error) {
	clean := strings.TrimSpace(priceHex)
	clean = strings.TrimPrefix(strings.TrimPrefix(clean, "0x"), "0X")
	raw, err := hex.DecodeString(clean)
	if err != nil {
		return nil, output.NewError(output.ConvertError, "failed to decode rentPrice hex", err)
	}
	if len(raw) < 64 {
		return nil, output.NewError(output.ConvertError,
			fmt.Sprintf("invalid rentPrice response length: got %d bytes, want at least 64", len(raw)), nil)
	}
	vals, err := controllerAbi.Unpack("rentPrice", raw)
	if err != nil {
		return nil, output.NewError(output.SerializationError, "failed to unpack rentPrice", err)
	}
	if len(vals) == 0 {
		return nil, output.NewError(output.SerializationError, "empty rentPrice response", nil)
	}
	type rentPriceResult struct {
		Base    *big.Int
		Premium *big.Int
	}
	priceTuple, ok := abi.ConvertType(vals[0], new(rentPriceResult)).(*rentPriceResult)
	if !ok || priceTuple == nil || priceTuple.Base == nil || priceTuple.Premium == nil {
		return nil, output.NewError(output.SerializationError, "incomplete rentPrice response", nil)
	}
	return new(big.Int).Add(priceTuple.Base, priceTuple.Premium), nil
}

func makeCommitment(
	name string,
	ownerAddr common.Address,
	resolverAddr common.Address,
	duration *big.Int,
	secret [32]byte,
	data [][]byte,
	reverseRecord bool,
	ownerControlledFuses uint16,
) ([32]byte, error) {
	sha := sha3.NewLegacyKeccak256()
	sha.Write([]byte(name))
	lable := [32]byte{}
	copy(lable[:], sha.Sum(nil))

	Bytes32, _ := abi.NewType("bytes32", "", nil)
	Address, _ := abi.NewType("address", "", nil)
	Uint256, _ := abi.NewType("uint256", "", nil)
	BytesArray, _ := abi.NewType("bytes[]", "", nil)
	Bool, _ := abi.NewType("bool", "", nil)
	Uint16, _ := abi.NewType("uint16", "", nil)
	args := abi.Arguments{
		{Type: Bytes32, Name: "name"},
		{Type: Address, Name: "owner"},
		{Type: Uint256, Name: "duration"},
		{Type: Bytes32, Name: "secret"},
		{Type: Address, Name: "resolver"},
		{Type: BytesArray, Name: "data"},
		{Type: Bool, Name: "reverseRecord"},
		{Type: Uint16, Name: "ownerControlledFuses"},
	}

	packed, err := args.Pack(lable, ownerAddr, duration, secret, resolverAddr, data, reverseRecord, ownerControlledFuses)
	if err != nil {
		return [32]byte{}, err
	}

	hash := sha3.NewLegacyKeccak256()
	hash.Write(packed)
	result := [32]byte{}
	copy(result[:], hash.Sum(nil))

	return result, nil
}

func commit(name string, ownerAddr, resolverAddr common.Address, secret [32]byte, data []byte, ioController address.Address, controllerAbi abi.ABI) error {
	commitment, err := makeCommitment(
		name,
		ownerAddr,
		resolverAddr,
		duration,
		secret,
		[][]byte{data},
		true,
		0,
	)
	if err != nil {
		return err
	}
	fmt.Printf("commit commitment for %s: %s ...\n", name, hex.EncodeToString(commitment[:]))

	commitData, err := controllerAbi.Pack("commit", commitment)
	if err != nil {
		return output.NewError(output.ConvertError, "failed to pack commit arguments", err)
	}
	err = action.Execute(ioController.String(), big.NewInt(0), commitData)
	if err != nil {
		return output.NewError(output.UpdateError, "failed to commit commitment", err)
	}
	return nil
}

func register(args []string) error {
	name := args[0]

	ownerInput := owner
	if ownerInput == "" {
		signer, err := action.Signer()
		if err != nil {
			return output.NewError(output.AddressError, "failed to get signer address", err)
		}
		ownerInput = signer
	}
	ownerAddr, _, err := parseINSAddress(ownerInput)
	if err != nil {
		return output.NewError(output.AddressError, "invalid owner address", err)
	}
	resolverAddr, _, err := parseINSAddress(resolver)
	if err != nil {
		return output.NewError(output.AddressError, "invalid resolver address", err)
	}
	_, ioController, err := parseINSAddress(controller)
	if err != nil {
		return output.NewError(output.AddressError, "invalid controller address", err)
	}

	secret, err := generateRegisterSecret()
	if err != nil {
		return output.NewError(output.CryptoError, "failed to generate registration secret", err)
	}

	hash, err := nameHash(name)
	if err != nil {
		return output.NewError(output.SerializationError, "failed to compute namehash", err)
	}

	setAddrAbi, err := abi.JSON(strings.NewReader(setAddrABI))
	if err != nil {
		return output.NewError(output.SerializationError, "failed to unmarshal abi", err)
	}
	setAddrData, err := setAddrAbi.Pack("setAddr", hash, ownerAddr)
	if err != nil {
		return output.NewError(output.ConvertError, "failed to pack setAddr arguments", err)
	}

	controllerAbi, err := abi.JSON(strings.NewReader(controllerABI))
	if err != nil {
		return output.NewError(output.SerializationError, "failed to unmarshal abi", err)
	}

	if err = commit(name, ownerAddr, resolverAddr, secret, setAddrData, ioController, controllerAbi); err != nil {
		return err
	}

	fmt.Printf("sleep for activation commitment ...\n")
	time.Sleep(60 * time.Second)

	priceData, err := controllerAbi.Pack("rentPrice", name, duration)
	if err != nil {
		return output.NewError(output.ConvertError, "failed to pack price arguments", err)
	}
	priceHex, err := action.Read(ioController, "0", priceData)
	if err != nil {
		return output.NewError(output.APIError, "failed to read contract", err)
	}
	price, err := unpackRentPrice(controllerAbi, priceHex)
	if err != nil {
		return err
	}

	registerData, err := controllerAbi.Pack(
		"register",
		name,
		ownerAddr,
		duration,
		secret,
		resolverAddr,
		[][]byte{setAddrData},
		true,
		uint16(0),
	)
	if err != nil {
		return output.NewError(output.ConvertError, "failed to pack register arguments", err)
	}

	return action.Execute(ioController.String(), price, registerData)
}
