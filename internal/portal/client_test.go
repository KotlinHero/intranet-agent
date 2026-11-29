package portal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
)

func TestDesiredSendsArchAndDecodesHostKeys(t *testing.T) {
	var gotArch, gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotArch = r.URL.Query().Get("arch")
		gotToken = r.Header.Get("X-Agent-Token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"revision": 7,
			"uplink": {"host":"203.0.113.10","port":22,"user":"tunnel",
			           "hostKeys":["ssh-ed25519 AAAA test@a"]},
			"sites": []
		}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "", "", "secret")
	d, err := c.Desired(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if gotArch != runtime.GOARCH {
		t.Fatalf("arch = %q, want %q", gotArch, runtime.GOARCH)
	}
	if gotToken != "secret" {
		t.Fatalf("X-Agent-Token = %q", gotToken)
	}
	if len(d.Uplink.HostKeys) != 1 || d.Uplink.HostKeys[0] != "ssh-ed25519 AAAA test@a" {
		t.Fatalf("hostKeys = %v", d.Uplink.HostKeys)
	}
}
