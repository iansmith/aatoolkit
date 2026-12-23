package twilio

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"time"
)

// endWithFarewell is the ending both timers share: the farewell, then the
// error naming which timer ran out. sentinel is that timer's own sentinel, and
// missing and bound say what it waited for and for how long, so each ending's
// message has one definition and the two cannot drift apart in shape.
func endWithFarewell(ctx context.Context, sink *carrierMediaSink, clip []byte, sentinel error, missing string, bound time.Duration) error {
	sink.playFarewell(ctx, clip, sentinel)
	return fmt.Errorf("%w: no %s for %s", sentinel, missing, bound)
}

// realtimeFarewellMarkPrefix begins the name of the mark the engine writes
// after the farewell clip, so it can recognise the echo that says the caller
// heard it. The call's own stream SID completes it.
//
// Per call rather than a constant, because an echo is matched by NAME and a
// consumer's own marks travel the same wire: a fixed name could be written by
// a consumer too, and its echo would then resolve this wait early. The stream
// SID is the one string on this call the engine knows a consumer's mark name
// cannot accidentally be.
const realtimeFarewellMarkPrefix = "aatoolkit-farewell-"

// playFarewell writes clip to the carrier and waits for the carrier to report
// it played, so HandleStreamRealtime's CloseNow defer runs AFTER the caller has
// actually heard it. A farewell cut off mid-word is worse than none.
//
// Nothing here is new machinery: the frames go through the sink's own
// write slot, and the wait is the mark protocol AATK-105 built. The loop is
// stopped and the carrier cleared ONCE, ahead of the clip rather than per
// frame, since after the first frame there is nothing left to stop.
//
// The frames are written as fast as the carrier accepts them rather than paced
// one per frame-time, and that differs from filler.play deliberately. Pacing
// exists there so a reply cannot end up queued behind the loop; here nothing
// follows the clip, and the mark's own bound — derived from the playout queued
// ahead of it — is what waits out the real time the audio takes to play.
//
// An empty clip is inert: the branch then ends the call at its bound with
// nothing written. A write failure ends the attempt rather than the call,
// because the call is already ending; the error the caller returns is the
// timer's own either way.
//
// why is the sentinel of the timer that ran out, and names it in the log line,
// so each ending's name has one definition — its sentinel's text.
//
// Every WRITE here is bounded, for the reason handleMarkRequest bounds its own:
// this runs on the select loop that observes every way the call can end, and it
// runs AHEAD of the CloseNow that would otherwise unblock a stalled carrier
// write. On the call's own unbounded context a carrier that stopped reading
// would park this branch forever and void the timer's bound entirely — the one
// guarantee this exit path exists to make. The WAIT for the echo is deliberately
// not bounded here: it carries the mark's own bound, derived from the playout
// the clip queued, which is the real time the audio takes to play.
func (s *carrierMediaSink) playFarewell(ctx context.Context, clip []byte, why error) {
	if len(clip) == 0 {
		return
	}
	log.Printf("%v: playing the farewell before ending the call", why)

	// bounded gives one carrier write its own deadline; see the paragraph above.
	bounded := func(write func(context.Context) error) error {
		return boundedWrite(ctx, write)
	}

	// The carrier may be holding audio the goodbye must not sit behind — the
	// hold loop if one is playing, and equally whatever the backend dumped
	// before it went quiet, which the idle guard fires on rather than waits
	// out. Before the flag below, since that flag is what makes clear a no-op.
	// clear rather than Clear: this is the engine's own clear, not the caller
	// speaking, so it must not reach the caller-silence bound (AATK-163).
	//
	// UNCONDITIONAL, and both halves of that are load-bearing.
	//
	// Not routed through stopFillerAndClear, which sends its clear only on the
	// filler's stop EDGE — and that edge belongs to whichever caller took it
	// first. Media and Clear run on Bridge.Run's read loop and call filler.stop
	// too, so one of them arriving as a timer fires can consume the edge
	// microseconds ahead of this, leaving stopFillerAndClear here with nothing
	// to report and no clear to send; that caller's OWN clear is then dropped by
	// the gate below, and the goodbye ships behind whatever the carrier still
	// holds of the loop.
	//
	// Not gated on a filler being configured either. The stale audio the clear
	// discards is not only the loop's: a backend that burst-dumped a long reply
	// and then stopped answering leaves the rest of it queued, and the idle
	// guard fires on the silence that followed rather than on the queue draining.
	// Without the clear the goodbye ships behind it AND the mark's bound is
	// derived from it, so the wait below — which every teardown this function's
	// caller owns sits behind — lasts the backlog rather than the clip. A call
	// that supplies no farewell never reaches here at all, so this writes
	// nothing on any wire that was silent before.
	s.filler.stop()
	if err := bounded(s.clear); err != nil {
		log.Printf("twilio: realtime: farewell audio: clear: %v", err)
		return
	}

	// From here the clip owns the carrier: a backend that finally speaks must
	// not interleave with it, and a speech_started must not clear it away. Not
	// unset — the call ends the moment this returns.
	s.farewelling.Store(true)

	// The flag alone is not enough, because the hold loop does not write
	// through Media: filler.play writes through fillerMedia, which takes the
	// carrier's write slot directly. stop() above only ended the CURRENT
	// episode — the machine can still be RE-ARMED, by an observe running on
	// the server-event drain goroutine for an event Bridge.Run read just as
	// a timer fired. Delay later that arm would start the loop over the
	// goodbye, which the farewell wait is long enough to allow. shutdown
	// latches the machine off for good, which is the truth of this path: the
	// call ends the moment this function returns.
	s.filler.shutdown()

	for off := 0; off < len(clip); off += defaultFrameBytes {
		payload := base64.StdEncoding.EncodeToString(clip[off:min(off+defaultFrameBytes, len(clip))])
		if err := bounded(func(c context.Context) error { return s.farewellMedia(c, payload) }); err != nil {
			log.Printf("twilio: realtime: farewell audio: %v", err)
			return
		}
	}

	// Registered before the write, not after: the echo can arrive as soon as
	// Mark returns, and a waiter registered afterwards would miss it and sit
	// out the whole bound.
	name := realtimeFarewellMarkPrefix + s.streamSID
	played := s.marks.await(name)
	if err := bounded(func(c context.Context) error { return s.Mark(c, name) }); err != nil {
		log.Printf("twilio: realtime: farewell audio: mark: %v", err)
		return
	}
	select {
	case <-played:
	case <-ctx.Done():
	}
}
