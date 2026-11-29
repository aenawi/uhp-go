package http

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

func echoHarness() uhpgo.Harness {
	return uhpgo.Harness{Harness: uhp.Harness{ID: "chrn_echo",
		Object:       "harness",
		Name:         "Echo",
		Base:         "echo",
		DefaultModel: "fast"},
		Models: []string{"fast", "slow"},
		Status: uhpgo.HarnessReady}
}

// modelEntries pulls one backend's model list out of GET /v1/models.
func modelEntries(t *testing.T, body map[string]any, backend string) []any {
	t.Helper()
	backends, ok := body["backends"].(map[string]any)
	if !ok {
		t.Fatalf("no backends object: %v", body)
	}
	entry, ok := backends[backend].(map[string]any)
	if !ok {
		t.Fatalf("no backend %q in %v", backend, backends)
	}
	return jsonArray(t, entry, "models")
}

// `available` is computed per model rather than asserted, because it reflects
// whether the CLI is reachable right now. A stand-in is the only way to hold
// that answer still: against a real registry it depends on what is installed on
// the machine running the test.
func TestListModelsComputesAvailability(t *testing.T) {
	asked := map[string]bool{}
	srv := newFakeServer(&fakeService{
		listHarnesses: func(context.Context) ([]uhpgo.Harness, error) {
			return []uhpgo.Harness{echoHarness()}, nil
		},
		modelAvailable: func(_ context.Context, harnessID, model string) bool {
			asked[harnessID+"/"+model] = true
			return model == "fast"
		},
	})

	status, body := callJSON(t, srv, "GET", "/v1/models", "")
	if status != 200 {
		t.Fatalf("expected 200, got %d: %v", status, body)
	}

	models := modelEntries(t, body, "echo")
	if len(models) != 2 {
		t.Fatalf("expected two models, got %d: %v", len(models), models)
	}
	for _, m := range models {
		entry, _ := m.(map[string]any)
		wantAvailable := entry["id"] == "fast"
		if entry["available"] != wantAvailable {
			t.Fatalf("model %v: available %v, want %v", entry["id"], entry["available"], wantAvailable)
		}
		if entry["default"] != (entry["id"] == "fast") {
			t.Fatalf("model %v: default %v", entry["id"], entry["default"])
		}
		if entry["backend"] != "echo" {
			t.Fatalf("model %v: backend %v, want echo", entry["id"], entry["backend"])
		}
	}
	if !asked["chrn_echo/fast"] || !asked["chrn_echo/slow"] {
		t.Fatalf("availability was not asked per model: %v", asked)
	}
}

// A harness with an empty catalogue still gets an array, not null: the field is
// what a client iterates to render a model picker.
func TestListModelsEmptyCatalogueIsAnArray(t *testing.T) {
	h := echoHarness()
	h.Models = nil
	h.DefaultModel = ""
	srv := newFakeServer(&fakeService{
		listHarnesses: func(context.Context) ([]uhpgo.Harness, error) {
			return []uhpgo.Harness{h}, nil
		},
		modelAvailable: func(context.Context, string, string) bool { return true },
	})

	status, body := callJSON(t, srv, "GET", "/v1/models", "")
	if status != 200 {
		t.Fatalf("expected 200, got %d: %v", status, body)
	}
	if got := modelEntries(t, body, "echo"); len(got) != 0 {
		t.Fatalf("expected no models, got %v", got)
	}
}

func TestHarnessModels(t *testing.T) {
	srv := newFakeServer(&fakeService{
		getHarness: func(_ context.Context, id string) (uhpgo.Harness, bool, error) {
			if id != "echo" {
				t.Fatalf("handler asked for %q", id)
			}
			return echoHarness(), true, nil
		},
		modelAvailable: func(_ context.Context, _, model string) bool { return model == "fast" },
	})

	status, body := callJSON(t, srv, "GET", "/v1/harnesses/echo/models", "")
	if status != 200 {
		t.Fatalf("expected 200, got %d: %v", status, body)
	}
	if body["harness_id"] != "chrn_echo" || body["backend"] != "echo" {
		t.Fatalf("unexpected identity: %v", body)
	}
	// `fallback` mirrors `default` and both are present: a client that reads
	// either one gets the same answer rather than a missing field.
	if body["default"] != "fast" || body["fallback"] != "fast" {
		t.Fatalf("unexpected default: %v", body)
	}
	models := jsonArray(t, body, "models")
	if len(models) != 2 {
		t.Fatalf("expected two models, got %v", models)
	}
	first, _ := models[0].(map[string]any)
	if first["id"] != "fast" || first["available"] != true || first["default"] != true {
		t.Fatalf("unexpected first model: %#v", models[0])
	}
}

func TestHarnessModelsUnknownHarness(t *testing.T) {
	srv := newFakeServer(&fakeService{
		getHarness: func(context.Context, string) (uhpgo.Harness, bool, error) {
			return uhpgo.Harness{}, false, nil
		},
	})

	status, body := callJSON(t, srv, "GET", "/v1/harnesses/nope/models", "")
	if status != 404 {
		t.Fatalf("expected 404, got %d: %v", status, body)
	}
	if code := errorCode(t, body); code != "harness_not_found" {
		t.Fatalf("expected harness_not_found, got %s", code)
	}
}

// A harness store that cannot be read is distinct from a server with no
// harnesses, and the listing must not flatten the two into an empty catalogue:
// a client would conclude there is nothing to run and stop asking. The refusal
// itself is in the storage-failure table in errors_test.go; this is the case it
// must not be confused with.
func TestListHarnessesEmptyIsAnArrayNotNull(t *testing.T) {
	srv := newFakeServer(&fakeService{
		listHarnesses: func(context.Context) ([]uhpgo.Harness, error) { return nil, nil },
	})

	status, body := callJSON(t, srv, "GET", "/v1/harnesses", "")
	if status != 200 {
		t.Fatalf("expected 200, got %d: %v", status, body)
	}
	if got := jsonArray(t, body, "harnesses"); len(got) != 0 {
		t.Fatalf("expected no harnesses, got %v", got)
	}
}

// d05Required is the list check D-05 of the conformance suite ("conformance_class
// agrees with capabilities") holds a class to, copied from the suite at the
// pinned revision 08d61ea145d6b78c433f6910547c1e7ee293c948 rather than
// paraphrased — re-read against that revision on 2026-09-01 and unchanged since
// 95b96d7, which is the check this copy is worth having (#107). `session_sharing` is deliberately absent from `full` there; see
// TestConformanceClassIsComputedFromTheCapabilitiesItClaims for why this
// server is stricter than the list it must satisfy.
var d05Required = map[string][]string{
	"core": {"streaming", "sessions", "cancellation"},
	"extended": {"streaming", "sessions", "cancellation",
		"files_input", "files_output", "session_listing"},
	"full": {"streaming", "sessions", "cancellation",
		"files_input", "files_output", "session_listing", "harness_management"},
}

// The class is a claim about the deployment, not about the binary, and three of
// the capabilities it has to agree with are answers to how uhpd was started.
// So the class is asserted over the configurations that produce it, and each
// document is then held to D-05's own rule: every capability the class it
// claims requires is true in that same document.
//
// The case that matters most is the bare one — no workspace, no harness store,
// sharing off — which must report `core` and must not report `full` merely
// because the binary contains the code for all of it.
func TestConformanceClassIsComputedFromTheCapabilitiesItClaims(t *testing.T) {
	for _, tc := range []struct {
		name              string
		files             bool
		harnessManagement bool
		sessionSharing    bool
		want              string
	}{
		{"bare", false, false, false, "core"},
		{"sharing only", false, false, true, "core"},
		{"harness management only", false, true, false, "core"},
		{"no workspace", false, true, true, "core"},
		{"workspace only", true, false, false, "extended"},
		{"no harness store", true, false, true, "extended"},
		{"no sharing", true, true, false, "extended"},
		{"everything", true, true, true, "full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeServer(&fakeService{
				filesEnabled:             tc.files,
				harnessManagementEnabled: tc.harnessManagement,
				sessionSharingEnabled:    tc.sessionSharing,
			})

			status, body := callJSON(t, srv, "GET", "/v1/uhp", "")
			if status != 200 {
				t.Fatalf("expected 200, got %d: %v", status, body)
			}
			if body["conformance_class"] != tc.want {
				t.Fatalf("class %v, want %v", body["conformance_class"], tc.want)
			}

			caps, ok := body["capabilities"].(map[string]any)
			if !ok {
				t.Fatalf("no capabilities object: %v", body)
			}
			for _, c := range d05Required[tc.want] {
				if caps[c] != true {
					t.Fatalf("class %s requires %s, document reports %v", tc.want, c, caps[c])
				}
			}
		})
	}
}

// The stricter half of the decision, asserted rather than left to the comment
// that records it: sharing gates `full` here even though D-05 would accept a
// `full` claim without it. A server with everything but sharing is `extended`,
// and the capability it is missing is reported false in the same document.
func TestFullRequiresSessionSharingEvenThoughTheSuiteDoesNot(t *testing.T) {
	srv := newFakeServer(&fakeService{
		filesEnabled:             true,
		harnessManagementEnabled: true,
		sessionSharingEnabled:    false,
	})

	_, body := callJSON(t, srv, "GET", "/v1/uhp", "")
	if body["conformance_class"] != "extended" {
		t.Fatalf("class %v, want extended", body["conformance_class"])
	}
	caps, _ := body["capabilities"].(map[string]any)
	if caps["session_sharing"] != false {
		t.Fatalf("session_sharing %v, want false", caps["session_sharing"])
	}
}

// All five published versions are served from one code path, the newest by
// default, and each answers in its own name: Lifecycle §1 forbids serving a
// version other than the one asked for.
func TestEveryPublishedVersionIsServedAndTheNewestIsTheDefault(t *testing.T) {
	srv := newTestServer()
	status, body := callJSON(t, srv, "GET", "/v1/uhp", "")
	if status != 200 {
		t.Fatalf("discovery: %d", status)
	}
	if body["default_version"] != "2026-10-19" {
		t.Errorf("default_version = %v, want 2026-10-19", body["default_version"])
	}
	versions, _ := body["versions"].([]any)
	want := []string{"2026-10-19", "2026-10-04", "2026-09-28", "2026-09-12", "2026-08-11"}
	if len(versions) != len(want) {
		t.Fatalf("versions = %v, want %v", versions, want)
	}
	for i, v := range want {
		if versions[i] != v {
			t.Errorf("versions[%d] = %v, want %s", i, versions[i], v)
		}
		code, _ := callVersion(t, srv, v, "GET", "/v1/uhp", "")
		if code != 200 {
			t.Errorf("UHP-Version %s: status %d", v, code)
		}
	}
	for _, v := range want {
		req := httptest.NewRequest("GET", "/v1/uhp", nil)
		req.Header.Set("UHP-Version", v)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if got := w.Header().Get("UHP-Version"); got != v {
			t.Errorf("asked for %s, served %s", v, got)
		}
	}
}

// Lifecycle §2: a server MUST report false for a capability it does not
// implement rather than omit it. These are the 2026-09-12 through 2026-10-19
// additions this server does not offer — harness_retirement false being the
// rule it follows rather than a gap: a deleted harness's sessions are kept —
// plus input_requests, which a server assembled without the question tool, as
// this test's is, does not offer either.
func TestTheCapabilitiesThisServerLacksAreReportedFalseNotOmitted(t *testing.T) {
	_, body := callJSON(t, newTestServer(), "GET", "/v1/uhp", "")
	caps, ok := body["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("no capabilities object: %v", body)
	}
	for _, c := range []string{
		"harness_retirement", "input_history", "input_requests", "session_branching",
		"harness_idempotency", "plugins", "environments", "memories",
	} {
		v, present := caps[c]
		if !present {
			t.Errorf("capability %s is omitted; Lifecycle §2 requires an explicit false", c)
			continue
		}
		if v != false {
			t.Errorf("capability %s = %v, want false", c, v)
		}
	}
	if _, present := body["plugin_schemas"]; present {
		t.Errorf("plugin_schemas = %v on a server that reports plugins false", body["plugin_schemas"])
	}
}

// Tasks §3.3: a turn this server cut short can be resumed, on any deployment —
// a resume is a continuation and needs no configuration.
func TestResumeIsReported(t *testing.T) {
	_, body := callJSON(t, newTestServer(), "GET", "/v1/uhp", "")
	caps, _ := body["capabilities"].(map[string]any)
	if caps["resume"] != true {
		t.Errorf("capability resume = %v, want true", caps["resume"])
	}
	if body["conformance_class"] != "core" {
		t.Errorf("conformance_class = %v; resume is optional at every class and moves none", body["conformance_class"])
	}
}
