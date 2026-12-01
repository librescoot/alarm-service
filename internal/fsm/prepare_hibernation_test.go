package fsm

import (
	"context"
	"errors"
	"testing"
)

func startFailingHibernationHandshake(t *testing.T) (*StateMachine, *mockMotionRPC, *mockSuspendInhibitor) {
	t.Helper()
	sm, motion, _, inhibitor, _ := createTestStateMachine()
	t.Cleanup(sm.cleanupTimers)
	sm.state = StateArmed
	sm.alarmEnabled = true
	sm.vehicleStandby = true
	motion.prepareErr = errors.New("motion-service restarting")
	sm.handleEvent(context.Background(), HibernationImminentEvent{Imminent: true})
	if motion.prepareCalls != 1 || !inhibitor.acquired || !inhibitor.exceptLastDitch {
		t.Fatalf("failed handshake: calls=%d held=%v exceptLastDitch=%v", motion.prepareCalls, inhibitor.acquired, inhibitor.exceptLastDitch)
	}
	return sm, motion, inhibitor
}

func retryExpiry(sm *StateMachine) timerExpiry {
	return timerExpiry{
		name:       "prepare_hibernation_retry",
		generation: sm.timerGeneration["prepare_hibernation_retry"],
		event:      PrepareHibernationRetryTimerEvent{},
	}
}

func TestFailedHibernationHandshakeRetriesUntilConfirmed(t *testing.T) {
	sm, motion, inhibitor := startFailingHibernationHandshake(t)
	ctx := context.Background()
	stale := retryExpiry(sm)

	sm.handleEvent(ctx, retryExpiry(sm))
	if motion.prepareCalls != 2 || !inhibitor.acquired || sm.prepareRetries != 2 {
		t.Fatalf("retry: calls=%d held=%v retries=%d", motion.prepareCalls, inhibitor.acquired, sm.prepareRetries)
	}
	sm.handleEvent(ctx, stale)
	if motion.prepareCalls != 2 {
		t.Fatal("superseded retry timer ran another handshake")
	}

	motion.prepareErr = nil
	sm.handleEvent(ctx, retryExpiry(sm))
	if motion.prepareCalls != 3 || inhibitor.acquired {
		t.Fatalf("confirmation: calls=%d held=%v", motion.prepareCalls, inhibitor.acquired)
	}
	if _, pending := sm.timers["prepare_hibernation_retry"]; pending || sm.prepareRetries != 0 {
		t.Fatal("retry state survived confirmation")
	}
}

func TestHibernationHandshakeRetryStops(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event Event
		state State
	}{
		{"hibernation-cancelled", HibernationImminentEvent{Imminent: false}, StateArmed},
		{"vehicle-unlocked", VehicleStateChangedEvent{State: VehicleStateParked}, StateDisarmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm, motion, inhibitor := startFailingHibernationHandshake(t)
			ctx := context.Background()
			pending := retryExpiry(sm)

			sm.handleEvent(ctx, tc.event)
			if sm.State() != tc.state || inhibitor.acquired {
				t.Fatalf("state=%s held=%v", sm.State(), inhibitor.acquired)
			}
			if _, ok := sm.timers["prepare_hibernation_retry"]; ok || sm.prepareRetries != 0 {
				t.Fatal("retry still scheduled")
			}
			sm.handleEvent(ctx, pending)
			sm.handleEvent(ctx, PrepareHibernationRetryTimerEvent{})
			if motion.prepareCalls != 1 {
				t.Fatalf("handshake retried after it stopped applying: calls=%d", motion.prepareCalls)
			}
		})
	}
}
