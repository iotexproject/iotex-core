// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bc

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/grpc-ecosystem/go-grpc-middleware/util/metautils"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/state"
)

const xmssH16TotalLeaves = uint64(1 << 16)

// Multi-language support
var (
	_bcCandGuardCmdShorts = map[config.Language]string{
		config.English: "Get IIP-66 candidate guard, subtree certs, and consensus cursor",
		config.Chinese: "读取 IIP-66 候选人守护状态、子树证书与共识游标",
	}
	_bcEpochCheckpointCmdShorts = map[config.Language]string{
		config.English: "Get IIP-66 epoch finality checkpoint",
		config.Chinese: "读取 IIP-66 纪元终局性检查点",
	}
)

var (
	_bcCandGuardHeight       uint64
	_bcEpochCheckpointHeight uint64
)

var _bcCandGuardCmd = &cobra.Command{
	Use:   "candguard CANDIDATE [--height HEIGHT]",
	Short: config.TranslateInLang(_bcCandGuardCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return output.PrintError(showBCCandGuard(args[0], _bcCandGuardHeight))
	},
}

var _bcEpochCheckpointCmd = &cobra.Command{
	Use:   "epochcheckpoint EPOCH [--height HEIGHT]",
	Short: config.TranslateInLang(_bcEpochCheckpointCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		err := func() error {
			epoch, err := strconv.ParseUint(args[0], 10, 64)
			if err != nil {
				return output.NewError(output.ConvertError, "invalid epoch number", err)
			}
			return showBCEpochCheckpoint(epoch, _bcEpochCheckpointHeight)
		}()
		return output.PrintError(err)
	},
}

func init() {
	_bcCandGuardCmd.Flags().Uint64Var(&_bcCandGuardHeight, "height", 0, "block height to query at (default: tip)")
	_bcEpochCheckpointCmd.Flags().Uint64Var(&_bcEpochCheckpointHeight, "height", 0, "block height to query at (default: tip)")
}

func interpretReadStateError(err error) (bool, error) {
	if sta, ok := status.FromError(err); ok {
		// coreService.ReadState maps all core.readState errors to codes.NotFound;
		// only treat explicit ErrStateNotExist as absent record.
		if sta.Code() == codes.NotFound && strings.Contains(sta.Message(), state.ErrStateNotExist.Error()) {
			return false, nil
		}
		return false, output.NewError(output.APIError, sta.Message(), nil)
	}
	return false, output.NewError(output.NetworkError, "failed to invoke ReadState api", err)
}

// ReadRawStakingState invokes ReadState on the staking protocol with raw method/arg bytes.
// Missing state returns (nil, 0, false, nil).
func ReadRawStakingState(method string, arg []byte, height uint64) ([]byte, uint64, bool, error) {
	req := &iotexapi.ReadStateRequest{
		ProtocolID: []byte("staking"),
		MethodName: []byte(method),
		Arguments:  [][]byte{arg},
	}
	if height > 0 {
		req.Height = strconv.FormatUint(height, 10)
	}
	conn, err := util.ConnectToEndpoint(config.ReadConfig.SecureConnect && !config.Insecure)
	if err != nil {
		return nil, 0, false, output.NewError(output.NetworkError, "failed to connect to endpoint", err)
	}
	defer conn.Close()
	ctx := context.Background()
	if jwtMD, err := util.JwtAuth(); err == nil {
		ctx = metautils.NiceMD(jwtMD).ToOutgoing(ctx)
	}
	resp, err := iotexapi.NewAPIServiceClient(conn).ReadState(ctx, req)
	if err != nil {
		found, interpreted := interpretReadStateError(err)
		return nil, 0, found, interpreted
	}
	return resp.GetData(), resp.GetBlockIdentifier().GetHeight(), true, nil
}

// GetCandidateByQuery resolves an io1..., 0x..., or candidate name to CandidateV2 at height (0=tip).
func GetCandidateByQuery(query string, height uint64) (*iotextypes.CandidateV2, uint64, error) {
	trimmed := strings.TrimSpace(query)
	var ioAddr string
	if strings.HasPrefix(trimmed, "io1") {
		if _, err := address.FromString(trimmed); err == nil {
			ioAddr = trimmed
		}
	} else if strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X") {
		if raw, err := hex.DecodeString(trimmed[2:]); err == nil && len(raw) == 20 {
			if a, err := address.FromBytes(raw); err == nil {
				ioAddr = a.String()
			}
		}
	}
	out := &iotextypes.CandidateV2{}
	var h uint64
	var err error
	if ioAddr != "" {
		h, err = ReadStakingData(iotexapi.ReadStakingDataMethod_CANDIDATE_BY_ADDRESS, &iotexapi.ReadStakingDataRequest{
			Request: &iotexapi.ReadStakingDataRequest_CandidateByAddress_{
				CandidateByAddress: &iotexapi.ReadStakingDataRequest_CandidateByAddress{
					OwnerAddr: ioAddr,
					Id:        ioAddr,
				},
			},
		}, height, out)
	} else {
		h, err = ReadStakingData(iotexapi.ReadStakingDataMethod_CANDIDATE_BY_NAME, &iotexapi.ReadStakingDataRequest{
			Request: &iotexapi.ReadStakingDataRequest_CandidateByName_{
				CandidateByName: &iotexapi.ReadStakingDataRequest_CandidateByName{CandName: trimmed},
			},
		}, height, out)
	}
	if err != nil {
		return nil, 0, err
	}
	if out.GetName() == "" && out.GetOwnerAddress() == "" && out.GetId() == "" {
		return nil, 0, output.NewError(output.APIError, fmt.Sprintf("candidate %q not found", query), nil)
	}
	return out, h, nil
}

// GetCandidateGuard reads CandidateGuardRecord for candidate arg at height (0=tip).
func GetCandidateGuard(arg string, height uint64) (*staking.CandidateGuardRecord, uint64, bool, error) {
	data, h, found, err := ReadRawStakingState(staking.ReadMethodCandidateGuard, []byte(arg), height)
	if err != nil || !found {
		return nil, h, found, err
	}
	var rec staking.CandidateGuardRecord
	if err := rec.Deserialize(data); err != nil {
		return nil, h, false, output.NewError(output.SerializationError, "failed to deserialize CandidateGuard", err)
	}
	return &rec, h, true, nil
}

// GetCandidateSubtreeCerts reads all registered StoredSubtreeCerts for candidate arg at height (0=tip).
func GetCandidateSubtreeCerts(arg string, height uint64) ([]staking.StoredSubtreeCert, uint64, error) {
	data, h, found, err := ReadRawStakingState(staking.ReadMethodCandidateSubtreeCerts, []byte(arg), height)
	if err != nil || !found || len(data) == 0 {
		return nil, h, err
	}
	certs, err := staking.DecodeSubtreeCertList(data)
	if err != nil {
		return nil, h, output.NewError(output.SerializationError, "failed to decode CandidateSubtreeCerts", err)
	}
	return certs, h, nil
}

// GetConsensusCursor reads ConsensusCursorRecord for candidate arg at height (0=tip).
func GetConsensusCursor(arg string, height uint64) (*staking.ConsensusCursorRecord, uint64, bool, error) {
	data, h, found, err := ReadRawStakingState(staking.ReadMethodConsensusCursor, []byte(arg), height)
	if err != nil || !found {
		return nil, h, found, err
	}
	var rec staking.ConsensusCursorRecord
	if err := rec.Deserialize(data); err != nil {
		return nil, h, false, output.NewError(output.SerializationError, "failed to deserialize ConsensusCursor", err)
	}
	return &rec, h, true, nil
}

// GetEpochCheckpoint reads StoredEpochCheckpoint for epoch at height (0=tip).
func GetEpochCheckpoint(epoch, height uint64) (*qcon.EpochFinalityCheckpoint, uint64, bool, error) {
	data, h, found, err := ReadRawStakingState(staking.ReadMethodEpochCheckpoint, binary.BigEndian.AppendUint64(nil, epoch), height)
	if err != nil || !found {
		return nil, h, found, err
	}
	var stored staking.StoredEpochCheckpoint
	if err := stored.Deserialize(data); err != nil {
		return nil, h, false, output.NewError(output.SerializationError, "failed to deserialize StoredEpochCheckpoint", err)
	}
	var cp qcon.EpochFinalityCheckpoint
	if err := cp.UnmarshalBinary(stored.Checkpoint); err != nil {
		return nil, h, false, output.NewError(output.SerializationError, "failed to unmarshal EpochFinalityCheckpoint", err)
	}
	return &cp, h, true, nil
}

type candGuardCertView struct {
	CertID     string `json:"certId"`
	Role       uint8  `json:"role"`
	Generation uint64 `json:"generation"`
	Sequence   uint64 `json:"sequence"`
	StartEpoch uint64 `json:"startEpoch"`
	EndEpoch   uint64 `json:"endEpoch"`
	XMSSPubKey string `json:"xmssPubKey"`
}

type candGuardCursorView struct {
	HighestSubtreeSeq      uint64 `json:"highestSubtreeSeq"`
	CertID                 string `json:"certId"`
	HasFinalizedLeaf       bool   `json:"hasFinalizedLeaf"`
	LastFinalizedLeafIndex uint32 `json:"lastFinalizedLeafIndex"`
	RemainingLeaves        uint64 `json:"remainingLeaves"`
}

type candGuardRoutingView struct {
	RewardAddress          string `json:"rewardAddress"`
	BlockCommissionBps     uint32 `json:"blockCommissionBps"`
	EpochCommissionBps     uint32 `json:"epochCommissionBps"`
	AutoDeposit            bool   `json:"autoDeposit"`
	AutoDepositBucketIndex uint64 `json:"autoDepositBucketIndex,omitempty"`
}

type candGuardView struct {
	Query                     string                `json:"query"`
	Height                    uint64                `json:"height"`
	CandidateID               string                `json:"candidateId,omitempty"`
	Name                      string                `json:"name,omitempty"`
	Owner                     string                `json:"owner,omitempty"`
	Guarded                   bool                  `json:"guarded"`
	RootAlg                   string                `json:"rootAlg,omitempty"`
	RootPubKey                string                `json:"rootPubKey,omitempty"`
	SubRootAlg                string                `json:"subRootAlg,omitempty"`
	ConsensusSubRootPK        string                `json:"consensusSubRootPK,omitempty"`
	Generation                uint64                `json:"generation,omitempty"`
	Nonce                     uint64                `json:"nonce,omitempty"`
	MinSubtreeSeqFloor        uint64                `json:"minSubtreeSeqFloor,omitempty"`
	BoundHeight               uint64                `json:"boundHeight,omitempty"`
	RewardRoutingLocked       bool                  `json:"rewardRoutingLocked,omitempty"`
	Routing                   *candGuardRoutingView `json:"routing,omitempty"`
	ProtectedSelfStakeBuckets []uint64              `json:"protectedSelfStakeBuckets,omitempty"`
	SubtreeCerts              []candGuardCertView   `json:"subtreeCerts,omitempty"`
	Cursor                    *candGuardCursorView  `json:"cursor,omitempty"`
}

func buildCandGuardView(query string, readHeight uint64, cand *iotextypes.CandidateV2, guard *staking.CandidateGuardRecord, certs []staking.StoredSubtreeCert, cursor *staking.ConsensusCursorRecord) *candGuardView {
	v := &candGuardView{
		Query:  query,
		Height: readHeight,
	}
	if cand != nil {
		v.CandidateID = cand.GetId()
		if v.CandidateID == "" {
			v.CandidateID = cand.GetOwnerAddress()
		}
		v.Name = cand.GetName()
		v.Owner = cand.GetOwnerAddress()
	}
	if guard != nil && guard.IsGuarded() {
		v.Guarded = true
		v.RootAlg = pqcrypto.AlgID(guard.RootAlgID).String()
		v.RootPubKey = hex.EncodeToString(guard.RootPubKey)
		if len(guard.ConsensusSubRootPK) > 0 {
			v.SubRootAlg = pqcrypto.AlgID(guard.SubRootAlgID).String()
			v.ConsensusSubRootPK = hex.EncodeToString(guard.ConsensusSubRootPK)
		}
		v.Generation = guard.Generation
		v.Nonce = guard.Nonce
		v.MinSubtreeSeqFloor = guard.MinSubtreeSeqFloor
		v.BoundHeight = guard.BoundHeight
		v.RewardRoutingLocked = guard.RewardRoutingLocked
		v.ProtectedSelfStakeBuckets = append([]uint64(nil), guard.ProtectedSelfStakeBuckets...)
		if guard.Routing != nil {
			rewStr := hex.EncodeToString(guard.Routing.RewardAddress)
			if a, err := address.FromBytes(guard.Routing.RewardAddress); err == nil {
				rewStr = a.String()
			}
			v.Routing = &candGuardRoutingView{
				RewardAddress:          rewStr,
				BlockCommissionBps:     guard.Routing.BlockCommissionBps,
				EpochCommissionBps:     guard.Routing.EpochCommissionBps,
				AutoDeposit:            guard.Routing.AutoDeposit,
				AutoDepositBucketIndex: guard.Routing.AutoDepositBucketIndex,
			}
		}
	}
	for _, sc := range certs {
		parsed, err := candguard.ParseCertificate(sc.Certificate)
		if err != nil {
			continue
		}
		v.SubtreeCerts = append(v.SubtreeCerts, candGuardCertView{
			CertID:     hex.EncodeToString(parsed.ID[:]),
			Role:       parsed.Role,
			Generation: parsed.Generation,
			Sequence:   parsed.Sequence,
			StartEpoch: parsed.StartEpoch,
			EndEpoch:   parsed.EndEpoch,
			XMSSPubKey: hex.EncodeToString(parsed.PublicKey),
		})
	}
	if cursor != nil {
		rem := xmssH16TotalLeaves
		if cursor.HasFinalizedLeaf {
			used := uint64(cursor.LastFinalizedLeafIndex) + 1
			if used >= xmssH16TotalLeaves {
				rem = 0
			} else {
				rem = xmssH16TotalLeaves - used
			}
		}
		v.Cursor = &candGuardCursorView{
			HighestSubtreeSeq:      cursor.HighestSubtreeSeq,
			CertID:                 hex.EncodeToString(cursor.CertID[:]),
			HasFinalizedLeaf:       cursor.HasFinalizedLeaf,
			LastFinalizedLeafIndex: cursor.LastFinalizedLeafIndex,
			RemainingLeaves:        rem,
		}
	}
	return v
}

func (v *candGuardView) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, v)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "candidate %s at height %d: guarded=%v\n", v.Query, v.Height, v.Guarded)
	if v.CandidateID != "" {
		fmt.Fprintf(&b, "  candidateID:      %s (name: %s, owner: %s)\n", v.CandidateID, v.Name, v.Owner)
	}
	if v.Guarded {
		fmt.Fprintf(&b, "  rootKey:          %s %s\n", v.RootAlg, v.RootPubKey)
		if v.ConsensusSubRootPK != "" {
			fmt.Fprintf(&b, "  subRootKey:       %s %s\n", v.SubRootAlg, v.ConsensusSubRootPK)
		}
		fmt.Fprintf(&b, "  gen/nonce/floor:  %d / %d / %d (bound at %d)\n", v.Generation, v.Nonce, v.MinSubtreeSeqFloor, v.BoundHeight)
		fmt.Fprintf(&b, "  routingLocked:    %v\n", v.RewardRoutingLocked)
		if v.Routing != nil {
			fmt.Fprintf(&b, "  routing:          reward=%s blockBps=%d epochBps=%d autoDeposit=%v(%d)\n",
				v.Routing.RewardAddress, v.Routing.BlockCommissionBps, v.Routing.EpochCommissionBps, v.Routing.AutoDeposit, v.Routing.AutoDepositBucketIndex)
		}
		if len(v.ProtectedSelfStakeBuckets) > 0 {
			fmt.Fprintf(&b, "  selfStakeBuckets: %v\n", v.ProtectedSelfStakeBuckets)
		}
	}
	fmt.Fprintf(&b, "  subtreeCerts:     %d\n", len(v.SubtreeCerts))
	for _, c := range v.SubtreeCerts {
		fmt.Fprintf(&b, "    - seq=%d gen=%d role=%d epochs=%d..%d certID=%s\n",
			c.Sequence, c.Generation, c.Role, c.StartEpoch, c.EndEpoch, c.CertID)
	}
	if v.Cursor != nil {
		fmt.Fprintf(&b, "  consensusCursor:  seq=%d certID=%s hasLeaf=%v lastLeaf=%d remaining=%d/%d\n",
			v.Cursor.HighestSubtreeSeq, v.Cursor.CertID, v.Cursor.HasFinalizedLeaf, v.Cursor.LastFinalizedLeafIndex, v.Cursor.RemainingLeaves, xmssH16TotalLeaves)
	} else {
		fmt.Fprintf(&b, "  consensusCursor:  <none>\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func showBCCandGuard(query string, height uint64) error {
	cand, candH, _ := GetCandidateByQuery(query, height)
	guardArg := query
	if cand != nil {
		if cand.GetId() != "" {
			guardArg = cand.GetId()
		} else if cand.GetOwnerAddress() != "" {
			guardArg = cand.GetOwnerAddress()
		}
	}
	guard, gh, _, err := GetCandidateGuard(guardArg, height)
	if err != nil {
		return err
	}
	certs, ch, err := GetCandidateSubtreeCerts(guardArg, height)
	if err != nil {
		return err
	}
	cursor, curH, _, err := GetConsensusCursor(guardArg, height)
	if err != nil {
		return err
	}
	readH := gh
	if readH == 0 {
		readH = ch
	}
	if readH == 0 {
		readH = curH
	}
	if readH == 0 {
		readH = candH
	}
	view := buildCandGuardView(query, readH, cand, guard, certs, cursor)
	fmt.Println(view.String())
	return nil
}

type checkpointSignerView struct {
	CandidateID string `json:"candidateId"`
	Generation  uint64 `json:"generation"`
}

type epochCheckpointView struct {
	EpochNum               uint64                 `json:"epochNum"`
	Height                 uint64                 `json:"height"`
	Found                  bool                   `json:"found"`
	TerminalHeight         uint64                 `json:"terminalHeight,omitempty"`
	TerminalBlockHash      string                 `json:"terminalBlockHash,omitempty"`
	EpochStateCommitment   string                 `json:"epochStateCommitment,omitempty"`
	NextEpochCommitteeRoot string                 `json:"nextEpochCommitteeRoot,omitempty"`
	SignerCount            int                    `json:"signerCount,omitempty"`
	Signers                []checkpointSignerView `json:"signers,omitempty"`
}

func buildEpochCheckpointView(epoch, readHeight uint64, cp *qcon.EpochFinalityCheckpoint) *epochCheckpointView {
	v := &epochCheckpointView{
		EpochNum: epoch,
		Height:   readHeight,
		Found:    cp != nil,
	}
	if cp != nil {
		v.TerminalHeight = cp.TerminalHeight
		v.TerminalBlockHash = hex.EncodeToString(cp.TerminalBlockHash[:])
		v.EpochStateCommitment = hex.EncodeToString(cp.EpochStateCommitment[:])
		v.NextEpochCommitteeRoot = hex.EncodeToString(cp.NextEpochCommitteeRoot[:])
		v.SignerCount = len(cp.Signers)
		for _, s := range cp.Signers {
			cidStr := hex.EncodeToString(s.CandidateID[:])
			if a, err := address.FromBytes(s.CandidateID[:]); err == nil {
				cidStr = a.String()
			}
			v.Signers = append(v.Signers, checkpointSignerView{
				CandidateID: cidStr,
				Generation:  s.Generation,
			})
		}
	}
	return v
}

func (v *epochCheckpointView) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, v)
	}
	if !v.Found {
		return fmt.Sprintf("epoch checkpoint %d: not found", v.EpochNum)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "epoch checkpoint %d (queried at height %d):\n", v.EpochNum, v.Height)
	fmt.Fprintf(&b, "  terminalHeight:         %d\n", v.TerminalHeight)
	fmt.Fprintf(&b, "  terminalBlockHash:      %s\n", v.TerminalBlockHash)
	fmt.Fprintf(&b, "  epochStateCommitment:   %s\n", v.EpochStateCommitment)
	fmt.Fprintf(&b, "  nextEpochCommitteeRoot: %s\n", v.NextEpochCommitteeRoot)
	fmt.Fprintf(&b, "  signers (%d):\n", v.SignerCount)
	for _, s := range v.Signers {
		fmt.Fprintf(&b, "    - %s (gen %d)\n", s.CandidateID, s.Generation)
	}
	return strings.TrimRight(b.String(), "\n")
}

func showBCEpochCheckpoint(epoch, height uint64) error {
	cp, readH, found, err := GetEpochCheckpoint(epoch, height)
	if err != nil {
		return err
	}
	if !found {
		view := buildEpochCheckpointView(epoch, readH, nil)
		fmt.Println(view.String())
		return nil
	}
	view := buildEpochCheckpointView(epoch, readH, cp)
	fmt.Println(view.String())
	return nil
}
