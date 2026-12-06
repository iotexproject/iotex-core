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

// MockERC20 compiled with solc 0.8.20 (--optimize --optimize-runs 200 --evm-version shanghai):
//
//	contract MockERC20 {
//	    string public name = "BunkerNet Dollar";
//	    string public symbol = "BNUSD";
//	    uint8 public constant decimals = 18;
//	    mapping(address => uint256) public balanceOf;
//	    event Transfer(address indexed from, address indexed to, uint256 value);
//	    function mint(address to, uint256 amount) external { balanceOf[to] += amount; emit Transfer(address(0), to, amount); }
//	    function transfer(address to, uint256 amount) external returns (bool) {
//	        require(balanceOf[msg.sender] >= amount, "insufficient balance");
//	        balanceOf[msg.sender] -= amount;
//	        balanceOf[to] += amount;
//	        emit Transfer(msg.sender, to, amount);
//	        return true;
//	    }
//	}
const mockERC20ABIJSON = `[{"anonymous":false,"inputs":[{"indexed":true,"internalType":"address","name":"from","type":"address"},{"indexed":true,"internalType":"address","name":"to","type":"address"},{"indexed":false,"internalType":"uint256","name":"value","type":"uint256"}],"name":"Transfer","type":"event"},{"inputs":[{"internalType":"address","name":"","type":"address"}],"name":"balanceOf","outputs":[{"internalType":"uint256","name":"","type":"uint256"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"decimals","outputs":[{"internalType":"uint8","name":"","type":"uint8"}],"stateMutability":"view","type":"function"},{"inputs":[{"internalType":"address","name":"to","type":"address"},{"internalType":"uint256","name":"amount","type":"uint256"}],"name":"mint","outputs":[],"stateMutability":"nonpayable","type":"function"},{"inputs":[],"name":"name","outputs":[{"internalType":"string","name":"","type":"string"}],"stateMutability":"view","type":"function"},{"inputs":[],"name":"symbol","outputs":[{"internalType":"string","name":"","type":"string"}],"stateMutability":"view","type":"function"},{"inputs":[{"internalType":"address","name":"to","type":"address"},{"internalType":"uint256","name":"amount","type":"uint256"}],"name":"transfer","outputs":[{"internalType":"bool","name":"","type":"bool"}],"stateMutability":"nonpayable","type":"function"}]`

const mockERC20BinHex = "60c0604052601060809081526f213ab735b2b92732ba102237b63630b960811b60a0525f9061002e9082610104565b5060408051808201909152600581526410939554d160da1b60208201526001906100589082610104565b50348015610064575f80fd5b506101bf565b634e487b7160e01b5f52604160045260245ffd5b600181811c9082168061009257607f821691505b6020821081036100b057634e487b7160e01b5f52602260045260245ffd5b50919050565b601f8211156100ff575f81815260208120601f850160051c810160208610156100dc5750805b601f850160051c820191505b818110156100fb578281556001016100e8565b5050505b505050565b81516001600160401b0381111561011d5761011d61006a565b6101318161012b845461007e565b846100b6565b602080601f831160018114610164575f841561014d5750858301515b5f19600386901b1c1916600185901b1785556100fb565b5f85815260208120601f198616915b8281101561019257888601518255948401946001909101908401610173565b50858210156101af57878501515f19600388901b60f8161c191681555b5050505050600190811b01905550565b610459806101cc5f395ff3fe608060405234801561000f575f80fd5b5060043610610060575f3560e01c806306fdde0314610064578063313ce5671461008257806340c10f191461009c57806370a08231146100b157806395d89b41146100de578063a9059cbb146100e6575b5f80fd5b61006c610109565b6040516100799190610303565b60405180910390f35b61008a601281565b60405160ff9091168152602001610079565b6100af6100aa366004610369565b610194565b005b6100d06100bf366004610391565b60026020525f908152604090205481565b604051908152602001610079565b61006c610204565b6100f96100f4366004610369565b610211565b6040519015158152602001610079565b5f8054610115906103b1565b80601f0160208091040260200160405190810160405280929190818152602001828054610141906103b1565b801561018c5780601f106101635761010080835404028352916020019161018c565b820191905f5260205f20905b81548152906001019060200180831161016f57829003601f168201915b505050505081565b6001600160a01b0382165f90815260026020526040812080548392906101bb9084906103fd565b90915550506040518181526001600160a01b038316905f907fddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef9060200160405180910390a35050565b60018054610115906103b1565b335f9081526002602052604081205482111561026a5760405162461bcd60e51b8152602060048201526014602482015273696e73756666696369656e742062616c616e636560601b604482015260640160405180910390fd5b335f9081526002602052604081208054849290610288908490610410565b90915550506001600160a01b0383165f90815260026020526040812080548492906102b49084906103fd565b90915550506040518281526001600160a01b0384169033907fddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef9060200160405180910390a35060015b92915050565b5f6020808352835180828501525f5b8181101561032e57858101830151858201604001528201610312565b505f604082860101526040601f19601f8301168501019250505092915050565b80356001600160a01b0381168114610364575f80fd5b919050565b5f806040838503121561037a575f80fd5b6103838361034e565b946020939093013593505050565b5f602082840312156103a1575f80fd5b6103aa8261034e565b9392505050565b600181811c908216806103c557607f821691505b6020821081036103e357634e487b7160e01b5f52602260045260245ffd5b50919050565b634e487b7160e01b5f52601160045260245ffd5b808201808211156102fd576102fd6103e9565b818103818111156102fd576102fd6103e956fea2646970667358221220b3d1713ff56247e882536526c958546f3ef05e79688f9152ee55dd2ae54117d564736f6c63430008140033"

func loadABCModule(t *testing.T) []byte {
	t.Helper()
	for _, p := range []string{
		filepath.Join("..", "..", "..", "..", "sdk", "bunkernet-supplier-template", "build", "abc.bin"),
		filepath.Join("..", "..", "..", "..", "pkg", "bunkernet", "account", "testdata", "abc.bin"),
	} {
		if b, err := os.ReadFile(p); err == nil {
			return b
		}
	}
	t.Fatal("abc.bin fixture not found")
	return nil
}

func abcKeygenTest(secret []byte) []byte {
	h := sha256.New()
	h.Write([]byte("ABC-PK-v1"))
	h.Write(secret)
	return h.Sum(nil)
}

func abcSignTest(secret, pk, digest []byte) []byte {
	rh := sha256.New()
	rh.Write([]byte("ABC-NONCE-v1"))
	rh.Write(secret)
	rh.Write(digest)
	rBytes := rh.Sum(nil)

	th := sha256.New()
	th.Write([]byte("ABC-SIG-v1"))
	th.Write(pk)
	th.Write(digest)
	th.Write(rBytes)
	tag := th.Sum(nil)

	sig := make([]byte, 64)
	copy(sig[:32], rBytes)
	copy(sig[32:], tag)
	return sig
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
) []byte {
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
	return out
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
	funder := common.HexToAddress("0x5555555555555555555555555555555555555555")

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
	fundEVMAddress(t, sm, funder, unit.ConvertIotxToRau(1000))

	// 1. Register custom Rust RV64IM algorithm ABC and ML-DSA-44 on 0x670001.
	abcCode := loadABCModule(t)
	regABCCall, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Signature),
		abcCode,
		uint32(32),
		uint32(32),
		uint32(64),
		uint64(rv64im.MaxVerifyGasMainnet),
		"sha256:abc-supplier-template",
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

	// 2. Deploy CipherAccountFactory, predict counterfactual 0xAccount, pre-fund 100 IOTX BEFORE deployment, then createAccount.
	factoryAddr := deployEVMContract(t, sm, g, height, supplier, account.FactoryBytecode, snapshotFn)

	abcSecret := []byte("bunkernet-user-abc-secret-key-01")
	abcPK := abcKeygenTest(abcSecret)
	slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{0x42}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	require.NoError(t, err)
	slhPK := slhKey.PublicKey().Bytes()
	slhPKHash := crypto.Keccak256Hash(slhPK)
	userSalt := crypto.Keccak256Hash([]byte("user-wallet-0"))

	predictedAddr, err := account.ComputeCreate2Address(factoryAddr, abcSchemeID, abcPK, bunkernet.SchemeSLHDSA192s, slhPKHash, userSalt)
	require.NoError(t, err)

	// Pre-fund counterfactual address with 100 IOTX BEFORE deployment.
	fundEVMAddress(t, sm, predictedAddr, unit.ConvertIotxToRau(100))
	require.Equal(t, 0, unit.ConvertIotxToRau(100).Cmp(readBalance(t, sm, predictedAddr)))

	createCall, err := account.PackFactoryCreateAccount(abcSchemeID, abcPK, bunkernet.SchemeSLHDSA192s, slhPKHash, userSalt)
	require.NoError(t, err)
	out, receipt = execPrecompileTx(t, sm, g, height, relayer, factoryAddr, nil, createCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	acctAddr, err := account.UnpackFactoryAddress("createAccount", out)
	require.NoError(t, err)
	require.Equal(t, predictedAddr, acctAddr)
	require.Equal(t, 0, unit.ConvertIotxToRau(100).Cmp(readBalance(t, sm, acctAddr)))

	// 3. Deploy MockERC20 and mint 1000 tokens to 0xAccount.
	erc20ABI, err := abi.JSON(strings.NewReader(mockERC20ABIJSON))
	require.NoError(t, err)
	erc20Addr := deployEVMContract(t, sm, g, height, supplier, common.FromHex(mockERC20BinHex), snapshotFn)
	mintCall, err := erc20ABI.Pack("mint", acctAddr, big.NewInt(1000))
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, supplier, erc20Addr, nil, mintCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// 4. Native IOTX Transfer (5 IOTX) signed ONLY by ABC and submitted by unrelated relayer!
	fiveIOTX := unit.ConvertIotxToRau(5)
	digest0, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, acctAddr, recipient, fiveIOTX, nil, 0, 0)
	require.NoError(t, err)
	sig0 := abcSignTest(abcSecret, abcPK, digest0[:])
	exec0, err := account.PackExecuteWithCipher(recipient, fiveIOTX, nil, 0, sig0)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, exec0, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Equal(t, 0, fiveIOTX.Cmp(readBalance(t, sm, recipient)))
	require.Equal(t, 0, unit.ConvertIotxToRau(95).Cmp(readBalance(t, sm, acctAddr)))

	// 5. Solidity ERC-20 transfer(bob, 250) signed ONLY by ABC!
	transferData, err := erc20ABI.Pack("transfer", bob, big.NewInt(250))
	require.NoError(t, err)
	digest1, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, acctAddr, erc20Addr, big.NewInt(0), transferData, 1, 0)
	require.NoError(t, err)
	sig1 := abcSignTest(abcSecret, abcPK, digest1[:])
	exec1, err := account.PackExecuteWithCipher(erc20Addr, big.NewInt(0), transferData, 0, sig1)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, exec1, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	balCallBob, err := erc20ABI.Pack("balanceOf", bob)
	require.NoError(t, err)
	balOut := readEVMContract(t, sm, g, height, relayer, erc20Addr, balCallBob, snapshotFn)
	require.Equal(t, big.NewInt(250), new(big.Int).SetBytes(balOut))

	balCallAcct, err := erc20ABI.Pack("balanceOf", acctAddr)
	require.NoError(t, err)
	balOut = readEVMContract(t, sm, g, height, relayer, erc20Addr, balCallAcct, snapshotFn)
	require.Equal(t, big.NewInt(750), new(big.Int).SetBytes(balOut))

	// 6. Replay rejection, 1-bit flip rejection, ERC-1271 isValidSignature, and EIP-7702 Delegated EOA mode.
	// 6a. Replay same nonce (exec1 again) must revert.
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, exec1, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	// 6b. 1-bit flipped ABC sig at nonce 2 must revert.
	digest2, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, acctAddr, recipient, unit.ConvertIotxToRau(1), nil, 2, 0)
	require.NoError(t, err)
	badSig := abcSignTest(abcSecret, abcPK, digest2[:])
	badSig[0] ^= 1
	execBad, err := account.PackExecuteWithCipher(recipient, unit.ConvertIotxToRau(1), nil, 0, badSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, execBad, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	// 6c. ERC-1271 isValidSignature returns 0x1626ba7e for valid ABC sig, 0xffffffff for tampered sig.
	orderHash := crypto.Keccak256Hash([]byte("erc1271-order-1"))
	ercDigest := account.ERC1271Digest(bunkernet.BunkerNetEVMChainID, acctAddr, orderHash)
	ercSig := abcSignTest(abcSecret, abcPK, ercDigest[:])
	isValidCall, err := account.PackIsValidSignature(orderHash, ercSig)
	require.NoError(t, err)
	isValidOut := readEVMContract(t, sm, g, height, relayer, acctAddr, isValidCall, snapshotFn)
	magic, err := account.UnpackBytes4Output("isValidSignature", isValidOut)
	require.NoError(t, err)
	require.Equal(t, account.ERC1271MagicValue, magic)

	badERC := bytes.Clone(ercSig)
	badERC[32] ^= 1
	isInvalidCall, err := account.PackIsValidSignature(orderHash, badERC)
	require.NoError(t, err)
	isInvalidOut := readEVMContract(t, sm, g, height, relayer, acctAddr, isInvalidCall, snapshotFn)
	invalidMagic, err := account.UnpackBytes4Output("isValidSignature", isInvalidOut)
	require.NoError(t, err)
	require.Equal(t, account.ERC1271InvalidValue, invalidMagic)

	// 6d. EIP-7702 SetCodeTx Mode: delegate a fresh secp256k1 EOA to factory.implementation(),
	//     initialize it with ABC in the same SetCodeTx, then transfer 3 IOTX via relayer signed ONLY by ABC!
	implCall, err := account.PackFactoryImplementation()
	require.NoError(t, err)
	implOut := readEVMContract(t, sm, g, height, relayer, factoryAddr, implCall, snapshotFn)
	implAddr, err := account.UnpackFactoryAddress("implementation", implOut)
	require.NoError(t, err)

	eoaKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	eoaAddr := crypto.PubkeyToAddress(eoaKey.PublicKey)
	fundEVMAddress(t, sm, eoaAddr, unit.ConvertIotxToRau(50))

	eoaIo := evmAddrToIoTeX(t, eoaAddr)
	eoaAcc, err := accountutil.LoadAccount(sm, eoaIo)
	require.NoError(t, err)
	eoaTxNonce := eoaAcc.PendingNonceConsideringFreshAccount()

	auth, err := types.SignSetCode(eoaKey, types.SetCodeAuthorization{
		ChainID: *uint256.NewInt(bunkernet.BunkerNetEVMChainID),
		Address: implAddr,
		Nonce:   eoaTxNonce + 1, // executeInEVM increments origin nonce before applyAuthorization
	})
	require.NoError(t, err)
	initData, err := account.PackAccountInitialize(abcSchemeID, abcPK, 0, [32]byte{})
	require.NoError(t, err)
	setCodeTx := types.MustSignNewTx(eoaKey, types.NewPragueSigner(big.NewInt(int64(bunkernet.BunkerNetEVMChainID))), &types.SetCodeTx{
		ChainID:   uint256.NewInt(bunkernet.BunkerNetEVMChainID),
		Nonce:     eoaTxNonce,
		GasTipCap: uint256.NewInt(1),
		GasFeeCap: uint256.NewInt(1),
		Gas:       5_000_000,
		To:        eoaAddr,
		Value:     uint256.NewInt(0),
		Data:      initData,
		AuthList:  []types.SetCodeAuthorization{auth},
	})
	setCodeElp, err := (&action.EnvelopeBuilder{}).BuildExecution(setCodeTx)
	require.NoError(t, err)
	_, receipt, err = ExecuteContract(makeBunkerNetCtx(g, height, eoaIo, snapshotFn), sm, setCodeElp)
	require.NoError(t, err)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	eoaRecipient := common.HexToAddress("0x6666666666666666666666666666666666666666")
	threeIOTX := unit.ConvertIotxToRau(3)
	eoaDigest, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, eoaAddr, eoaRecipient, threeIOTX, nil, 0, 0)
	require.NoError(t, err)
	eoaSig := abcSignTest(abcSecret, abcPK, eoaDigest[:])
	eoaExecCall, err := account.PackExecuteWithCipher(eoaRecipient, threeIOTX, nil, 0, eoaSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, eoaAddr, nil, eoaExecCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	require.Equal(t, 0, threeIOTX.Cmp(readBalance(t, sm, eoaRecipient)))

	// 7. Live Quarantine Circuit-Breaker + Keyless-Lossless Rotation:
	//    Quarantine ABC on 0x670001 -> ABC executeWithCipher immediately reverts ->
	//    rotateCipher with SLH-DSA-SHA2-192s (0x0012) to ML-DSA-44 ->
	//    next ERC-20 transfer signed by ML-DSA-44 succeeds from the SAME 0xAccount address!
	getSchemeCall, err := bunkernet.PackRegistryCall("getScheme", abcSchemeID)
	require.NoError(t, err)
	schemeOut := readEVMContract(t, sm, g, height, supplier, bunkernet.AddrCipherRegistry, getSchemeCall, snapshotFn)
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

	reason := crypto.Keccak256Hash([]byte("abc-missing-key-binding-broken"))
	qDeadline := height + 10
	qDigest := bunkernet.QuarantineDigest(
		bunkernet.BunkerNetEVMChainID,
		bunkernet.SchemeRecord{SchemeId: recStruct.SchemeId, CodeHash: recStruct.CodeHash},
		epoch,
		setHash,
		0,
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
	quarantineCall, err := bunkernet.PackRegistryCall("quarantineScheme", abcSchemeID, epoch, setHash, uint64(0), qDeadline, reason, qSigs)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, bunkernet.AddrCipherRegistry, nil, quarantineCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// ABC-signed executeWithCipher must now revert immediately!
	sig2Valid := abcSignTest(abcSecret, abcPK, digest2[:])
	exec2ABC, err := account.PackExecuteWithCipher(recipient, unit.ConvertIotxToRau(1), nil, 0, sig2Valid)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, exec2ABC, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), receipt.Status)

	// Rotate 0xAccount from quarantined ABC to ML-DSA-44 using SLH-DSA-SHA2-192s (0x0012).
	mldsaSeed := []byte("user-mldsa44-rotation-seed-01")
	mldsaPK, err := mldsaDesc.PublicKey(mldsaSeed)
	require.NoError(t, err)

	rotDigest := account.RotateDigest(bunkernet.BunkerNetEVMChainID, acctAddr, 2, mldsaSchemeID, mldsaPK, 0)
	slhRotSig, err := slhKey.SignDeterministic(nil, rotDigest[:])
	require.NoError(t, err)
	rotCall, err := account.PackRotateCipher(mldsaSchemeID, mldsaPK, 0, slhPK, slhRotSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, rotCall, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	// Execute next ERC-20 transfer(bob, 150) signed with ML-DSA-44 through RV64IM from the SAME 0xAccount!
	transfer2Data, err := erc20ABI.Pack("transfer", bob, big.NewInt(150))
	require.NoError(t, err)
	digest3, err := account.IntentDigest(bunkernet.BunkerNetEVMChainID, acctAddr, erc20Addr, big.NewInt(0), transfer2Data, 3, 0)
	require.NoError(t, err)
	_, mldsaSig, err := mldsaDesc.Sign(mldsaSeed, digest3)
	require.NoError(t, err)
	exec3ML, err := account.PackExecuteWithCipher(erc20Addr, big.NewInt(0), transfer2Data, 0, mldsaSig)
	require.NoError(t, err)
	_, receipt = execPrecompileTx(t, sm, g, height, relayer, acctAddr, nil, exec3ML, snapshotFn)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_Success), receipt.Status)

	balOut = readEVMContract(t, sm, g, height, relayer, erc20Addr, balCallBob, snapshotFn)
	require.Equal(t, big.NewInt(400), new(big.Int).SetBytes(balOut))
	balOut = readEVMContract(t, sm, g, height, relayer, erc20Addr, balCallAcct, snapshotFn)
	require.Equal(t, big.NewInt(600), new(big.Int).SetBytes(balOut))
}
