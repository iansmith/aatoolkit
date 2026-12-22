package lifecycle

import (
	"reflect"
	"testing"

	"github.com/iansmith/aatoolkit/config"
)

func TestMLXArgs_BuildsExpectedCommand(t *testing.T) {
	s := config.Server{
		Name:  "chat-llm",
		Type:  config.TypeMLX,
		Host:  "127.0.0.1",
		Port:  1235,
		Model: "qwen2.5-14b",
	}

	command, args := MLXCommand(s)

	if command != "mlx-serve" {
		t.Fatalf("expected command 'mlx-serve', got %q", command)
	}
	want := []string{"serve", "qwen2.5-14b", "--host", "127.0.0.1", "--port", "1235"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("expected args %v, got %v", want, args)
	}
}

// TestMLXArgs_AppendsServerArgs pins AATK-91: an `args = [...]` on a
// `type = "mlx"` server reaches the mlx-serve process instead of being
// silently discarded. The order is the contract, not an accident — the
// built-in flags come first and the operator's args come last, so a flag
// repeated in args wins under mlx-serve's last-one-wins parsing. That is the
// deliberate choice AATK-91 asks to be documented: the operator can override a
// built-in, which is the point of exposing args at all.
func TestMLXArgs_AppendsServerArgs(t *testing.T) {
	s := config.Server{
		Name:  "chat-llm",
		Type:  config.TypeMLX,
		Host:  "127.0.0.1",
		Port:  1235,
		Model: "qwen2.5-14b",
		Args:  []string{"--prefix-cache-mem", "8GB", "--kv-quant", "8"},
	}

	_, args := MLXCommand(s)

	want := []string{
		"serve", "qwen2.5-14b", "--host", "127.0.0.1", "--port", "1235",
		"--prefix-cache-mem", "8GB", "--kv-quant", "8",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("expected args %v, got %v", want, args)
	}
}

func TestMLXArgs_NoAutoFlagsBeyondHostPort(t *testing.T) {
	s := config.Server{
		Name:  "code-llm",
		Type:  config.TypeMLX,
		Host:  "0.0.0.0",
		Port:  1234,
		Model: "deepseek-coder",
	}

	_, args := MLXCommand(s)

	for _, a := range args {
		if a == "--verbose" || a == "--debug" {
			t.Fatalf("unexpected auto-appended flag %q in args %v", a, args)
		}
	}
	if len(args) != 6 {
		t.Fatalf("expected exactly 6 args (serve, model, --host, host, --port, port), got %d: %v", len(args), args)
	}
}
