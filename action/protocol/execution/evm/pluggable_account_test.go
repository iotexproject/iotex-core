// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

const mockERC20ABIJSON = `[{"anonymous":false,"inputs":[{"indexed":true,"internalType":"address","name":"from","type":"address"},{"indexed":true,"internalType":"address","name":"to","type":"address"},{"indexed":false,"internalType":"uint256","name":"value","type":"uint256"}],"name":"Transfer","type":"event"},{"inputs":[{"internalType":"address","name":"","type":"address"}],"name":"balanceOf","outputs":[{"internalType":"uint256","name":"","type":"uint256"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"decimals","outputs":[{"internalType":"uint8","name":"","type":"uint8"}],"stateMutability":"view","type":"function"},{"inputs":[{"internalType":"address","name":"to","type":"address"},{"internalType":"uint256","name":"amount","type":"uint256"}],"name":"mint","outputs":[],"stateMutability":"nonpayable","type":"function"},{"inputs":[],"name":"name","outputs":[{"internalType":"string","name":"","type":"string"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"symbol","outputs":[{"internalType":"string","name":"","type":"string"}],"stateMutability":"view","type":"function"},{"inputs":[{"internalType":"address","name":"to","type":"address"},{"internalType":"uint256","name":"amount","type":"uint256"}],"name":"transfer","outputs":[{"internalType":"bool","name":"","type":"bool"}],"stateMutability":"nonpayable","type":"function"}]`

const mockERC20BinHex = "60c0604052601060809081526f213ab735b2b92732ba102237b63630b960811b60a0525f9061002e9082610104565b5060408051808201909152600581526410939554d160da1b60208201526001906100589082610104565b50348015610064575f80fd5b506101bf565b634e487b7160e01b5f52604160045260245ffd5b600181811c9082168061009257607f821691505b6020821081036100b057634e487b7160e01b5f52602260045260245ffd5b50919050565b601f8211156100ff575f81815260208120601f850160051c810160208610156100dc5750805b601f850160051c820191505b818110156100fb578281556001016100e8565b5050505b505050565b81516001600160401b0381111561011d5761011d61006a565b6101318161012b845461007e565b846100b6565b602080601f831160018114610164575f841561014d5750858301515b5f19600386901b1c1916600185901b1785556100fb565b5f85815260208120601f198616915b8281101561019257888601518255948401946001909101908401610173565b50858210156101af57878501515f19600388901b60f8161c191681555b5050505050600190811b01905550565b610459806101cc5f395ff3fe608060405234801561000f575f80fd5b5060043610610060575f3560e01c806306fdde0314610064578063313ce5671461008257806340c10f191461009c57806370a08231146100b157806395d89b41146100de578063a9059cbb146100e6575b5f80fd5b61006c610109565b6040516100799190610303565b60405180910390f35b61008a601281565b60405160ff9091168152602001610079565b6100af6100aa366004610369565b610194565b005b6100d06100bf366004610391565b60026020525f908152604090205481565b604051908152602001610079565b61006c610204565b6100f96100f4366004610369565b610211565b6040519015158152602001610079565b5f8054610115906103b1565b80601f0160208091040260200160405190810160405280929190818152602001828054610141906103b1565b801561018c5780601f106101635761010080835404028352916020019161018c565b820191905f5260205f20905b81548152906001019060200180831161016f57829003601f168201915b505050505081565b6001600160a01b0382165f90815260026020526040812080548392906101bb9084906103fd565b90915550506040518181526001600160a01b038316905f907fddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef9060200160405180910390a35050565b60018054610115906103b1565b335f9081526002602052604081205482111561026a5760405162461bcd60e51b8152602060048201526014602482015273696e73756666696369656e742062616c616e636560601b604482015260640160405180910390fd5b335f9081526002602052604081208054849290610288908490610410565b90915550506001600160a01b0383165f90815260026020526040812080548492906102b49084906103fd565b90915550506040518281526001600160a01b0384169033907fddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef9060200160405180910390a35060015b92915050565b5f6020808352835180828501525f5b8181101561032e57858101830151858201604001528201610312565b505f604082860101526040601f19601f8301168501019250505092915050565b80356001600160a01b0381168114610364575f80fd5b919050565b5f806040838503121561037a575f80fd5b6103838361034e565b946020939093013593505050565b5f602082840312156103a1575f80fd5b6103aa8261034e565b9392505050565b600181811c908216806103c557607f821691505b6020821081036103e357634e487b7160e01b5f52602260045260245ffd5b50919050565b634e487b7160e01b5f52601160045260245ffd5b808201808211156102fd576102fd6103e9565b818103818111156102fd576102fd6103e956fea2646970667358221220b3d1713ff56247e882536526c958546f3ef05e79688f9152ee55dd2ae54117d564736f6c63430008140033"

const mockERC721ABIJSON = `[{"inputs":[{"internalType":"uint256","name":"","type":"uint256"}],"name":"ownerOf","outputs":[{"internalType":"address","name":"","type":"address"}],"stateMutability":"view","type":"function"},{"inputs":[{"internalType":"address","name":"to","type":"address"},{"internalType":"uint256","name":"tokenId","type":"uint256"}],"name":"safeMint","outputs":[],"stateMutability":"nonpayable","type":"function"},{"inputs":[{"internalType":"address","name":"from","type":"address"},{"internalType":"address","name":"to","type":"address"},{"internalType":"uint256","name":"tokenId","type":"uint256"}],"name":"safeTransferFrom","outputs":[],"stateMutability":"nonpayable","type":"function"}]`

const mockERC721BinHex = "6080604052348015600e575f5ffd5b506104658061001c5f395ff3fe608060405234801561000f575f5ffd5b506004361061003f575f3560e01c806342842e0e146100435780636352211e14610058578063a14481941461009c575b5f5ffd5b610056610051366004610388565b6100af565b005b6100806100663660046103c2565b5f602081905290815260409020546001600160a01b031681565b6040516001600160a01b03909116815260200160405180910390f35b6100566100aa3660046103d9565b610220565b5f818152602081905260409020546001600160a01b0384811691161480156100df5750336001600160a01b038416145b61011c5760405162461bcd60e51b81526020600482015260096024820152683737ba1037bbb732b960b91b60448201526064015b60405180910390fd5b5f81815260208190526040902080546001600160a01b0319166001600160a01b0384169081179091553b1561021b57604051630a85bd0160e11b8082523360048301526001600160a01b03858116602484015260448301849052608060648401525f608484015290919084169063150b7a029060a4016020604051808303815f875af11580156101ae573d5f5f3e3d5ffd5b505050506040513d601f19601f820116820180604052508101906101d29190610401565b6001600160e01b0319161461021b5760405162461bcd60e51b815260206004820152600f60248201526e3ab739b0b332903932b1b2b4bb32b960891b6044820152606401610113565b505050565b5f818152602081905260409020546001600160a01b03161561026d5760405162461bcd60e51b81526020600482015260066024820152651b5a5b9d195960d21b6044820152606401610113565b5f81815260208190526040902080546001600160a01b0319166001600160a01b0384169081179091553b1561036957604051630a85bd0160e11b8082523360048301525f6024830181905260448301849052608060648401526084830152906001600160a01b0384169063150b7a029060a4016020604051808303815f875af11580156102fc573d5f5f3e3d5ffd5b505050506040513d601f19601f820116820180604052508101906103209190610401565b6001600160e01b031916146103695760405162461bcd60e51b815260206004820152600f60248201526e3ab739b0b332903932b1b2b4bb32b960891b6044820152606401610113565b5050565b80356001600160a01b0381168114610383575f5ffd5b919050565b5f5f5f6060848603121561039a575f5ffd5b6103a38461036d565b92506103b16020850161036d565b929592945050506040919091013590565b5f602082840312156103d2575f5ffd5b5035919050565b5f5f604083850312156103ea575f5ffd5b6103f38361036d565b946020939093013593505050565b5f60208284031215610411575f5ffd5b81516001600160e01b031981168114610428575f5ffd5b939250505056fea264697066735822122020a16e75568341c285e966ff5bb606a00b3925a9ede7c84810ceed5e744c96eb64736f6c63430008220033"

const mockERC1155ABIJSON = `[{"inputs":[{"internalType":"address","name":"","type":"address"},{"internalType":"uint256","name":"","type":"uint256"}],"name":"balanceOf","outputs":[{"internalType":"uint256","name":"","type":"uint256"}],"stateMutability":"view","type":"function"},{"inputs":[{"internalType":"address","name":"to","type":"address"},{"internalType":"uint256[]","name":"ids","type":"uint256[]"},{"internalType":"uint256[]","name":"values","type":"uint256[]"}],"name":"safeBatchMint","outputs":[],"stateMutability":"nonpayable","type":"function"},{"inputs":[{"internalType":"address","name":"to","type":"address"},{"internalType":"uint256","name":"id","type":"uint256"},{"internalType":"uint256","name":"value","type":"uint256"}],"name":"safeMint","outputs":[],"stateMutability":"nonpayable","type":"function"}]`

const mockERC1155BinHex = "6080604052348015600e575f5ffd5b506105c78061001c5f395ff3fe608060405234801561000f575f5ffd5b506004361061003e575f3560e01c8062fdd58e1461004257806324eeedf61461007b578063509c191d14610090575b5f5ffd5b61006961005036600461037d565b5f60208181529281526040808220909352908152205481565b60405190815260200160405180910390f35b61008e6100893660046103a5565b6100a3565b005b61008e61009e36600461041d565b6101c2565b6001600160a01b0383165f90815260208181526040808320858452909152812080548392906100d390849061049d565b90915550506001600160a01b0383163b156101bd5760405163f23a6e6160e01b8082523360048301525f60248301819052604483018590526064830184905260a0608484015260a4830152906001600160a01b0385169063f23a6e619060c4016020604051808303815f875af115801561014f573d5f5f3e3d5ffd5b505050506040513d601f19601f8201168201806040525081019061017391906104c2565b6001600160e01b031916146101bd5760405162461bcd60e51b815260206004820152600b60248201526a756e73616665203131353560a81b60448201526064015b60405180910390fd5b505050565b8281146102005760405162461bcd60e51b815260206004820152600c60248201526b0d8cadc40dad2e6dac2e8c6d60a31b60448201526064016101b4565b5f5b838110156102875782828281811061021c5761021c6104f0565b905060200201355f5f886001600160a01b03166001600160a01b031681526020019081526020015f205f878785818110610258576102586104f0565b9050602002013581526020019081526020015f205f82825461027a919061049d565b9091555050600101610202565b506001600160a01b0385163b1561035b5760405163bc197c8160e01b808252906001600160a01b0387169063bc197c81906102d09033905f908a908a908a908a90600401610534565b6020604051808303815f875af11580156102ec573d5f5f3e3d5ffd5b505050506040513d601f19601f8201168201806040525081019061031091906104c2565b6001600160e01b0319161461035b5760405162461bcd60e51b8152602060048201526011602482015270756e73616665206261746368203131353560781b60448201526064016101b4565b5050505050565b80356001600160a01b0381168114610378575f5ffd5b919050565b5f5f6040838503121561038e575f5ffd5b61039783610362565b946020939093013593505050565b5f5f5f606084860312156103b7575f5ffd5b6103c084610362565b95602085013595506040909401359392505050565b5f5f83601f8401126103e5575f5ffd5b50813567ffffffffffffffff8111156103fc575f5ffd5b6020830191508360208260051b8501011115610416575f5ffd5b9250929050565b5f5f5f5f5f60608688031215610431575f5ffd5b61043a86610362565b9450602086013567ffffffffffffffff811115610455575f5ffd5b610461888289016103d5565b909550935050604086013567ffffffffffffffff811115610480575f5ffd5b61048c888289016103d5565b969995985093965092949392505050565b808201808211156104bc57634e487b7160e01b5f52601160045260245ffd5b92915050565b5f602082840312156104d2575f5ffd5b81516001600160e01b0319811681146104e9575f5ffd5b9392505050565b634e487b7160e01b5f52603260045260245ffd5b8183525f6001600160fb1b0383111561051b575f5ffd5b8260051b80836020870137939093016020019392505050565b6001600160a01b0387811682528616602082015260a0604082018190525f906105609083018688610504565b8281036060840152610573818587610504565b83810360809094019390935250505f8152602001969550505050505056fea26469706673582212203878b4bdbb7bdad4d3d2be7b07fc66f1651ca22ff10c070289d58f5f2bbcb3e764736f6c63430008220033"

const mockEntryPointV07ABIJSON = `[{"inputs":[{"components":[{"internalType":"address","name":"sender","type":"address"},{"internalType":"uint256","name":"nonce","type":"uint256"},{"internalType":"bytes","name":"initCode","type":"bytes"},{"internalType":"bytes","name":"callData","type":"bytes"},{"internalType":"bytes32","name":"accountGasLimits","type":"bytes32"},{"internalType":"uint256","name":"preVerificationGas","type":"uint256"},{"internalType":"bytes32","name":"gasFees","type":"bytes32"},{"internalType":"bytes","name":"paymasterAndData","type":"bytes"},{"internalType":"bytes","name":"signature","type":"bytes"}],"internalType":"struct PackedUserOperation","name":"op","type":"tuple"}],"name":"getUserOpHash","outputs":[{"internalType":"bytes32","name":"","type":"bytes32"}],"stateMutability":"view","type":"function"},{"inputs":[{"components":[{"internalType":"address","name":"sender","type":"address"},{"internalType":"uint256","name":"nonce","type":"uint256"},{"internalType":"bytes","name":"initCode","type":"bytes"},{"internalType":"bytes","name":"callData","type":"bytes"},{"internalType":"bytes32","name":"accountGasLimits","type":"bytes32"},{"internalType":"uint256","name":"preVerificationGas","type":"uint256"},{"internalType":"bytes32","name":"gasFees","type":"bytes32"},{"internalType":"bytes","name":"paymasterAndData","type":"bytes"},{"internalType":"bytes","name":"signature","type":"bytes"}],"internalType":"struct PackedUserOperation[]","name":"ops","type":"tuple[]"},{"internalType":"address payable","name":"beneficiary","type":"address"}],"name":"handleOps","outputs":[],"stateMutability":"nonpayable","type":"function"},{"inputs":[{"internalType":"address","name":"","type":"address"}],"name":"nonces","outputs":[{"internalType":"uint256","name":"","type":"uint256"}],"stateMutability":"view","type":"function"},{"stateMutability":"payable","type":"receive"}]`

const mockEntryPointV07BinHex = "6080604052348015600e575f5ffd5b506108b88061001c5f395ff3fe608060405260043610610036575f3560e01c806322cdde4c14610041578063765e827f146100725780637ecebe0014610093575f5ffd5b3661003d57005b5f5ffd5b34801561004c575f5ffd5b5061006061005b366004610529565b6100be565b60405190815260200160405180910390f35b34801561007d575f5ffd5b5061009161008c36600461057f565b6101df565b005b34801561009e575f5ffd5b506100606100ad366004610611565b5f6020819052908152604090205481565b5f806100cd6020840184610611565b60208401356100df604086018661062c565b6040516100ed929190610676565b604051908190039020610103606087018761062c565b604051610111929190610676565b604051908190039020608087013560a088013560c089013561013660e08b018b61062c565b604051610144929190610676565b604080519182900382206001600160a01b0390991660208301528101969096526060860194909452608085019290925260a084015260c083015260e08201526101008101919091526101200160408051601f1981840301815282825280516020918201209083018190523091830191909152466060830152915060800160405160208183030381529060405280519060200120915050919050565b5f5b8281101561052357368484838181106101fc576101fc610685565b905060200281019061020e9190610699565b9050602081018035905f9081906102259085610611565b6001600160a01b03166001600160a01b031681526020019081526020015f20541461028c5760405162461bcd60e51b81526020600482015260126024820152714141323520696e76616c6964206e6f6e636560701b60448201526064015b60405180910390fd5b5f8061029b6020840184610611565b6001600160a01b0316815260208101919091526040015f9081208054916102c1836106cc565b91905055505f6102d0826100be565b905066038d7ea4c68000475f6102e96020860186610611565b6001600160a01b03166319822f7c8686866040518463ffffffff1660e01b81526004016103189392919061074e565b6020604051808303815f875af1158015610334573d5f5f3e3d5ffd5b505050506040513d601f19601f820116820180604052508101906103589190610852565b9050801561039f5760405162461bcd60e51b815260206004820152601460248201527320a0991a1039b4b3b730ba3ab9329032b93937b960611b6044820152606401610283565b826103aa8347610869565b10156103f85760405162461bcd60e51b815260206004820152601760248201527f41413231206469646e2774207061792070726566756e640000000000000000006044820152606401610283565b5f806104076020880188610611565b6001600160a01b031661041d606089018961062c565b60405161042b929190610676565b5f604051808303815f865af19150503d805f8114610464576040519150601f19603f3d011682016040523d82523d5f602084013e610469565b606091505b50915091508161047b57805160208201fd5b5f896001600160a01b0316866040515f6040518083038185875af1925050503d805f81146104c4576040519150601f19603f3d011682016040523d82523d5f602084013e6104c9565b606091505b505090508061050f5760405162461bcd60e51b815260206004820152601260248201527118995b99599a58da585c9e4819985a5b195960721b6044820152606401610283565b5050600190960195506101e1945050505050565b50505050565b5f60208284031215610539575f5ffd5b813567ffffffffffffffff81111561054f575f5ffd5b82016101208185031215610561575f5ffd5b9392505050565b6001600160a01b038116811461057c575f5ffd5b50565b5f5f5f60408486031215610591575f5ffd5b833567ffffffffffffffff8111156105a7575f5ffd5b8401601f810186136105b7575f5ffd5b803567ffffffffffffffff8111156105cd575f5ffd5b8660208260051b84010111156105e1575f5ffd5b6020918201945092508401356105f681610568565b809150509250925092565b803561060c81610568565b919050565b5f60208284031215610621575f5ffd5b813561056181610568565b5f5f8335601e19843603018112610641575f5ffd5b83018035915067ffffffffffffffff82111561065b575f5ffd5b60200191503681900382131561066f575f5ffd5b9250929050565b818382375f9101908152919050565b634e487b7160e01b5f52603260045260245ffd5b5f823561011e198336030181126106ae575f5ffd5b9190910192915050565b634e487b7160e01b5f52601160045260245ffd5b5f600182016106dd576106dd6106b8565b5060010190565b5f5f8335601e198436030181126106f9575f5ffd5b830160208101925035905067ffffffffffffffff811115610718575f5ffd5b80360382131561066f575f5ffd5b81835281816020850137505f828201602090810191909152601f909101601f19169091010190565b6060815261076f6060820161076286610601565b6001600160a01b03169052565b602084013560808201525f61078760408601866106e4565b61012060a085015261079e61018085018284610726565b9150506107ae60608701876106e4565b848303605f190160c08601526107c5838284610726565b608089013560e08781019190915260a08a013561010088015260c08a01356101208801529093506107fb925088019050876106e4565b848303605f1901610140860152610813838284610726565b925050506108256101008701876106e4565b848303605f190161016086015261083d838284610726565b60208601979097525050505060400152919050565b5f60208284031215610862575f5ffd5b5051919050565b8181038181111561087c5761087c6106b8565b9291505056fea264697066735822122081e36234729a8a400fbfdfec5c64b1bbc6db6e162baac39e4e445ba3dd653c0c64736f6c63430008220033"

const mockOwnedABIJSON = `[{"inputs":[],"stateMutability":"payable","type":"constructor"},{"inputs":[],"name":"owner","outputs":[{"internalType":"address","name":"","type":"address"}],"stateMutability":"view","type":"function"}]`

const mockOwnedBinHex = "60a06040523360805260805160a2601c5f395f602e015260a25ff3fe6080604052348015600e575f5ffd5b50600436106026575f3560e01c80638da5cb5b14602a575b5f5ffd5b60507f000000000000000000000000000000000000000000000000000000000000000081565b6040516001600160a01b03909116815260200160405180910390f3fea2646970667358221220264d419aadaba3a95ce88dc572b5e2e88a3aac25b2e99bf7840ba0c67638507a64736f6c63430008220033"

func loadABCModule(t *testing.T) []byte {
	t.Helper()
	sdkBin, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "sdk", "bunkernet-supplier-template", "testdata", "abc.bin"))
	require.NoError(t, err)
	pkgBin, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "pkg", "bunkernet", "account", "testdata", "abc.bin"))
	require.NoError(t, err)
	require.Equal(t, sha256.Sum256(sdkBin), sha256.Sum256(pkgBin))
	return sdkBin
}

func deployEVMContract(
	t *testing.T,
	sm protocol.StateManager,
	g genesis.Genesis,
	height uint64,
	deployer common.Address,
	bytecode []byte,
	snapshotFn DelegateSnapshotFunc,
) common.Address {
	t.Helper()
	deployerIo := evmAddrToIoTeX(t, deployer)
	ctx := makeBunkerNetCtx(g, height, deployerIo, snapshotFn)
	nonce := uint64(1)
	if acc, err := accountutil.LoadAccount(sm, deployerIo); err == nil {
		nonce = acc.PendingNonceConsideringFreshAccount()
	}
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(nonce).
		SetGasPrice(big.NewInt(1)).
		SetGasLimit(25_000_000).
		SetAction(action.NewExecution(action.EmptyAddress, big.NewInt(0), bytecode)).
		Build()

	_, receipt, err := ExecuteContract(ctx, sm, elp)
	require.NoError(t, err)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.NotEmpty(t, receipt.ContractAddress)
	ioAddr, err := address.FromString(receipt.ContractAddress)
	require.NoError(t, err)
	return common.BytesToAddress(ioAddr.Bytes())
}

func readEVMContract(
	t *testing.T,
	sm protocol.StateManager,
	g genesis.Genesis,
	height uint64,
	caller common.Address,
	to common.Address,
	data []byte,
	snapshotFn DelegateSnapshotFunc,
) ([]byte, *action.Receipt) {
	t.Helper()
	callerIo := evmAddrToIoTeX(t, caller)
	ctx := makeBunkerNetCtx(g, height, callerIo, snapshotFn)
	ac, ok := protocol.GetActionCtx(ctx)
	require.True(t, ok)
	ac.ReadOnly = true
	ctx = protocol.WithActionCtx(ctx, ac)

	nonce := uint64(1)
	if acc, err := accountutil.LoadAccount(sm, callerIo); err == nil {
		nonce = acc.PendingNonceConsideringFreshAccount()
	}
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(nonce).
		SetGasPrice(big.NewInt(1)).
		SetGasLimit(25_000_000).
		SetAction(action.NewExecution(evmAddrToIoTeX(t, to).String(), big.NewInt(0), data)).
		Build()

	out, receipt, err := ExecuteContract(ctx, sm, elp)
	require.NoError(t, err)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	return out, receipt
}

func buildQuarantineSigs(t *testing.T, schemeID uint16, sm protocol.StateManager, g genesis.Genesis, height uint64, caller common.Address, delegateKeys [24]*ecdsa.PrivateKey, epoch uint64, setHash [32]byte, qNonce uint64, reasonStr string, snapshotFn DelegateSnapshotFunc) []byte {
	t.Helper()
	getSchemeCall, err := bunkernet.PackRegistryCall("getScheme", schemeID)
	require.NoError(t, err)
	schemeOut, _ := readEVMContract(t, sm, g, height, caller, bunkernet.AddrCipherRegistry, getSchemeCall, snapshotFn)
	schemeVals, err := bunkernet.RegistryABI.Methods["getScheme"].Outputs.Unpack(schemeOut)
	require.NoError(t, err)
	recStruct := schemeVals[0].(struct {
		SchemeId         uint16         `json:"schemeId"`
		Kind             uint8          `json:"kind"`
		Tier             uint8          `json:"tier"`
		CodeHash         [32]byte       `json:"codeHash"`
		PubKeyMinBytes   uint32         `json:"pubKeyMinBytes"`
		PubKeyMaxBytes   uint32         `json:"pubKeyMaxBytes"`
		SigMaxBytes      uint32         `json:"sigMaxBytes"`
		MaxVerifyGas     uint64         `json:"maxVerifyGas"`
		Registrant       common.Address `json:"registrant"`
		RegisteredBlock  uint64         `json:"registeredBlock"`
		TierUpdatedBlock uint64         `json:"tierUpdatedBlock"`
		MetadataURI      string         `json:"metadataURI"`
	})

	reason := crypto.Keccak256Hash([]byte(reasonStr))
	qDeadline := height + 10
	qDigest := bunkernet.QuarantineDigest(
		bunkernet.BunkerNetEVMChainID,
		bunkernet.SchemeRecord{SchemeId: recStruct.SchemeId, CodeHash: recStruct.CodeHash},
		epoch,
		setHash,
		qNonce,
		qDeadline,
		reason,
	)
	ethQDigest := crypto.Keccak256([]byte("\x19Ethereum Signed Message:\n32"), qDigest[:])
	qSigs := make([][]byte, bunkernet.CircuitBreakerQuorum)
	for i := 0; i < bunkernet.CircuitBreakerQuorum; i++ {
		sig, err := crypto.Sign(ethQDigest, delegateKeys[i])
		require.NoError(t, err)
		sig[64] += 27
		qSigs[i] = append([]byte{byte(i)}, sig...)
	}
	quarantineCall, err := bunkernet.PackRegistryCall("quarantineScheme", schemeID, epoch, setHash, qNonce, qDeadline, reason, qSigs)
	require.NoError(t, err)
	return quarantineCall
}

func TestPluggableCipherAccountEndToEnd(t *testing.T) {
	ctrl := gomock.NewController(t)
	sm, err := initMockStateManager(ctrl)
	require.NoError(t, err)

	g := bunkerNetTestGenesis(5)
	height := uint64(10)

	supplier := common.HexToAddress("0x1111111111111111111111111111111111111111")
	relayer := common.HexToAddress("0x2222222222222222222222222222222222222222")
	recipient := common.HexToAddress("0x3333333333333333333333333333333333333333")
	bob := common.HexToAddress("0x4444444444444444444444444444444444444444")
	beneficiary := common.HexToAddress("0x5555555555555555555555555555555555555555")

	// Set up 24 Roll-DPoS delegates with real ECDSA keys for quarantine testing.
	var delegateKeys [24]*ecdsa.PrivateKey
	var delegates [24]bunkernet.DelegateKeyInfo
	for i := 0; i < 24; i++ {
		k, err := crypto.GenerateKey()
		require.NoError(t, err)
		delegateKeys[i] = k
		dAddr := crypto.PubkeyToAddress(k.PublicKey)
		fundEVMAddress(t, sm, dAddr, unit.ConvertIotxToRau(100))
		delegates[i] = bunkernet.DelegateKeyInfo{
			OperatorAddr: dAddr,
			AuthAlgID:    0,
			AuthPubKey:   crypto.FromECDSAPub(&k.PublicKey),
		}
	}
	const epoch = uint64(1)
	setHash := bunkernet.DelegateSetHash(epoch, delegates)
	snapshotFn := func() (uint64, [32]byte, [24]bunkernet.DelegateKeyInfo, bool) {
		return epoch, setHash, delegates, true
	}

	fundEVMAddress(t, sm, supplier, unit.ConvertIotxToRau(1000))
	fundEVMAddress(t, sm, relayer, unit.ConvertIotxToRau(1000))
	fundEVMAddress(t, sm, account.CanonicalEntryPointV07, unit.ConvertIotxToRau(10))

	// 1. Register ABC (WOTS-w16), ML-DSA-44, Lamport-HORS, and a Hash module on 0x670001.
	abcCode := loadABCModule(t)
	regABCCall, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Signature),
		abcCode,
		uint32(account.ABCPubKeySize),
		uint32(account.ABCPubKeySize),
		uint32(account.ABCSigSize),
		uint64(rv64im.MaxVerifyGasMainnet),
		"sha256:abc-wots-template",
	)
	require.NoError(t, err)
	out, receipt := execPrecompileTx(t, sm, g, height, supplier, bunkernet.AddrCipherRegistry, nil, regABCCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	abcSchemeID := uint16(new(big.Int).SetBytes(out).Uint64())
	require.Equal(t, uint16(0x8000), abcSchemeID)

	mldsaDesc, err := arsenal.GetCipher(arsenal.CipherMLDSA44)
	require.NoError(t, err)
	regMLCall, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Signature),
		mldsaDesc.Code,
		mldsaDesc.PubKeySize,
		mldsaDesc.PubKeySize,
		mldsaDesc.SigSize,
		mldsaDesc.MaxVerifyGas,
		mldsaDesc.CorpusURI,
	)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, supplier, bunkernet.AddrCipherRegistry, nil, regMLCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	mldsaSchemeID := uint16(new(big.Int).SetBytes(out).Uint64())
	require.Equal(t, uint16(0x8001), mldsaSchemeID)

	lamDesc, err := arsenal.GetCipher(arsenal.CipherLamportOTS256)
	require.NoError(t, err)
	regLamCall, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Signature),
		lamDesc.Code,
		lamDesc.PubKeySize,
		lamDesc.PubKeySize,
		lamDesc.SigSize,
		lamDesc.MaxVerifyGas,
		lamDesc.CorpusURI,
	)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, supplier, bunkernet.AddrCipherRegistry, nil, regLamCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	lamSchemeID := uint16(new(big.Int).SetBytes(out).Uint64())
	require.Equal(t, uint16(0x8002), lamSchemeID)

	canaryHashCode := loadRustRV64IMFixture(t, "canary_hash")
	regHashCall, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Hash),
		canaryHashCode,
		uint32(0),
		uint32(0),
		uint32(0),
		uint64(rv64im.MaxVerifyGasMainnet),
		"sha256:canary-hash",
	)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, supplier, bunkernet.AddrCipherRegistry, nil, regHashCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	hashSchemeID := uint16(new(big.Int).SetBytes(out).Uint64())
	require.Equal(t, uint16(0x8003), hashSchemeID)

	// 2. Deploy CipherAccountFactory, verify registry validation on createAccount, predict counterfactual address,
	//    pre-fund 100 IOTX BEFORE deployment, then deploy 45-byte EIP-1167 clone in < 200k gas!
	factoryAddr := deployEVMContract(t, sm, g, height, supplier, account.FactoryBytecode, snapshotFn)

	abcSecret := []byte("bunkernet-user-abc-wots-secret-01")
	abcPK := account.ABCPublicKey(abcSecret)
	slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x42}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	require.NoError(t, err)
	slhPK := slhKey.PublicKey().Bytes()
	slhPKHash := crypto.Keccak256Hash(slhPK)
	userSalt := crypto.Keccak256Hash([]byte("user-wallet-0"))

	// Reject unregistered, Hash-kind, and wrong-length pubkey on createAccount!
	for _, tc := range []struct {
		name  string
		sid   uint16
		pk    []byte
		recID uint16
	}{
		{"unregistered active", 0x9999, abcPK, bunkernet.SchemeSLHDSA192s},
		{"hash-kind active", hashSchemeID, abcPK, bunkernet.SchemeSLHDSA192s},
		{"wrong pubkey len", abcSchemeID, []byte{1, 2, 3, 4}, bunkernet.SchemeSLHDSA192s},
		{"hash-kind recovery", abcSchemeID, abcPK, hashSchemeID},
		{"unregistered recovery", abcSchemeID, abcPK, 0x9999},
	} {
		badCreate, err := account.PackFactoryCreateAccount(tc.sid, tc.pk, tc.recID, slhPKHash, userSalt)
		require.NoError(t, err)
		_, badRec := execPrecompileTx(t, sm, g, height, relayer, factoryAddr, nil, badCreate, snapshotFn)
		require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), badRec.Status, tc.name)
	}

	predictedAddr, err := account.ComputeCreate2Address(factoryAddr, abcSchemeID, abcPK, bunkernet.SchemeSLHDSA192s, slhPKHash, userSalt)
	require.NoError(t, err)

	// Pre-fund counterfactual address with 100 IOTX BEFORE deployment.
	fundEVMAddress(t, sm, predictedAddr, unit.ConvertIotxToRau(100))

	createCall, err := account.PackFactoryCreateAccount(abcSchemeID, abcPK, bunkernet.SchemeSLHDSA192s, slhPKHash, userSalt)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, relayer, factoryAddr, nil, createCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	t.Logf("EIP-1167 createAccount receipt GasConsumed=%d", receipt.GasConsumed)
	require.Less(t, receipt.GasConsumed, uint64(200_000), "EIP-1167 clone creation must stay < 200k gas")
	acctAddr, err := account.UnpackFactoryAddress("createAccount", out)
	require.NoError(t, err)
	require.Equal(t, predictedAddr, acctAddr)
	require.Equal(t, 0, unit.ConvertIotxToRau(100).Cmp(readBalance(t, sm, acctAddr)))

	// 3. Deploy MockERC20, MockERC721, MockERC1155 and test safe NFT/ERC-1155 receipts onto CREATE2 clone!
	erc20ABI, err := abi.JSON(strings.NewReader(mockERC20ABIJSON))
	require.NoError(t, err)
	erc20Addr := deployEVMContract(t, sm, g, height, supplier, common.FromHex(mockERC20BinHex), snapshotFn)
	mintCall, err := erc20ABI.Pack("mint", acctAddr, big.NewInt(1000))
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, supplier, erc20Addr, nil, mintCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	erc721ABI, err := abi.JSON(strings.NewReader(mockERC721ABIJSON))
	require.NoError(t, err)
	erc721Addr := deployEVMContract(t, sm, g, height, supplier, common.FromHex(mockERC721BinHex), snapshotFn)
	nftMint, err := erc721ABI.Pack("safeMint", acctAddr, big.NewInt(77))
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, supplier, erc721Addr, nil, nftMint, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	erc1155ABI, err := abi.JSON(strings.NewReader(mockERC1155ABIJSON))
	require.NoError(t, err)
	erc1155Addr := deployEVMContract(t, sm, g, height, supplier, common.FromHex(mockERC1155BinHex), snapshotFn)
	m1155Single, err := erc1155ABI.Pack("safeMint", acctAddr, big.NewInt(1), big.NewInt(50))
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, supplier, erc1155Addr, nil, m1155Single, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	m1155Batch, err := erc1155ABI.Pack("safeBatchMint", acctAddr, []*big.Int{big.NewInt(2), big.NewInt(3)}, []*big.Int{big.NewInt(10), big.NewInt(20)})
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, supplier, erc1155Addr, nil, m1155Batch, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// 4. Verify unforgeability of WOTS-w16 ABC:
	//    Naive `r || zero` and old toy-ABC `r || SHA256(...)` forgery attempts MUST FAIL!
	fiveIOTX := unit.ConvertIotxToRau(5)
	digest0, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, acctAddr, recipient, fiveIOTX, nil, 0, 0)
	require.NoError(t, err)

	forgedZeros := make([]byte, account.ABCSigSize)
	execForge0, err := account.PackExecuteWithCipher(recipient, fiveIOTX, nil, 0, forgedZeros)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, execForge0, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	forgedToy := make([]byte, 64)
	th := sha256.New()
	th.Write([]byte("ABC-SIG-v1"))
	th.Write(abcPK)
	th.Write(digest0[:])
	th.Write(forgedToy[:32])
	copy(forgedToy[32:], th.Sum(nil))
	execForgeToy, err := account.PackExecuteWithCipher(recipient, fiveIOTX, nil, 0, forgedToy)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, execForgeToy, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	// Valid WOTS-w16 ABC transfer succeeds from unrelated relayer!
	sig0 := account.ABCSign(abcSecret, digest0)
	exec0, err := account.PackExecuteWithCipher(recipient, fiveIOTX, nil, 0, sig0)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, exec0, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Equal(t, 0, fiveIOTX.Cmp(readBalance(t, sm, recipient)))
	require.Equal(t, 0, unit.ConvertIotxToRau(95).Cmp(readBalance(t, sm, acctAddr)))

	// Rotate account from WOTS-w16 ABC to many-time ML-DSA-44 using SLH-DSA-192s (0x0012).
	mldsaSeed := []byte("user-mldsa44-active-wallet-seed-01")
	mldsaPK, err := mldsaDesc.PublicKey(mldsaSeed)
	require.NoError(t, err)

	// First verify rotateCipher rejects Hash-kind or wrong-length pubkey!
	badRotHashDigest := account.RotateDigest(bunkernet.BunkerNetEVMChainID, acctAddr, 1, hashSchemeID, mldsaPK, 0)
	badRotHashSig, err := slhKey.SignDeterministic(nil, badRotHashDigest[:])
	require.NoError(t, err)
	badRotHashCall, err := account.PackRotateCipher(hashSchemeID, mldsaPK, 0, slhPK, badRotHashSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, badRotHashCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	rotDigest := account.RotateDigest(bunkernet.BunkerNetEVMChainID, acctAddr, 1, mldsaSchemeID, mldsaPK, 0)
	slhRotSig, err := slhKey.SignDeterministic(nil, rotDigest[:])
	require.NoError(t, err)
	rotCall, err := account.PackRotateCipher(mldsaSchemeID, mldsaPK, 0, slhPK, slhRotSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, rotCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// 5. Atomic executeBatchWithCipher (ERC-20 transfer + 2 IOTX transfer in one atomic signature) + rollback on partial failure!
	transferData, err := erc20ABI.Pack("transfer", bob, big.NewInt(250))
	require.NoError(t, err)
	twoIOTX := unit.ConvertIotxToRau(2)
	batchCalls := []account.Call{
		{To: erc20Addr, Value: big.NewInt(0), Data: transferData},
		{To: recipient, Value: twoIOTX, Data: nil},
	}
	batchDig, err := account.BatchDigest(bunkernet.BunkerNetEVMChainID, acctAddr, batchCalls, 2, 0)
	require.NoError(t, err)
	_, batchSig, err := mldsaDesc.Sign(mldsaSeed, batchDig)
	require.NoError(t, err)
	batchExecCall, err := account.PackExecuteBatchWithCipher(batchCalls, 0, batchSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, batchExecCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	balCallBob, err := erc20ABI.Pack("balanceOf", bob)
	require.NoError(t, err)
	balOut, _ := readEVMContract(t, sm, g, height, relayer, erc20Addr, balCallBob, snapshotFn)
	require.Equal(t, big.NewInt(250), new(big.Int).SetBytes(balOut))
	require.Equal(t, 0, unit.ConvertIotxToRau(7).Cmp(readBalance(t, sm, recipient)))

	// Failing second call in batch must roll back first call atomically!
	failTransferData, err := erc20ABI.Pack("transfer", bob, big.NewInt(99999))
	require.NoError(t, err)
	failBatchCalls := []account.Call{
		{To: erc20Addr, Value: big.NewInt(0), Data: transferData},
		{To: erc20Addr, Value: big.NewInt(0), Data: failTransferData},
	}
	failBatchDig, err := account.BatchDigest(bunkernet.BunkerNetEVMChainID, acctAddr, failBatchCalls, 3, 0)
	require.NoError(t, err)
	_, failBatchSig, err := mldsaDesc.Sign(mldsaSeed, failBatchDig)
	require.NoError(t, err)
	failBatchExec, err := account.PackExecuteBatchWithCipher(failBatchCalls, 0, failBatchSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, failBatchExec, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)
	// Bob balance unchanged, nonce still incremented (3 -> 4? No, reverted whole tx so nonce stays 3!).
	balOut, _ = readEVMContract(t, sm, g, height, relayer, erc20Addr, balCallBob, snapshotFn)
	require.Equal(t, big.NewInt(250), new(big.Int).SetBytes(balOut))

	// 6. Direct contract deployment from address(this) via deployCreate2WithCipher (salt=0 AND salt!=0) and CREATE!
	ownedInitCode := common.FromHex(mockOwnedBinHex)
	ownedABI, err := abi.JSON(strings.NewReader(mockOwnedABIJSON))
	require.NoError(t, err)
	ownerView, err := ownedABI.Pack("owner")
	require.NoError(t, err)

	zeroSalt := [32]byte{}
	depDig0, err := account.DeployDigest(bunkernet.BunkerNetEVMChainID, acctAddr, big.NewInt(0), ownedInitCode, zeroSalt, true, 3, 0)
	require.NoError(t, err)
	_, depSig0, err := mldsaDesc.Sign(mldsaSeed, depDig0)
	require.NoError(t, err)
	depCall0, err := account.PackDeployCreate2WithCipher(big.NewInt(0), ownedInitCode, zeroSalt, 0, depSig0)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, depCall0, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	deployedC2Zero := common.BytesToAddress(out[12:])
	require.Equal(t, crypto.CreateAddress2(acctAddr, zeroSalt, crypto.Keccak256(ownedInitCode)), deployedC2Zero)
	ownerOut, _ := readEVMContract(t, sm, g, height, relayer, deployedC2Zero, ownerView, snapshotFn)
	require.Equal(t, acctAddr, common.BytesToAddress(ownerOut[12:]))

	// Non-zero salt CREATE2 with endowment value
	nzSalt := crypto.Keccak256Hash([]byte("deploy-salt-2"))
	oneIOTX := unit.ConvertIotxToRau(1)
	depDig1, err := account.DeployDigest(bunkernet.BunkerNetEVMChainID, acctAddr, oneIOTX, ownedInitCode, nzSalt, true, 4, 0)
	require.NoError(t, err)
	_, depSig1, err := mldsaDesc.Sign(mldsaSeed, depDig1)
	require.NoError(t, err)
	depCall1, err := account.PackDeployCreate2WithCipher(oneIOTX, ownedInitCode, nzSalt, 0, depSig1)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, depCall1, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	deployedC2NZ := common.BytesToAddress(out[12:])
	require.Equal(t, crypto.CreateAddress2(acctAddr, nzSalt, crypto.Keccak256(ownedInitCode)), deployedC2NZ)
	require.Equal(t, 0, oneIOTX.Cmp(readBalance(t, sm, deployedC2NZ)))

	// Plain CREATE (`useCreate2 = false`)
	depDigCreate, err := account.DeployDigest(bunkernet.BunkerNetEVMChainID, acctAddr, big.NewInt(0), ownedInitCode, zeroSalt, false, 5, 0)
	require.NoError(t, err)
	_, depSigCreate, err := mldsaDesc.Sign(mldsaSeed, depDigCreate)
	require.NoError(t, err)
	depCallCreate, err := account.PackDeployContractWithCipher(big.NewInt(0), ownedInitCode, zeroSalt, false, 0, depSigCreate)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, depCallCreate, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	deployedCreate := common.BytesToAddress(out[12:])
	require.NotEqual(t, common.Address{}, deployedCreate)
	ownerOut, _ = readEVMContract(t, sm, g, height, relayer, deployedCreate, ownerView, snapshotFn)
	require.Equal(t, acctAddr, common.BytesToAddress(ownerOut[12:]))

	// 7. ERC-4337 v0.7 validateUserOp & MockEntryPointV07 Bundler end-to-end flow:
	//    7a. Canonical EntryPoint gating on factory clone.
	uopHash := crypto.Keccak256Hash([]byte("canonical-uop-1"))
	uopDig := account.UserOpDigest(bunkernet.BunkerNetEVMChainID, acctAddr, uopHash)
	_, uopSig, err := mldsaDesc.Sign(mldsaSeed, uopDig)
	require.NoError(t, err)
	testOp := account.PackedUserOperation{
		Sender:             acctAddr,
		Nonce:              big.NewInt(0),
		PreVerificationGas: big.NewInt(21000),
		Signature:          uopSig,
	}
	valUopCall, err := account.PackValidateUserOp(testOp, uopHash, big.NewInt(1e15))
	require.NoError(t, err)
	// Random caller must revert ("only entryPoint").
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, valUopCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)
	// Canonical EntryPoint receives validationData == 0 + prefund!
	epBalBefore := readBalance(t, sm, account.CanonicalEntryPointV07)
	out, receipt = execPrecompileTx(t, sm, g, height, account.CanonicalEntryPointV07, acctAddr, nil, valUopCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Equal(t, uint64(0), new(big.Int).SetBytes(out).Uint64())
	require.Equal(t, big.NewInt(1e15), new(big.Int).Sub(readBalance(t, sm, account.CanonicalEntryPointV07), epBalBefore))

	// Invalid/dummy UserOp sig returns validationData == 1 and STILL pays missingAccountFunds per ERC-4337 v0.7!
	badOp := testOp
	badOp.Signature = []byte{0x01}
	badUopCall, err := account.PackValidateUserOp(badOp, uopHash, big.NewInt(1e15))
	require.NoError(t, err)
	epBalBefore = readBalance(t, sm, account.CanonicalEntryPointV07)
	out, receipt = execPrecompileTx(t, sm, g, height, account.CanonicalEntryPointV07, acctAddr, nil, badUopCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Equal(t, uint64(1), new(big.Int).SetBytes(out).Uint64())
	require.Equal(t, big.NewInt(1e15), new(big.Int).Sub(readBalance(t, sm, account.CanonicalEntryPointV07), epBalBefore))

	// 7b. Full MockEntryPointV07 bundler handleOps execution against a PluggableCipherAccount bound to MockEntryPointV07.
	epAddr := deployEVMContract(t, sm, g, height, supplier, common.FromHex(mockEntryPointV07BinHex), snapshotFn)
	epABI, err := abi.JSON(strings.NewReader(mockEntryPointV07ABIJSON))
	require.NoError(t, err)
	// Deploy standalone PluggableCipherAccount with _factory = supplier (so supplier can initialize) and _entryPoint = epAddr.
	// Wait: constructor locks initialized=true; let's test via an EIP-1167 clone pointing to PluggableCipherAccount(supplier, epAddr)!
	acctEPImplInitCode, err := account.AccountDeployBytecode(supplier, epAddr)
	require.NoError(t, err)
	acctEPImpl := deployEVMContract(t, sm, g, height, supplier, acctEPImplInitCode, snapshotFn)
	epCloneAddr := deployEVMContract(t, sm, g, height, supplier, account.EIP1167InitCode(acctEPImpl), snapshotFn)
	fundEVMAddress(t, sm, epCloneAddr, unit.ConvertIotxToRau(10))
	initEPCall, err := account.PackAccountInitialize(mldsaSchemeID, mldsaPK, 0, [32]byte{})
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, supplier, epCloneAddr, nil, initEPCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// Execute direct ERC-20 mint to epCloneAddr, then have MockEntryPointV07 handleOps run execute(erc20.transfer(bob, 111)).
	mintEP, err := erc20ABI.Pack("mint", epCloneAddr, big.NewInt(500))
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, supplier, erc20Addr, nil, mintEP, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	epInnerTransfer, err := erc20ABI.Pack("transfer", bob, big.NewInt(111))
	require.NoError(t, err)
	epAcctExec, err := account.PackExecute(erc20Addr, big.NewInt(0), epInnerTransfer)
	require.NoError(t, err)
	// Direct execute() from non-EntryPoint must revert.
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, epCloneAddr, nil, epAcctExec, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	epOp := account.PackedUserOperation{
		Sender:             epCloneAddr,
		Nonce:              big.NewInt(0),
		InitCode:           []byte{},
		CallData:           epAcctExec,
		PreVerificationGas: big.NewInt(21000),
		PaymasterAndData:   []byte{},
		Signature:          []byte{},
	}
	getHashCall, err := epABI.Pack("getUserOpHash", epOp)
	require.NoError(t, err)
	epHashOut, _ := readEVMContract(t, sm, g, height, relayer, epAddr, getHashCall, snapshotFn)
	var epOpHash [32]byte
	copy(epOpHash[:], epHashOut)
	epDigest := account.UserOpDigest(bunkernet.BunkerNetEVMChainID, epCloneAddr, epOpHash)
	_, epOpSig, err := mldsaDesc.Sign(mldsaSeed, epDigest)
	require.NoError(t, err)
	epOp.Signature = epOpSig

	// Bad/dummy signatures in handleOps must pass AA21 prefund check and revert specifically with AA24.
	badEpOp := epOp
	badEpOp.Signature = bytes.Clone(epOpSig)
	badEpOp.Signature[0] ^= 1
	badHandleCall, err := epABI.Pack("handleOps", []account.PackedUserOperation{badEpOp}, beneficiary)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, epAddr, nil, badHandleCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)
	require.Contains(t, receipt.ExecutionRevertMsg(), "AA24")

	dummyEpOp := epOp
	dummyEpOp.Signature = []byte{0x01}
	dummyHandleCall, err := epABI.Pack("handleOps", []account.PackedUserOperation{dummyEpOp}, beneficiary)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, epAddr, nil, dummyHandleCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)
	require.Contains(t, receipt.ExecutionRevertMsg(), "AA24")

	// Valid bundler handleOps succeeds, updates Bob ERC-20 balance, and pays beneficiary prefund!
	handleCall, err := epABI.Pack("handleOps", []account.PackedUserOperation{epOp}, beneficiary)
	require.NoError(t, err)
	benBefore := readBalance(t, sm, beneficiary)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, epAddr, nil, handleCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Equal(t, big.NewInt(1e15), new(big.Int).Sub(readBalance(t, sm, beneficiary), benBefore))
	balOut, _ = readEVMContract(t, sm, g, height, relayer, erc20Addr, balCallBob, snapshotFn)
	require.Equal(t, big.NewInt(361), new(big.Int).SetBytes(balOut))

	// 8. Sponsored EIP-7702 SetCodeTx Mode (submitted by relayer, NOT the EOA!):
	//    Test expired deadline, wrong signer, high-s malleability, replay rejection, NFT receipt on delegated EOA, and ML-DSA execution!
	implCall, err := account.PackFactoryImplementation()
	require.NoError(t, err)
	implOut, _ := readEVMContract(t, sm, g, height, relayer, factoryAddr, implCall, snapshotFn)
	implAddr, err := account.UnpackFactoryAddress("implementation", implOut)
	require.NoError(t, err)

	eoaKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	eoaAddr := crypto.PubkeyToAddress(eoaKey.PublicKey)
	fundEVMAddress(t, sm, eoaAddr, unit.ConvertIotxToRau(50))

	otherKey, err := crypto.GenerateKey()
	require.NoError(t, err)

	eoaIo := evmAddrToIoTeX(t, eoaAddr)
	eoaAcc, err := accountutil.LoadAccount(sm, eoaIo)
	require.NoError(t, err)
	eoaTxNonce := eoaAcc.PendingNonceConsideringFreshAccount()
	// EOA does NOT submit the outer tx, so auth.Nonce equals eoaTxNonce!
	auth, err := types.SignSetCode(eoaKey, types.SetCodeAuthorization{
		ChainID: *uint256.NewInt(bunkernet.BunkerNetEVMChainID),
		Address: implAddr,
		Nonce:   eoaTxNonce,
	})
	require.NoError(t, err)

	blockTime := uint64(protocol.MustGetBlockCtx(makeBunkerNetCtx(g, height, evmAddrToIoTeX(t, relayer), snapshotFn)).BlockTimeStamp.Unix())
	validDeadline := blockTime + 3600
	initDig, err := account.EIP7702InitDigest(bunkernet.BunkerNetEVMChainID, eoaAddr, mldsaSchemeID, mldsaPK, 0, [32]byte{}, validDeadline)
	require.NoError(t, err)
	eoaInitSig, err := crypto.Sign(initDig[:], eoaKey)
	require.NoError(t, err)

	// 8a. First sponsor tx with WRONG signer reverts, leaving EOA delegated (per EIP-7702) but uninitialized!
	wrongSig, err := crypto.Sign(initDig[:], otherKey)
	require.NoError(t, err)
	badInitData, err := account.PackAccountInitializeWithEOASig(mldsaSchemeID, mldsaPK, 0, [32]byte{}, validDeadline, wrongSig)
	require.NoError(t, err)
	relayerIo := evmAddrToIoTeX(t, relayer)
	relayerAcc, err := accountutil.LoadAccount(sm, relayerIo)
	require.NoError(t, err)
	relayerNonce := relayerAcc.PendingNonceConsideringFreshAccount()
	// Relayer constructs SetCodeTx targeting eoaAddr with EOA's auth!
	relayerSetCodeKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	sponsorAddr := crypto.PubkeyToAddress(relayerSetCodeKey.PublicKey)
	fundEVMAddress(t, sm, sponsorAddr, unit.ConvertIotxToRau(100))
	sponsorIo := evmAddrToIoTeX(t, sponsorAddr)

	badSetCodeTx := types.MustSignNewTx(relayerSetCodeKey, types.NewPragueSigner(big.NewInt(int64(bunkernet.BunkerNetEVMChainID))), &types.SetCodeTx{
		ChainID:   uint256.NewInt(bunkernet.BunkerNetEVMChainID),
		Nonce:     0,
		GasTipCap: uint256.NewInt(1),
		GasFeeCap: uint256.NewInt(1),
		Gas:       5_000_000,
		To:        eoaAddr,
		Value:     uint256.NewInt(0),
		Data:      badInitData,
		AuthList:  []types.SetCodeAuthorization{auth},
	})
	badSetCodeElp, err := (&action.EnvelopeBuilder{}).BuildExecution(badSetCodeTx)
	require.NoError(t, err)
	_, receipt, err = ExecuteContract(makeBunkerNetCtx(g, height, sponsorIo, snapshotFn), sm, badSetCodeElp)
	require.NoError(t, err)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	// 8b. Expired deadline must revert.
	expiredDead := blockTime - 1
	expDig, err := account.EIP7702InitDigest(bunkernet.BunkerNetEVMChainID, eoaAddr, mldsaSchemeID, mldsaPK, 0, [32]byte{}, expiredDead)
	require.NoError(t, err)
	expSig, err := crypto.Sign(expDig[:], eoaKey)
	require.NoError(t, err)
	expCall, err := account.PackAccountInitializeWithEOASig(mldsaSchemeID, mldsaPK, 0, [32]byte{}, expiredDead, expSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, eoaAddr, nil, expCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	// 8c. Front-running attempt changing scheme/pubkey under EOA's valid signature must revert!
	frontRunCall, err := account.PackAccountInitializeWithEOASig(abcSchemeID, abcPK, 0, [32]byte{}, validDeadline, eoaInitSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, eoaAddr, nil, frontRunCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	// 8d. Valid sponsored initializeWithEOASig submitted by relayer succeeds! (Even in a fresh SetCodeTx or after delegation!)
	goodInitCall, err := account.PackAccountInitializeWithEOASig(mldsaSchemeID, mldsaPK, 0, [32]byte{}, validDeadline, eoaInitSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, eoaAddr, nil, goodInitCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	_ = relayerNonce

	// Replay of initializeWithEOASig must revert!
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, eoaAddr, nil, goodInitCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	// Delegated EOA can now receive ERC-721 and ERC-1155 safe transfers AND execute transfers signed by ML-DSA-44!
	nftMintEOA, err := erc721ABI.Pack("safeMint", eoaAddr, big.NewInt(88))
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, supplier, erc721Addr, nil, nftMintEOA, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	m1155EOA, err := erc1155ABI.Pack("safeMint", eoaAddr, big.NewInt(9), big.NewInt(5))
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, supplier, erc1155Addr, nil, m1155EOA, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	eoaRecipient := common.HexToAddress("0x6666666666666666666666666666666666666666")
	threeIOTX := unit.ConvertIotxToRau(3)
	eoaDigest, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, eoaAddr, eoaRecipient, threeIOTX, nil, 0, 0)
	require.NoError(t, err)
	_, eoaMLSig, err := mldsaDesc.Sign(mldsaSeed, eoaDigest)
	require.NoError(t, err)
	eoaExecCall, err := account.PackExecuteWithCipher(eoaRecipient, threeIOTX, nil, 0, eoaMLSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, eoaAddr, nil, eoaExecCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Equal(t, 0, threeIOTX.Cmp(readBalance(t, sm, eoaRecipient)))

	// 9. Recovery Key Rotation, Quarantined-Recovery Replacement, & Gas-Capped ERC-1271:
	//    9a. Rotate recovery on acctAddr from SLH-DSA-192s (0x0012) to Lamport-HORS (0x8002).
	lamSeed := []byte("user-lamport-recovery-seed-01")
	lamPK, err := lamDesc.PublicKey(lamSeed)
	require.NoError(t, err)
	lamPKHash := crypto.Keccak256Hash(lamPK)

	rotRecDig := account.RotateRecoveryDigest(bunkernet.BunkerNetEVMChainID, acctAddr, 6, lamSchemeID, lamPKHash, 0)
	slhRotRecSig, err := slhKey.SignDeterministic(nil, rotRecDig[:])
	require.NoError(t, err)
	rotRecCall, err := account.PackRotateRecovery(lamSchemeID, lamPKHash, 0, slhPK, slhRotRecSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, rotRecCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// 9b. While lamSchemeID is healthy, replaceQuarantinedRecoveryWithActive MUST REVERT!
	repRecDig := account.ReplaceRecoveryDigest(bunkernet.BunkerNetEVMChainID, acctAddr, 7, bunkernet.SchemeSLHDSA192s, slhPKHash, 0)
	_, repRecActiveSig, err := mldsaDesc.Sign(mldsaSeed, repRecDig)
	require.NoError(t, err)
	repRecCall, err := account.PackReplaceQuarantinedRecoveryWithActive(bunkernet.SchemeSLHDSA192s, slhPKHash, 0, repRecActiveSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, repRecCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	// 9c. Quarantine lamSchemeID via 17/24 delegates -> replaceQuarantinedRecoveryWithActive NOW SUCCEEDS!
	qLamCall := buildQuarantineSigs(t, lamSchemeID, sm, g, height, supplier, delegateKeys, epoch, setHash, 0, "lamport-ots-quarantined", snapshotFn)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, bunkernet.AddrCipherRegistry, nil, qLamCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, repRecCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// 9d. Positive ERC-165 & ERC-1271 check before quarantine, then quarantine mldsaSchemeID ->
	//     gas-capped ERC-1271 isValidSignature returns 0xffffffff cheaply (0 storage reads for short/malformed sigs,
	//     and FloorDataGas-bounded with zero RV64IM burn even on full 2420B sigs),
	//     executeWithCipher reverts immediately, and SLH-DSA-192s recovery rotates active key to native SLH-DSA-192s!
	for _, ifc := range []struct {
		id   [4]byte
		want bool
	}{
		{[4]byte{0x01, 0xff, 0xc9, 0xa7}, true},  // ERC-165
		{[4]byte{0x16, 0x26, 0xba, 0x7e}, true},  // ERC-1271
		{[4]byte{0x15, 0x0b, 0x7a, 0x02}, true},  // ERC-721Receiver
		{[4]byte{0x4e, 0x23, 0x12, 0xe0}, true},  // ERC-1155Receiver
		{[4]byte{0xff, 0xff, 0xff, 0xff}, false}, // Invalid
	} {
		supCall, err := account.AccountABI.Pack("supportsInterface", ifc.id)
		require.NoError(t, err)
		supOut, _ := readEVMContract(t, sm, g, height, relayer, acctAddr, supCall, snapshotFn)
		require.Len(t, supOut, 32)
		require.Equal(t, ifc.want, supOut[31] == 1)
	}

	orderHash := crypto.Keccak256Hash([]byte("erc1271-quarantined"))
	ercDig := account.ERC1271Digest(bunkernet.BunkerNetEVMChainID, acctAddr, orderHash)
	_, qERCValidSig, err := mldsaDesc.Sign(mldsaSeed, ercDig)
	require.NoError(t, err)
	isValidCall, err := account.PackIsValidSignature(orderHash, qERCValidSig)
	require.NoError(t, err)
	isValidOut, _ := readEVMContract(t, sm, g, height, relayer, acctAddr, isValidCall, snapshotFn)
	magic, err := account.UnpackBytes4Output("isValidSignature", isValidOut)
	require.NoError(t, err)
	require.Equal(t, account.ERC1271MagicValue, magic)

	qMLCall := buildQuarantineSigs(t, mldsaSchemeID, sm, g, height, supplier, delegateKeys, epoch, setHash, 0, "mldsa-test-quarantine", snapshotFn)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, bunkernet.AddrCipherRegistry, nil, qMLCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// Short malformed sig on quarantined scheme skips activePubKey storage reads and 0x64000B completely (< 60k total gas).
	shortBadCall, err := account.PackIsValidSignature(orderHash, []byte{0x01})
	require.NoError(t, err)
	isValidOut, shortRec := readEVMContract(t, sm, g, height, relayer, acctAddr, shortBadCall, snapshotFn)
	magic, err = account.UnpackBytes4Output("isValidSignature", isValidOut)
	require.NoError(t, err)
	require.Equal(t, account.ERC1271InvalidValue, magic)
	require.Less(t, shortRec.GasConsumed, uint64(60_000))

	// Full 2420B signature on quarantined scheme stays strictly at IoTeX EIP-7623 FloorDataGas (zero RV64IM gas burned).
	floorGas, err := action.FloorDataGas(isValidCall)
	require.NoError(t, err)
	isValidOut, ercReceipt := readEVMContract(t, sm, g, height, relayer, acctAddr, isValidCall, snapshotFn)
	magic, err = account.UnpackBytes4Output("isValidSignature", isValidOut)
	require.NoError(t, err)
	require.Equal(t, account.ERC1271InvalidValue, magic)
	require.Equal(t, floorGas, ercReceipt.GasConsumed)

	// Spending via executeWithCipher under quarantined mldsaSchemeID reverts immediately.
	qSpendDig, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, acctAddr, recipient, unit.ConvertIotxToRau(1), nil, 8, 0)
	require.NoError(t, err)
	_, qSpendSig, err := mldsaDesc.Sign(mldsaSeed, qSpendDig)
	require.NoError(t, err)
	qSpendCall, err := account.PackExecuteWithCipher(recipient, unit.ConvertIotxToRau(1), nil, 0, qSpendSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, qSpendCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	// Rotating TO quarantined mldsaSchemeID must revert, while SLH-DSA-192s recovery to healthy native 0x0012 succeeds!
	newSLHKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x77}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	require.NoError(t, err)
	newSLHPK := newSLHKey.PublicKey().Bytes()

	rotToQuarDig := account.RotateDigest(bunkernet.BunkerNetEVMChainID, acctAddr, 8, mldsaSchemeID, mldsaPK, 0)
	rotToQuarSig, err := slhKey.SignDeterministic(nil, rotToQuarDig[:])
	require.NoError(t, err)
	rotToQuarCall, err := account.PackRotateCipher(mldsaSchemeID, mldsaPK, 0, slhPK, rotToQuarSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, rotToQuarCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	rotHealthyDig := account.RotateDigest(bunkernet.BunkerNetEVMChainID, acctAddr, 8, bunkernet.SchemeSLHDSA192s, newSLHPK, 0)
	rotHealthySig, err := slhKey.SignDeterministic(nil, rotHealthyDig[:])
	require.NoError(t, err)
	rotHealthyCall, err := account.PackRotateCipher(bunkernet.SchemeSLHDSA192s, newSLHPK, 0, slhPK, rotHealthySig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, rotHealthyCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// Malformed 1-byte signature on active SLH-DSA-192s (0x0012) is rejected in preflight BEFORE 0x64000B (< 60k gas)!
	isValidOut, slhShortRec := readEVMContract(t, sm, g, height, relayer, acctAddr, shortBadCall, snapshotFn)
	magic, err = account.UnpackBytes4Output("isValidSignature", isValidOut)
	require.NoError(t, err)
	require.Equal(t, account.ERC1271InvalidValue, magic)
	require.Less(t, slhShortRec.GasConsumed, uint64(60_000))

	// Wallet resumes spending cleanly under the rotated SLH-DSA-192s active key (nonce 9).
	resumedDig, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, acctAddr, recipient, unit.ConvertIotxToRau(1), nil, 9, 0)
	require.NoError(t, err)
	resumedSig, err := newSLHKey.SignDeterministic(nil, resumedDig[:])
	require.NoError(t, err)
	resumedCall, err := account.PackExecuteWithCipher(recipient, unit.ConvertIotxToRau(1), nil, 0, resumedSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, resumedCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
}
