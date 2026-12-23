package twilio

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/iansmith/aatoolkit/telephony/realtime"
)

// RealtimeOption configures one call on the realtime transport.
//
// The zero set of options is today's behavior exactly. Every option is
// therefore additive: a caller that supplies none gets what a caller before
// that option existed got.
type RealtimeOption func(*realtimeConfig)

// realtimeConfig is the resolved option set for one call. Unexported: the
// options are the API, and a struct literal would be a second way to build the
// same value.
type realtimeConfig struct {
	idleTimeout time.Duration

	// callerSilenceTimeout is WithCallerSilenceTimeout's bound: a plain value,
	// like idleTimeout, and zero or negative is off.
	callerSilenceTimeout time.Duration

	// instructionsFor is resolved per call rather than stored as a string, and
	// that is the whole point. A handler that builds its options once reuses
	// them for every call it serves, so a plain string there would be
	// per-process — a consumer could never vary the persona by caller, which
	// is the case this exists for. A function of the call is resolved when the
	// call arrives, however the options were built.
	instructionsFor func(start Frame) string

	// voice is the constant case: a plain string rather than a per-call
	// resolver. Before this field, Instructions was the only session field
	// this engine exposed; a general session-config passthrough is
	// explicitly out of scope (it would let a consumer reconfigure
	// turn-taking, which this engine has opinions about), so voice is added
	// as its own field rather than opening that passthrough. Voice does not
	// touch turn-taking. With no stated need to vary it per call, there is
	// no WithVoiceFor to go with it.
	//
	// This is the voice the call OPENS with, not the voice for its whole
	// life: voiceUpdateChanFor below carries mid-call changes, taking the
	// identical shape for the identical reason.
	voice string

	// tools mirrors voice: a plain value rather than a per-call resolver.
	// AATK-85's behaviours ask for one declaration at handshake time, not a
	// per-call resolver, so there is no WithToolsFor.
	tools json.RawMessage

	// sessionIDFor mirrors instructionsFor — resolved per call, for the same
	// reason — rather than voice's plain value.
	sessionIDFor func(start Frame) string

	// serverEventChanFor is resolved per call rather than stored as a plain
	// channel, for the same reason as instructionsFor.
	serverEventChanFor func(start Frame) chan<- ServerEvent

	// clientEventChanFor mirrors serverEventChanFor, direction reversed: the
	// consumer writes, the engine reads. Resolved per call for the same reason
	// as the others — one option slice may serve every call.
	clientEventChanFor func(start Frame) <-chan json.RawMessage

	// voiceUpdateChanFor mirrors clientEventChanFor — the consumer writes,
	// the engine reads — but carries voice IDs rather than event bytes.
	// AATK-104: it is the mid-call half of the same policy voice's field
	// above states for the dial half. A general session-config passthrough
	// stays out of scope, so voice gets its own seam here too, and because
	// the engine marshals the frame a consumer cannot reach turn detection,
	// instructions or tools through it even by accident.
	voiceUpdateChanFor func(start Frame) <-chan string

	// carrierAudioChanFor mirrors serverEventChanFor: resolved per call
	// rather than stored as a plain channel, for the same reason.
	carrierAudioChanFor func(start Frame) chan<- CarrierAudio

	// inboundAudioChanFor is the caller→backend μ-law, base64 as on the wire.
	inboundAudioChanFor func(start Frame) chan<- string

	// markRequestChanFor mirrors voiceUpdateChanFor — the consumer writes,
	// the engine reads — but carries the name of a Twilio mark to place after
	// the audio written so far. AATK-105: it is the request half of the
	// playout-position seam this path had no answer for, the echo half being
	// markEchoChanFor below.
	markRequestChanFor func(start Frame) <-chan string

	// markEchoChanFor mirrors carrierAudioChanFor: the engine writes, the
	// consumer reads, resolved per call for the same reason.
	markEchoChanFor func(start Frame) chan<- MarkEcho

	// farewell is the clip played to the caller on the two timer exit paths —
	// the idle guard's and the caller-silence bound's — before the carrier is
	// closed. A plain value rather than a per-call resolver, mirroring voice
	// and tools: what a deployment says as it hangs up is a property of the
	// deployment, and no stated need varies it by caller. nil is inert.
	farewell []byte

	// fillerFor mirrors instructionsFor rather than the channel resolvers: it
	// carries a value, not a seam. Resolved per call for the reason every
	// other resolver here is — one option slice may serve every call, so a
	// consumer that wants a different loop or a different delay per caller has
	// no other way to say so.
	fillerFor func(start Frame) FillerConfig
}

// FillerConfig is the audio the relay plays to the caller while the backend
// is silent, and how long it waits before starting (AATK-108).
//
// Loop is 8 kHz G.711 μ-law, raw bytes — the same codec the carrier speaks,
// so nothing here transcodes it. It is played as a ring: the relay emits one
// MuLawFrameMS frame per MuLawFrameMS, wrapping at the end with no gap, until
// the reply's first frame arrives. It must already be at the level the
// consumer wants it heard at; this engine does no gain, no fade and no
// mixing, because a relay that reached into the samples would be making an
// editorial choice that belongs to whoever supplied the clip.
//
// Delay is how long a wait must last before the loop may start. It is measured
// from the caller's last word, and — since AATK-128 — from the call opening,
// with nothing yet said on either side. Zero means never: the option is then
// inert, exactly as if it had not been supplied. Choosing the value is a
// deployment question — long enough that a fast turn stays silent, short enough
// that the caller does not think the line died — and so it is the consumer's,
// not this engine's.
//
// An empty Loop is inert for the same reason a zero Delay is.
type FillerConfig struct {
	Loop  []byte
	Delay time.Duration
}

// CarrierAudio is one record of what the engine sent to the carrier —
// a payload field plus a bool per record kind, rather than a struct-per-kind
// or a separate enum. AATK-84 named two kinds; AATK-108 and AATK-128 added one each, in the
// same shape and for the reasons the paragraphs below give.
//
// Clear == true means this record is a barge-in signal (carrierMediaSink.Clear)
// and Payload is empty. Clear == false means this record is one chunk of
// synthesized audio (carrierMediaSink.Media), carried as the same base64
// string the carrier received — never decoded, never re-encoded.
//
// Filler == true means the chunk is a frame of the consumer's own filler loop
// (WithFillerAudio) rather than the backend's speech. It is a third field
// rather than a third record kind because both are audio that shipped, which
// is what this type reports; what a consumer needs is to be able to tell them
// apart, and the run of Filler records is also the only place a call's history
// says exactly when the loop played. Zero for every record on a call that
// supplies no filler, which is what keeps this additive.
//
// Farewell == true means the chunk is a frame of the consumer's farewell clip
// (WithFarewellAudio), added by AATK-128 in the shape Filler already
// established and for the same reason: it is engine-originated audio, so
// reporting it with both bools clear would assert backend speech that never
// happened — on an idle ending, on the one call whose error says there was
// none. The three are mutually exclusive.
// Zero for every record on a call that supplies no farewell.
type CarrierAudio struct {
	Payload  string
	Clear    bool
	Filler   bool
	Farewell bool
}

// ServerEvent is one backend server event, re-exported so a consumer does not
// have to import telephony/realtime to name the type its channel carries.
type ServerEvent = realtime.ServerEvent

// perCall resolves one per-call option, or the zero value when the consumer set
// none.
func perCall[T any](fn func(Frame) T, start Frame) T {
	if fn == nil {
		var zero T
		return zero
	}
	return fn(start)
}

func resolveRealtimeConfig(opts []RealtimeOption) realtimeConfig {
	var cfg realtimeConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	return cfg
}

// WithIdleTimeout bounds how long the call may run with the backend producing
// no event. Unset, or zero, arms no timer: unbounded, exactly the behavior of a
// call with no options at all.
//
// A positive value is reset on every backend event bridge.Run observes, of any
// type. Carrier frames do NOT reset it, so a carrier that is streaming
// continuously cannot mask a backend that has gone silent. If it elapses with
// no backend activity, the call ends with an error naming "idle timeout".
//
// A hung backend and a legitimately quiet one look identical on this path —
// there is no local VAD or turn state to tell them apart (see
// telephony.MaxSilenceMS for the order of magnitude the default transport uses
// to make that call). Set this longer than the longest backend-quiet interval
// the deployment tolerates, or a normal pause in conversation will end the
// call.
func WithIdleTimeout(d time.Duration) RealtimeOption {
	return func(c *realtimeConfig) { c.idleTimeout = d }
}

// ErrIdleTimeout identifies the ending WithIdleTimeout produces, so a consumer
// can recognise it with errors.Is rather than by matching the sentence the
// error happens to be phrased in today (AATK-128).
//
// The returned error wraps this and adds how long the bound was, so the message
// is unchanged from before this sentinel existed; what changed is that the
// CONDITION now has a name. A consumer logging "the backend stopped answering"
// wants this one ending and not the several other non-nil errors this path can
// return, and a message is not an API.
var ErrIdleTimeout = errors.New("twilio: realtime: idle timeout")

// WithCallerSilenceTimeout ends the call once the caller has said nothing for
// d after the agent's audio has finished playing to them (AATK-163). Zero or
// negative is off — no timer, no mark, a carrier wire byte-identical to a call
// that never named the option — and off is the default: the engine picks no
// value, because how long a silent caller is worth waiting for is the
// deployment's call.
//
// The count is anchored to PLAYOUT, not to the backend. After each agent turn
// that put audio on the line, and that the caller did not interrupt, the
// engine writes a mark of its own to the carrier, behind the turn's audio, and
// the count starts when the carrier echoes it — or, for a carrier that never
// echoes, when the mark's own bound elapses. So a reply the backend sent
// in a burst seconds ago and the carrier is still playing is never counted as
// the caller's silence. Each agent turn that plays grants a whole d again.
//
// The count stops when the caller starts speaking (the backend's
// speech_started), when agent audio reaches the carrier, and when a response
// ends in a function call, which leaves the reply pending until the next
// response that does not. It does not run at call open: a call where the agent
// never speaks is bounded only by WithIdleTimeout, so set both. They measure
// different things — this one the caller, that one the backend — and the
// first to run out ends the call.
//
// LINE NOISE that the backend's VAD hears as speech is caller speech to this
// bound: it stops the count, and the call stays up. This option does not bound
// a noisy line.
//
// On expiry the call ends through the same path as the idle guard, so
// WithFarewellAudio's clip plays first, and HandleStreamRealtime returns an
// error wrapping ErrCallerSilenceTimeout. That error reaches only a consumer
// that calls HandleStreamRealtime and reads what it returns:
// Server.ServeStreams discards a handler's error.
//
// The engine's marks are its own. They are never delivered on
// WithMarkEchoChanFor, and an echo of one that arrives after its bound has
// fired is not logged as unmatched. A mark the carrier fails to echo in time
// logs the same "did not honor mark protocol" line a consumer's does. A
// playout mark whose write fails ends the call with an error naming the
// playout mark send, as a consumer mark's failed write does.
//
// One value for every call this handler serves. There is no "For" twin, for
// the reason WithFarewellAudio has none: no stated need varies it per caller.
func WithCallerSilenceTimeout(d time.Duration) RealtimeOption {
	return func(c *realtimeConfig) { c.callerSilenceTimeout = d }
}

// ErrCallerSilenceTimeout identifies the ending WithCallerSilenceTimeout
// produces, so a consumer can tell it apart from ErrIdleTimeout with errors.Is.
// The returned error wraps this and adds how long the bound was. It neither
// wraps nor is wrapped by ErrIdleTimeout: the two conditions are different
// facts — the caller went quiet, or the backend did.
var ErrCallerSilenceTimeout = errors.New("twilio: realtime: caller silence timeout")

// WithFarewellAudio plays clip to the caller on the two timer exit paths —
// WithIdleTimeout's and WithCallerSilenceTimeout's — before the carrier
// connection is closed (AATK-128).
//
// The gap it fills is the one a caller reads as the line having died: the
// timer fires while they are still holding an open line expecting something,
// and without it the call simply stops. Those are the only exit paths it
// covers, and deliberately — every other ending either has the caller hanging
// up already or has the backend still speaking.
//
// clip is 8 kHz G.711 μ-law raw bytes, the same codec and the same "no
// transcoding, no gain, no fade" contract FillerConfig.Loop carries; see there
// for why the engine does not touch the samples. Unlike the loop it is played
// ONCE, start to finish, and the call ends when the carrier reports it has
// played (or the engine's own bound for that report elapses) — so a farewell is
// never cut off mid-word by the close.
//
// nil or empty is inert: each timer's branch then ends the call at its bound
// with nothing written, which for the idle branch is exactly what it did before
// this option existed.
//
// One clip for every call this handler serves. There is no "For" twin, for the
// reason WithVoice and WithTools have none: no stated need varies it per
// caller.
func WithFarewellAudio(clip []byte) RealtimeOption {
	return func(c *realtimeConfig) { c.farewell = clip }
}

// WithVoice sets the backend's output voice for every call this option is
// applied to. A general session-config passthrough is out of scope — it would
// let a consumer reconfigure turn-taking, which this engine has opinions
// about — so this adds voice as its own field rather than opening that
// passthrough. Voice does not touch turn-taking.
//
// This engine does not validate, trim, or case-fold the name — the backend
// owns which names it accepts, so whatever is supplied here reaches the wire
// unmodified.
//
// Empty omits the field entirely, which is byte-for-byte the handshake a
// caller supplying no option gets.
//
// This sets the voice the call OPENS with. It is no longer the only chance to
// set one: WithVoiceUpdateChan changes the backend's output voice mid-call,
// through a seam of the same shape and for the same reason — voice gets its
// own channel rather than the session-config passthrough this comment rules
// out.
func WithVoice(name string) RealtimeOption {
	return func(c *realtimeConfig) { c.voice = name }
}

// WithTools declares the consumer's tool definitions for every call this
// option is applied to (AATK-85). This engine models nothing about what a
// tool is, or how one is dispatched — that is entirely the consumer's — so
// tools is carried as json.RawMessage and reaches the handshake exactly as
// supplied, the same reasoning WithVoice's doc comment gives for staying out
// of session-config modelling generally.
//
// Nil (the default) omits the field entirely, byte-identical to the
// handshake a caller supplying no option gets. A tools value that is not
// syntactically valid JSON makes HandleStreamRealtime return an error
// rather than sending a malformed handshake.
func WithTools(tools json.RawMessage) RealtimeOption {
	return func(c *realtimeConfig) { c.tools = tools }
}

// WithSessionID puts the consumer's OWN identifier for the session into the
// handshake (AATK-136), under the wire name
// realtime.sessionSpec.ClientSessionID's struct tag states. It forwards to
// the client layer's realtime.WithSessionID, which carries the reasoning;
// this engine mints nothing, validates nothing, and never reads the value
// back.
//
// Empty (the default) omits the field entirely, which is byte-for-byte the
// handshake a caller supplying no option gets — the same rule WithVoice,
// WithInstructionsFor and WithTools all state.
//
// ONE identifier for every call this option is applied to, which is the right
// shape only where the option slice is built per call — realtime.WithSessionID
// carries that argument in full and this comment does not repeat it. A handler
// that binds its options once and replays them would have every concurrent
// caller announce the same session, the collision the field exists to prevent.
func WithSessionID(id string) RealtimeOption {
	return func(c *realtimeConfig) { c.sessionIDFor = func(Frame) string { return id } }
}

// WithServerEventChanFor delivers every backend server event to the channel
// fn returns for the call (ch, below) — including event types this engine
// does not act on, transcripts among them, carried with Raw
// set to the whole frame as it arrived. Without it those events are observed
// only by Bridge.Activity and otherwise dropped, which is what happens before
// this existed.
//
// The consumer owns ch: its buffer, its reader, and its lifetime. The engine
// NEVER closes it, so it may be reused across calls and a reader is never
// handed a spurious zero value.
//
// Delivery is non-blocking. When ch is full the event is DROPPED, counted, and
// the count logged at realtime.LogDrop's bounded rate. A blocking send here
// could not stall the backend read loop, because Bridge.Events never waits on
// its reader; what it would do is stop draining Events() and leave this engine
// goroutine parked past the end of the call — a bounded loss turned into a
// total one, plus a leak.
//
// fn is called with the call's start frame when the call arrives, so a consumer
// can give each call its own channel. A nil function, or one returning nil,
// means no consumer.
func WithServerEventChanFor(fn func(start Frame) chan<- ServerEvent) RealtimeOption {
	return func(c *realtimeConfig) { c.serverEventChanFor = fn }
}

// WithCarrierAudioChanFor delivers a record of every payload the engine sends
// to the carrier — media and clears alike — to the channel fn returns for the
// call (ch, below), mirroring WithServerEventChanFor: the consumer owns ch
// (its buffer, its reader, its lifetime), the engine NEVER closes it, and
// delivery is non-blocking — a full ch drops the record, counted and logged,
// rather than parking the goroutine that also drives carrier audio.
//
// Without this option the engine sends carrier audio exactly as it does
// today, with no observer.
//
// fn is called with the call's start frame when the call arrives. A nil
// function, or one returning nil, means no consumer.
func WithCarrierAudioChanFor(fn func(start Frame) chan<- CarrierAudio) RealtimeOption {
	return func(c *realtimeConfig) { c.carrierAudioChanFor = fn }
}

// WithInboundAudioChanFor delivers each inbound media payload (base64 μ-law,
// as on the wire) to the channel fn returns for the call (ch, below).
// Non-blocking: a full ch drops the frame rather than stalling the carrier
// pump. The engine never closes ch, so a consumer may reuse it across
// sequential calls.
//
// Observation is independent of forwarding: a dropped observation still
// reaches the backend. Without this option, inbound is forwarded exactly as
// today, with no observer.
//
// fn is called with the call's start frame when the call arrives. A nil
// function, or one returning nil, means no consumer.
func WithInboundAudioChanFor(fn func(start Frame) chan<- string) RealtimeOption {
	return func(c *realtimeConfig) { c.inboundAudioChanFor = fn }
}

// WithClientEventChanFor lets a consumer send its own events to the backend
// for the whole life of one call: the channel fn returns for the call (ch,
// below) is read, and every value read from it is
// forwarded to the backend via realtime.Client.Send, byte-for-byte, exactly
// as the consumer supplied it, with one exception. This package does not
// model, validate, or interpret what a consumer puts on ch — a
// conversation.item.create, a response.create, function-call output, or
// anything else the backend's protocol accepts — except that a session.update
// is refused: it is never forwarded, and is logged instead. It would
// permanently rewrite the session config the handshake already established;
// set that through this package's own options instead.
//
// The exception is only as good as the "type" field is readable. An event
// whose type cannot be read at all — malformed JSON, or a "type" that is
// absent or not a string — is forwarded unchanged and logs nothing, exactly
// as it did before the exception existed: a parse failure never refuses and
// never ends the call, leaving the backend the judge of what it accepts. So
// bytes spelling a session.update can still leave this process — in a form
// the backend will reject, which is what makes leaving it the judge safe.
//
// Nor is the read quite the protocol's. The probe decodes "type" through
// encoding/json, which matches field names case-insensitively where the wire
// format does not: an event whose only such key is "Type" or "TYPE" is
// refused as though it carried "type", and one carrying more than one is
// judged on whichever decodes last. Read the refusal as policy against the
// session.update a consumer sends by mistake, not as a gate against one
// spelled to get past it.
//
// The arrows reverse here relative to WithServerEventChanFor: the consumer
// writes, the engine reads. The engine never blocks waiting for a value,
// survives ch never being written to for the whole call, and never requires
// ch to be closed — a consumer that never sends is exactly today's behavior,
// byte-for-byte. The read lives in the same select loop HandleStreamRealtime
// already runs, so no goroutine is ever spawned to service ch and none can
// outlive the call.
//
// That leak-freedom is the ENGINE's, not the consumer's, and the distinction
// is another consequence of the reversal. Once the call ends nothing reads ch
// again — the select loop is gone, and the engine never drains what it does
// not own — so a consumer parked in a send on an unbuffered or full ch stays
// parked forever: one leaked goroutine per call that ended while it was
// sending. Buffer ch, or select the send against a done signal the consumer
// closes when its own call returns. The engine cannot raise that signal,
// precisely because ch is the consumer's.
//
// A value read from ch does NOT reset the idle timer armed by
// WithIdleTimeout: only backend activity does. A consumer that sends steadily
// against a backend that has gone silent must not mask that silence.
//
// A send that fails is logged, and the call ends with a non-nil error — the
// same ending path as the backend going away. This transport's underlying
// writer poisons itself after one write error (every subsequent write to
// that connection fails forever), so a failed send here is never transient;
// continuing the call would mean running it against a permanently dead
// backend link.
//
// A send that never completes is bounded rather than waited on: the write is
// given realtimeClientEventSendTimeout, and a backend that has stopped
// reading its socket ends the call on that bound instead of wedging it. The
// forwarding read shares HandleStreamRealtime's select loop with every other
// way the call can end, so an unbounded write here would silence the idle
// timer and the carrier hangup along with itself.
//
// fn is called with the call's start frame when the call arrives. A nil
// function, or one returning nil, means no consumer: the engine never reads
// anything beyond what it already reads, exactly as with no option at all.
func WithClientEventChanFor(fn func(start Frame) <-chan json.RawMessage) RealtimeOption {
	return func(c *realtimeConfig) { c.clientEventChanFor = fn }
}

// WithVoiceUpdateChan lets a consumer change the backend's OUTPUT voice
// during a call (AATK-104): every non-empty value read from ch is turned into
// a minimal session.update and sent to the backend, and the call carries on.
//
// The channel carries a voice ID — a string — not event bytes, and that is
// the point of it. This engine builds the frame itself, so what crosses the
// wire is exactly {"type":"session.update","session":{"type":"realtime",
// "audio":{"output":{"voice":"<id>"}}}} and nothing else: no instructions, no
// tools, no turn_detection, and no audio format on either direction. A
// consumer cannot reach the rest of the session config through this seam even
// by mistake, which is what lets the seam exist at all — the general
// session-config passthrough WithVoice's doc rules out stays shut, and
// WithClientEventChanFor's refusal of a consumer-supplied session.update is
// untouched. The two are halves of one policy: session config changes through
// this package's own options, never through consumer-supplied event bytes.
//
// The voice ID is not validated, trimmed, or case-folded — which names a
// backend accepts is the backend's to say, the same rule WithVoice states for
// the dial voice. An EMPTY string is the one value that is not forwarded: an
// empty voice is what WithVoice means by "no voice", so sending one would ask
// the backend to unset a field rather than to change it, and this package has
// nothing to say about what unsetting a voice mid-call means.
//
// A voice update is a consumer event, not backend activity: it does not reset
// the idle timeout. A chatty consumer against a silent backend must not mask
// that silence.
//
// Closing ch is not an error and does not end the call — the engine simply
// stops reading it. A send that never completes is bounded rather than waited
// on, exactly as WithClientEventChanFor's is and for the same reason: the read
// shares HandleStreamRealtime's select loop with every other way the call can
// end, so an unbounded write here would silence the idle timer and the
// carrier hangup along with itself. A send that FAILS is logged, and the call
// ends with a non-nil error — the same ending path as the backend going away,
// because this transport's writer poisons itself after one write error.
//
// Everything WithClientEventChanFor's doc says about the reversed arrow — the
// consumer writes, the engine reads — holds here unchanged. In short: the
// engine's leak-freedom is not the CONSUMER's, so a consumer parked in a send
// on an unbuffered or full ch when the call ends stays parked forever. A value
// goes to one reader only, so give each call its own channel.
//
// A nil channel means no consumer: the engine never sends a mid-call
// session.update at all, and the frames the backend receives are byte-for-byte
// what it receives with no option supplied.
func WithVoiceUpdateChan(ch <-chan string) RealtimeOption {
	return func(c *realtimeConfig) { c.voiceUpdateChanFor = func(Frame) <-chan string { return ch } }
}

// WithMarkRequestChanFor lets a consumer ask "has everything I sent to the
// carrier actually played yet?" (AATK-105): every non-empty name read from the
// channel fn returns for the call (ch, below) is written to the carrier as a
// Twilio mark, placed AFTER every media frame the engine had already written,
// and the carrier echoes it back once that audio has finished playing.
// WithMarkEchoChanFor is where the echo arrives.
//
// The backend owns playback here, so without this option nothing local
// consumes marks and an inbound one is dropped. A consumer can still have a
// reason to care about the carrier's playout position — ending a call after a
// spoken line, without cutting the line mid-word — and the alternative is for
// it to model the carrier as a real-time player and add up the audio deltas it
// observed. That estimate is short by however many deltas it missed, because
// they reach a consumer through a seam that drops when the consumer is behind.
//
// Ordering is the property being bought, and it comes from WHERE the write
// happens: through carrierMediaSink's own write slot, never from this
// package's select loop directly. See handleMarkRequest, which states the
// hazard in full — a second writer on the carrier connection, and a mark able
// to land ahead of audio the bridge has not yet flushed, so the echo would
// report a playout position that has not happened.
//
// NAME EVERY MARK DISTINCTLY. A consumer may have more than one outstanding,
// the wire carries nothing but the name, and an echo is matched on it: reusing
// a name while the first is still in flight collapses the two, and the engine
// logs that and re-arms rather than tracking both. An empty name is refused
// outright — its echo could never be matched to the request that caused it.
//
// A mark request does NOT reset the idle timer armed by WithIdleTimeout: only
// backend activity does. A consumer marking steadily against a backend that
// has gone silent must not mask that silence.
//
// A write that fails is logged and ends the call with a non-nil error, and one
// that never completes is bounded rather than waited on — both exactly as
// WithClientEventChanFor's are, and for the reasons stated there.
//
// Everything WithClientEventChanFor's doc says about the reversed arrow — the
// consumer writes, the engine reads — holds here unchanged. In short: the
// engine's leak-freedom is not the CONSUMER's, so a consumer parked in a send
// on an unbuffered or full ch when the call ends stays parked forever.
//
// Supplying neither this nor WithMarkEchoChanFor is byte-for-byte today's
// behavior: no mark of the consumer's is written, and an inbound mark frame
// matching none of the engine's own is still ignored. The engine's own marks —
// WithFarewellAudio's and WithCallerSilenceTimeout's — are written when those
// options are set, whatever the consumer chose here.
//
// fn is called with the call's start frame when the call arrives. A nil
// function, or one returning nil, means no consumer: the engine writes no mark
// at all.
func WithMarkRequestChanFor(fn func(start Frame) <-chan string) RealtimeOption {
	return func(c *realtimeConfig) { c.markRequestChanFor = fn }
}

// WithMarkEchoChanFor delivers each resolved mark to the channel fn returns for
// the call (ch, below): the carrier has finished playing everything written
// ahead of that mark. It is the answer half of WithMarkRequestChanFor, and it
// mirrors WithCarrierAudioChanFor — the consumer owns
// ch (its buffer, its reader, its lifetime), the engine NEVER closes it, and
// delivery is non-blocking, so a full ch drops the record (counted and logged)
// rather than parking an engine goroutine.
//
// A record arrives for a requested mark in exactly two cases, distinguished by
// MarkEcho.TimedOut: the carrier echoed it, or it did not and the engine's own
// bound elapsed. THE BOUND LIVES HERE, not in the consumer — see
// carrierMediaSink.markEchoBound, which derives it from the playout still
// queued ahead of the mark plus telephony.MarkEchoGraceMS. So a carrier that
// never honors the mark protocol cannot leave a consumer waiting, and a
// carrier that is honoring it perfectly is not cut short for still playing.
//
// An echo whose name matches nothing outstanding is logged and NOT delivered:
// it is not the mark anything is waiting on, and delivering it as one is the
// mistake a consumer with two marks in flight cannot recover from. The one
// echo not logged is a late one of the engine's own playout mark; see
// WithCallerSilenceTimeout.
//
// Nothing is delivered once the call has ended. A consumer must not treat this
// channel as the only way its wait can finish — the call ending is the other,
// and it is the consumer's own context that ends it.
//
// fn is called with the call's start frame when the call arrives. A nil
// function, or one returning nil, means no consumer: a requested mark is still
// written and still tracked, but its resolution goes nowhere.
func WithMarkEchoChanFor(fn func(start Frame) chan<- MarkEcho) RealtimeOption {
	return func(c *realtimeConfig) { c.markEchoChanFor = fn }
}

// WithFillerAudio plays cfg.Loop to the caller when the backend has produced
// no audio for cfg.Delay, and stops it the instant the reply's first frame
// arrives (AATK-108).
//
// TWO waits start that countdown. The caller finishing a sentence is the
// original one (AATK-108); the CALL OPENING is the second (AATK-128), so a
// backend that completes its handshake and then says nothing is covered from
// the start rather than leaving the caller on an apparently dead line until the
// idle guard drops it. A consumer that named this option before AATK-128 gets
// the second one without asking, which is the point: it is the same silence.
//
// The wait it fills is real: measured on a demo call, the median gap between
// the caller's last word and the backend's first audio frame was 10.5 s and
// the worst was 24.2 s. Across it the line is dead air, which a caller reads
// as a dropped call rather than as thinking.
//
// It lives on the relay rather than anywhere else that can see the wait
// because the relay is the only place that can act on it: it is the single
// writer of outbound frames on the carrier socket, and it already sends the
// carrier's clear for barge-in, which is what stopping the loop needs.
//
// Unset, or supplied with a zero Delay or an empty Loop, this is inert — no
// goroutine, no timer, and a carrier wire byte-identical to a call that never
// named the option. See FillerConfig for what the two fields mean.
func WithFillerAudio(cfg FillerConfig) RealtimeOption {
	return func(c *realtimeConfig) { c.fillerFor = func(Frame) FillerConfig { return cfg } }
}

// WithInstructionsFor resolves the session persona when the call arrives, from
// the start frame — which carries the caller identity, so a consumer can vary
// the persona per caller.
//
// A nil function, or one returning empty, sends no instructions field, which is
// byte-for-byte the handshake a caller supplying no option gets.
func WithInstructionsFor(fn func(start Frame) string) RealtimeOption {
	return func(c *realtimeConfig) { c.instructionsFor = fn }
}
