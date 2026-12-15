// Copyright (c) 2020 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package vote

import (
	"sort"

	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"

	updpb "github.com/iotexproject/iotex-core/v2/action/protocol/vote/unproductivedelegatepb"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

// UnproductiveDelegate defines unproductive delegates information within probation period
type UnproductiveDelegate struct {
	delegatelist    [][]string
	probationPeriod uint64
	cacheSize       uint64
}

// NewUnproductiveDelegate creates new UnproductiveDelegate with probationperiod and cacheSize
func NewUnproductiveDelegate(probationPeriod uint64, cacheSize uint64) (*UnproductiveDelegate, error) {
	if probationPeriod == 0 {
		return nil, errors.New("probation period must be positive")
	}
	if probationPeriod > cacheSize {
		return nil, errors.New("cache size of unproductiveDelegate should be bigger than probation period + 1")
	}
	return &UnproductiveDelegate{
		delegatelist:    make([][]string, cacheSize),
		probationPeriod: probationPeriod,
		cacheSize:       cacheSize,
	}, nil
}

// AddRecentUPD adds new epoch upd-list at the leftmost and shift existing lists to the right
func (upd *UnproductiveDelegate) AddRecentUPD(new map[string]uint64) error {
	delegates := make([]string, 0, len(new))
	for d := range new {
		delegates = append(delegates, d)
	}
	sort.Strings(delegates)
	endIdx := int(upd.probationPeriod) - 1
	if endIdx > len(upd.delegatelist) {
		endIdx = len(upd.delegatelist)
	}
	upd.delegatelist = append([][]string{delegates}, upd.delegatelist[0:endIdx]...)
	if len(upd.delegatelist) > int(upd.probationPeriod) {
		return errors.New("wrong length of UPD delegatelist")
	}
	return nil
}

// ReadOldestUPD returns the last upd-list
func (upd *UnproductiveDelegate) ReadOldestUPD() []string {
	if len(upd.delegatelist) == 0 {
		return nil
	}
	idx := int(upd.probationPeriod) - 1
	if idx >= len(upd.delegatelist) {
		idx = len(upd.delegatelist) - 1
	}
	return upd.delegatelist[idx]
}

// Serialize serializes unproductvieDelegate struct to bytes
func (upd *UnproductiveDelegate) Serialize() ([]byte, error) {
	return proto.Marshal(upd.Proto())
}

// Proto converts the unproductvieDelegate struct to a protobuf message
func (upd *UnproductiveDelegate) Proto() *updpb.UnproductiveDelegate {
	delegatespb := make([]*updpb.Delegatelist, 0, len(upd.delegatelist))
	for _, elem := range upd.delegatelist {
		data := make([]string, len(elem))
		copy(data, elem)
		listpb := &updpb.Delegatelist{
			Delegates: data,
		}
		delegatespb = append(delegatespb, listpb)
	}
	return &updpb.UnproductiveDelegate{
		DelegateList:    delegatespb,
		ProbationPeriod: upd.probationPeriod,
		CacheSize:       upd.cacheSize,
	}
}

// Deserialize deserializes bytes to UnproductiveDelegate struct
func (upd *UnproductiveDelegate) Deserialize(buf []byte) error {
	unproductivedelegatePb := &updpb.UnproductiveDelegate{}
	if err := proto.Unmarshal(buf, unproductivedelegatePb); err != nil {
		return errors.Wrap(err, "failed to unmarshal unproductive delegate")
	}
	return upd.LoadProto(unproductivedelegatePb)
}

// LoadProto converts protobuf message to unproductvieDelegate struct
func (upd *UnproductiveDelegate) LoadProto(updPb *updpb.UnproductiveDelegate) error {
	var delegates [][]string
	for _, delegatelistpb := range updPb.DelegateList {
		var delegateElem []string
		delegateElem = append(delegateElem, delegatelistpb.Delegates...)
		delegates = append(delegates, delegateElem)
	}
	upd.delegatelist = delegates
	upd.probationPeriod = updPb.ProbationPeriod
	upd.cacheSize = updPb.CacheSize

	return nil
}

// Equal compares with other upd struct and returns true if it's equal
func (upd *UnproductiveDelegate) Equal(upd2 *UnproductiveDelegate) bool {
	if upd.probationPeriod != upd2.probationPeriod {
		return false
	}
	if upd.cacheSize != upd2.cacheSize {
		return false
	}
	if len(upd.delegatelist) != len(upd2.delegatelist) {
		return false
	}
	for i, list := range upd.delegatelist {
		if len(list) != len(upd2.delegatelist[i]) {
			return false
		}
		for j, str := range list {
			if str != upd2.delegatelist[i][j] {
				return false
			}
		}
	}
	return true
}

// DelegateList returns delegate list 2D array
func (upd *UnproductiveDelegate) DelegateList() [][]string {
	return upd.delegatelist
}

// New creates a new instance of UnproductiveDelegate
func (upd *UnproductiveDelegate) Encode() (systemcontracts.GenericValue, error) {
	data, err := upd.Serialize()
	if err != nil {
		return systemcontracts.GenericValue{}, err
	}
	return systemcontracts.GenericValue{PrimaryData: data}, nil
}

func (upd *UnproductiveDelegate) Decode(data systemcontracts.GenericValue) error {
	return upd.Deserialize(data.PrimaryData)
}
