package twilio

import (
	"context"
	"log"
	"testing"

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
