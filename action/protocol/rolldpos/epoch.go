// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"context"
	"math"
	"strconv"

	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

const protocolID = "rolldpos"

// Protocol defines an epoch protocol
type Protocol struct {
	numCandidateDelegates   uint64
	numDelegates            uint64
	numSubEpochs            uint64
	numSubEpochsDardanelles uint64
	dardanellesHeight       uint64
	dardanellesOn           bool
	numSubEpochsWake        uint64
	wakeHeight              uint64
}

// FindProtocol return a registered protocol from registry
func FindProtocol(registry *protocol.Registry) *Protocol {
	if registry == nil {
		return nil
	}
	p, ok := registry.Find(protocolID)
	if !ok {
		return nil
	}
	rp, ok := p.(*Protocol)
	if !ok {
		log.S().Panic("fail to cast rolldpos protocol")
	}
	return rp
}

// MustGetProtocol return a registered protocol from registry
func MustGetProtocol(registry *protocol.Registry) *Protocol {
	if registry == nil {
		log.S().Panic("registry cannot be nil")
	}
	p, ok := registry.Find(protocolID)
	if !ok {
		log.S().Panic("rolldpos protocol is not registered")
	}
	rp, ok := p.(*Protocol)
	if !ok {
		log.S().Panic("fail to cast to rolldpos protocol")
	}
	return rp
}

// Option is optional setting for epoch protocol
type Option func(*Protocol) error

// EnableDardanellesSubEpoch will set give numSubEpochs at give height.
func EnableDardanellesSubEpoch(height, numSubEpochs uint64) Option {
	return func(p *Protocol) error {
		p.dardanellesOn = true
		p.numSubEpochsDardanelles = numSubEpochs
		p.dardanellesHeight = height
		return nil
	}
}

// EnableWakeSubEpoch will set give numSubEpochs at give height.
func EnableWakeSubEpoch(height, numSubEpochs uint64) Option {
	return func(p *Protocol) error {
		p.numSubEpochsWake = numSubEpochs
		p.wakeHeight = height
		return nil
	}
}

// NewProtocol returns a new rolldpos protocol
func NewProtocol(numCandidateDelegates, numDelegates, numSubEpochs uint64, opts ...Option) *Protocol {
	if numCandidateDelegates < numDelegates {
		numCandidateDelegates = numDelegates
	}
	p := &Protocol{
		numCandidateDelegates: numCandidateDelegates,
		numDelegates:          numDelegates,
		numSubEpochs:          numSubEpochs,
	}
	for _, opt := range opts {
		if err := opt(p); err != nil {
			log.S().Panicf("Failed to execute epoch protocol creation option %p: %v", opt, err)
		}
	}
	return p
}

// ProtocolAddr returns the address generated from protocol id
func ProtocolAddr() address.Address {
	return protocol.HashStringToAddress(protocolID)
}

// Handle handles a modification
func (p *Protocol) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}

// ReadState read the state on blockchain via protocol
func (p *Protocol) ReadState(ctx context.Context, sr protocol.StateReader, method []byte, args ...[]byte) ([]byte, uint64, error) {
	tipHeight, err := sr.Height()
	if err != nil {
		return nil, uint64(0), err
	}
	switch string(method) {
	case "NumCandidateDelegates":
		return []byte(strconv.FormatUint(p.numCandidateDelegates, 10)), tipHeight, nil
	case "NumDelegates":
		return []byte(strconv.FormatUint(p.numDelegates, 10)), tipHeight, nil
	case "NumSubEpochs":
		if len(args) != 1 {
			return nil, uint64(0), errors.Errorf("invalid number of arguments %d", len(args))
		}
		height, err := strconv.ParseUint(string(args[0]), 10, 64)
		if err != nil {
			return nil, uint64(0), err
		}
		numSubEpochs := p.NumSubEpochs(height)
		return []byte(strconv.FormatUint(numSubEpochs, 10)), tipHeight, nil
	case "EpochNumber":
		if len(args) != 1 {
			return nil, uint64(0), errors.Errorf("invalid number of arguments %d", len(args))
		}
		height, err := strconv.ParseUint(string(args[0]), 10, 64)
		if err != nil {
			return nil, uint64(0), err
		}
		epochNumber := p.GetEpochNum(height)
		return []byte(strconv.FormatUint(epochNumber, 10)), tipHeight, nil
	case "EpochHeight":
		if len(args) != 1 {
			return nil, uint64(0), errors.Errorf("invalid number of arguments %d", len(args))
		}
		epochNumber, err := strconv.ParseUint(string(args[0]), 10, 64)
		if err != nil {
			return nil, uint64(0), err
		}
		epochHeight := p.GetEpochHeight(epochNumber)
		return []byte(strconv.FormatUint(epochHeight, 10)), tipHeight, nil
	case "EpochLastHeight":
		if len(args) != 1 {
			return nil, uint64(0), errors.Errorf("invalid number of arguments %d", len(args))
		}
		epochNumber, err := strconv.ParseUint(string(args[0]), 10, 64)
		if err != nil {
			return nil, uint64(0), err
		}
		epochLastHeight := p.GetEpochLastBlockHeight(epochNumber)
		return []byte(strconv.FormatUint(epochLastHeight, 10)), tipHeight, nil
	case "SubEpochNumber":
		if len(args) != 1 {
			return nil, uint64(0), errors.Errorf("invalid number of arguments %d", len(args))
		}
		height, err := strconv.ParseUint(string(args[0]), 10, 64)
		if err != nil {
			return nil, uint64(0), err
		}
		subEpochNumber := p.GetSubEpochNum(height)
		return []byte(strconv.FormatUint(subEpochNumber, 10)), tipHeight, nil
	default:
		return nil, tipHeight, errors.New("corresponding method isn't found")
	}
}

// Register registers the protocol with a unique ID
func (p *Protocol) Register(r *protocol.Registry) error {
	return r.Register(protocolID, p)
}

// ForceRegister registers the protocol with a unique ID and force replacing the previous protocol if it exists
func (p *Protocol) ForceRegister(r *protocol.Registry) error {
	return r.ForceRegister(protocolID, p)
}

// Name returns the name of protocol
func (p *Protocol) Name() string {
	return protocolID
}

// NumCandidateDelegates returns the number of delegate candidates for an epoch
func (p *Protocol) NumCandidateDelegates() uint64 {
	return p.numCandidateDelegates
}

// NumDelegates returns the number of delegates in an epoch
func (p *Protocol) NumDelegates() uint64 {
	return p.numDelegates
}

// NumSubEpochs returns the number of subEpochs given a block height
func (p *Protocol) NumSubEpochs(height uint64) uint64 {
	if !p.dardanellesOn || height < p.dardanellesHeight {
		return p.numSubEpochs
	}
	if p.wakeHeight == 0 || height < p.wakeHeight {
		return p.numSubEpochsDardanelles
	}
	return p.numSubEpochsWake
}

// GetEpochNum returns the number of the epoch for a given height.
// It returns zero if the calculation is invalid or exceeds uint64.
func (p *Protocol) GetEpochNum(height uint64) uint64 {
	if height == 0 {
		return 0
	}
	if !p.dardanellesOn || height <= p.dardanellesHeight {
		return epochNumber(1, height-1, epochSize(p.numDelegates, p.numSubEpochs))
	}
	dardanellesEpoch := p.GetEpochNum(p.dardanellesHeight)
	if p.dardanellesOn && p.dardanellesHeight != 0 && dardanellesEpoch == 0 {
		return 0
	}
	dardanellesEpochHeight := p.GetEpochHeight(dardanellesEpoch)
	if p.wakeHeight == 0 || height <= p.wakeHeight {
		return epochNumber(dardanellesEpoch, height-dardanellesEpochHeight, epochSize(p.numDelegates, p.numSubEpochsDardanelles))
	}
	wakeEpoch := p.GetEpochNum(p.wakeHeight)
	if p.wakeHeight != 0 && wakeEpoch == 0 {
		return 0
	}
	wakeEpochHeight := p.GetEpochHeight(wakeEpoch)
	return epochNumber(wakeEpoch, height-wakeEpochHeight, epochSize(p.numDelegates, p.numSubEpochsWake))
}

// GetEpochHeight returns the start height of an epoch.
// It returns zero if the calculation is invalid or exceeds uint64.
func (p *Protocol) GetEpochHeight(epochNum uint64) uint64 {
	if epochNum == 0 {
		return 0
	}
	dardanellesEpoch := p.GetEpochNum(p.dardanellesHeight)
	if p.dardanellesOn && p.dardanellesHeight != 0 && dardanellesEpoch == 0 {
		return 0
	}
	if !p.dardanellesOn || epochNum <= dardanellesEpoch {
		return epochHeight(1, epochNum-1, epochSize(p.numDelegates, p.numSubEpochs))
	}
	dardanellesEpochHeight := p.GetEpochHeight(dardanellesEpoch)
	wakeEpoch := p.GetEpochNum(p.wakeHeight)
	if p.wakeHeight != 0 && wakeEpoch == 0 {
		return 0
	}
	if p.wakeHeight == 0 || epochNum <= wakeEpoch {
		return epochHeight(dardanellesEpochHeight, epochNum-dardanellesEpoch, epochSize(p.numDelegates, p.numSubEpochsDardanelles))
	}
	wakeEpochHeight := p.GetEpochHeight(wakeEpoch)
	return epochHeight(wakeEpochHeight, epochNum-wakeEpoch, epochSize(p.numDelegates, p.numSubEpochsWake))
}

// GetEpochLastBlockHeight returns the last height of an epoch.
// It returns zero if the calculation is invalid or exceeds uint64.
func (p *Protocol) GetEpochLastBlockHeight(epochNum uint64) uint64 {
	if epochNum == math.MaxUint64 {
		return 0
	}
	height := p.GetEpochHeight(epochNum + 1)
	if height == 0 {
		return 0
	}
	return height - 1
}

// GetSubEpochNum returns the sub epoch number of a block height
func (p *Protocol) GetSubEpochNum(height uint64) uint64 {
	if height == 0 || p.numDelegates == 0 {
		return 0
	}
	epochHeight := p.GetEpochHeight(p.GetEpochNum(height))
	if epochHeight == 0 || epochHeight > height {
		return 0
	}
	return (height - epochHeight) / p.numDelegates
}

// ProductivityByEpoch read the productivity in an epoch
func (p *Protocol) ProductivityByEpoch(
	epochNum uint64,
	tipHeight uint64,
	productivity func(uint64, uint64) (map[string]uint64, error),
) (uint64, map[string]uint64, error) {
	if tipHeight == 0 {
		return 0, map[string]uint64{}, nil
	}
	currentEpochNum := p.GetEpochNum(tipHeight)
	if epochNum > currentEpochNum {
		return 0, nil, errors.Errorf("epoch number %d is larger than current epoch number %d", epochNum, currentEpochNum)
	}
	epochStartHeight := p.GetEpochHeight(epochNum)
	var epochEndHeight uint64
	if epochNum == currentEpochNum {
		epochEndHeight = tipHeight
	} else {
		epochEndHeight = p.GetEpochLastBlockHeight(epochNum)
	}
	produce, err := productivity(epochStartHeight, epochEndHeight)
	return epochEndHeight - epochStartHeight + 1, produce, err
}

// NumBlocksByEpoch returns the number of blocks in an epoch
func (p *Protocol) NumBlocksByEpoch(epochNum uint64) uint64 {
	return epochSize(p.NumDelegates(), p.NumSubEpochs(p.GetEpochHeight(epochNum)))
}

// epochSize checks the configured factors before multiplying them.
func epochSize(delegates, subEpochs uint64) uint64 {
	if delegates == 0 || subEpochs == 0 {
		return 0
	}
	if delegates > math.MaxUint64/subEpochs {
		return 0
	}
	return delegates * subEpochs
}

func epochHeight(base, epochs, size uint64) uint64 {
	if size == 0 || epochs > (math.MaxUint64-base)/size {
		return 0
	}
	return base + epochs*size
}

func epochNumber(base, height, size uint64) uint64 {
	if size == 0 {
		return 0
	}
	epochs := height / size
	if epochs > math.MaxUint64-base {
		return 0
	}
	return base + epochs
}
