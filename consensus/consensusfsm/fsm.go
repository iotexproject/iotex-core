// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package consensusfsm

import (
	"context"
	"sync"
	"time"

	"github.com/facebookgo/clock"
	fsm "github.com/iotexproject/go-fsm"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
)

/**
 * TODO: For the nodes received correct proposal, add proposer's proposal endorse
 * without signature, which could be replaced with real signature
 */
var (
	_consensusEvtsMtc = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_consensus_events",
			Help: "IoTeX consensus events",
		},
		[]string{"type", "status"},
	)
	consensusGuage = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "iotex_consensus_gauge",
			Help: "IoTeX consensus gauge",
		},
		[]string{"type"},
	)
)

func init() {
	prometheus.MustRegister(_consensusEvtsMtc)
	prometheus.MustRegister(consensusGuage)
}

const (
	// consensus states
	sPrepare                    fsm.State = "S_PREPARE"
	sAcceptBlockProposal        fsm.State = "S_ACCEPT_BLOCK_PROPOSAL"
	sAcceptProposalEndorsement  fsm.State = "S_ACCEPT_PROPOSAL_ENDORSEMENT"
	sAcceptLockEndorsement      fsm.State = "S_ACCEPT_LOCK_ENDORSEMENT"
	sAcceptPreCommitEndorsement fsm.State = "S_ACCEPT_PRECOMMIT_ENDORSEMENT"

	// consensus event types
	eCalibrate                         fsm.EventType = "E_CALIBRATE"
	ePrepare                           fsm.EventType = "E_PREPARE"
	eReceiveBlock                      fsm.EventType = "E_RECEIVE_BLOCK"
	eFailedToReceiveBlock              fsm.EventType = "E_FAILED_TO_RECEIVE_BLOCK"
	eReceiveProposalEndorsement        fsm.EventType = "E_RECEIVE_PROPOSAL_ENDORSEMENT"
	eStopReceivingProposalEndorsement  fsm.EventType = "E_STOP_RECEIVING_PROPOSAL_ENDORSEMENT"
	eReceiveLockEndorsement            fsm.EventType = "E_RECEIVE_LOCK_ENDORSEMENT"
	eStopReceivingLockEndorsement      fsm.EventType = "E_STOP_RECEIVING_LOCK_ENDORSEMENT"
	eReceivePreCommitEndorsement       fsm.EventType = "E_RECEIVE_PRECOMMIT_ENDORSEMENT"
	eStopReceivingPreCommitEndorsement fsm.EventType = "E_STOP_RECEIVING_PRECOMMIT_ENDORSEMENT"
	eBroadcastPreCommitEndorsement     fsm.EventType = "E_BROADCAST_PRECOMMIT_ENDORSEMENT"

	// BackdoorEvent indicates a backdoor event type
	BackdoorEvent fsm.EventType = "E_BACKDOOR"

	// InitState refers the initial state of the consensus fsm
	InitState = sPrepare

	// prepareBackoffBase is the retry delay after the second consecutive
	// failed prepare attempt. It doubles with each further failure, so a
	// persistently failing prepare cannot become a zero-delay hot loop while
	// a genuine recovery (e.g., the wall clock catching up with a future
	// block timestamp) still happens promptly.
	prepareBackoffBase = 100 * time.Millisecond
	// prepareBackoffCap bounds the retry delay, so once the failure cause is
	// gone the round resumes within a fraction of a block interval
	prepareBackoffCap = 5 * time.Second
)

var (
	// ErrEvtCast indicates the error of casting the event
	ErrEvtCast = errors.New("error when casting the event")
	// ErrMsgCast indicates the error of casting to endorsed message
	ErrMsgCast = errors.New("error when casting to endorsed message")
	// ErrEvtConvert indicates the error of converting the event from/to the proto message
	ErrEvtConvert = errors.New("error when converting the event from/to the proto message")
	// ErrEvtType represents an unexpected event type error
	ErrEvtType = errors.New("error when check the event type")
	// ErrOldCalibrateEvt indicates the error of ignoring old calibrate event
	ErrOldCalibrateEvt = errors.New("ignore old calibrate event")

	// consensusStates is a slice consisting of all consensus states
	consensusStates = []fsm.State{
		sPrepare,
		sAcceptBlockProposal,
		sAcceptProposalEndorsement,
		sAcceptLockEndorsement,
		sAcceptPreCommitEndorsement,
	}
)

// ConsensusFSM wraps over the general purpose FSM and implements the consensus logic
type ConsensusFSM struct {
	fsm       fsm.FSM
	evtq      chan *ConsensusEvent
	close     chan interface{}
	clock     clock.Clock
	ctx       Context
	wg        sync.WaitGroup
	mu        sync.Mutex
	stopped   bool
	stateWake chan struct{} // closed and replaced on state transition to wake deferred peer events
	delayed   chan struct{} // limits deferred peer events
	// followups is used only by the event consumer.
	followups []*ConsensusEvent
	// prepareFailStreak counts consecutive failed prepare attempts to drive
	// the exponential backoff. Only touched by the single event-consuming
	// goroutine, no lock needed.
	prepareFailStreak int
}

// NewConsensusFSM returns a new fsm
func NewConsensusFSM(ctx Context, clock clock.Clock) (*ConsensusFSM, error) {
	queueSize := ctx.EventChanSize()
	cm := &ConsensusFSM{
		evtq:      make(chan *ConsensusEvent, queueSize),
		delayed:   make(chan struct{}, max(4, queueSize)),
		stateWake: make(chan struct{}),
		close:     make(chan interface{}),
		ctx:       ctx,
		clock:     clock,
	}
	b := fsm.NewBuilder().
		AddInitialState(sPrepare).
		AddStates(
			sAcceptBlockProposal,
			sAcceptProposalEndorsement,
			sAcceptLockEndorsement,
			sAcceptPreCommitEndorsement,
		).
		AddTransition(sPrepare, ePrepare, cm.prepare, []fsm.State{
			sPrepare,
			sAcceptBlockProposal,
			sAcceptPreCommitEndorsement,
		}).
		AddTransition(
			sAcceptBlockProposal,
			eReceiveBlock,
			cm.onReceiveBlock,
			[]fsm.State{
				sAcceptBlockProposal,       // proposed block invalid
				sAcceptProposalEndorsement, // receive valid block, jump to next step
			}).
		AddTransition(
			sAcceptBlockProposal,
			eFailedToReceiveBlock,
			cm.onFailedToReceiveBlock,
			[]fsm.State{
				sAcceptProposalEndorsement, // no valid block, jump to next step
			}).
		AddTransition(
			sAcceptProposalEndorsement,
			eReceiveProposalEndorsement,
			cm.onReceiveProposalEndorsementInAcceptProposalEndorsementState,
			[]fsm.State{
				sAcceptProposalEndorsement, // not enough endorsements
				sAcceptLockEndorsement,     // enough endorsements
			}).
		AddTransition(
			sAcceptProposalEndorsement,
			eReceivePreCommitEndorsement,
			cm.onReceiveProposalEndorsementInAcceptProposalEndorsementState,
			[]fsm.State{
				sAcceptProposalEndorsement, // not enough endorsements
				sAcceptLockEndorsement,     // enough endorsements
			}).
		AddTransition(
			sAcceptProposalEndorsement,
			eStopReceivingProposalEndorsement,
			cm.onStopReceivingProposalEndorsement,
			[]fsm.State{
				sAcceptLockEndorsement, // timeout, jump to next step
			}).
		AddTransition(
			sAcceptLockEndorsement,
			eReceiveProposalEndorsement,
			cm.onReceiveProposalEndorsementInAcceptLockEndorsementState,
			[]fsm.State{
				sAcceptLockEndorsement,
			},
		).
		AddTransition(
			sAcceptLockEndorsement,
			eReceiveLockEndorsement,
			cm.onReceiveLockEndorsement,
			[]fsm.State{
				sAcceptLockEndorsement,      // not enough endorsements
				sAcceptPreCommitEndorsement, // reach commit agreement, jump to next step
			}).
		AddTransition(
			sAcceptLockEndorsement,
			eReceivePreCommitEndorsement,
			cm.onReceiveLockEndorsement,
			[]fsm.State{
				sAcceptLockEndorsement,      // not enough endorsements
				sAcceptPreCommitEndorsement, // reach commit agreement, jump to next step
			}).
		AddTransition(
			sAcceptLockEndorsement,
			eStopReceivingLockEndorsement,
			cm.onStopReceivingLockEndorsement,
			[]fsm.State{
				sPrepare, // timeout, jump to next round
			}).
		AddTransition(
			sAcceptPreCommitEndorsement,
			eBroadcastPreCommitEndorsement,
			cm.onBroadcastPreCommitEndorsement,
			[]fsm.State{
				sAcceptPreCommitEndorsement,
			}).
		AddTransition(
			sAcceptPreCommitEndorsement,
			eStopReceivingPreCommitEndorsement,
			cm.onStopReceivingPreCommitEndorsement,
			[]fsm.State{
				sPrepare,
			}).
		AddTransition(
			sAcceptPreCommitEndorsement,
			eReceivePreCommitEndorsement,
			cm.onReceivePreCommitEndorsement,
			[]fsm.State{
				sAcceptPreCommitEndorsement,
				sPrepare, // reach consensus, start next epoch
			})
	// Add the backdoor transition so that we could unit test the transition from any given state
	for _, state := range consensusStates {
		b = b.AddTransition(state, BackdoorEvent, cm.handleBackdoorEvt, consensusStates)
		if state != sPrepare {
			b = b.AddTransition(state, eCalibrate, cm.calibrate, []fsm.State{sPrepare, state})
		}
	}
	m, err := b.Build()
	if err != nil {
		return nil, errors.Wrap(err, "error when building the FSM")
	}
	cm.fsm = m
	return cm, nil
}

// Start starts the fsm and get in initial state
func (m *ConsensusFSM) Start(c context.Context) error {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for {
			select {
			case <-m.close:
				return
			default:
			}
			var evt *ConsensusEvent
			if len(m.followups) > 0 {
				evt = m.followups[0]
				m.followups[0] = nil
				m.followups = m.followups[1:]
			} else {
				select {
				case <-m.close:
					return
				case evt = <-m.evtq:
				}
			}
			if err := m.handle(evt); err != nil {
				m.ctx.Logger().Error("consensus state transition fails", zap.Error(err))
			}
		}
	}()
	return nil
}

// Stop stops the consensus fsm
func (m *ConsensusFSM) Stop(_ context.Context) error {
	m.mu.Lock()
	m.stopped = true
	close(m.close)
	m.mu.Unlock()
	m.wg.Wait()
	return nil
}

// CurrentState returns the current state
func (m *ConsensusFSM) CurrentState() fsm.State {
	return m.fsm.CurrentState()
}

// NumPendingEvents returns the number of pending events
func (m *ConsensusFSM) NumPendingEvents() int {
	return len(m.evtq)
}

// Calibrate calibrates the state if necessary
func (m *ConsensusFSM) Calibrate(height uint64) {
	m.instantProduce(m.ctx.NewConsensusEvent(eCalibrate, height)...)
}

// BackToPrepare produces an ePrepare event after delay
func (m *ConsensusFSM) BackToPrepare(delay time.Duration) (fsm.State, error) {
	// If the node is not active in consensus, stay at sPrepare and no need to produce ePrepare
	if m.ctx.Active() {
		for _, evt := range m.ctx.NewConsensusEvent(ePrepare, nil) {
			m.produceOne(evt, delay)
		}
	}
	return sPrepare, nil
}

// backToPrepare schedules the next prepare from the event consumer.
func (m *ConsensusFSM) backToPrepare(delay time.Duration) (fsm.State, error) {
	if m.ctx.Active() {
		m.produceConsensusEvent(ePrepare, delay)
	}
	return sPrepare, nil
}

// ProduceReceiveBlockEvent produces an eReceiveBlock event after delay
func (m *ConsensusFSM) ProduceReceiveBlockEvent(block interface{}) {
	m.instantProduce(m.ctx.NewConsensusEvent(eReceiveBlock, block)...)
}

// ProduceReceiveProposalEndorsementEvent produces an eReceiveProposalEndorsement event right away
func (m *ConsensusFSM) ProduceReceiveProposalEndorsementEvent(vote interface{}) {
	m.instantProduce(m.ctx.NewConsensusEvent(eReceiveProposalEndorsement, vote)...)
}

// ProduceReceiveLockEndorsementEvent produces an eReceiveLockEndorsement event right away
func (m *ConsensusFSM) ProduceReceiveLockEndorsementEvent(vote interface{}) {
	m.instantProduce(m.ctx.NewConsensusEvent(eReceiveLockEndorsement, vote)...)
}

// ProduceReceivePreCommitEndorsementEvent produces an eReceivePreCommitEndorsement event right away
func (m *ConsensusFSM) ProduceReceivePreCommitEndorsementEvent(vote interface{}) {
	m.instantProduce(m.ctx.NewConsensusEvent(eReceivePreCommitEndorsement, vote)...)
}

func (m *ConsensusFSM) produceConsensusEvent(et fsm.EventType, delay time.Duration) {
	m.produceFollowups(delay, m.ctx.NewConsensusEvent(et, nil)...)
}

// produceFollowups schedules internal events from the event consumer.
func (m *ConsensusFSM) produceFollowups(delay time.Duration, evts ...*ConsensusEvent) {
	for _, evt := range evts {
		if delay > 0 {
			m.produceOne(evt, delay)
		} else if evt != nil {
			_consensusEvtsMtc.WithLabelValues(string(evt.Type()), "produced").Inc()
			select {
			case <-m.close:
			case m.evtq <- evt:
			default:
				m.followups = append(m.followups, evt)
			}
		}
	}
}

func (m *ConsensusFSM) instantProduce(evts ...*ConsensusEvent) {
	for _, evt := range evts {
		m.produceOne(evt, 0)
	}
}

// delayProduce defers peer events subject to the deferred-event budget.
func (m *ConsensusFSM) delayProduce(delay time.Duration, evts ...*ConsensusEvent) {
	for _, evt := range evts {
		if delay > 0 {
			m.scheduleEvent(evt, delay, true)
		} else {
			m.produceFollowups(delay, evt)
		}
	}
}

// produceOne adds an event into the queue for the consensus FSM to process.
func (m *ConsensusFSM) produceOne(evt *ConsensusEvent, delay time.Duration) {
	m.scheduleEvent(evt, delay, false)
}

// scheduleEvent optionally reserves a deferred peer-event slot until delivery or shutdown.
func (m *ConsensusFSM) scheduleEvent(evt *ConsensusEvent, delay time.Duration, deferred bool) {
	if evt == nil {
		return
	}
	_consensusEvtsMtc.WithLabelValues(string(evt.Type()), "produced").Inc()
	if delay > 0 {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.stopped {
			return
		}
		var wakeCh <-chan struct{}
		if deferred {
			select {
			case m.delayed <- struct{}{}:
			default:
				_consensusEvtsMtc.WithLabelValues(string(evt.Type()), "discarded").Inc()
				return
			}
			wakeCh = m.stateWake
		}
		timer := m.clock.Timer(delay)
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			if deferred {
				defer func() { <-m.delayed }()
			}
			defer timer.Stop()
			select {
			case <-m.close:
			case <-timer.C:
				select {
				case <-m.close:
				case m.evtq <- evt:
				}
			case <-wakeCh:
				select {
				case <-m.close:
				case m.evtq <- evt:
				}
			}
		}()
	} else {
		select {
		case <-m.close:
		case m.evtq <- evt:
		}
	}
}

func (m *ConsensusFSM) handle(evt *ConsensusEvent) error {
	if m.ctx.IsStaleEvent(evt) {
		m.ctx.Logger().Debug("stale event", zap.Any("event", evt.Type()))
		_consensusEvtsMtc.WithLabelValues(string(evt.Type()), "stale").Inc()
		return nil
	}
	if m.ctx.IsFutureEvent(evt) {
		if m.ctx.IsStaleUnmatchedEvent(evt) {
			_consensusEvtsMtc.WithLabelValues(string(evt.Type()), "stale").Inc()
			return nil
		}
		m.ctx.Logger().Debug("future event", zap.Any("event", evt.Type()))
		// TODO: find a more appropriate delay
		m.delayProduce(m.ctx.UnmatchedEventInterval(evt.Height()), evt)
		_consensusEvtsMtc.WithLabelValues(string(evt.Type()), "backoff").Inc()
		return nil
	}
	src := m.fsm.CurrentState()
	err := m.fsm.Handle(evt)
	switch errors.Cause(err) {
	case nil:
		dst := m.fsm.CurrentState()
		if dst != src {
			m.wakeDeferred()
		}
		m.ctx.Logger().Debug(
			"consensus state transition happens",
			zap.String("src", string(src)),
			zap.String("dst", string(dst)),
			zap.String("evt", string(evt.Type())),
		)
		_consensusEvtsMtc.WithLabelValues(string(evt.Type()), "consumed").Inc()
	case fsm.ErrTransitionNotFound:
		if m.ctx.IsStaleUnmatchedEvent(evt) {
			_consensusEvtsMtc.WithLabelValues(string(evt.Type()), "stale").Inc()
			return nil
		}
		m.delayProduce(m.ctx.UnmatchedEventInterval(evt.Height()), evt)
		m.ctx.Logger().Debug(
			"consensus state transition could find the match",
			zap.String("src", string(src)),
			zap.String("evt", string(evt.Type())),
			zap.Error(err),
		)
		_consensusEvtsMtc.WithLabelValues(string(evt.Type()), "backoff").Inc()
	case ErrOldCalibrateEvt:
		m.ctx.Logger().Debug(
			"failed to handle eCalibrate, event height is less than current height",
			zap.Error(err),
		)
	default:
		return errors.Wrapf(
			err,
			"failed to handle event %s with src %s",
			string(evt.Type()),
			string(src),
		)
	}
	return nil
}

// wakeDeferred immediately wakes all deferred early peer events so they are
// re-evaluated right after an FSM state transition instead of waiting out
// UnmatchedEventInterval.
func (m *ConsensusFSM) wakeDeferred() {
	m.mu.Lock()
	close(m.stateWake)
	m.stateWake = make(chan struct{})
	m.mu.Unlock()
}

func (m *ConsensusFSM) calibrate(evt fsm.Event) (fsm.State, error) {
	cEvt, ok := evt.(*ConsensusEvent)
	if !ok {
		return sPrepare, errors.New("invalid fsm event")
	}
	height, ok := cEvt.Data().(uint64)
	if !ok {
		return sPrepare, errors.New("invalid data type")
	}
	consensusHeight := m.ctx.Height()
	if consensusHeight > height {
		return sPrepare, ErrOldCalibrateEvt
	}
	m.ctx.Logger().Debug(
		"Calibrate consensus context",
		zap.Uint64("consensusHeight", consensusHeight),
		zap.Uint64("height", height),
	)
	return m.backToPrepare(0)
}

// prepareBackoffDelay returns the retry delay after n consecutive failed
// prepare attempts. The first failure retries immediately, so a transient
// hiccup costs nothing; from the second failure on, the delay doubles per
// failure up to prepareBackoffCap.
func prepareBackoffDelay(n int) time.Duration {
	if n <= 1 {
		return 0
	}
	delay := prepareBackoffBase
	for i := 2; i < n && delay < prepareBackoffCap; i++ {
		delay *= 2
	}
	if delay > prepareBackoffCap {
		return prepareBackoffCap
	}
	return delay
}

func (m *ConsensusFSM) prepare(evt fsm.Event) (fsm.State, error) {
	if err := m.ctx.Prepare(); err != nil {
		m.ctx.Logger().Error("Error during prepare", zap.Error(err))
		m.prepareFailStreak++
		return m.backToPrepare(prepareBackoffDelay(m.prepareFailStreak))
	}
	m.prepareFailStreak = 0
	m.ctx.Logger().Debug("Start a new round")
	proposal, err := m.ctx.Proposal()
	if err != nil {
		m.ctx.Logger().Error("failed to generate block proposal", zap.Error(err))
		return m.backToPrepare(0)
	}

	overtime := m.ctx.WaitUntilRoundStart()
	if proposal != nil {
		consensusGuage.WithLabelValues("mintOverTime").Set(float64(overtime.Milliseconds()))
		m.ctx.Broadcast(proposal)
	}
	if !m.ctx.HasDelegate() {
		return m.backToPrepare(0)
	}
	if proposal != nil {
		m.produceFollowups(0, m.ctx.NewConsensusEvent(eReceiveBlock, proposal)...)
	}

	h := m.ctx.Height()
	ttl := m.ctx.AcceptBlockTTL(h) - overtime
	// Setup timeouts
	if preCommitEndorsements := m.ctx.PreCommitEndorsement(); preCommitEndorsements != nil {
		height := m.ctx.Height()
		cEvt := m.ctx.NewConsensusEvent(eBroadcastPreCommitEndorsement, preCommitEndorsements)
		m.produceFollowups(ttl, cEvt...)
		ttl += m.ctx.AcceptProposalEndorsementTTL(height)
		m.produceFollowups(ttl, cEvt...)
		ttl += m.ctx.AcceptLockEndorsementTTL(height)
		m.produceFollowups(ttl, cEvt...)
		ttl += m.ctx.CommitTTL(height)
		m.produceConsensusEvent(eStopReceivingPreCommitEndorsement, ttl)
		return sAcceptPreCommitEndorsement, nil
	}
	m.produceConsensusEvent(eFailedToReceiveBlock, ttl)
	ttl += m.ctx.AcceptProposalEndorsementTTL(h)
	m.produceConsensusEvent(eStopReceivingProposalEndorsement, ttl)
	ttl += m.ctx.AcceptLockEndorsementTTL(h)
	m.produceConsensusEvent(eStopReceivingLockEndorsement, ttl)
	ttl += m.ctx.CommitTTL(h)
	m.produceConsensusEvent(eStopReceivingPreCommitEndorsement, ttl)
	return sAcceptBlockProposal, nil
}

func (m *ConsensusFSM) onReceiveBlock(evt fsm.Event) (fsm.State, error) {
	m.ctx.Logger().Debug("Receive block")
	cEvt, ok := evt.(*ConsensusEvent)
	if !ok {
		m.ctx.Logger().Error("invalid fsm event", zap.Any("event", evt))
		return sAcceptBlockProposal, nil
	}
	if err := m.processBlock(cEvt.Data()); err != nil {
		m.ctx.Logger().Warn("Failed to generate proposal endorsement", zap.Error(err))
		return sAcceptBlockProposal, nil
	}
	return sAcceptProposalEndorsement, nil
}

func (m *ConsensusFSM) processBlock(block interface{}) error {
	en, err := m.ctx.NewProposalEndorsement(block)
	if err != nil {
		return err
	}
	m.produceFollowups(0, m.ctx.NewConsensusEvent(eReceiveProposalEndorsement, en)...)
	m.ctx.Broadcast(en)
	return nil
}

func (m *ConsensusFSM) onFailedToReceiveBlock(evt fsm.Event) (fsm.State, error) {
	m.ctx.Logger().Warn("didn't receive the proposed block before timeout")
	if err := m.processBlock(nil); err != nil {
		m.ctx.Logger().Debug("Failed to generate proposal endorsement", zap.Error(err))
	}

	return sAcceptProposalEndorsement, nil
}

func (m *ConsensusFSM) onReceiveProposalEndorsementInAcceptLockEndorsementState(evt fsm.Event) (fsm.State, error) {
	return m.onReceiveProposalEndorsement(evt, sAcceptLockEndorsement)
}

func (m *ConsensusFSM) onReceiveProposalEndorsementInAcceptProposalEndorsementState(evt fsm.Event) (fsm.State, error) {
	return m.onReceiveProposalEndorsement(evt, sAcceptProposalEndorsement)
}

func (m *ConsensusFSM) onReceiveProposalEndorsement(evt fsm.Event, currentState fsm.State) (fsm.State, error) {
	cEvt, ok := evt.(*ConsensusEvent)
	if !ok {
		return currentState, errors.Wrap(ErrEvtCast, "failed to cast to consensus event")
	}
	lockEndorsement, err := m.ctx.NewLockEndorsement(cEvt.Data())
	if err != nil {
		m.ctx.Logger().Debug("Failed to add proposal endorsement", zap.Error(err))
		return currentState, nil
	}
	if lockEndorsement == nil {
		return currentState, nil
	}
	m.produceFollowups(0, m.ctx.NewConsensusEvent(eReceiveLockEndorsement, lockEndorsement)...)
	m.ctx.Broadcast(lockEndorsement)

	return sAcceptLockEndorsement, err
}

func (m *ConsensusFSM) onStopReceivingProposalEndorsement(evt fsm.Event) (fsm.State, error) {
	m.ctx.Logger().Warn("Not enough proposal endorsements")

	return sAcceptLockEndorsement, nil
}

func (m *ConsensusFSM) onReceiveLockEndorsement(evt fsm.Event) (fsm.State, error) {
	cEvt, ok := evt.(*ConsensusEvent)
	if !ok {
		return sAcceptLockEndorsement, errors.Wrap(ErrEvtCast, "failed to cast to consensus event")
	}
	preCommitEndorsement, err := m.ctx.NewPreCommitEndorsement(cEvt.Data())
	if err != nil {
		return sAcceptLockEndorsement, err
	}
	if preCommitEndorsement == nil {
		return sAcceptLockEndorsement, nil
	}
	m.produceFollowups(0, m.ctx.NewConsensusEvent(eReceivePreCommitEndorsement, preCommitEndorsement)...)
	m.ctx.Broadcast(preCommitEndorsement)

	return sAcceptPreCommitEndorsement, nil
}

func (m *ConsensusFSM) onBroadcastPreCommitEndorsement(evt fsm.Event) (fsm.State, error) {
	cEvt, ok := evt.(*ConsensusEvent)
	if !ok {
		return sAcceptPreCommitEndorsement, errors.Wrap(ErrEvtCast, "failed to cast to consensus event")
	}
	m.ctx.Logger().Debug("broadcast pre-commit endorsement")
	m.ctx.Broadcast(cEvt.Data())

	return sAcceptPreCommitEndorsement, nil
}

func (m *ConsensusFSM) onStopReceivingLockEndorsement(evt fsm.Event) (fsm.State, error) {
	m.ctx.Logger().Warn("Not enough lock endorsements")

	return m.backToPrepare(0)
}

func (m *ConsensusFSM) onReceivePreCommitEndorsement(evt fsm.Event) (fsm.State, error) {
	cEvt, ok := evt.(*ConsensusEvent)
	if !ok {
		return sAcceptPreCommitEndorsement, errors.Wrap(ErrEvtCast, "failed to cast to consensus event")
	}
	committed, err := m.ctx.Commit(cEvt.Data())
	if err != nil || !committed {
		return sAcceptPreCommitEndorsement, err
	}
	return m.backToPrepare(0)
}

func (m *ConsensusFSM) onStopReceivingPreCommitEndorsement(evt fsm.Event) (fsm.State, error) {
	m.ctx.Logger().Warn("Not enough pre-commit endorsements")

	return m.backToPrepare(0)
}

// handleBackdoorEvt takes the dst state from the event and move the FSM into it
func (m *ConsensusFSM) handleBackdoorEvt(evt fsm.Event) (fsm.State, error) {
	cEvt, ok := evt.(*ConsensusEvent)
	if !ok {
		return sPrepare, errors.Wrap(ErrEvtCast, "the event is not a backdoor event")
	}
	dst, ok := cEvt.Data().(fsm.State)
	if !ok {
		return sPrepare, errors.Wrap(ErrEvtCast, "the data is not a fsm.State")
	}

	return dst, nil
}
