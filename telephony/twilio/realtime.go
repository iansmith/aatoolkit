package twilio

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/coder/websocket"
	"github.com/iansmith/aatoolkit/telephony/realtime"
)

// realtimeDialTimeout bounds the backend handshake. A backend that neither
// accepts nor refuses would otherwise hold the call open with silence on the
// line for as long as the carrier tolerates it.
const realtimeDialTimeout = 10 * time.Second

// realtimeSlowResolverWarning is how long a handshake resolver — the
// instructions or session-ID lookup, which the call cannot dial without — may
// run before the engine logs that it is still running (AATK-138).
//
// A warning, not a bound. A resolver is not context-aware, so it cannot be
// cancelled, only abandoned; abandoning it would mean dialing with a fallback
// value, and for either resolver the fallback is "" — a call with no persona,
// or with no session identity. A hang is visible and gets investigated; that
// substitution would not be. So the engine names the resolver and keeps
// waiting, and a resolver that never returns is diagnosable instead of a
// connected carrier with nothing on the line and nothing in the log.
const realtimeSlowResolverWarning = 2 * time.Second

// resolveHandshake runs one handshake resolution site, logging by name if it
// is still running after realtimeSlowResolverWarning. The timer is stopped
// when resolve returns, so the line is written only for a resolver that was
// still running at the threshold (one returning at that very instant may see
// its line land just after).
func resolveHandshake(name string, resolve func(Frame) string, start Frame) string {
	defer time.AfterFunc(realtimeSlowResolverWarning, func() {
		log.Printf("twilio: realtime: %s resolver still running after %v; the call cannot dial until it returns",
			name, realtimeSlowResolverWarning)
	}).Stop()
	return resolve(start)
}

// realtimeClientEventSendTimeout bounds one consumer-event write to the
// backend, for the same reason realtimeDialTimeout bounds the handshake: a
// backend that neither accepts nor refuses would otherwise hold the call open
// indefinitely.
//
// It matters more here than anywhere else on this path, and the reason is
// which goroutine does the writing. Carrier audio is written from
// pumpCarrierToBridge's goroutine, so a write that parks there still leaves
// HandleStreamRealtime's select loop free to observe backendDone,
// carrierDone, and the idle timer — the call still ends. A consumer event is
// written from that select loop ITSELF, so a write that parks there parks the
// loop, and every one of those endings stops being observed: a backend that
// has stopped reading its socket (buffers fill, the write blocks) is exactly
// the case WithIdleTimeout exists to catch, and it is exactly the case that
// would prevent the timer from ever being selected on. Measured before this
// bound existed: with a 200 ms idle timeout and a write that blocks, the call
// was still hung 3 s later.
//
// It bounds the writes to the other socket too: the mark handleMarkRequest
// writes to the CARRIER, every frame, clear and mark playFarewell writes there
// (AATK-128), and the playout mark handlePlayoutMark writes (AATK-163). The reason is the same one stated above and so is the
// value, so this stays the single definition rather than growing a near-identical
// twin (CLAUDE.md #5) — those writes also happen on the select loop, and the
// write slot they queue behind is held by carrier audio written on the call's own
// unbounded context.
//
// Generous by orders of magnitude for what it bounds — a client event is one
// small frame, which a backend that is reading at all accepts in
// microseconds. Exceeding it means the write half is wedged, and the call
// then ends the same way any other failed send does: logged, with a non-nil
// error.
const realtimeClientEventSendTimeout = 5 * time.Second

// dialRealtime is a seam so tests can substitute a custom dial (e.g. to
// inject a transport-level fault). Production code never overrides it.
var dialRealtime = realtime.Dial

// HandleStreamRealtime drives one call over the realtime voice backend. It
// takes the (ctx, conn, start) a StreamHandler receives, plus the backend URL
// and options, and is called from the consumer's own handler body, where
// per-call setup and teardown live.
//
// Carrier audio crosses to the backend as the base64 string it arrived as, and
// the backend's audio comes back the same way — no transcoding in either
// direction.
//
// TURN-TAKING: the *backend's* VAD and turn logic govern the conversation;
// this engine has none of its own.
//
// The call ends when either side does: the carrier hangs up (a stop frame or a
// read error) or the backend goes away. A backend that fails to dial, or drops
// mid-call, ends the call with a logged error rather than leaving the session
// hung.
//
// Options configure one call; see RealtimeOption and WithIdleTimeout. Supplying
// none is unbounded, exactly the behavior this function had before options
// existed.
func HandleStreamRealtime(ctx context.Context, conn *websocket.Conn, start Frame, url string, opts ...RealtimeOption) error {
	cfg := resolveRealtimeConfig(opts)

	// CloseNow on every exit path, not Close: there is no local session to
	// drain, and closing the carrier is also what unblocks the carrier pump
	// below if it is still parked in Read, so no goroutine outlives this
	// function however the call ends.
	defer func() { _ = conn.CloseNow() }()

	// Resolved BEFORE the dial context exists, not as arguments to
	// dialRealtime, so consumer code cannot spend the backend's handshake
	// budget (AATK-138). Keep it that way: inlining them into the call below
	// looks harmless and brings the bug back.
	instructions := resolveHandshake("instructions", func(f Frame) string { return perCall(cfg.instructionsFor, f) }, start)
	sessionID := resolveHandshake("session ID", func(f Frame) string { return perCall(cfg.sessionIDFor, f) }, start)

	dialCtx, cancelDial := context.WithTimeout(ctx, realtimeDialTimeout)
	defer cancelDial()

	client, err := dialRealtime(dialCtx, url,
		realtime.WithInstructions(instructions),
		realtime.WithVoice(cfg.voice),
		realtime.WithTools(cfg.tools),
		realtime.WithSessionID(sessionID),
	)
	if err != nil {
		log.Printf("twilio: realtime: dial: %v", err)
		return err
	}
	defer client.Close()

	// carrierAudioChan is resolved ONCE, here, before bridge.Run is spawned —
	// not inside carrierMediaSink.Media/Clear. Those are called once per 20 ms
	// audio frame from bridge.Run's own read-loop goroutine, and re-invoking
	// consumer code there on every frame would let it stall the loop that
	// drives audio.
	//
	// Both mark channels are resolved here too, earlier than clientEventChan
	// and voiceUpdateChan below, and for a reason of construction rather than
	// preference: the sink needs the tracker and the tracker needs the echo
	// destination, and whether a tracker exists at all depends on whether
	// EITHER mark option was supplied. Resolving them here runs consumer code
	// on this goroutine before bridge.Run is spawned, the same cost
	// carrierAudioChan already pays and for the same reason; it is far ahead
	// of the idle guard being armed, which is the ordering that comment below
	// protects.
	markRequestCh := perCall(cfg.markRequestChanFor, start)
	markEchoCh := perCall(cfg.markEchoChanFor, start)

	// nil tracker when the consumer asked for no marks, which is what keeps a
	// call with neither option byte-identical to today: no mark is written,
	// and an inbound mark frame is ignored without even a log line.
	//
	// A farewell also needs one, and for the engine's own use rather than the
	// consumer's: playFarewell waits on the mark's echo to know the clip
	// actually reached the caller before the socket closes (AATK-128). Such a
	// tracker is told it is not the consumer's, which is what keeps the
	// paragraph above true of a farewell-only call: nothing is delivered
	// anywhere it was not already going, AND an inbound mark frame is still
	// ignored without a log line.
	//
	// The caller-silence bound needs one for the same reason (AATK-163): its
	// count starts at the echo of the engine's own playout mark, and the
	// tracker is told the same thing about whose marks it holds.
	silence := newCallerSilence(cfg.callerSilenceTimeout)
	defer silence.stop()

	consumerMarks := markRequestCh != nil || markEchoCh != nil
	var marks *markTracker
	if consumerMarks || len(cfg.farewell) > 0 || silence != nil {
		marks = newMarkTracker(markEchoCh, consumerMarks)
	}
	// Before conn.CloseNow's defer runs, so a bound firing during teardown
	// cannot deliver on a channel the consumer may already be reusing — while
	// pumpCarrierToBridge, which outlives this until the conn closes, is still
	// free to call marks.echo and be ignored.
	defer marks.stop()

	// Resolved here for the reason the mark channels above are: it runs
	// consumer code, and it has to happen before the sink is built because the
	// sink is what stops the loop.
	//
	// The filler and the sink point at each other — the sink stops the filler,
	// the filler writes through the sink — so one of the two is completed
	// after construction rather than in its constructor. attach does that, on
	// this goroutine, before bridge.Run is spawned and therefore before
	// anything else can see either of them. nil filler (no option, a zero
	// Delay, or an empty Loop) makes every call below a no-op: no timer, no
	// goroutine, and a carrier wire byte-identical to today's.
	fill := newFiller(ctx, perCall(cfg.fillerFor, start))
	defer fill.shutdown()

	sink := newCarrierMediaSink(conn, start.StreamSID, perCall(cfg.carrierAudioChanFor, start), marks, fill, silence)
	fill.attach(sink)

	// The call is now open on both sides, and nothing has been said on either.
	// That is the third arming trigger (AATK-128): the two observe knows both
	// mean "the caller has finished talking", so before this a backend that
	// completed its handshake and then produced nothing left the opening
	// silence uncovered until the idle guard dropped the line. Armed here
	// rather than earlier because the loop writes through the sink, and after
	// attach the sink exists; the countdown is Delay long, so the ordering
	// against bridge.Run below is not tight either way.
	fill.arm(armedByCallOpen)

	bridge := realtime.NewBridge(client, sink)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	backendDone := make(chan error, 1)
	go func() { backendDone <- bridge.Run(runCtx) }()

	// The destination is resolved by consumer code on this goroutine while Run
	// is already reading, so a slow resolver costs events, which Bridge drops,
	// and never audio.
	//
	// The filler's arming half rides this drain: the events that arm it reach
	// this package nowhere else. See filler's type comment for why arming and
	// stopping are driven from two different places. The caller-silence
	// bound's drain half rides it for the same reason (see callerSilence),
	// after the filler's, in stream order.
	go deliver(bridge.Events(), perCall(cfg.serverEventChanFor, start), "server event", func(ev ServerEvent) {
		fill.observe(ev)
		silence.observe(ev)
	})

	carrierDone := make(chan error, 1)
	go func() {
		carrierDone <- pumpCarrierToBridge(ctx, conn, bridge, marks, perCall(cfg.inboundAudioChanFor, start))
	}()

	// Resolved once, before the loop, as the server-event destination is above,
	// rather than per-iteration. nil (no option, or the resolver returned nil)
	// means the select case below simply never fires — a nil channel blocks
	// forever in a select, which is exactly "never blocks waiting, survives
	// never being written to".
	//
	// It resolves BEFORE the idle guard is armed, and that order is
	// load-bearing: this line runs CONSUMER code on this goroutine, and a
	// consumer resolver is free to be slow. Armed first, the guard would spend its whole first
	// window inside the resolver and fire the instant the loop is entered — on
	// a backend that had been streaming the entire time. Measured, with a
	// 500 ms idle timeout and a resolver sleeping 1.2 s: 6 of 10 calls ended
	// with "idle timeout" against a continuously active backend, the coin flip
	// being whether the select picked the stale timer or the pending
	// bridge.Activity() signal that would have reset it.
	clientEventCh := perCall(cfg.clientEventChanFor, start)
	// Resolved here, beside clientEventCh and before the idle guard is armed,
	// for the reason stated immediately above: this runs consumer code on
	// this goroutine, and an armed guard would spend its first window inside
	// the resolver.
	voiceUpdateCh := perCall(cfg.voiceUpdateChanFor, start)

	idle := newIdleGuard(cfg.idleTimeout)
	defer idle.stop()

	// One goroutine, one select: bridge.Activity() resets the guard without any
	// Reset call crossing a goroutine boundary, which is what keeps this
	// race-free under -race. Only backendDone, carrierDone, either timer
	// running out — the idle guard or the caller-silence bound — or a send
	// failure — client event, voice update, mark or playout mark alike — ends
	// the loop; an activity signal, a forwarded client event, a forwarded voice
	// update, a written mark, or a caller-silence expiry that caller speech
	// overtook just re-arms/loops again.
	for {
		select {
		case err := <-backendDone:
			log.Printf("twilio: realtime: backend ended the call: %v", err)
			return err
		case err := <-carrierDone:
			return err
		case <-idle.fired():
			// The two timer endings are the ones that fire while the caller is
			// still holding a live line expecting something, so they are the
			// ones that owe them a word — played before the return, and
			// therefore before the CloseNow defer. Inert when no clip was
			// supplied.
			return endWithFarewell(ctx, sink, cfg.farewell, ErrIdleTimeout, "backend activity", cfg.idleTimeout)
		case <-silence.expired():
			// end re-checks under the bound's own lock: a caller who started
			// speaking after the count ran out and before this case ran is no
			// longer silent, and is not hung up on.
			if silence.end() {
				return endWithFarewell(ctx, sink, cfg.farewell, ErrCallerSilenceTimeout, "caller speech", cfg.callerSilenceTimeout)
			}
		case <-silence.markDue():
			if err := handlePlayoutMark(ctx, sink, silence); err != nil {
				return err
			}
		case <-bridge.Activity():
			idle.reset()
		case ev, ok := <-clientEventCh:
			var err error
			clientEventCh, err = handleClientEvent(ctx, client, clientEventCh, ev, ok)
			if err != nil {
				return err
			}
		case voice, ok := <-voiceUpdateCh:
			var err error
			voiceUpdateCh, err = handleVoiceUpdate(ctx, client, voiceUpdateCh, voice, ok)
			if err != nil {
				return err
			}
		case name, ok := <-markRequestCh:
			var err error
			markRequestCh, err = handleMarkRequest(ctx, sink, markRequestCh, name, ok)
			if err != nil {
				return err
			}
		}
	}
}

// sendBounded writes one frame to the backend from HandleStreamRealtime's
// select loop and reports what went wrong in terms of what was being sent.
// It is the single definition of that write: handleClientEvent and
// handleVoiceUpdate both go through it, and what differs between them is one
// label.
//
// Bounded, because this runs on HandleStreamRealtime's select loop: an
// unbounded write that parks here parks every other way the call can end. See
// realtimeClientEventSendTimeout, whose bound both senders share — each is one
// small frame on the same socket, sent from the same loop, for the same
// reason.
//
// Wrapped, not returned bare: the transport's write error reads identically
// whether it came from forwarding carrier audio, a consumer event, or a voice
// update, so an unwrapped return would leave the caller unable to tell them
// apart from the error alone. The idle timeout names itself on the way out for
// the same reason. This transport's writer poisons itself after one write
// error, so a failure here is never transient — hence logged, and fatal to the
// call, rather than swallowed.
//
// what names the sender in both the log line and the wrapped error, so those
// strings stay one definition rather than two that can drift apart.
func sendBounded(ctx context.Context, client *realtime.Client, ev json.RawMessage, what string) error {
	return boundedSend(ctx, what, func(c context.Context) error { return client.Send(c, ev) })
}

// boundedSend is the one definition of a bounded, attributed send from
// HandleStreamRealtime's select loop, whichever socket it writes: write runs
// under realtimeClientEventSendTimeout, and a failure is logged and returned
// wrapped, both naming what. sendBounded is its backend form; handleMarkRequest
// and handlePlayoutMark write the carrier through it (AATK-163 folded the
// third copy of this shape into one).
func boundedSend(ctx context.Context, what string, write func(context.Context) error) error {
	if err := boundedWrite(ctx, write); err != nil {
		log.Printf("twilio: realtime: %s send failed: %v", what, err)
		return fmt.Errorf("twilio: realtime: %s send: %w", what, err)
	}
	return nil
}

// boundedWrite runs one write under realtimeClientEventSendTimeout, and is the
// one definition of that deadline: boundedSend and playFarewell's own writes
// both take it from here.
func boundedWrite(ctx context.Context, write func(context.Context) error) error {
	wctx, cancel := context.WithTimeout(ctx, realtimeClientEventSendTimeout)
	defer cancel()
	return write(wctx)
}

// handleClientEvent processes one receive from the client-event select case,
// returning the channel HandleStreamRealtime's loop should keep selecting on
// next (nil once the consumer has closed it) and any error that should end
// the call. Extracted from the select loop itself, mirroring deliver's role
// for the server-event drain above — a named unit for one
// select case's branching, not the whole loop's.
//
// Deliberately does NOT call idle.reset(): a consumer event is not backend
// activity, and a chatty consumer against a silent backend must not mask
// that silence. That includes a refused session.update: it is still a
// consumer event, not backend activity.
//
// A session.update on this channel is refused rather than forwarded: it
// would permanently rewrite the session config the handshake established,
// which belongs to the options a consumer sets through, not to whatever it
// puts on this channel mid-call. The refusal is an equality test on the
// decoded "type" field, not a prefix or substring match on the raw bytes —
// a type that merely mentions "session.update" in its payload, or that
// starts with "session." without being equal to it, still forwards
// byte-for-byte. When the type cannot be read at all — malformed JSON, or
// valid JSON whose "type" is absent or not a string — the event is forwarded
// unchanged; a parse failure never refuses and never ends the call. "Absent"
// here means absent to encoding/json, which matches field names
// case-insensitively: a lone "Type" or "TYPE" is read as the type and
// refused, though the wire format is case-sensitive.
func handleClientEvent(ctx context.Context, client *realtime.Client, ch <-chan json.RawMessage, ev json.RawMessage, ok bool) (<-chan json.RawMessage, error) {
	if !ok {
		// The consumer closed its channel: return nil so the caller's select
		// case never fires again, rather than busy-looping on a closed
		// channel that is always ready to receive its zero value.
		return nil, nil
	}

	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(ev, &probe) == nil && probe.Type == realtime.EventSessionUpdate {
		log.Printf("twilio: realtime: client-event channel: refusing session.update; set session config through options")
		return ch, nil
	}

	if err := sendBounded(ctx, client, ev, "client event"); err != nil {
		return ch, err
	}
	return ch, nil
}

// handleVoiceUpdate processes one receive from the voice-update select case,
// returning the channel HandleStreamRealtime's loop should keep selecting on
// next (nil once the consumer has closed it) and any error that should end
// the call. Mirrors handleClientEvent, which is the shape it is deliberately
// modelled on — same extraction, same bound, same failure path.
//
// The engine marshals the frame; the consumer supplies a voice ID and nothing
// else. realtime.BuildVoiceUpdate emits the minimal shape rather than the
// dial handshake's, and that distinction is load-bearing rather than tidy:
// the handshake's audio channels carry a non-omitempty format, and a backend
// that merges exactly the fields an update sent would read an empty one as an
// instruction to clear the negotiated G.711 mu-law format on a live call.
//
// Deliberately does NOT call idle.reset(), for the reason handleClientEvent
// gives: a voice update is a consumer event, not backend activity, and a
// chatty consumer against a silent backend must not mask that silence.
//
// An empty voice is dropped rather than sent. Empty is what WithVoice means
// by "no voice" (the field is omitempty at the handshake), so forwarding one
// would ask the backend to unset a field rather than to change it, and this
// package has no way to say what unsetting a voice mid-call means.
func handleVoiceUpdate(ctx context.Context, client *realtime.Client, ch <-chan string, voice string, ok bool) (<-chan string, error) {
	if !ok {
		// The consumer closed its channel: return nil so the caller's select
		// case never fires again, rather than busy-looping on a closed
		// channel that is always ready to receive its zero value.
		return nil, nil
	}
	if voice == "" {
		return ch, nil
	}

	ev, err := realtime.BuildVoiceUpdate(voice)
	if err != nil {
		log.Printf("twilio: realtime: build voice update: %v", err)
		return ch, fmt.Errorf("twilio: realtime: build voice update: %w", err)
	}

	if err := sendBounded(ctx, client, ev, "voice update"); err != nil {
		return ch, err
	}
	return ch, nil
}

// idleGuard is the idle timeout as a single object, so HandleStreamRealtime's
// loop reads as the things that can end or extend a call rather than as timer
// bookkeeping. A zero duration produces a guard that never fires: fired()
// returns a nil channel, which blocks forever in a select, so the loop reduces
// to the original two-case shape — unbounded, exactly today's behavior.
//
// Not safe for concurrent use, and deliberately so: every method is called from
// the one goroutine that owns the select above.
type idleGuard struct {
	timer *time.Timer
	after time.Duration
}

func newIdleGuard(after time.Duration) *idleGuard {
	if after <= 0 {
		return &idleGuard{}
	}
	return &idleGuard{timer: time.NewTimer(after), after: after}
}

// fired is the channel the guard signals on, or nil when it is disarmed.
func (g *idleGuard) fired() <-chan time.Time {
	if g.timer == nil {
		return nil
	}
	return g.timer.C
}

// reset restarts the guard. Stop-then-drain before Reset is the required idiom:
// a timer that already fired has a value parked in its channel, and resetting
// without draining it would fire again immediately on stale time.
func (g *idleGuard) reset() {
	if g.timer == nil {
		return
	}
	if !g.timer.Stop() {
		select {
		case <-g.timer.C:
		default:
		}
	}
	g.timer.Reset(g.after)
}

func (g *idleGuard) stop() {
	if g.timer != nil {
		g.timer.Stop()
	}
}

// sendOrDrop attempts a non-blocking send of v to out, and on a full channel
// increments *dropped and logs at LogDrop's bounded rate. One definition for
// the drop-and-log idiom deliver's stream drain and carrierMediaSink's inline
// delivery both need: the log line and the counting policy were identical
// between the two hand-copies this replaces, so a fix to either now lands
// once (CLAUDE.md #4/#5 — dedupe, one definition per value).
//
// The what parameter names the payload in the drop log ("server event",
// "carrier audio", "inbound audio").
func sendOrDrop[T any](out chan<- T, v T, dropped *int, what string) {
	select {
	case out <- v:
	default:
		// The consumer is behind. Drop, and say so: a silently lossy seam is
		// worse than a lossy one, because the consumer cannot tell an absent
		// value from one that never happened. Rate-bounded for the reason
		// realtime.LogDrop documents — every drop is counted and every line
		// carries the running total, so nothing is silent in aggregate.
		*dropped++
		if realtime.LogDrop(*dropped) {
			log.Printf("twilio: realtime: %s dropped, consumer is behind (%d dropped on this call)", what, *dropped)
		}
	}
}

// deliver drains src, forwarding each value to out if a consumer asked for
// one. It never blocks and it never runs consumer code, which is the whole
// design.
//
// src is fed from Bridge.Run's read loop, which also drives audio to the
// carrier and drops rather than waits when src is full. This drain must not
// add a place to block either, hence the non-blocking send and the drop.
//
// The goroutine running this blocks only on src, which Run closes, and on a
// select that always has a default. It therefore exits on every call ending, no
// matter what the consumer does or fails to do.
//
// With no consumer this is a bare drain: byte for byte the behaviour of a call
// supplying no channel option at all.
//
// observe, when non-nil, is called for every value BEFORE the consumer send —
// and on the no-consumer path too, which is the point of it being here rather
// than in a wrapper: it is engine-internal work that must happen whether or
// not anybody asked to watch the stream. It runs on this goroutine, so it must
// not block; the server-event drain's is the only one today, composing
// filler.observe and callerSilence.observe, and each takes a mutex and
// returns.
func deliver[T any](src <-chan T, out chan<- T, what string, observe func(T)) {
	var dropped int
	for v := range src {
		if observe != nil {
			observe(v)
		}
		if out == nil {
			continue
		}
		sendOrDrop(out, v, &dropped, what)
	}
	// out is deliberately NOT closed: the engine did not create it, the consumer
	// may reuse it across calls, and closing a channel you do not own hands its
	// receiver a zero value it cannot distinguish from a real one.
}

// pumpCarrierToBridge reads carrier frames and forwards media to the backend.
// It forwards Frame.EncodedPayload — the base64 exactly as it arrived — never
// re-encoding Frame.Payload, which would spend a decode and an encode per 20 ms
// frame reproducing bytes the carrier already sent.
func pumpCarrierToBridge(ctx context.Context, conn *websocket.Conn, bridge *realtime.Bridge, marks *markTracker, inbound chan<- string) error {
	var inboundDropped int
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			// The carrier went away: a hangup, not a fault.
			return nil
		}

		f, err := DecodeFrame(raw)
		if err != nil {
			log.Printf("twilio: realtime: %v", err)
			continue
		}

		switch f.Event {
		case EventMedia:
			if inbound != nil && f.EncodedPayload != "" {
				sendOrDrop(inbound, f.EncodedPayload, &inboundDropped, "inbound audio")
			}
			if err := bridge.Forward(ctx, f.EncodedPayload); err != nil {
				log.Printf("twilio: realtime: forward to backend: %v", err)
				return err
			}
		case EventStop:
			return nil
		case EventMark:
			// The carrier has finished playing everything written ahead of
			// this mark. A nil tracker — the consumer asked for no marks — is
			// today's behavior: dropped, silently.
			marks.echo(f.MarkName)
		default:
			// clear/connected carry no meaning on this path: the backend owns
			// playback and barge-in, so there is no local clear handling for
			// them to drive. Marks are the exception, handled above, because a
			// consumer can have a reason to care about the carrier's playout
			// position even when it does not own playback (AATK-105).
		}
	}
}
