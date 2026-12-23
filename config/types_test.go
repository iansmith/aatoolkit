package config

import (
	"reflect"
	"testing"

	"github.com/BurntSushi/toml"
)

func decodeHealth(t *testing.T, tomlSrc string) Health {
	t.Helper()
	var v struct {
		Health Health `toml:"health"`
	}
	if _, err := toml.Decode(tomlSrc, &v); err != nil {
		t.Fatalf("decoding %q: %v", tomlSrc, err)
	}
	return v.Health
}

func decodeHealthErr(t *testing.T, tomlSrc string) error {
	t.Helper()
	var v struct {
		Health Health `toml:"health"`
	}
	_, err := toml.Decode(tomlSrc, &v)
	return err
}

func TestHealth_UnmarshalTOML_TableForm(t *testing.T) {
	h := decodeHealth(t, `health = { host = "127.0.0.1", port = 2019, path = "/config/" }`)
	want := Health{Host: "127.0.0.1", Port: 2019, Path: "/config/"}
	// DeepEqual rather than !=: Health carries an Exec slice since the exec
	// form landed, and a struct containing a slice is not comparable. Same
	// assertion — every field, including the one that must stay unset here.
	if !reflect.DeepEqual(h, want) {
		t.Errorf("got %+v, want %+v", h, want)
	}
}

func TestHealth_UnmarshalTOML_StringForm(t *testing.T) {
	h := decodeHealth(t, `health = "GET /status?verbose=1"`)
	want := Health{Path: "/status?verbose=1"}
	if !reflect.DeepEqual(h, want) {
		t.Errorf("got %+v, want %+v (host/port left unset, default to the server's own)", h, want)
	}
}

func TestHealth_UnmarshalTOML_StringForm_CaseInsensitiveMethod(t *testing.T) {
	h := decodeHealth(t, `health = "get /healthz"`)
	if h.Path != "/healthz" {
		t.Errorf("got path %q, want /healthz", h.Path)
	}
}

func TestHealth_UnmarshalTOML_StringForm_RejectsNonGET(t *testing.T) {
	if err := decodeHealthErr(t, `health = "POST /spend"`); err == nil {
		t.Fatal("expected error for non-GET method in string form, got nil")
	}
}

func TestHealth_UnmarshalTOML_StringForm_RejectsMissingPath(t *testing.T) {
	if err := decodeHealthErr(t, `health = "GET"`); err == nil {
		t.Fatal("expected error for string form with no path, got nil")
	}
}

func TestHealth_UnmarshalTOML_RejectsOtherTypes(t *testing.T) {
	if err := decodeHealthErr(t, `health = 42`); err == nil {
		t.Fatal("expected error for non-string, non-table health value, got nil")
	}
}

// TestDeclaredPorts_PortAndListensDeduplicated is a small happy-path unit
// test for the declared-set helper feeding Target.Ports.
func TestDeclaredPorts_PortAndListensDeduplicated(t *testing.T) {
	s := Server{Port: 9000, Listens: []int{9000, 9001}}
	got := s.DeclaredPorts()
	want := []int{9000, 9001}
	if len(got) != len(want) {
		t.Fatalf("expected deduplicated %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected %v, got %v", want, got)
		}
	}
}
