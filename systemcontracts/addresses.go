package systemcontracts

import (
	"github.com/erigontech/erigon-lib/common"
	"github.com/erigontech/erigon-lib/crypto"
	"github.com/iotexproject/go-pkgs/hash"
)

// ErigonSystemContractCount is the number of internal Erigon storage contracts.
const ErigonSystemContractCount = 16

var erigonSystemContractAddresses = make(map[common.Address]struct{}, ErigonSystemContractCount)

func init() {
	creator := hash.Hash160b([]byte("system_contract_creator"))
	for i := uint64(0); i < ErigonSystemContractCount; i++ {
		erigonSystemContractAddresses[crypto.CreateAddress(common.Address(creator), i)] = struct{}{}
	}
}

// IsSystemContractAddress reports whether addr belongs to an internal Erigon
// storage contract. These contracts must not be mutated by EVM user execution.
func IsSystemContractAddress(addr common.Address) bool {
	_, ok := erigonSystemContractAddresses[addr]
	return ok
}
