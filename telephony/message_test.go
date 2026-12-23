package telephony

import (
	"testing"
)

func TestMessage_FromField(t *testing.T) {
	msg := Message{
		Text:      "hi",
		Transport: TransportSMS,
		From:      "+15105550123",
		SessionID: "CA1",
	}

	if msg.Text != "hi" {
		t.Errorf("expected Text='hi', got '%s'", msg.Text)
	}
	if msg.Transport != TransportSMS {
		t.Errorf("expected Transport=TransportSMS, got %s", msg.Transport)
	}
	if msg.From != "+15105550123" {
		t.Errorf("expected From='+15105550123', got '%s'", msg.From)
	}
	if msg.SessionID != "CA1" {
		t.Errorf("expected SessionID='CA1', got '%s'", msg.SessionID)
	}

	voiceMsg := Message{
		Text:      "hello",
		Transport: TransportVoice,
		From:      "+12025551234",
		SessionID: "CALL-456",
	}

	if voiceMsg.From != "+12025551234" {
		t.Errorf("expected From='+12025551234', got '%s'", voiceMsg.From)
	}

	zeroMsg := Message{}
	if zeroMsg.From != "" {
		t.Errorf("expected zero-value From to be empty string, got '%s'", zeroMsg.From)
	}

	partialMsg := Message{
		Text:      "test",
		Transport: TransportSMS,
		SessionID: "S123",
	}
	if partialMsg.From != "" {
		t.Errorf("expected unset From to default to empty string, got '%s'", partialMsg.From)
	}
}

func TestMessage_MessageSIDField(t *testing.T) {
	const sid = "SM0123456789abcdef0123456789abcdef"
	msg := Message{
		Text:       "hi",
		Transport:  TransportSMS,
		SessionID:  "S1",
		From:       "+15105550123",
		MessageSID: sid,
	}
	if msg.MessageSID != sid {
		t.Errorf("MessageSID: got %q want %q", msg.MessageSID, sid)
	}
	if msg.Text != "hi" || msg.Transport != TransportSMS || msg.SessionID != "S1" || msg.From != "+15105550123" {
		t.Errorf("other fields changed: got %+v", msg)
	}

	if got := (Message{}).MessageSID; got != "" {
		t.Errorf("zero-value MessageSID: got %q want empty", got)
	}

	voiceMsg := Message{Text: "hello", Transport: TransportVoice, SessionID: "CALL-1"}
	if voiceMsg.MessageSID != "" {
		t.Errorf("unset MessageSID on a voice turn: got %q want empty", voiceMsg.MessageSID)
	}
}

// Compile-time: TransportType constants exist and are the declared type.
var (
	_ TransportType = TransportVoice
	_ TransportType = TransportSMS
	_ TransportType = TransportOutbound
)

func TestMessage_FieldsRoundTrip(t *testing.T) {
	m := Message{
		Text:      "hello",
		Transport: TransportVoice,
		SessionID: "sess-abc",
	}
	if m.Text != "hello" {
		t.Fatalf("Text: got %q want %q", m.Text, "hello")
	}
	if m.Transport != TransportVoice {
		t.Fatalf("Transport: got %q want %q", m.Transport, TransportVoice)
	}
	if m.SessionID != "sess-abc" {
		t.Fatalf("SessionID: got %q want %q", m.SessionID, "sess-abc")
	}
}

func TestTransportType_IsStringBased(t *testing.T) {
	// Must accept arbitrary string values — open set for future transports.
	var tt TransportType = "experimental"
	if string(tt) != "experimental" {
		t.Fatal("TransportType is not string-based")
	}
}

func TestTransportType_BuiltinValuesDistinct(t *testing.T) {
	if TransportVoice == TransportSMS {
		t.Fatal("TransportVoice and TransportSMS must be distinct")
	}
	if TransportVoice == TransportOutbound {
		t.Fatal("TransportVoice and TransportOutbound must be distinct")
	}
	if TransportSMS == TransportOutbound {
		t.Fatal("TransportSMS and TransportOutbound must be distinct")
	}
}

// TransportType named constants must not be the zero/empty string.
func TestTransportType_NamedConstantsAreNonEmpty(t *testing.T) {
	for name, tt := range map[string]TransportType{
		"TransportVoice":    TransportVoice,
		"TransportSMS":      TransportSMS,
		"TransportOutbound": TransportOutbound,
	} {
		if string(tt) == "" {
			t.Errorf("%s must not be the empty string", name)
		}
	}
}

func TestTransportType_ZeroValueDistinctFromAllConstants(t *testing.T) {
	var zero TransportType
	if zero == TransportVoice {
		t.Error("zero TransportType must not equal TransportVoice")
	}
	if zero == TransportSMS {
		t.Error("zero TransportType must not equal TransportSMS")
	}
	if zero == TransportOutbound {
		t.Error("zero TransportType must not equal TransportOutbound")
	}
}

// Message zero value and partial init must be representable.
func TestMessage_ZeroValue(t *testing.T) {
	var m Message
	if m.Text != "" {
		t.Errorf("zero Message.Text: got %q", m.Text)
	}
	if m.SessionID != "" {
		t.Errorf("zero Message.SessionID: got %q", m.SessionID)
	}
	var zeroTransport TransportType
	if m.Transport != zeroTransport {
		t.Errorf("zero Message.Transport: got %q want zero TransportType", m.Transport)
	}
}
