package twilio

import (
	"context"
	"encoding/json"
	"log"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// captureLog redirects the standard logger for one test and returns the buffer
// it writes into. It restores the previous writer rather than assuming stderr,
// so a caller that is itself capturing gets its output back.
//
// A syncBuffer, so a test may read it while an engine goroutine is still
// logging into it.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	var buf syncBuffer
	orig := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(orig) })
	return &buf
}

// NewStreamHandler is a StreamHandler that runs every call over the backend at
// url with opts.
func NewStreamHandler(url string, opts ...RealtimeOption) StreamHandler {
	return func(ctx context.Context, conn *websocket.Conn, start Frame) error {
		return HandleStreamRealtime(ctx, conn, start, url, opts...)
	}
}

// The with* helpers below set one per-call option to a fixed value, or to a
// resolver a test controls.

func withInstructions(text string) RealtimeOption {
	return WithInstructionsFor(func(Frame) string { return text })
}

func withServerEventChan(ch chan<- ServerEvent) RealtimeOption {
	return WithServerEventChanFor(func(Frame) chan<- ServerEvent { return ch })
}

func withCarrierAudioChan(ch chan<- CarrierAudio) RealtimeOption {
	return WithCarrierAudioChanFor(func(Frame) chan<- CarrierAudio { return ch })
}

func withInboundAudioChan(ch chan<- string) RealtimeOption {
	return WithInboundAudioChanFor(func(Frame) chan<- string { return ch })
}

func withClientEventChan(ch <-chan json.RawMessage) RealtimeOption {
	return WithClientEventChanFor(func(Frame) <-chan json.RawMessage { return ch })
}

func withMarkRequestChan(ch <-chan string) RealtimeOption {
	return WithMarkRequestChanFor(func(Frame) <-chan string { return ch })
}

func withMarkEchoChan(ch chan<- MarkEcho) RealtimeOption {
	return WithMarkEchoChanFor(func(Frame) chan<- MarkEcho { return ch })
}

func withSessionIDFor(fn func(start Frame) string) RealtimeOption {
	return func(c *realtimeConfig) { c.sessionIDFor = fn }
}

func withVoiceUpdateChanFor(fn func(start Frame) <-chan string) RealtimeOption {
	return func(c *realtimeConfig) { c.voiceUpdateChanFor = fn }
}

// testChanBuffer is the buffer the tests give their own channels. The engine has
// no buffer of its own any more — the consumer owns the channel and its depth.
const testChanBuffer = 8

// emitTranscript pushes one transcription event from the backend.
func emitTranscript(t *testing.T, be *fakeRealtimeBackend, text string, final bool) {
	t.Helper()
	typ := "conversation.item.input_audio_transcription.delta"
	if final {
		typ = "conversation.item.input_audio_transcription.completed"
	}
	be.emitOnce(t, map[string]string{"type": typ, "transcript": text})
}

// conditionNeverHeld is waitFor's failure text: the original sentence, then
// each error t's harness handler has returned, so a call that already ended
// names why.
func conditionNeverHeld(t *testing.T) string {
	msg := "condition never held within the deadline"
	for _, err := range harnessHandlerErrs(t) {
		msg += "; stream handler returned: " + err.Error()
	}
	return msg
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.After(d)
	for {
		if cond() {
			return
		}
		select {
		case <-deadline:
			t.Fatal(conditionNeverHeld(t))
		case <-time.After(5 * time.Millisecond):
		}
	}
}
