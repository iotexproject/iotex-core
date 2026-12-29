package evm

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
)

// SELFDESTRUCT call sequences
//
// Every SubBalance, AddBalance and SelfDestruct of the adapter writes the
// account into the working set right away, and the block header commits to
// the hash of those writes (the delta state digest). So the order and number
// of StateDB calls made by SELFDESTRUCT are part of consensus.
//
// go-ethereum v1.17 changed those calls. The adapter translates them back to
// the calls of the previous base (go-ethereum v1.15), so that blocks have the
// same digest as on nodes that run the previous base:
//
//	before Cancun (opSelfdestruct)
//	  beneficiary   v1.17 calls                     previous base
//	  other         Add(b), Sub(this), SD(this)     Add(b), SD(this)
//	  this          Sub(this), SD(this)             Add(this), SD(this)
//	  SD(this) clears the whole balance and always writes the account.
//	  => SubBalance(this) writes nothing; SelfDestruct credits the contract
//	     itself when no AddBalance preceded the SubBalance.
//
//	after Cancun (opSelfdestruct6780); SD only marks the account for deletion
//	  contract  beneficiary  v1.17 calls                  previous base
//	  new       other        Add(b), Sub(this), SD(this)  Sub(this), Add(b), SD
//	  new       this         Sub(this), SD(this)          Sub(this), Add(this), SD
//	  existing  other        Sub(this), Add(b)            Sub(this), Add(b), SD
//	  existing  this         (nothing)                    Sub(this), Add(this), SD
//	  => for a new contract, AddBalance(b) is deferred until after
//	     SubBalance(this), and SelfDestruct credits the contract itself when
//	     the debit was not followed by a credit; for an existing contract
//	     with a balance, the adapter cannot tell from IsNewContract whether
//	     the beneficiary is the contract itself. If the next call is
//	     SubBalance(this), it is not; any other call first writes the
//	     Sub(this)+Add(this) pair of the previous base (see
//	     flushSelfDestructToSelf).
//
// Amsterdam (EIP-8246) is never enabled on IoTeX chain configs.
type selfDestructSeq struct {
	// before Cancun
	credited   bool     // AddBalance(beneficiary) was called by the current SELFDESTRUCT
	selfCredit *big.Int // amount to credit back to the contract itself in SelfDestruct
	// after Cancun
	newContract    bool                  // IsNewContract returned true for the current SELFDESTRUCT
	deferredCredit *selfDestructTransfer // AddBalance(beneficiary) of a new contract, applied after SubBalance(this)
	selfToSelf     *selfDestructTransfer // existing contract with a balance whose beneficiary is not known yet
}

type selfDestructTransfer struct {
	addr   common.Address
	amount *uint256.Int
}

// selfDestructSubBalance handles SubBalance(this, balance, BalanceDecreaseSelfdestruct).
// It returns true if the call must not write anything.
func (stateDB *StateDBAdapter) selfDestructSubBalance(evmAddr common.Address, amount *uint256.Int) (bool, uint256.Int) {
	seq := &stateDB.selfDestructSeq
	if !stateDB.enableCancun {
		// The previous base did not debit the contract here: SelfDestruct
		// clears the balance. Without a preceding credit the beneficiary is
		// the contract itself, which the previous base credited.
		if seq.credited {
			seq.selfCredit = nil
		} else {
			seq.selfCredit = amount.ToBig()
		}
		seq.credited = false
		return true, *stateDB.GetBalance(evmAddr)
	}
	if seq.selfToSelf != nil && seq.selfToSelf.addr == evmAddr {
		// existing contract, beneficiary != this: same calls as the previous base
		seq.selfToSelf = nil
	}
	stateDB.flushSelfDestructToSelf()
	seq.newContract = false
	return false, uint256.Int{}
}

// deferSelfDestructCredit handles AddBalance(beneficiary, balance, BalanceIncreaseSelfdestruct).
// It returns true if the credit is deferred until SubBalance(this).
func (stateDB *StateDBAdapter) deferSelfDestructCredit(evmAddr common.Address, amount *uint256.Int) bool {
	seq := &stateDB.selfDestructSeq
	if !stateDB.enableCancun {
		seq.credited = true
		return false
	}
	isNew := seq.newContract
	seq.newContract = false
	if !isNew || amount.Sign() == 0 || seq.deferredCredit != nil {
		return false
	}
	// new contract, beneficiary != this: the previous base debited the
	// contract first
	seq.deferredCredit = &selfDestructTransfer{addr: evmAddr, amount: amount.Clone()}
	return true
}

// applyDeferredSelfDestructCredit writes a credit deferred by deferSelfDestructCredit.
func (stateDB *StateDBAdapter) applyDeferredSelfDestructCredit() {
	c := stateDB.selfDestructSeq.deferredCredit
	if c == nil {
		return
	}
	stateDB.selfDestructSeq.deferredCredit = nil
	stateDB.AddBalance(c.addr, c.amount, tracing.BalanceIncreaseSelfdestruct)
}

// beginSelfDestruct6780 starts tracking a SELFDESTRUCT after Cancun; it is
// called from IsNewContract.
func (stateDB *StateDBAdapter) beginSelfDestruct6780(evmAddr common.Address, isNew bool) {
	seq := &stateDB.selfDestructSeq
	seq.newContract = isNew
	if isNew {
		return
	}
	if balance := stateDB.GetBalance(evmAddr); balance.Sign() > 0 {
		seq.selfToSelf = &selfDestructTransfer{addr: evmAddr, amount: balance.Clone()}
	}
}

// flushSelfDestructToSelf writes the Sub(this)+Add(this) pair that the
// previous base wrote when an existing contract self-destructed to itself
// after Cancun. go-ethereum v1.17 makes no call in that case, so the pair is
// written right before the next state change, snapshot, revert or commit of
// the adapter: every public method that writes the working set, the
// transaction logs or the journal calls it first. Reads in between see the
// same balance either way.
func (stateDB *StateDBAdapter) flushSelfDestructToSelf() {
	c := stateDB.selfDestructSeq.selfToSelf
	if c == nil {
		return
	}
	stateDB.selfDestructSeq.selfToSelf = nil
	stateDB.SubBalance(c.addr, c.amount, tracing.BalanceDecreaseSelfdestruct)
	stateDB.AddBalance(c.addr, c.amount, tracing.BalanceIncreaseSelfdestruct)
}

// replaySelfDestructSelfCredit is called from SelfDestruct before Cancun: it
// credits the contract itself if it is the beneficiary, as the previous base did.
// The credit is made also for a zero balance: it writes nothing, but like on
// the previous base it resets lastAddBalanceAmount, which SelfDestruct compares
// with the cleared balance (SuicideTxLogMismatchPanic).
func (stateDB *StateDBAdapter) replaySelfDestructSelfCredit(evmAddr common.Address) {
	amount := stateDB.selfDestructSeq.selfCredit
	stateDB.selfDestructSeq = selfDestructSeq{}
	if amount == nil {
		return
	}
	stateDB.AddBalance(evmAddr, uint256.MustFromBig(amount), tracing.BalanceIncreaseSelfdestruct)
	stateDB.selfDestructSeq = selfDestructSeq{}
}

// replaySelfDestruct6780SelfCredit is called from SelfDestruct after Cancun:
// if SubBalance(this) was not followed by a credit, the beneficiary is the
// contract itself, which the previous base credited.
func (stateDB *StateDBAdapter) replaySelfDestruct6780SelfCredit(evmAddr common.Address) {
	if stateDB.pendingSelfDestructAmount.Sign() == 0 {
		return
	}
	if from, err := address.FromBytes(evmAddr.Bytes()); err != nil || from.String() != stateDB.pendingSelfDestructFrom {
		return
	}
	stateDB.AddBalance(evmAddr, uint256.MustFromBig(stateDB.pendingSelfDestructAmount), tracing.BalanceIncreaseSelfdestruct)
}
