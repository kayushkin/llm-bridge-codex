package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestPrehookPostsToTheGateAddressAsGiven pins that gateViaPrehook posts to the
// address the spawn set, byte for byte. bridge-server escapes the session id
// into one path segment when it builds that address; were the wrapper to
// rebuild or re-escape it, %2F would turn into %252F and the request would
// address no session. It asserts r.RequestURI, not r.URL.Path, because Go's
// server has already decoded %2F by the time it fills URL.Path.
func TestPrehookPostsToTheGateAddressAsGiven(t *testing.T) {
	for _, escapedID := range []string{"br_01HXYZ", "a%2Fb", "br%23frag", "br%3Fallow=1", "br%20one"} {
		t.Run(escapedID, func(t *testing.T) {
			var got string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.RequestURI
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"hookSpecificOutput":{"permissionDecision":"allow"}}`))
			}))
			defer srv.Close()

			path := "/permission/codex-prehook/" + escapedID
			if approved, reason := gateViaPrehook(context.Background(), srv.URL+path, "bridge-1", "Bash", map[string]any{}, "tu_1"); !approved {
				t.Fatalf("an allow over a 200 was denied: %s", reason)
			}
			if got != path {
				t.Errorf("posted to %q, want the address as given, %q", got, path)
			}
		})
	}
}
