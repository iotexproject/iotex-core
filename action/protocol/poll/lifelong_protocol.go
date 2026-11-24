// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package poll

import (
	"context"
	"strconv"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/state"
)

type lifeLongDelegatesProtocol struct {
	delegates state.CandidateList
	addr      address.Address
}

// NewLifeLongDelegatesProtocol creates a poll protocol with life long delegates
func NewLifeLongDelegatesProtocol(delegates []genesis.Delegate) Protocol {
	var l state.CandidateList
	for _, delegate := range delegates {
		rewardAddress := delegate.RewardAddr()
		if rewardAddress == nil {
			rewardAddress = delegate.OperatorAddr()
		}
		l = append(l, &state.Candidate{
			Address: delegate.OperatorAddr().String(),
			// TODO: load votes from genesis
			Votes:         delegate.Votes(),
			RewardAddress: rewardAddress.String(),
		})
	}
	h := hash.Hash160b([]byte(_protocolID))
	addr, err := address.FromBytes(h[:])
	if err != nil {
		log.L().Panic("Error when constructing the address of poll protocol", zap.Error(err))
	}
	return &lifeLongDelegatesProtocol{delegates: l, addr: addr}
}

func (p *lifeLongDelegatesProtocol) CreateGenesisStates(
	ctx context.Context,
	sm protocol.StateManager,
) (err error) {
	blkCtx := protocol.MustGetBlockCtx(ctx)
	if blkCtx.BlockHeight != 0 {
		return errors.Errorf("Cannot create genesis state for height %d", blkCtx.BlockHeight)
	}
	log.L().Info("Creating genesis states for lifelong delegates protocol")
	// Genesis states carry no receipt, so freeze logs (which cannot occur at
	// height 1 anyway) are discarded.
	_, err = setCandidates(ctx, sm, nil, p.delegates, uint64(1))
	return err
}

func (p *lifeLongDelegatesProtocol) Handle(ctx context.Context, elp action.Envelope, sm protocol.StateManager) (*action.Receipt, error) {
	if err := validate(ctx, sm, p, elp.Action()); err != nil {
		return nil, err
	}
	return handle(ctx, elp.Action(), sm, nil, p.addr.String())
}

func (p *lifeLongDelegatesProtocol) Validate(ctx context.Context, elp action.Envelope, sr protocol.StateReader) error {
	return validate(ctx, sr, p, elp.Action())
}

func (p *lifeLongDelegatesProtocol) CalculateCandidatesByHeight(ctx context.Context, _ protocol.StateReader, _ uint64) (state.CandidateList, error) {
	return p.delegates, nil
}

func (p *lifeLongDelegatesProtocol) Delegates(ctx context.Context, sr protocol.StateReader) (state.CandidateList, error) {
	return p.readActiveBlockProducers(ctx, sr, false)
}

func (p *lifeLongDelegatesProtocol) NextDelegates(ctx context.Context, sr protocol.StateReader) (state.CandidateList, error) {
	return p.readActiveBlockProducers(ctx, sr, true)
}

func (p *lifeLongDelegatesProtocol) Candidates(ctx context.Context, sr protocol.StateReader) (state.CandidateList, error) {
	return p.delegates, nil
}

func (p *lifeLongDelegatesProtocol) NextCandidates(ctx context.Context, sr protocol.StateReader) (state.CandidateList, error) {
	return p.delegates, nil
}

func (p *lifeLongDelegatesProtocol) CalculateUnproductiveDelegates(
	ctx context.Context,
	sr protocol.StateReader,
) (map[string]uint64, error) {
	return nil, nil
}

func (p *lifeLongDelegatesProtocol) ReadState(
	ctx context.Context,
	sr protocol.StateReader,
	method []byte,
	args ...[]byte,
) ([]byte, uint64, error) {
	height, err := sr.Height()
	if err != nil {
		return nil, uint64(0), err
	}
	switch string(method) {
	case "CandidatesByEpoch":
		bp, err := p.delegates.Serialize()
		return bp, height, err
	case "BlockProducersByEpoch":
		rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
		producers := p.delegates[:min(len(p.delegates), int(rp.NumCandidateDelegates()))]
		bp, err := producers.Serialize()
		return bp, height, err
	case "ActiveBlockProducersByEpoch":
		rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
		epoch := rp.GetEpochNum(height)
		if len(args) > 1 {
			return nil, height, errors.New("invalid number of arguments")
		}
		if len(args) == 1 {
			epoch, err = strconv.ParseUint(string(args[0]), 10, 64)
			if err != nil {
				return nil, height, err
			}
		}
		bp := p.activeBlockProducers(ctx, rp.GetEpochHeight(epoch))
		data, err := bp.Serialize()
		return data, height, err
	case "GetGravityChainStartHeight":
		if len(args) != 1 {
			return nil, uint64(0), errors.Errorf("invalid number of arguments %d", len(args))
		}
		return args[0], height, nil
	default:
		return nil, uint64(0), errors.New("corresponding method isn't found")
	}
}

// Register registers the protocol with a unique ID
func (p *lifeLongDelegatesProtocol) Register(r *protocol.Registry) error {
	return r.Register(_protocolID, p)
}

// ForceRegister registers the protocol with a unique ID and force replacing the previous protocol if it exists
func (p *lifeLongDelegatesProtocol) ForceRegister(r *protocol.Registry) error {
	return r.ForceRegister(_protocolID, p)
}

// Name returns the name of protocol
func (p *lifeLongDelegatesProtocol) Name() string {
	return _protocolID
}

func (p *lifeLongDelegatesProtocol) readActiveBlockProducers(ctx context.Context, sr protocol.StateReader, readFromNext bool) (state.CandidateList, error) {
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	targetHeight, err := sr.Height()
	if err != nil {
		return nil, err
	}
	// make sure it's epochStartHeight
	targetEpochStartHeight := rp.GetEpochHeight(rp.GetEpochNum(targetHeight))
	if readFromNext {
		targetEpochNum := rp.GetEpochNum(targetEpochStartHeight) + 1
		targetEpochStartHeight = rp.GetEpochHeight(targetEpochNum) // next epoch start height
	}
	return p.activeBlockProducers(ctx, targetEpochStartHeight), nil
}

func (p *lifeLongDelegatesProtocol) activeBlockProducers(ctx context.Context, targetEpochStartHeight uint64) state.CandidateList {
	var blockProducerList []string
	rp := rolldpos.MustGetProtocol(protocol.MustGetRegistry(ctx))
	blockProducerMap := make(map[string]*state.Candidate)
	delegates := p.delegates
	if len(p.delegates) > int(rp.NumCandidateDelegates()) {
		delegates = p.delegates[:rp.NumCandidateDelegates()]
	}
	for _, bp := range delegates {
		blockProducerList = append(blockProducerList, bp.Address)
		blockProducerMap[bp.Address] = bp
	}
	crypto.SortCandidates(blockProducerList, targetEpochStartHeight, crypto.CryptoSeed)
	// TODO: if the number of delegates is smaller than expected, should it return error or not?
	length := min(len(blockProducerList), int(rp.NumDelegates()))

	var activeBlockProducers state.CandidateList
	for i := 0; i < length; i++ {
		activeBlockProducers = append(activeBlockProducers, blockProducerMap[blockProducerList[i]])
	}
	return activeBlockProducers
}
