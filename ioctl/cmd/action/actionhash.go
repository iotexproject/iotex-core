// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"math/big"
	"strconv"

	"github.com/grpc-ecosystem/go-grpc-middleware/util/metautils"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	protoV1 "google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/alias"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// Multi-language support
var (
	_hashCmdShorts = map[config.Language]string{
		config.English: "Get action by hash",
		config.Chinese: "依据哈希值，获取交易",
	}
	_hashCmdUses = map[config.Language]string{
		config.English: "hash ACTION_HASH",
		config.Chinese: "hash 交易哈希",
	}
)

// _actionHashCmd represents the action hash command
var _actionHashCmd = &cobra.Command{
	Use:   config.TranslateInLang(_hashCmdUses, config.UILanguage),
	Short: config.TranslateInLang(_hashCmdShorts, config.UILanguage),
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		err := getActionByHash(args)
		return output.PrintError(err)
	},
}

type actionState int

const (
	// Pending action is in the action pool but not executed by blockchain
	Pending actionState = iota
	// Executed action has been run and recorded on blockchain
	Executed
)

type actionMessage struct {
	State   actionState          `json:"state"`
	Proto   *iotexapi.ActionInfo `json:"proto"`
	Receipt *iotextypes.Receipt  `json:"receipt"`
}

func (m *actionMessage) String() string {
	if output.Format == "" {
		message, err := printAction(m.Proto)
		if err != nil {
			log.Panic(err.Error())
		}
		if m.State == Pending {
			message += "\n#This action is pending"
		} else {
			message += "\n#This action has been written on blockchain\n\n" + printReceiptProto(m.Receipt)
		}
		return message
	}
	return output.FormatString(output.Result, m)
}

// getActionByHash gets action of IoTeX Blockchain by hash
func getActionByHash(args []string) error {
	hash := args[0]
	conn, err := util.ConnectToEndpoint(config.ReadConfig.SecureConnect && !config.Insecure)
	if err != nil {
		return output.NewError(output.NetworkError, "failed to connect to endpoint", err)
	}
	defer conn.Close()
	cli := iotexapi.NewAPIServiceClient(conn)
	ctx := context.Background()

	jwtMD, err := util.JwtAuth()
	if err == nil {
		ctx = metautils.NiceMD(jwtMD).ToOutgoing(ctx)
	}

	// search action on blockchain
	requestGetAction := iotexapi.GetActionsRequest{
		Lookup: &iotexapi.GetActionsRequest_ByHash{
			ByHash: &iotexapi.GetActionByHashRequest{
				ActionHash:   hash,
				CheckPending: false,
			},
		},
	}
	response, err := cli.GetActions(ctx, &requestGetAction)
	if err != nil {
		sta, ok := status.FromError(err)
		if ok {
			return output.NewError(output.APIError, sta.Message(), nil)
		}
		return output.NewError(output.NetworkError, "failed to invoke GetActions api", err)
	}
	if len(response.ActionInfo) == 0 {
		return output.NewError(output.APIError, "no action info returned", nil)
	}
	message := actionMessage{Proto: response.ActionInfo[0]}

	requestGetReceipt := &iotexapi.GetReceiptByActionRequest{ActionHash: hash}
	responseReceipt, err := cli.GetReceiptByAction(ctx, requestGetReceipt)
	if err != nil {
		sta, ok := status.FromError(err)
		if ok && sta.Code() == codes.NotFound {
			message.State = Pending
		} else if ok {
			return output.NewError(output.APIError, sta.Message(), nil)
		}
		return output.NewError(output.NetworkError, "failed to invoke GetReceiptByAction api", err)
	}
	message.State = Executed
	message.Receipt = responseReceipt.ReceiptInfo.Receipt
	fmt.Println(message.String())
	return nil
}

func printAction(actionInfo *iotexapi.ActionInfo) (string, error) {
	result, err := printActionProto(actionInfo.Action)
	if err != nil {
		return "", err
	}
	if actionInfo.Timestamp != nil {
		if err := actionInfo.Timestamp.CheckValid(); err != nil {
			return "", err
		}
		ts := actionInfo.Timestamp.AsTime()
		result += fmt.Sprintf("timeStamp: %d\n", ts.Unix())
		result += fmt.Sprintf("blkHash: %s\n", actionInfo.BlkHash)
	}
	result += fmt.Sprintf("actHash: %s\n", actionInfo.ActHash)
	return result, nil
}

func printActionProto(act *iotextypes.Action) (string, error) {
	pubKey, err := crypto.BytesToPublicKey(act.SenderPubKey)
	if err != nil {
		return "", output.NewError(output.ConvertError, "failed to convert public key from bytes", err)
	}
	senderAddress := pubKey.Address()
	if senderAddress == nil {
		return "", output.NewError(output.ConvertError, "failed to convert bytes into address", nil)
	}
	//ioctl action should display IOTX unit instead Raul
	core := act.Core
	result := fmt.Sprintf("\nversion: %d  ", core.GetVersion()) +
		fmt.Sprintf("txType: %d  ", core.GetTxType()) +
		fmt.Sprintf("nonce: %d  ", core.GetNonce()) +
		fmt.Sprintf("gasLimit: %d  ", core.GasLimit) +
		fmt.Sprintf("chainID: %d  ", core.GetChainID()) +
		fmt.Sprintf("encoding: %d\n", act.GetEncoding()) +
		fmt.Sprintf("senderAddress: %s %s\n", senderAddress.String(),
			Match(senderAddress.String(), "address"))
	if len(core.GasPrice) > 0 {
		gasPriceUnitIOTX, err := util.StringToIOTX(core.GasPrice)
		if err != nil {
			return "", output.NewError(output.ConfigError, "failed to convert string to IOTX", err)
		}
		result += fmt.Sprintf("gasPrice: %s IOTX \n", gasPriceUnitIOTX)
	}
	if len(core.GetGasFeeCap()) > 0 {
		feeCapIOTX, err := util.StringToIOTX(core.GetGasFeeCap())
		if err != nil {
			return "", output.NewError(output.ConfigError, "failed to convert string to IOTX", err)
		}
		tipCapIOTX, err := util.StringToIOTX(core.GetGasTipCap())
		if err != nil {
			return "", output.NewError(output.ConfigError, "failed to convert string to IOTX", err)
		}
		result += fmt.Sprintf("gasFeeCap: %s IOTX ", feeCapIOTX) +
			fmt.Sprintf("gasTipCap: %s IOTX \n", tipCapIOTX)
	}
	if len(core.GetAccessList()) > 0 {
		result += "accessList: <\n"
		for _, access := range core.GetAccessList() {
			result += fmt.Sprintf("  address: %s %s\n", access.Address,
				Match(access.Address, "address"))
			result += "  storageKeys: <\n"
			for _, key := range access.StorageKeys {
				result += fmt.Sprintf("    %s\n", key)
			}
			result += "  >\n"
		}
		result += ">\n"
	}
	if core.BlobTxData != nil {
		result += fmt.Sprintf("blob hashes: <\n")
		for _, hash := range core.BlobTxData.BlobHashes {
			result += fmt.Sprintf("  %x\n", hash)
		}
		result += ">\n"
	}

	switch {
	case core.GetTransfer() != nil:
		transfer := core.GetTransfer()
		amount, err := util.StringToIOTX(transfer.Amount)
		if err != nil {
			return "", output.NewError(output.ConvertError, "failed to convert string into IOTX amount", err)
		}
		result += "transfer: <\n" +
			fmt.Sprintf("  recipient: %s %s\n", transfer.Recipient,
				Match(transfer.Recipient, "address")) +
			fmt.Sprintf("  amount: %s IOTX\n", amount)
		if len(transfer.Payload) != 0 {
			result += fmt.Sprintf("  payload: %s\n", transfer.Payload)
		}
		result += ">\n"
	case core.GetExecution() != nil:
		execution := core.GetExecution()
		result += "execution: <\n" +
			fmt.Sprintf("  contract: %s %s\n", execution.Contract,
				Match(execution.Contract, "address"))
		if execution.Amount != "0" {
			amount, err := util.StringToIOTX(execution.Amount)
			if err != nil {
				return "", output.NewError(output.ConvertError, "failed to convert string into IOTX amount", err)
			}
			result += fmt.Sprintf("  amount: %s IOTX\n", amount)
		}
		result += fmt.Sprintf("  data: %x\n", execution.Data) + ">\n"
	case core.GetPutPollResult() != nil:
		putPollResult := core.GetPutPollResult()
		result += "putPollResult: <\n" +
			fmt.Sprintf("  height: %d\n", putPollResult.Height) +
			"  candidates: <\n"
		for _, candidate := range putPollResult.Candidates.Candidates {
			result += "    candidate: <\n" +
				fmt.Sprintf("      address: %s\n", candidate.Address)
			votes := big.NewInt(0).SetBytes(candidate.Votes)
			result += fmt.Sprintf("      votes: %s\n", votes.String()) +
				fmt.Sprintf("      rewardAdress: %s\n", candidate.RewardAddress) +
				"    >\n"
		}
		result += "  >\n" +
			">\n"
	case core.GetBindBucketGuard() != nil:
		b := core.GetBindBucketGuard()
		result += "bindBucketGuard: <\n" +
			fmt.Sprintf("  bucketIndex: %d\n", b.GetBucketIndex()) +
			fmt.Sprintf("  algID: %d (%s)\n", b.GetAlgID(), pqcrypto.AlgID(b.GetAlgID())) +
			fmt.Sprintf("  publicKey: %x\n", b.GetPublicKey()) +
			fmt.Sprintf("  acceptSig: %s\n", sigDigest(b.GetAcceptSig())) +
			">\n"
	case core.GetGuardedBucketOp() != nil:
		result += printGuardedBucketOp(core.GetGuardedBucketOp())
	case core.GetBindCandidateGuard() != nil:
		result += printBindCandidateGuard(core.GetBindCandidateGuard())
	case core.GetGuardedCandidateOp() != nil:
		result += printGuardedCandidateOp(core.GetGuardedCandidateOp())
	case core.GetSubmitEpochCheckpoint() != nil:
		cp := core.GetSubmitEpochCheckpoint().GetCheckpoint()
		result += fmt.Sprintf("submitEpochCheckpoint: <\n  checkpoint: %s\n>\n", sigDigest(cp))
	default:
		bs, _ := protoV1.Marshal(core)
		result += string(bs)
	}
	result += fmt.Sprintf("senderPubKey: %x\n", act.SenderPubKey) +
		fmt.Sprintf("signature: %x\n", act.Signature)

	return result, nil
}

// sigDigest describes a post-quantum signature (16 KB for SLH-DSA-SHA2-192s)
// by its size and SHA-256 instead of dumping it.
func sigDigest(sig []byte) string {
	if len(sig) == 0 {
		return "<none>"
	}
	return fmt.Sprintf("<%d bytes, sha256 %x>", len(sig), sha256.Sum256(sig))
}

func printGuardedBucketOp(m *iotextypes.GuardedBucketOp) string {
	addr := func(b []byte) string {
		a, err := address.FromBytes(b)
		if err != nil {
			return fmt.Sprintf("%x", b)
		}
		return a.String()
	}
	result := "guardedBucketOp: <\n" +
		fmt.Sprintf("  bucketIndex: %d\n", m.GetBucketIndex()) +
		fmt.Sprintf("  op: %d (%s)\n", m.GetOp(), bucketguard.Op(m.GetOp())) +
		fmt.Sprintf("  generation: %d\n", m.GetGeneration()) +
		fmt.Sprintf("  nonce: %d\n", m.GetNonce()) +
		fmt.Sprintf("  deadline: %d\n", m.GetDeadline()) +
		fmt.Sprintf("  anchorHeight: %d\n", m.GetAnchorHeight()) +
		fmt.Sprintf("  anchorHash: %x\n", m.GetAnchorHash())
	if len(m.GetSponsor()) > 0 {
		result += fmt.Sprintf("  sponsor: %s\n", addr(m.GetSponsor()))
	}
	if len(m.GetRecipient()) > 0 {
		result += fmt.Sprintf("  recipient: %s\n", addr(m.GetRecipient()))
	}
	if len(m.GetNewOwner()) > 0 {
		result += fmt.Sprintf("  newOwner: %s\n", addr(m.GetNewOwner()))
	}
	if m.GetCandidateName() != "" {
		result += fmt.Sprintf("  candidateName: %s\n", m.GetCandidateName()) +
			fmt.Sprintf("  expectedCandidateID: %s\n", addr(m.GetExpectedCandidateID()))
	}
	if m.GetDuration() != 0 || m.GetAutoStake() {
		result += fmt.Sprintf("  duration: %d\n", m.GetDuration()) +
			fmt.Sprintf("  autoStake: %v\n", m.GetAutoStake())
	}
	if ng := m.GetNewGuard(); ng != nil {
		result += "  newGuard: <\n" +
			fmt.Sprintf("    algID: %d (%s)\n", ng.GetAlgID(), pqcrypto.AlgID(ng.GetAlgID())) +
			fmt.Sprintf("    publicKey: %x\n", ng.GetPublicKey()) +
			fmt.Sprintf("    acceptSig: %s\n", sigDigest(ng.GetAcceptSig())) +
			"  >\n"
	}
	if m.GetClearGuard() {
		result += "  clearGuard: true\n"
	}
	return result + fmt.Sprintf("  sig: %s\n", sigDigest(m.GetSig())) + ">\n"
}

func printBindCandidateGuard(b *iotextypes.BindCandidateGuard) string {
	cid := fmt.Sprintf("%x", b.GetCandidateID())
	if a, err := address.FromBytes(b.GetCandidateID()); err == nil {
		cid = a.String()
	}
	res := "bindCandidateGuard: <\n" +
		fmt.Sprintf("  candidateID: %s\n", cid) +
		fmt.Sprintf("  rootAlgID: %d (%s)\n", b.GetRootAlgID(), pqcrypto.AlgID(b.GetRootAlgID())) +
		fmt.Sprintf("  rootPubKey: %x\n", b.GetRootPubKey()) +
		fmt.Sprintf("  acceptSig: %s\n", sigDigest(b.GetAcceptSig())) +
		fmt.Sprintf("  rewardRoutingLocked: %v\n", b.GetRewardRoutingLocked())
	if len(b.GetConsensusSubRootPK()) > 0 {
		res += fmt.Sprintf("  subRootAlgID: %d (%s)\n", b.GetSubRootAlgID(), pqcrypto.AlgID(b.GetSubRootAlgID())) +
			fmt.Sprintf("  consensusSubRootPK: %x\n", b.GetConsensusSubRootPK()) +
			fmt.Sprintf("  subRootAcceptSig: %s\n", sigDigest(b.GetSubRootAcceptSig()))
	}
	return res + ">\n"
}

func printGuardedCandidateOp(m *iotextypes.GuardedCandidateOp) string {
	addr := func(b []byte) string {
		if a, err := address.FromBytes(b); err == nil {
			return a.String()
		}
		return fmt.Sprintf("%x", b)
	}
	res := "guardedCandidateOp: <\n" +
		fmt.Sprintf("  candidateID: %s\n", addr(m.GetCandidateID())) +
		fmt.Sprintf("  op: %d\n", m.GetOp()) +
		fmt.Sprintf("  generation: %d\n", m.GetGeneration()) +
		fmt.Sprintf("  nonce: %d\n", m.GetNonce()) +
		fmt.Sprintf("  deadline: %d\n", m.GetDeadline()) +
		fmt.Sprintf("  anchorHeight: %d\n", m.GetAnchorHeight()) +
		fmt.Sprintf("  anchorHash: %x\n", m.GetAnchorHash())
	if len(m.GetSponsor()) > 0 {
		res += fmt.Sprintf("  sponsor: %s\n", addr(m.GetSponsor()))
	}
	if len(m.GetSubtreeCert()) > 0 {
		res += fmt.Sprintf("  subtreeCert: %s\n", sigDigest(m.GetSubtreeCert()))
	}
	if ng := m.GetNewRootGuard(); ng != nil {
		res += fmt.Sprintf("  newRootGuard: <%s %x, acceptSig %s>\n",
			pqcrypto.AlgID(ng.GetRootAlgID()), ng.GetRootPubKey(), sigDigest(ng.GetAcceptSig()))
	}
	return res + fmt.Sprintf("  sig: %s\n", sigDigest(m.GetSig())) + ">\n"
}

func printReceiptProto(receipt *iotextypes.Receipt) string {
	result := fmt.Sprintf("status: %d %s\n", receipt.Status,
		Match(strconv.Itoa(int(receipt.Status)), "status")) +
		fmt.Sprintf("actHash: %x\n", receipt.ActHash) +
		fmt.Sprintf("blkHeight: %d\n", receipt.BlkHeight) +
		fmt.Sprintf("gasConsumed: %d\n", receipt.GasConsumed)
	if receipt.BlobGasUsed > 0 {
		result += fmt.Sprintf("blobGasUsed: %d\n", receipt.BlobGasUsed)
	}
	if len(receipt.BlobGasPrice) > 0 {
		blobGasPrice, err := util.StringToIOTX(receipt.BlobGasPrice)
		if err != nil {
			result += fmt.Sprintf("blobGasPrice: %s \n", receipt.BlobGasPrice)
		} else {
			result += fmt.Sprintf("blobGasPrice: %s IOTX\n", blobGasPrice)
		}
	}
	if len(receipt.EffectiveGasPrice) > 0 {
		effectiveGasPrice, err := util.StringToIOTX(receipt.EffectiveGasPrice)
		if err != nil {
			result += fmt.Sprintf("effectiveGasPrice: %s \n", receipt.EffectiveGasPrice)
		} else {
			result += fmt.Sprintf("effectiveGasPrice: %s IOTX\n", effectiveGasPrice)
		}
	}
	result += printLogs(receipt.Logs)
	if len(receipt.ContractAddress) != 0 {
		result += fmt.Sprintf("\ncontractAddress: %s %s", receipt.ContractAddress,
			Match(receipt.ContractAddress, "address"))
	}
	if len(receipt.Logs) > 0 {
		if index, ok := staking.BucketIndexFromReceiptLog(receipt.Logs[0]); ok {
			result += fmt.Sprintf("\nbucket index: %d", index)
		}
	}
	if receipt.Status == uint64(iotextypes.ReceiptStatus_ErrExecutionReverted) {
		result += fmt.Sprintf("\nexecution revert reason: %s", receipt.ExecutionRevertMsg)
	}
	return result
}

func printLogs(logs []*iotextypes.Log) string {
	result := "logs:<\n"
	for _, l := range logs {
		result += "  <\n" +
			fmt.Sprintf("    contractAddress: %s\n", l.ContractAddress) +
			"    topics:<\n"
		for _, topic := range l.Topics {
			result += fmt.Sprintf("      %s\n", hex.EncodeToString(topic))
		}
		result += "    >\n"
		if len(l.Data) > 0 {
			result += fmt.Sprintf("    data: %s\n", hex.EncodeToString(l.Data))
		}
		result += "  >\n"

	}
	result += ">\n"
	return result
}

// Match returns human readable expression
func Match(in string, matchType string) string {
	switch matchType {
	case "address":
		alias, err := alias.Alias(in)
		if err != nil {
			return ""
		}
		return "(" + alias + ")"
	case "status":
		switch in {
		case "0":
			return "(Failure)"
		case "1":
			return "(Success)"
		case "100":
			return "(Failure : Unknown)"
		case "101":
			return "(Failure : Execution out of gas)"
		case "102":
			return "(Failure : Deployment out of gas - not enough gas to store code)"
		case "103":
			return "(Failure : Max call depth exceeded)"
		case "104":
			return "(Failure : Contract address collision)"
		case "105":
			return "(Failure : No compatible interpreter)"
		case "106":
			return "(Failure : Execution reverted)"
		case "107":
			return "(Failure : Max code size exceeded)"
		case "108":
			return "(Failure : Write protection)"
		case "216":
			return "(Failure : Bucket is guarded)"
		case "217":
			return "(Failure : Bucket is not guarded)"
		case "218":
			return "(Failure : Guard generation, nonce, anchor or deadline mismatch)"
		case "219":
			return "(Failure : Invalid guard signature)"
		case "220":
			return "(Failure : Bucket cannot be guarded)"
		case "221":
			return "(Failure : Candidate does not match the signed identifier)"
		}
	}
	return ""
}
