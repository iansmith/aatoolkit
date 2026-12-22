package realtime

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A URL can fail to parse and still carry a readable password, so Dial's error
// must repeat neither the URL nor a parse error that quotes any of it.
func TestDial_UnparseableURLKeepsItsPasswordOutOfTheError(t *testing.T) {
	for _, c := range []struct{ name, url, why string }{
		{"bad escape in the path", "ws://user:secret@127.0.0.1:1/%zz", "invalid URL escape"},
		{"slash in the password", "ws://user:secret/x@127.0.0.1:1/", "invalid port"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			conn, err := Dial(ctx, c.url)
			if err == nil {
				_ = conn.Close()
				t.Fatal("Dial of an unparseable URL returned no error")
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("Dial's error shows the password: %v", err)
			}
			if !strings.Contains(err.Error(), c.why) {
				t.Errorf("Dial's error = %v, want it to say %q", err, c.why)
			}
		})
	}
}

func TestDial_UnreachableURLIsNamedWithoutItsPassword(t *testing.T) {
	be := newFakeBackend(t)
	url := be.url()
	be.srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := Dial(ctx, strings.Replace(url, "://", "://user:secret@", 1))
	if err == nil {
		_ = c.Close()
		t.Fatal("Dial of a closed backend returned no error")
	}
	host := strings.TrimPrefix(url, "ws://")
	if !strings.HasPrefix(err.Error(), "realtime: dial ws://redacted@"+host) {
		t.Errorf("Dial's error = %v, want it to name the redacted URL", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("Dial's error shows the password: %v", err)
	}
}
