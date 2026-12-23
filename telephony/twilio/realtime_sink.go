package twilio

import (
	"context"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/iansmith/aatoolkit/telephony"
	"github.com/iansmith/aatoolkit/telephony/realtime"
)

// defaultFrameBytes is one MuLawFrameMS frame of mu-law audio.
const defaultFrameBytes = telephony.SampleRateHz * telephony.MuLawFrameMS / 1000

// wsWriter is the part of *websocket.Conn the carrier sink writes through.
type wsWriter interface {
	Write(ctx context.Context, typ websocket.MessageType, data []byte) error
}

// carrierMediaSink is the carrier-facing side of the bridge: it writes the
// backend's audio and barge-in signals to the Twilio Media Streams WebSocket.
// Audio arrives base64 and is placed on the wire unchanged.
type carrierMediaSink struct {
	conn      wsWriter
	streamSID string

	// carrierAudioCh is the consumer's observation channel for what this sink
	// sends to the carrier, resolved once at construction time by
	// HandleStreamRealtime (see the comment at the NewBridge call site) and
	// nil when no consumer asked for one. Instrumenting Media/Clear directly,
	// rather than deriving records from bridge.Events(), is deliberate: that
	// event stream drops once its 16-slot buffer fills while Bridge.Run calls
	// this sink unconditionally, so an Events()-sourced observer would
	// silently under-report what actually shipped to the carrier.
	carrierAudioCh chan<- CarrierAudio

	// carrierAudioDropped counts records dropped because carrierAudioCh was
	// full. No lock, and what makes that safe is WHERE it is touched: every
	// delivery happens inside writeSem, as the afterWrite of the write it
	// describes, so the one slot serialises the counter along with the writes.
	// It has to, since AATK-108: the filler's play goroutine delivers records
	// too, so the "only Bridge.Run's read loop touches this" reasoning this
	// field carried before is no longer true of the callers, only of the slot.
	carrierAudioDropped int

	// writeSem serialises every write to the carrier connection through one
	// chokepoint. It exists because this sink has TWO writers: Bridge.Run's
	// read loop calls Media and Clear, while HandleStreamRealtime's select
	// loop calls Mark and playoutMark. Ordering is what a mark is for, so the
	// two cannot simply race — a mark that overtook a media frame would report
	// a playout position that has not happened.
	//
	// A one-slot channel rather than a sync.Mutex, and THAT part is
	// load-bearing for the reason realtime.Client.writeSem states in full:
	// acquisition has to honour ctx, because the two writers do not carry the
	// same kind of deadline. Media and Clear are written on the call's own
	// context, which has none; Mark is written under a bounded one, from the
	// select loop that observes every way the call can end. sync.Mutex.Lock
	// cannot be cancelled, so a plain mutex would put an unbounded wait in
	// front of a bounded write and void its deadline — wedging that loop.
	writeSem chan struct{}

	// playout is how much written audio has not been heard yet, which is what
	// a mark's echo bound is derived from. Guarded by writeSem: every method
	// on it runs inside the slot, beside the write it accounts for, so the
	// figure a mark's bound is computed from is the queue that mark actually
	// sits behind.
	playout playoutClock

	// marks tracks the marks written and not yet echoed, nil when the consumer
	// asked for none — see markTracker, whose methods all tolerate nil.
	marks *markTracker

	// farewelling is set for as long as the farewell clip owns the carrier.
	// While it is set, Media and Clear DROP the backend's audio and its
	// barge-in signal instead of writing them.
	//
	// That is the point rather than a side effect. The bridge is still reading
	// the backend when the idle guard fires, so a backend that finally speaks
	// mid-goodbye would interleave frames with the clip, and a speech_started
	// would send a clear that discards the queued goodbye outright — the
	// farewell cut off mid-word that this whole exit path exists to prevent.
	// Whatever the backend says now is arriving after the call has been
	// decided to end, and the caller is owed the goodbye instead.
	//
	// atomic rather than mutex-guarded because the two sides are different
	// goroutines and neither may wait on the other: playFarewell runs on
	// HandleStreamRealtime's select loop, Media and Clear on Bridge.Run's read
	// loop, which is also what feeds the carrier.
	farewelling atomic.Bool

	// filler is the loop played while the backend is silent, nil when the
	// consumer asked for none — see filler, whose methods all tolerate nil.
	// The sink holds it because the sink is where the loop has to STOP: Media
	// and Clear are called for every audio delta and every speech_started,
	// unconditionally, which no other seam on this path can promise.
	filler *filler

	// silence is the caller-silence bound, nil when the consumer set none —
	// see callerSilence, whose methods all tolerate nil. The sink holds it for
	// the reason it holds the filler, inverted: the bound's STOPS have to be
	// lossless, and Clear and Media are where caller speech and agent audio
	// arrive without a drop.
	silence *callerSilence
}

// newCarrierMediaSink builds the sink with its write slot open. A constructor
// rather than a struct literal because writeSem must exist: a nil channel
// blocks forever in a send, so a sink assembled without it would hang on its
// first write rather than fail visibly.
func newCarrierMediaSink(conn wsWriter, streamSID string, carrierAudioCh chan<- CarrierAudio, marks *markTracker, fill *filler, silence *callerSilence) *carrierMediaSink {
	return &carrierMediaSink{
		conn:           conn,
		streamSID:      streamSID,
		carrierAudioCh: carrierAudioCh,
		marks:          marks,
		filler:         fill,
		silence:        silence,
		writeSem:       make(chan struct{}, 1),
	}
}

var _ realtime.MediaSink = (*carrierMediaSink)(nil)

// write is the single chokepoint every carrier write funnels through, and
// afterWrite is whatever bookkeeping belongs to that write and must not be
// separable from it — the playout clock, and a mark's bound.
//
// Inside the slot rather than after it, which is the point of taking a
// closure at all: the playout figure a mark's bound is derived from is the
// queue as of that mark's own write, so a media frame slipping in between the
// write and the accounting would change the answer. Holding the slot across
// both is what makes them one step.
//
// The wait for the slot is taken under ctx, so a caller's deadline covers the
// whole write — the queueing behind the other writer as well as the write
// itself. See writeSem for why that is not optional.
//
// build produces the message, INSIDE the slot, and may decline: false means
// the caller no longer wants this write and write returns (false, nil) having
// written nothing. That is the seam filler audio needs and the reason building
// is a callback rather than a parameter — a filler frame's right to be on the
// wire expires the moment the reply's first frame stops the loop, and only a
// decision taken inside the slot can be ordered against the clear that goes
// with it. The farewelling gate (gatedMessage) and a playout mark's claim
// (playoutMark, AATK-163) decline through the same seam for the same reason;
// every other caller always writes.
func (s *carrierMediaSink) write(ctx context.Context, build func() ([]byte, bool), afterWrite func()) (bool, error) {
	select {
	case s.writeSem <- struct{}{}:
	case <-ctx.Done():
		return false, fmt.Errorf("twilio: realtime: awaiting carrier write slot: %w", ctx.Err())
	}
	defer func() { <-s.writeSem }()

	msg, ok := build()
	if !ok {
		return false, nil
	}
	if err := s.conn.Write(ctx, websocket.MessageText, msg); err != nil {
		return false, err
	}
	if afterWrite != nil {
		afterWrite()
	}
	return true, nil
}

// staticMessage is the build callback for a caller that already has its bytes
// and always means to write them, whatever else is happening on the carrier —
// today the mark, and the farewell's own frames.
func staticMessage(msg []byte) func() ([]byte, bool) {
	return func() ([]byte, bool) { return msg, true }
}

// gatedMessage is staticMessage with the farewelling gate: bytes already built,
// written unless the goodbye has taken the carrier by the time this runs.
//
// The gate has to be evaluated HERE, inside the write slot, and that is the
// whole reason building is a callback. The early returns in Media and Clear test
// the flag BEFORE queueing for the slot, on Bridge.Run's read loop and on the
// call's own unbounded context, so a Media or Clear that passed the test can
// still be parked on the slot when playFarewell sets the flag — and the slot has
// no fairness, so it lands in the MIDDLE of the clip. A clear there is the worst
// case: Twilio empties its buffer and the queued goodbye is gone, which is the
// farewell cut off mid-word that this exit path exists to prevent.
//
// One definition rather than a copy in Media's helper and another in Clear: the
// two need the same decision at the same instant, and a gate that drifted apart
// between them would be a gate on one write kind only (CLAUDE.md #4/#5).
func (s *carrierMediaSink) gatedMessage(msg []byte) func() ([]byte, bool) {
	return func() ([]byte, bool) {
		if s.farewelling.Load() {
			return nil, false
		}
		return msg, true
	}
}

// Media delivers one chunk of the backend's audio to the carrier.
//
// It is also where filler audio stops, and the ORDER here is AATK-108's
// central promise: the loop is stopped, the carrier is cleared, and only then
// is the reply's first frame written. A clear sent after that frame would
// discard the reply itself; a clear not sent at all would leave the reply
// queued behind however much of the loop the carrier has buffered, which is
// the delay filler audio exists to hide rather than to cause.
//
// When the clear goes out and when it does not is stopFillerAndClear's.
func (s *carrierMediaSink) Media(ctx context.Context, payload string) error {
	if s.farewelling.Load() {
		// The goodbye owns the carrier; see the field. Cheap early out — the
		// binding test is gatedMessage's, inside the write slot.
		return nil
	}
	if err := s.stopFillerAndClear(ctx); err != nil {
		return err
	}
	return s.mediaWrite(ctx, payload, CarrierAudio{Payload: payload}, s.gatedMessage, s.silence.agentAudio)
}

// stopFillerAndClear ends the loop and, if it was actually playing, sends the
// clear the carrier is then owed — one definition of the ordering Media's doc
// calls AATK-108's central promise.
//
// The clear goes out only when the loop was actually PLAYING. A reply that
// arrived inside Delay merely disarms, and a call with no filler configured
// takes neither branch — s.filler is nil and both calls are no-ops, so a
// caller's wire output is byte-identical to what it was before AATK-108.
//
// playFarewell deliberately does NOT use this: the stop edge belongs to
// whichever caller took it first, so a Media or Clear racing a timer can
// consume it and leave the goodbye with no clear at all. See the comment there.
//
// The clear it sends is clear, not Clear: it is the engine's own, not the
// caller speaking, and counting it as speech would put the sink's count of
// speech starts ahead of the drain's for the rest of the call — which the
// caller-silence bound reads as speech the drain has not seen, and never
// writes a playout mark again.
func (s *carrierMediaSink) stopFillerAndClear(ctx context.Context) error {
	if !s.filler.stop() {
		return nil
	}
	return s.clear(ctx)
}

// mediaWrite is the encode-write-account step every media frame takes that
// already knows its bytes: Media and farewellMedia differ only in what happens
// BEFORE it and in the record they deliver.
//
// fillerMedia deliberately does not go through it. Its frame is built INSIDE
// the write slot and may decline there, which is the seam the whole stop path
// rests on; it shares the encoding and the accounting through the same
// helpers, but not this shape.
//
// build is which of the two ready-bytes callbacks this frame gets — the
// farewelling gate (gatedMessage) or none (staticMessage) — taken as a function
// rather than a bool so the decision names itself at the two call sites.
//
// after, when non-nil, runs at the end of the frame's afterWrite, inside the
// slot: Media passes the caller-silence bound's agentAudio there, so the
// bound's record of agent audio is ordered against a playout mark exactly as
// the two are on the wire. farewellMedia passes nil — the farewell is not the
// agent speaking.
func (s *carrierMediaSink) mediaWrite(ctx context.Context, payload string, rec CarrierAudio, build func([]byte) func() ([]byte, bool), after func()) error {
	msg, err := EncodeMediaB64(s.streamSID, payload)
	if err != nil {
		return err
	}
	_, err = s.write(ctx, build(msg), func() {
		s.playout.fed(muLawBytesInB64(payload), time.Now())
		s.deliverCarrierAudio(rec)
		if after != nil {
			after()
		}
	})
	return err
}

// farewellMedia writes one frame of the farewell clip (AATK-128).
//
// Separate from Media for the reason fillerMedia is: the record it delivers
// says which audio this was, and a farewell reported as backend speech would
// contradict the error the same call returns. It does NOT re-enter Media's stop
// path either — playFarewell stops the loop and clears once, ahead of the whole
// clip, rather than once per frame.
func (s *carrierMediaSink) farewellMedia(ctx context.Context, payload string) error {
	// staticMessage, not gatedMessage: the farewell is what the gate exists to
	// protect, so it is the one media write the gate must not stop.
	return s.mediaWrite(ctx, payload, CarrierAudio{Payload: payload, Farewell: true}, staticMessage, nil)
}

// fillerMedia writes one frame of filler audio, built inside the write slot by
// next, which returns false when the frame's right to be on the wire has
// expired. It reports whether it wrote.
//
// Separate from Media rather than a flag on it, because the two differ in
// every respect that matters here: this one may decline to write, it must not
// re-enter the stop path Media owns, and the record it delivers is marked as
// filler. What it shares with Media — the encoding, the playout accounting,
// the delivery — it shares through the same slot and the same helpers.
func (s *carrierMediaSink) fillerMedia(ctx context.Context, next func() (string, bool)) (bool, error) {
	var payload string
	return s.write(ctx, func() ([]byte, bool) {
		p, ok := next()
		if !ok {
			return nil, false
		}
		msg, err := EncodeMediaB64(s.streamSID, p)
		if err != nil {
			// EncodeMediaB64 marshals a struct of two strings, so this is
			// unreachable in practice; declining the write is the honest
			// answer rather than inventing an error path the caller would
			// treat as a carrier failure.
			log.Printf("twilio: realtime: filler audio: encode: %v", err)
			return nil, false
		}
		payload = p
		return msg, true
	}, func() {
		s.playout.fed(muLawBytesInB64(payload), time.Now())
		s.deliverCarrierAudio(CarrierAudio{Payload: payload, Filler: true})
	})
}

// Clear discards what the carrier has buffered. It is the barge-in signal:
// Bridge.Run calls it once for every speech_started (and every turn.resumed,
// its equivalent from a backend that sends no speech_started; AATK-167), and
// nothing else does.
// That is what lets it tell the caller-silence bound the caller has started
// speaking (AATK-163) — before the clear is written, so an echo the clear
// releases from the carrier is already stale when it arrives. The engine's own
// clears — the one Media sends ahead of a reply that interrupted the filler
// loop, and the farewell's — go through clear, which is the write alone.
func (s *carrierMediaSink) Clear(ctx context.Context) error {
	s.silence.callerSpoke()
	return s.clear(ctx)
}

// clear writes the carrier's clear, with nothing said to the caller-silence
// bound; see Clear for who calls which.
//
// The loop is stopped BEFORE the clear is written, not after, so no filler
// frame can be admitted between the two — filler.writeFrame takes its decision
// inside the write slot, against a machine this method stopped before it began
// queueing for that slot. Which of the two reaches the slot first does not
// matter: a frame already ahead of the clear is discarded by it, and one
// behind it runs its decision afterwards and finds the machine stopped.
//
// Whether the loop was playing is deliberately ignored here: on the barge-in
// path this clear is the one the caller is owed, and asking for a second would
// change barge-in semantics, which AATK-108 puts out of scope. On Media's path
// this call IS that second clear, and Media has already tested the same thing
// to decide whether to make it.
func (s *carrierMediaSink) clear(ctx context.Context) error {
	if s.farewelling.Load() {
		// The goodbye owns the carrier, and a clear here would discard it; see
		// the field. playFarewell sends its OWN clear before setting the flag,
		// so the hold loop is still flushed. Cheap early out — the binding test
		// is gatedMessage's, inside the write slot below.
		return nil
	}
	s.filler.stop()
	msg, err := EncodeClear(s.streamSID)
	if err != nil {
		return err
	}
	_, err = s.write(ctx, s.gatedMessage(msg), func() {
		// Barge-in: the carrier discards what it has buffered, so every
		// quantity derived from the playout clock must stop describing audio
		// nobody will hear. A mark written after this is owed the grace and
		// nothing more, instead of waiting out an abandoned reply.
		//
		// A mark already ARMED when this clear goes out keeps its original,
		// longer bound, and deliberately so. Twilio does not discard queued
		// marks on a clear: it empties the audio buffer and immediately echoes
		// back every mark still queued behind it. So the echo arrives at once,
		// markTracker.echo stops the timer, and the stale bound never fires —
		// shortening it here would buy nothing and would add a second path
		// into the tracker from this goroutine. Recorded because three review
		// rounds re-opened the question from this file alone.
		s.playout.flush(time.Now())
		s.deliverCarrierAudio(CarrierAudio{Clear: true})
	})
	return err
}

// Mark writes a Twilio mark named name to the carrier, after every media frame
// written before it, and arms the bound for its echo.
//
// Called only from HandleStreamRealtime's select loop — via handleMarkRequest
// for a consumer's mark, and via playFarewell for the engine's own (AATK-128).
// handleMarkRequest is where the reason the write belongs to the sink is
// stated. Nothing is delivered to the carrier-audio channel: a mark is not
// audio, and CarrierAudio's record kinds are what shipped as sound.
func (s *carrierMediaSink) Mark(ctx context.Context, name string) error {
	return s.writeMark(ctx, name, staticMessage, func(bound time.Duration) { s.marks.arm(name, bound) })
}

// playoutMark writes the caller-silence bound's playout mark named name, the
// mark whose echo says the agent's turn has finished playing (AATK-163).
// Called only from handlePlayoutMark, on HandleStreamRealtime's select loop.
//
// Whether it is written at all is decided INSIDE the write slot, by the
// bound's claim: the slot is what orders the decision against the audio and
// the caller's speech on the wire, so a claim taken outside it could admit a
// mark that some later frame had already overtaken. The generation the claim
// captures rides the arming into the tracker, which hands it back on the
// echo or the bound.
func (s *carrierMediaSink) playoutMark(ctx context.Context, name string, tag uint64) error {
	var gen uint64
	claimed := func(msg []byte) func() ([]byte, bool) {
		return func() ([]byte, bool) {
			g, ok := s.silence.claim(tag)
			if !ok {
				return nil, false
			}
			gen = g
			return msg, true
		}
	}
	return s.writeMark(ctx, name, claimed, func(bound time.Duration) {
		s.marks.armPlayout(name, bound, func() { s.silence.played(gen) })
	})
}

// writeMark is the step every mark takes: encode it, write it through the
// slot, and arm its echo bound inside the slot beside the write, from the
// playout queued ahead of it. Mark and playoutMark differ only in build —
// which ready-bytes callback the mark gets, as mediaWrite takes it — and in
// what arming means.
func (s *carrierMediaSink) writeMark(ctx context.Context, name string, build func([]byte) func() ([]byte, bool), arm func(bound time.Duration)) error {
	msg, err := EncodeMark(s.streamSID, name)
	if err != nil {
		return err
	}
	_, err = s.write(ctx, build(msg), func() {
		arm(s.markEchoBound(time.Now()))
	})
	return err
}

// markEchoBound is how long the carrier is given to echo a mark written now:
// the playout still queued ahead of it, plus telephony.MarkEchoGraceMS.
//
// Derived, not a constant: a mark written behind two seconds of audio cannot
// be judged late until that audio has had two seconds to play, or a carrier
// honoring the protocol perfectly is reported as having timed out simply for
// still playing.
//
// The playout term comes from telephony.MuLawDuration, the module's one
// definition of the μ-law byte-to-duration conversion. Its result is exact,
// keeping the sub-millisecond remainder; the truncating whole-millisecond
// spelling is a different function and must not be substituted.
//
// Called under writeSem, beside the write whose queue it describes.
func (s *carrierMediaSink) markEchoBound(now time.Time) time.Duration {
	return s.playout.outstanding(now) + telephony.MarkEchoGraceMS*time.Millisecond
}

// deliverCarrierAudio hands rec to carrierAudioCh without ever blocking, via
// the same sendOrDrop idiom deliver's stream drain uses. deliver drains a
// source channel from a goroutine it spawns; there is no source channel here,
// because rec originates inline beside the write it describes — in Media and
// Clear on Bridge.Run's read-loop goroutine, and since AATK-108 in fillerMedia
// on the filler's play goroutine as well. Inventing a source channel to route
// through deliver would reintroduce a per-call goroutine to drain it — the
// leak AATK-84's non-blocking, inline design exists to avoid.
//
// Every caller reaches this from inside writeSem, as the afterWrite of its own
// write. That is what serialises carrierAudioDropped now that the callers are
// on more than one goroutine; see the field.
func (s *carrierMediaSink) deliverCarrierAudio(rec CarrierAudio) {
	if s.carrierAudioCh == nil {
		return
	}
	sendOrDrop(s.carrierAudioCh, rec, &s.carrierAudioDropped, "carrier audio")
}
