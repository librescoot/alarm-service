package fsm

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

type State int

const (
	StateInit State = iota
	StateWaitingEnabled
	StateDisarmed
	StateDelayArmed
	StateArmed
	StateTriggerLevel1Wait
	StateTriggerLevel1
	StateTriggerLevel2
	StateWaitingMovement
	StateSeatboxAccess
)

func (s State) String() string {
	return []string{
		"init",
		"waiting_enabled",
		"disarmed",
		"delay_armed",
		"armed",
		"trigger_level_1_wait",
		"trigger_level_1",
		"trigger_level_2",
		"waiting_movement",
		"seatbox_access",
	}[s]
}

type Sensitivity int

const (
	SensitivityLow Sensitivity = iota
	SensitivityMedium
	SensitivityHigh
)

func (s Sensitivity) String() string {
	switch s {
	case SensitivityLow:
		return "low"
	case SensitivityMedium:
		return "medium"
	case SensitivityHigh:
		return "high"
	default:
		return "unknown"
	}
}

// Bound an alarm episode so a stuck trigger cannot sound indefinitely.
const maxLevel2Cycles = 6

// Gives an in-progress NFC tap time to disarm before the L1 cue.
const level1TriggerDelay = 750 * time.Millisecond

// Vehicle lock actuation creates handlebar edges; keep only those sensors muted
// until its positioning retries finish. Other tamper sources remain live.
const handlebarSettleDelay = 90 * time.Second

const runtimeDisarmDuration = 8 * time.Hour

// Retry a failed motion hibernation handshake while pm-service waits on the hold.
const (
	prepareHibernationRetryMin = time.Second
	prepareHibernationRetryMax = 30 * time.Second
)

type StateMachine struct {
	mu     sync.RWMutex
	state  State
	events chan Event
	log    *slog.Logger
	done   chan struct{}

	motion          MotionRPC
	publisher       StatusPublisher
	inhibitor       SuspendInhibitor
	alarmController AlarmController
	powerCommander  PowerCommander

	timers              map[string]*time.Timer
	timerGeneration     map[string]uint64
	alarmEnabled        bool
	vehicleStandby      bool
	lastVehicleState    VehicleState
	level2Cycles        int
	requestDisarm       bool
	alarmDuration       int
	hairTriggerEnabled  bool
	hairTriggerDuration int
	l1CooldownDuration  int
	quietTime           int
	lastDisturbance     time.Time
	quietElapsed        bool
	quietGeneration     uint64
	burstGeneration     uint64
	preSeatboxState     State
	seatboxLockClosed   bool
	// A durable motion wake is consumed once and drives safe re-hibernation.
	wakeFromHibernation   bool
	hibernationImminent   bool
	prepareRetries        int
	runtimeDisarmed       bool
	runtimeDisarmSawInUse bool

	// Motion stays in the FSM so its wake stamp survives a disabled trigger.
	motionTriggerEnabled bool

	handlebarSettled bool

	// UMS mass-storage sessions have the rider replugging USB at the MDB,
	// which trips the motion engine while the work is authorized.
	umsActive bool
}

type MotionRPC interface {
	PrepareHibernation(ctx context.Context) error
}

type StatusPublisher interface {
	PublishStatus(status string) error
	PublishTrigger(source string, at time.Time) error
}

type SuspendInhibitor interface {
	Acquire(reason string) error
	AcquireExceptLastDitch(reason string) error
	Release() error
}

type PowerCommander interface {
	RequestHibernate() error
}

type AlarmController interface {
	Start(duration time.Duration) error
	Stop() error
	SetHornEnabled(enabled bool)
	BlinkHazards() error
}

func New(
	motion MotionRPC,
	pub StatusPublisher,
	inh SuspendInhibitor,
	alarm AlarmController,
	power PowerCommander,
	alarmDuration int,
	log *slog.Logger,
) *StateMachine {
	return &StateMachine{
		state:               StateInit,
		events:              make(chan Event, 100),
		done:                make(chan struct{}),
		log:                 log,
		motion:              motion,
		publisher:           pub,
		inhibitor:           inh,
		alarmController:     alarm,
		powerCommander:      power,
		timers:              make(map[string]*time.Timer),
		timerGeneration:     make(map[string]uint64),
		alarmEnabled:        false,
		vehicleStandby:      false,
		level2Cycles:        0,
		requestDisarm:       false,
		alarmDuration:       alarmDuration,
		hairTriggerEnabled:  false,
		hairTriggerDuration: 3,
		l1CooldownDuration:  2,
		quietTime:           30,
		preSeatboxState:     StateInit,
		seatboxLockClosed:   true,

		motionTriggerEnabled: true,

		handlebarSettled: true,
		umsActive:        false,
	}
}

func isTamperTrigger(e Event) bool {
	switch e.(type) {
	case BMXInterruptEvent, InputTriggerEvent:
		return true
	}
	return false
}

func triggerSourceOf(e Event) (string, bool) {
	switch ev := e.(type) {
	case InputTriggerEvent:
		return ev.Source.String(), true
	case BMXInterruptEvent:
		return "motion", true
	case UnauthorizedSeatboxEvent:
		return "seatbox", true
	}
	return "", false
}

func (sm *StateMachine) Run(ctx context.Context) {
	sm.log.Info("starting state machine")
	defer close(sm.done)

	for {
		select {
		case event := <-sm.events:
			sm.handleEvent(ctx, event)

		case <-ctx.Done():
			sm.log.Info("state machine stopped")
			sm.cleanupTimers()
			return
		}
	}
}

func (sm *StateMachine) SendEvent(event Event) {
	select {
	case sm.events <- event:
	case <-sm.done:
	}
}

func (sm *StateMachine) RuntimeArm() { sm.SendEvent(RuntimeArmEvent{}) }

func (sm *StateMachine) RuntimeStop() { sm.SendEvent(RuntimeStopEvent{}) }

func (sm *StateMachine) RuntimeDisarm() { sm.SendEvent(RuntimeDisarmEvent{}) }

func (sm *StateMachine) State() State {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.state
}

func (sm *StateMachine) handleEvent(ctx context.Context, event Event) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if expiry, ok := event.(timerExpiry); ok {
		if sm.timerGeneration[expiry.name] != expiry.generation {
			return
		}
		event = expiry.event
	}

	// Track the raw vehicle state so onEnterDisarmed can tell a transient
	// non-stand-by state (waiting-seatbox) from the rider actually using the
	// scooter. Only the latter cancels a pending post-wake re-hibernate.
	if e, ok := event.(VehicleStateChangedEvent); ok {
		sm.lastVehicleState = e.State
		if sm.runtimeDisarmed && vehicleInUse(e.State) {
			sm.runtimeDisarmSawInUse = true
		}
	}

	if _, ok := event.(RuntimeDisarmEvent); ok && sm.alarmEnabled {
		sm.runtimeDisarmed = true
		sm.runtimeDisarmSawInUse = vehicleInUse(sm.lastVehicleState)
		sm.stopTimer("post_alarm_cooldown")
		sm.startTimer("runtime_disarm", runtimeDisarmDuration, RuntimeDisarmTimerEvent{})
		sm.log.Info("runtime disarm started", "duration", runtimeDisarmDuration)
	}

	if _, ok := event.(RuntimeArmEvent); ok {
		sm.clearRuntimeDisarm("runtime arm")
	}

	if e, ok := event.(AlarmModeChangedEvent); ok && !e.Enabled {
		sm.clearRuntimeDisarm("alarm disabled")
	}

	if _, ok := event.(RuntimeDisarmTimerEvent); ok {
		if !sm.runtimeDisarmed {
			return
		}
		sm.clearRuntimeDisarm("maximum duration elapsed")
		if sm.state != StateDisarmed || !sm.alarmEnabled || !sm.vehicleStandby || sm.umsActive {
			return
		}
	}

	if e, ok := event.(HornSettingChangedEvent); ok {
		sm.alarmController.SetHornEnabled(e.Enabled)
		return
	}

	if e, ok := event.(AlarmDurationChangedEvent); ok {
		sm.alarmDuration = e.Duration
		sm.log.Info("alarm duration updated", "duration", e.Duration)
		return
	}

	if e, ok := event.(HairTriggerSettingChangedEvent); ok {
		sm.hairTriggerEnabled = e.Enabled
		sm.log.Info("hair trigger setting updated", "enabled", e.Enabled)
		return
	}

	if e, ok := event.(HairTriggerDurationChangedEvent); ok {
		sm.hairTriggerDuration = e.Duration
		sm.log.Info("hair trigger duration updated", "duration", e.Duration)
		return
	}

	if e, ok := event.(L1CooldownDurationChangedEvent); ok {
		sm.l1CooldownDuration = e.Duration
		sm.log.Info("L2 escalation delay updated", "duration", e.Duration)
		return
	}

	if e, ok := event.(QuietTimeChangedEvent); ok {
		if e.Duration < 1 || e.Duration > 300 {
			sm.log.Warn("invalid alarm quiet time", "seconds", e.Duration)
			return
		}
		sm.quietTime = e.Duration
		sm.log.Info("quiet time before rearming updated", "seconds", e.Duration)
		if alarmEpisodeState(sm.state) {
			sm.scheduleQuietTimer()
		}
		return
	}

	if e, ok := event.(MotionTriggerSettingChangedEvent); ok {
		sm.motionTriggerEnabled = e.Enabled
		sm.log.Info("motion trigger source updated", "enabled", e.Enabled)
		return
	}

	if e, ok := event.(UMSModeChangedEvent); ok {
		if sm.umsActive == e.Active {
			return
		}
		sm.umsActive = e.Active
		sm.log.Info("USB mass-storage mode changed", "active", e.Active)
		// Fall through: the clamp below forces disarmed on entry, and the
		// disarmed transition rule re-arms on exit.
	}

	if _, ok := event.(HandlebarSettleTimerEvent); ok {
		sm.handlebarSettled = true
		sm.log.Debug("handlebar settling window elapsed, handlebar triggers live again")
		return
	}

	if e, ok := event.(HibernationImminentEvent); ok {
		changed := sm.hibernationImminent != e.Imminent
		sm.hibernationImminent = e.Imminent
		if changed {
			sm.log.Info("hibernation-imminent flag updated", "imminent", e.Imminent)
		}
		if e.Imminent && sm.runtimeDisarmed {
			sm.clearRuntimeDisarm("hibernation started")
			if sm.state == StateDisarmed && sm.alarmEnabled && sm.vehicleStandby && !sm.umsActive {
				// Enter Armed before suspend so motion-service can confirm its profile.
			} else {
				return
			}
		} else {
			if sm.state == StateArmed && changed {
				if e.Imminent {
					sm.confirmHibernationProfile(ctx)
				} else {
					// Armed holds nothing else; a leftover hold would block suspend.
					sm.stopPrepareHibernationRetry()
					if err := sm.inhibitor.Release(); err != nil {
						sm.log.Error("failed to release inhibitor", "error", err)
					}
				}
			}
			return
		}
	}

	if _, ok := event.(PrepareHibernationRetryTimerEvent); ok {
		if sm.state == StateArmed && sm.hibernationImminent {
			sm.confirmHibernationProfile(ctx)
		}
		return
	}

	if _, ok := event.(HibernateAfterWakeTimerEvent); ok {
		if sm.state == StateArmed && sm.wakeFromHibernation && sm.vehicleStandby {
			sm.wakeFromHibernation = false
			sm.log.Info("hibernate cooldown elapsed, requesting re-hibernate")
			if err := sm.powerCommander.RequestHibernate(); err != nil {
				sm.log.Error("failed to request hibernation", "error", err)
			}
		}
		return
	}

	if _, ok := event.(PostAlarmCooldownTimerEvent); ok {
		if sm.state != StateDisarmed || !sm.alarmEnabled || !sm.vehicleStandby || sm.runtimeDisarmed {
			return
		}
		if sm.wakeFromHibernation {
			// Enter Armed first so motion hardware is ready for the next wake.
			sm.wakeFromHibernation = false
			sm.log.Info("post-alarm cooldown elapsed, arming and requesting re-hibernate")
			sm.exitState(ctx, StateDisarmed)
			sm.state = StateArmed
			sm.enterState(ctx, StateArmed)
			sm.publishCurrentStatus()
			if err := sm.powerCommander.RequestHibernate(); err != nil {
				sm.log.Error("failed to request hibernation", "error", err)
			}
			return
		}

	}

	if _, ok := event.(Level1TriggerDelayTimerEvent); ok {
		if sm.state == StateTriggerLevel1Wait {
			sm.triggerLevel1Cue()
		}
		return
	}

	// Disabled motion must not alarm, but a hibernation wake still needs its
	// cooldown bookkeeping.
	if be, ok := event.(BMXInterruptEvent); ok && !sm.motionTriggerEnabled {
		if be.Data == "wake-hibernation" {
			sm.wakeFromHibernation = true
		}
		sm.log.Debug("dropping motion event, motion trigger source disabled", "data", be.Data)
		return
	}

	// Drop, rather than defer, stale edges from the vehicle's own lock cycle.
	if e, ok := event.(InputTriggerEvent); ok && e.Source.isHandlebar() && !sm.handlebarSettled {
		sm.log.Debug("dropping handlebar trigger, still inside the post-arm settling window",
			"source", e.Source.String())
		return
	}

	if e, ok := event.(QuietTimerEvent); ok {
		if !alarmEpisodeState(sm.state) || e.Generation != sm.quietGeneration {
			return
		}
		sm.quietElapsed = true
		sm.log.Info("alarm quiet interval elapsed", "seconds", sm.quietTime)
	}
	if e, ok := event.(AlarmBurstTimerEvent); ok {
		if sm.state != StateTriggerLevel2 || e.Generation != sm.burstGeneration {
			return
		}
	}

	oldState := sm.state
	sm.log.Debug("handling event",
		"event", event.Type(),
		"state", oldState.String())

	newState := sm.getTransition(event)

	// Nothing may arm or escalate while the rider is handling the USB cable.
	if sm.umsActive && newState != StateInit && newState != StateDisarmed && newState != StateWaitingEnabled {
		sm.log.Info("suppressing alarm state change, USB mass-storage mode active",
			"event", event.Type(), "from", oldState.String(), "requested", newState.String())
		newState = StateDisarmed
	}

	if alarmEpisodeState(newState) {
		if !alarmEpisodeState(oldState) {
			sm.level2Cycles = 0
		}
		_, disturbance := triggerSourceOf(event)
		if _, manual := event.(ManualTriggerEvent); manual {
			disturbance = true
		}
		if !alarmEpisodeState(oldState) || disturbance {
			sm.lastDisturbance = time.Now()
			sm.scheduleQuietTimer()
		}
	} else if alarmEpisodeState(oldState) {
		sm.stopTimer("quiet")
		sm.quietGeneration++
		sm.lastDisturbance = time.Time{}
	}

	if newState != oldState {

		if oldState == StateTriggerLevel1 && newState == StateTriggerLevel2 && isTamperTrigger(event) {
			sm.log.Info("tampering detected during L1, blinking hazards", "event", event.Type())
			if err := sm.alarmController.BlinkHazards(); err != nil {
				sm.log.Error("failed to blink hazards", "error", err)
			}
		}

		sm.exitState(ctx, oldState)
		sm.state = newState
		sm.log.Info("state transition",
			"from", oldState.String(),
			"to", newState.String(),
			"event", event.Type())
		sm.enterState(ctx, newState)

		// Publish provenance before status so observers see a matching source.
		sm.publishTriggerSource(event)
		sm.publishCurrentStatus()
	}
}

func (sm *StateMachine) publishTriggerSource(event Event) {
	source, ok := triggerSourceOf(event)
	if !ok {
		return
	}
	if err := sm.publisher.PublishTrigger(source, time.Now()); err != nil {
		sm.log.Error("failed to publish trigger source", "source", source, "error", err)
	}
}

func (sm *StateMachine) publishCurrentStatus() {
	status := sm.stateToStatus(sm.state)
	if err := sm.publisher.PublishStatus(status); err != nil {
		sm.log.Error("failed to publish status", "error", err)
	}
}

func (sm *StateMachine) stateToStatus(state State) string {
	switch state {
	case StateWaitingEnabled:
		return "disabled"
	case StateDisarmed:
		return "disarmed"
	case StateDelayArmed:
		return "delay-armed"
	case StateArmed:
		return "armed"
	case StateTriggerLevel1Wait, StateTriggerLevel1:
		return "level-1-triggered"
	case StateTriggerLevel2, StateWaitingMovement:
		return "level-2-triggered"
	case StateSeatboxAccess:
		return "seatbox-access"
	default:
		return "unknown"
	}
}

// confirmHibernationProfile synchronously gates hibernation on the stricter
// motion profile; reactive profile updates are insufficient once power is
// removed. The hold yields to last-ditch hibernation so a failing handshake
// cannot drain the AUX battery.
func (sm *StateMachine) confirmHibernationProfile(ctx context.Context) {
	const reason = "Preparing motion for hibernation"
	if err := sm.inhibitor.AcquireExceptLastDitch(reason); err != nil {
		sm.log.Error("failed to acquire suspend inhibitor", "error", err)
	}
	sm.log.Info("requesting motion-service prepare-hibernation", "attempt", sm.prepareRetries+1)
	if err := sm.motion.PrepareHibernation(ctx); err != nil {
		delay := prepareHibernationRetryDelay(sm.prepareRetries)
		sm.prepareRetries++
		sm.log.Error("prepare-hibernation failed, holding suspend inhibitor", "error", err, "retry_in", delay)
		// A no-op unless the first acquire failed.
		if err := sm.inhibitor.AcquireExceptLastDitch(reason); err != nil {
			sm.log.Error("failed to hold suspend inhibitor after motion preparation failure", "error", err)
		}
		sm.startTimer("prepare_hibernation_retry", delay, PrepareHibernationRetryTimerEvent{})
		return
	}
	sm.log.Info("motion-service confirmed armed-hibernation profile")
	sm.stopPrepareHibernationRetry()
	if err := sm.inhibitor.Release(); err != nil {
		sm.log.Error("failed to release inhibitor", "error", err)
	}
}

func prepareHibernationRetryDelay(failures int) time.Duration {
	delay := prepareHibernationRetryMin
	for i := 0; i < failures && delay < prepareHibernationRetryMax; i++ {
		delay *= 2
	}
	return min(delay, prepareHibernationRetryMax)
}

func (sm *StateMachine) stopPrepareHibernationRetry() {
	sm.stopTimer("prepare_hibernation_retry")
	sm.prepareRetries = 0
}

func alarmEpisodeState(state State) bool {
	switch state {
	case StateTriggerLevel1Wait, StateTriggerLevel1, StateTriggerLevel2, StateWaitingMovement:
		return true
	}
	return false
}

func (sm *StateMachine) scheduleQuietTimer() {
	sm.quietElapsed = false
	sm.quietGeneration++
	generation := sm.quietGeneration
	delay := time.Until(sm.lastDisturbance.Add(time.Duration(sm.quietTime) * time.Second))
	// A queued expiry from before a disturbance must not end the renewed episode.
	sm.startTimer("quiet", delay, QuietTimerEvent{Generation: generation})
}

type timerExpiry struct {
	name       string
	generation uint64
	event      Event
}

func (e timerExpiry) Type() string { return e.event.Type() }

func (sm *StateMachine) startTimer(name string, duration time.Duration, event Event) {
	sm.stopTimer(name)
	generation := sm.timerGeneration[name]
	timer := time.AfterFunc(duration, func() {
		sm.SendEvent(timerExpiry{name: name, generation: generation, event: event})
	})

	sm.timers[name] = timer
	sm.log.Debug("started timer", "name", name, "duration", duration)
}

func (sm *StateMachine) stopTimer(name string) {
	sm.timerGeneration[name]++
	if timer, ok := sm.timers[name]; ok {
		timer.Stop()
		delete(sm.timers, name)
		sm.log.Debug("stopped timer", "name", name)
	}
}

func (sm *StateMachine) clearRuntimeDisarm(reason string) {
	if !sm.runtimeDisarmed {
		return
	}
	sm.runtimeDisarmed = false
	sm.runtimeDisarmSawInUse = false
	sm.stopTimer("runtime_disarm")
	sm.log.Info("runtime disarm ended", "reason", reason)
}

func (sm *StateMachine) cleanupTimers() {
	for name := range sm.timers {
		sm.stopTimer(name)
	}
}
