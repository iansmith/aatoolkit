package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"

	"github.com/coder/websocket"
)

// Client is one websocket connection to a realtime voice backend. It owns the
// connection's lifetime only in the sense that Close shuts it down; it never
// reconnects. Reconnect policy belongs to whatever owns the call, which knows
// whether a dropped backend should end the call or be retried.
type Client struct {
	conn *websocket.Conn

	// writeSem serialises every client-originated write (AppendAudio, Send, the
	// Dial handshake) through one chokepoint. coder/websocket's own Conn
	// already guarantees safe concurrent Write calls per its documented
	// contract (conn.go, backed by write.go's writeFrameMu), so this is
	// defensive redundancy against a future library change rather than
	// something load-bearing today — kept anyway because relying solely on a
	// dependency's internal locking is fragile.
	//
	// A one-slot channel rather than a sync.Mutex, and THAT part is
	// load-bearing: acquisition has to honour ctx. Callers do NOT all carry a
	// deadline, and that asymmetry is the whole hazard — a consumer event is
	// written under a bounded context, while carrier audio is written on the
	// call's own context, which has none. coder/websocket's own write locks
	// are context-aware for exactly that reason (conn.go's mu.lock selects on
	// ctx.Done()). sync.Mutex.Lock cannot be cancelled, so a plain mutex here
	// would put an UNBOUNDED wait in front of a bounded write and silently
	// void the caller's deadline — measured: with the carrier pump parked in
	// conn.Write on the unbounded call context, a consumer Send carrying a 5 s
	// deadline was still blocked 9 s later, wedging the select loop that
	// observes every way a call can end.
	writeSem chan struct{}
}

// Dial connects to url, sends the session.update handshake, and waits for the
// backend's session.created before returning. A Client that comes back from
// Dial has a negotiated session; on any failure the connection is torn down and
// the returned Client is nil, so a half-open Client can never escape and defer
// its error to the first frame of a live call.
func Dial(ctx context.Context, url string, opts ...DialOption) (*Client, error) {
	var cfg dialConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	// The handshake response never needs closing — coder/websocket owns it.
	var dialOpts *websocket.DialOptions
	if cfg.httpClient != nil {
		dialOpts = &websocket.DialOptions{HTTPClient: cfg.httpClient}
	}
	conn, _, err := websocket.Dial(ctx, url, dialOpts)
	if err != nil {
		// RedactUserinfo keeps credentials out of logs: a ws:// URL may carry
		// user:password, and this error is the one thing guaranteed to be logged.
		// err quotes a URL that does not parse, so only the reason is given then.
		safe, reason, ok := RedactUserinfo(url)
		if !ok {
			return nil, fmt.Errorf("realtime: dial (unparseable URL): %w", reason)
		}
		return nil, fmt.Errorf("realtime: dial %s: %w", safe, err)
	}
	conn.SetReadLimit(readLimit)
	c := &Client{conn: conn, writeSem: make(chan struct{}, 1)}

	// buildSessionUpdate, not c.send(newSessionUpdate(...)): cfg.tools must
	// reach the wire unmodified, and c.send's json.Marshal path re-escapes
	// and re-compacts a json.RawMessage field — see buildSessionUpdate's doc
	// comment for the measured failure this avoids.
	handshake, err := buildSessionUpdate(cfg.instructions, cfg.voice, cfg.sessionID, cfg.tools)
	if err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("realtime: building %s: %w", EventSessionUpdate, err)
	}
	if err := c.write(ctx, handshake); err != nil {
		conn.CloseNow()
		return nil, fmt.Errorf("realtime: sending %s: %w", EventSessionUpdate, err)
	}

	// Read until the session is acknowledged. A backend is free to emit other
	// events first; only session.created ends the handshake.
	//
	// One such frame is kept, and named in the failure, because it is
	// usually the only thing that says WHY the handshake never completed
	// (AATK-136). A backend that refuses the session — an unknown field, a
	// rejected voice, a malformed tool declaration — answers with an error
	// frame and then waits. Nothing else is listening yet: the bridge that
	// would publish server events to a consumer is not built until this
	// function returns, so a frame discarded here reaches nobody, and the
	// dial used to fail carrying only the caller's own deadline. The
	// diagnosis was on the wire and thrown away.
	//
	// Raw, not a summary of it — this package models only the handful of
	// fields it acts on, and the part naming the problem is one the protocol
	// defines and this package does not read.
	//
	// PREFERRED, not merely latest: the first EventError frame wins and is
	// then never replaced, because a backend that refuses the session may
	// well keep talking afterwards — a rate-limit notice, a keepalive — and
	// the newest frame is then noise that buries the reason. Measured: error
	// frame, then one benign frame, and the dial named the benign one.
	// Preferring rather than FILTERING is the other half, and deliberate: a
	// backend refusing an engine extension need not label its refusal
	// EventError at all, so filtering would return exactly those callers to a
	// bare deadline.
	var last json.RawMessage
	var haveError bool
	for {
		ev, err := c.Read(ctx)
		if err != nil {
			conn.CloseNow()
			if len(last) > 0 {
				return nil, fmt.Errorf("realtime: awaiting %s: %w (%s: %s)",
					EventSessionCreated, err, lastFrameLabel, clipFrame(last))
			}
			return nil, fmt.Errorf("realtime: awaiting %s: %w", EventSessionCreated, err)
		}
		if ev.Type == EventSessionCreated {
			return c, nil
		}
		if !haveError {
			last = ev.Raw
			haveError = ev.Type == EventError
		}
	}
}

// lastFrameLabel introduces the retained frame in Dial's error. It is a
// constant rather than a literal so the tests that assert on it — one that
// requires it when a frame arrived, one that forbids it when none did —
// cannot be silently defeated by rewording the message.
const lastFrameLabel = "last frame from backend"

// readLimit is the largest server event Dial's connection will read (AATK-141).
// coder/websocket's default is 32 KiB, and exceeding it is fatal: the read
// fails and the connection is closed, ending the call. A backend echoes the
// whole session in session.updated, so long instructions or many tool
// declarations push that one frame past the default. 1 MiB clears any
// plausible session with room to spare while still bounding a runaway frame.
const readLimit = 1 << 20

// maxFrameInError bounds how much of a backend frame reaches that error.
//
// The transport already caps a frame at readLimit, so this is not about
// unbounded growth; it is about the log line. HandleStreamRealtime logs this
// error on every refused dial, and a frame-sized single line is a bad trade
// for a diagnostic that measured 60-120 bytes in every refusal actually
// observed.
const maxFrameInError = 512

// clipFrame renders raw for an error message, bounded. The result is for
// human eyes and is not guaranteed to be valid JSON — a clipped frame says
// so rather than pretending to be whole.
func clipFrame(raw json.RawMessage) string {
	if len(raw) <= maxFrameInError {
		return string(raw)
	}
	return fmt.Sprintf("%s… (%d bytes truncated)", raw[:maxFrameInError], len(raw)-maxFrameInError)
}

// DialOption configures the session negotiated by Dial. Supplying none
// produces the handshake this package sent before options existed.
type DialOption func(*dialConfig)

type dialConfig struct {
	instructions string
	voice        string
	sessionID    string
	tools        json.RawMessage
	httpClient   *http.Client
}

// WithInstructions sets the session persona the backend is told to adopt. The
// protocol's session object defines this field; a backend that builds its
// runtime config from the session request reads it and prepends it as a system
// message. Empty omits the field rather than sending "".
func WithInstructions(s string) DialOption {
	return func(c *dialConfig) { c.instructions = s }
}

// WithVoice sets the backend's output voice for the session. The protocol's
// session object defines this field on the output side of the audio spec; a
// backend that supports multiple voices reads it and answers in the named
// one. This package does not validate or normalize the name — the backend
// owns which names it accepts, so whatever is supplied here reaches the wire
// unmodified. Empty omits the field rather than sending "".
func WithVoice(name string) DialOption {
	return func(c *dialConfig) { c.voice = name }
}

// WithSessionID puts the consumer's OWN identifier for this session into the
// handshake (AATK-136), under the wire name sessionSpec.ClientSessionID's
// struct tag states. A backend that forwards this session's work onward — to
// a proxy, a context service, anything holding per-session state — has
// nothing in the request identifying which session it belongs to; this is
// that identifier, and what the backend does with it is entirely the
// backend's and the consumer's business.
//
// The value is opaque to this package: it is neither generated, validated,
// nor normalized here, and it is never read back off the wire. Empty (the
// default) omits the field rather than sending "".
//
// A plain string is the right shape HERE and needs no resolver twin: this
// package has no entry point that binds options once and replays them across
// sessions, so a caller is always able to supply the right value at dial time
// — one Dial, one session, one identifier. Able, not forced; hoisting an
// option slice to a package variable would still share one identifier across
// dials. That is a property of this layer rather than a general one, and the
// layer that does bind options once has twilio.WithSessionIDFor for it.
func WithSessionID(id string) DialOption {
	return func(c *dialConfig) { c.sessionID = id }
}

// XClientSessionID is the HTTP header under which the speech-to-speech fork
// stamps the client_session_id given to WithSessionID on every outbound
// chat-completions request, so a proxy in front of the model can tie each
// request to its session. The fork defines the same string as
// CLIENT_SESSION_HEADER; Go cannot import it, so the copy here is pinned by
// a test and a rename must be made on both sides together.
const XClientSessionID = "X-Client-Session-Id"

// WithTools declares the consumer's tool definitions for this session
// (AATK-85). This package models nothing about what a tool is — the
// consumer owns tool schemas entirely — so tools is carried as
// json.RawMessage rather than a typed struct: a typed struct would
// re-encode the consumer's bytes on the way to the wire (reordering keys,
// dropping unknown fields, re-escaping '<', '>', '&'), and the declared
// tools must reach the backend unmodified. Nil (the default) omits the
// field entirely, producing the handshake this package sent before tools
// existed. A tools value that is not syntactically valid JSON makes Dial
// return an error rather than sending a malformed handshake.
func WithTools(tools json.RawMessage) DialOption {
	return func(c *dialConfig) { c.tools = tools }
}

// WithHTTPClient overrides the HTTP client used for the WebSocket dial's
// handshake, giving control over the underlying transport.
//
// This option exists FOR TESTING ONLY — specifically, to inject a
// transport-level fault (e.g. a connection whose Write calls can be made to
// fail on demand while Read keeps working) so a test can drive send-failure
// handling deterministically. Nil (the default) uses coder/websocket's own
// default transport. Production callers should never need this option; if
// you find yourself reaching for it outside a test, that is a sign this
// package needs a different seam.
func WithHTTPClient(hc *http.Client) DialOption {
	return func(c *dialConfig) { c.httpClient = hc }
}

// AppendAudio forwards one carrier frame's payload to the backend. payload is
// base64 G.711 and is placed on the wire unchanged.
func (c *Client) AppendAudio(ctx context.Context, payload string) error {
	return c.send(ctx, audioAppend{Type: EventAudioAppend, Audio: payload})
}

// Send writes one consumer-supplied client event to the backend, verbatim.
// This package does not model, validate, or interpret event — the consumer
// owns its own protocol correctness (session.update, conversation.item.create,
// response.create, function-call output, or anything else the backend
// accepts).
//
// event's bytes go on the wire exactly as supplied: unlike send(), this does
// NOT go through json.Marshal, which would re-escape '<', '>', '&' and
// recompact whitespace on a json.RawMessage. It goes through the same write
// chokepoint as AppendAudio, so the two are safe to call concurrently.
func (c *Client) Send(ctx context.Context, event json.RawMessage) error {
	return c.write(ctx, event)
}

// Read returns the next server event. Events whose type this package does not
// model decode with their Type set and the rest zero — Read never fails on an
// unrecognised type, because the protocol is larger than the subset used here
// and a backend may legitimately emit more of it. It returns an error when the
// connection ends.
func (c *Client) Read(ctx context.Context) (ServerEvent, error) {
	_, data, err := c.conn.Read(ctx)
	if err != nil {
		return ServerEvent{}, fmt.Errorf("realtime: reading server event: %w", err)
	}
	var ev ServerEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return ServerEvent{}, fmt.Errorf("realtime: decoding server event: %w", err)
	}
	// Raw must be the verbatim wire bytes, not a re-marshal of ev: a re-marshal
	// would re-order keys and drop fields this package does not model.
	//
	// The copy is insurance, not a fix for a live aliasing bug: websocket.Conn.Read
	// returns a freshly allocated slice per message (io.ReadAll on the frame
	// reader), so data is not a shared buffer today. It is one alloc per event on
	// a path that already allocates one, and it means Raw survives any future
	// pooling on the transport rather than turning into a silent corruption.
	ev.Raw = append([]byte(nil), data...)
	return ev, nil
}

// Close shuts the connection down. It is safe on a nil Client and on one whose
// connection has already gone away.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close(websocket.StatusNormalClosure, "")
}

// RedactUserinfo strips any credentials from a URL so it is safe to log. ok is
// false, and safe empty, when raw does not parse: it may still hold a readable
// user:password (a bad escape in its path is enough), so it must not be printed.
// reason is then why it does not parse, cut before the part of the URL it quotes:
// a password with a slash in it reads as a port, and is quoted as an invalid one.
func RedactUserinfo(raw string) (safe string, reason error, ok bool) {
	u, err := neturl.Parse(raw)
	if err != nil {
		var urlErr *neturl.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		why, _, _ := strings.Cut(err.Error(), `"`)
		return "", errors.New(strings.TrimSpace(why)), false
	}
	if u.User == nil {
		return raw, nil, true
	}
	u.User = neturl.User("redacted")
	return u.String(), nil, true
}

// send marshals and writes one client event.
func (c *Client) send(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("realtime: marshal client event: %w", err)
	}
	return c.write(ctx, b)
}

// write is the single chokepoint every client-originated write funnels
// through: the Dial handshake, AppendAudio (via send), and Send. Serialising
// here means AppendAudio and Send are safe to call concurrently.
//
// The wait for the slot is taken under ctx, so a caller's deadline covers the
// whole write — the queueing behind a slower writer as well as the write
// itself. See writeSem for why that is not optional.
func (c *Client) write(ctx context.Context, b []byte) error {
	select {
	case c.writeSem <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("realtime: awaiting write slot: %w", ctx.Err())
	}
	defer func() { <-c.writeSem }()
	return c.conn.Write(ctx, websocket.MessageText, b)
}
