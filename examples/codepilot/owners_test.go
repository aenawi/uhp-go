package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/aenawi/uhp-go/uhp"
)

func TestOwnershipIsKeptAcrossARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	o, err := openOwners(path)
	if err != nil {
		t.Fatal(err)
	}
	req := uhp.CreateResponseRequest{Input: "hello", Metadata: map[string]any{"harness_id": "fake"}}
	if err := o.recordRun("alice", "resp_1", runRecord{Session: "sess_1", Key: "k1", Request: req}); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("state file mode %o, want 600: it holds the users' messages", perm)
		}
	}

	again, err := openOwners(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.owner("sess_1"); got != "alice" {
		t.Errorf("after a restart sess_1 belongs to %q, want alice", got)
	}
	run, ok := again.run("resp_1")
	if !ok || run.Key != "k1" || run.Request.Input != "hello" {
		t.Errorf("after a restart the run is %+v, %v", run, ok)
	}
}

func TestOnlyTheLatestRunOfASessionIsKept(t *testing.T) {
	o, _ := openOwners("")
	_ = o.recordRun("alice", "resp_1", runRecord{Session: "sess_1", Key: "k1"})
	_ = o.recordRun("alice", "resp_2", runRecord{Session: "sess_1", Key: "k2"})
	if _, ok := o.run("resp_1"); ok {
		t.Error("the first run is still kept; only the latest of a session can be running")
	}
	if run, ok := o.run("resp_2"); !ok || run.Key != "k2" {
		t.Errorf("the latest run is %+v, %v", run, ok)
	}

	// A retry records the same task again with a request built afresh. The
	// first is what the key was bound to, and it is kept.
	_ = o.recordRun("alice", "resp_2", runRecord{Session: "sess_1", Key: "k2",
		Request: uhp.CreateResponseRequest{Input: "different"}})
	if run, _ := o.run("resp_2"); run.Request.Input != nil {
		t.Errorf("a retry replaced the recorded request with %+v", run.Request)
	}
}

func TestATaskInSomebodyElsesSessionIsRefused(t *testing.T) {
	o, _ := openOwners("")
	_ = o.recordRun("alice", "resp_1", runRecord{Session: "sess_1"})
	if err := o.recordRun("bob", "resp_2", runRecord{Session: "sess_1"}); !errors.Is(err, errNotYours) {
		t.Errorf("err = %v, want errNotYours", err)
	}
	if got := o.owner("sess_1"); got != "alice" {
		t.Errorf("sess_1 belongs to %q now, want alice still", got)
	}
	if mine := o.sessionsOf("bob"); len(mine) != 0 {
		t.Errorf("bob owns %v", mine)
	}
}

func TestACorruptStateFileStopsTheStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openOwners(path); err == nil {
		t.Error("a state file that does not parse was accepted; starting empty would orphan every conversation")
	}
}

func TestTheCookieIsSecureOffLoopback(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1:8090":       false,
		"localhost:8090":       false,
		"[::1]:8090":           false,
		"127.0.0.1":            false,
		"pilot.example.com":    true,
		"pilot.example.com:80": true,
		"192.168.1.20:8090":    true,
		"[2001:db8::1]:443":    true,
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/login", nil)
		r.Host = host
		if got := secureCookie(r); got != want {
			t.Errorf("secureCookie(Host: %s) = %v, want %v", host, got, want)
		}
	}
}
