package twilio

import (
	"strings"
	"testing"
	"time"
)

// Option-reachability tests for the realtime path (AATK-78): an option supplied
// where the handler is built reaches the call, and supplying none arms nothing.

// TestNewStreamHandler_WithIdleTimeoutBoundsASilentBackend is the assertion that
// could not be written before options existed. Same silent-backend fixture the
// direct-entry tests use, but entered through NewStreamHandler.
func TestNewStreamHandler_WithIdleTimeoutBoundsASilentBackend(t *testing.T) {
	be := newFakeRealtimeBackend(t)
	h := newRealtimeHarnessWith(t, NewStreamHandler(be.url(), WithIdleTimeout(idleGapTimeout)))

	err := h.waitDone(idleGapTimeout + 500*time.Millisecond)
	if err == nil {
		t.Fatal("an idle timeout supplied to NewStreamHandler must bound a silent backend")
	}
	if !strings.Contains(err.Error(), "idle timeout") {
		t.Fatalf("error must name the idle timeout, got: %v", err)
	}
}

// TestNewStreamHandler_WithNoOptionsLeavesASilentCallRunning pins the other
// half: the zero-option path arms nothing. A caller who supplies nothing must not acquire a bound by accident.
func TestNewStreamHandler_WithNoOptionsLeavesASilentCallRunning(t *testing.T) {
	be := newFakeRealtimeBackend(t)
	h := newRealtimeHarnessWith(t, NewStreamHandler(be.url()))

	time.Sleep(idleGapTimeout * 5)

	assertStillRunning(t, h, "NewStreamHandler with no options must arm no timer")
}

// --- WithFillerAudio's inert cases (AATK-108) ------------------------------
//
// The filler option carries a value rather than a channel, so its "asked for
// nothing" cases are not a nil channel but a zero field: a Delay of zero, or
// an empty Loop. Neither may write anything to the carrier —
// pinned here, beside the idle timeout's own zero case, rather than in the
// filler suite, because what they pin is the option's reachability and not
// the loop's behaviour.

// TestWithFillerAudio_ZeroDelayWritesNothing pins the documented off switch:
// Delay zero means never start, not start immediately.
func TestWithFillerAudio_ZeroDelayWritesNothing(t *testing.T) {
	be := newFakeRealtimeBackend(t)
	h := fillerHarness(t, be.url(), FillerConfig{Loop: fillerTestLoop()})
	waitBackendReady(t, be, h)
	wire := h.captureCarrierWire(t)

	armFiller(t, be)
	time.Sleep(fillerTestDelay * 3)

	if got := wire(); len(got) != 0 {
		t.Fatalf("a zero Delay must never start the loop, got %+v", got)
	}
}

// TestWithFillerAudio_EmptyLoopWritesNothing pins the other half: a delay with
// nothing to play must not write empty frames, and must not wedge looking for
// a frame in a zero-length ring.
func TestWithFillerAudio_EmptyLoopWritesNothing(t *testing.T) {
	be := newFakeRealtimeBackend(t)
	h := fillerHarness(t, be.url(), FillerConfig{Delay: fillerTestDelay})
	waitBackendReady(t, be, h)
	wire := h.captureCarrierWire(t)

	armFiller(t, be)
	time.Sleep(fillerTestDelay * 3)

	if got := wire(); len(got) != 0 {
		t.Fatalf("an empty Loop must never write to the carrier, got %+v", got)
	}
	assertStillRunning(t, h, "an empty Loop must not end the call")
}
