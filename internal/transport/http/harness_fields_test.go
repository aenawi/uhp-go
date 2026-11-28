package http

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aenawi/uhp-go/internal/domain"
	"github.com/aenawi/uhp-go/internal/harness"
	"github.com/aenawi/uhp-go/internal/service"
	"github.com/aenawi/uhp-go/internal/store"
	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// Harnesses §5.1, 2026-10-19: a harness write refuses what it cannot store —
// a field the harness object does not have, and a default model its base does
// not run — and a harness read and sent back saves. Before, both mistakes
// answered 200 and stored nothing, and sending a read harness back quietly
// reset every field whose name differs between the read and the write.

// catalogAdapter is a base that names the models it runs, which is what a
// default-model refusal needs: a base with no catalogue promises nothing, so
// nothing is refused on it.
type catalogAdapter struct{ echoAdapter }

func (catalogAdapter) Info() uhpgo.Harness {
	return uhpgo.Harness{
		Harness: uhp.Harness{ID: "chrn_catalog", Base: "catalog", Object: "harness", Name: "Catalog"},
		Models:  []string{"m-one", "m-two"},
		Status:  uhpgo.HarnessReady,
	}
}

func (catalogAdapter) Delivery() harness.Delivery { return harness.Delivery{MCPServers: true} }

func newFieldsTestServer(t *testing.T) (*Server, service.HarnessStore) {
	t.Helper()
	hs, err := store.NewFileHarnesses(filepath.Join(t.TempDir(), "harnesses.json"))
	if err != nil {
		t.Fatalf("harness store: %v", err)
	}
	reg := harness.NewRegistry()
	reg.Register(catalogAdapter{})
	svc := service.NewTaskService(reg, store.NewMemoryStore(), slog.Default(), service.WithHarnessStore(hs))
	return NewServer(svc, slog.Default(), nil, 0), hs
}

// callVersion is callJSON with a UHP-Version header, or none when version is
// empty, which a server serves as its default — 2026-10-19 here.
func callVersion(t *testing.T, srv *Server, version, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if version != "" {
		req.Header.Set("UHP-Version", version)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var decoded map[string]any
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("%s %s: body is not JSON (%d): %s", method, path, w.Code, w.Body.String())
		}
	}
	return w.Code, decoded
}

func errorField(body map[string]any, key string) any {
	e, _ := body["error"].(map[string]any)
	return e[key]
}

func harnessCount(t *testing.T, srv *Server) int {
	t.Helper()
	code, body := callJSON(t, srv, "GET", "/v1/harnesses", "")
	if code != 200 {
		t.Fatalf("list harnesses: %d", code)
	}
	list, _ := body["harnesses"].([]any)
	return len(list)
}

func TestAHarnessReadAndSentBackSaves(t *testing.T) {
	srv, _ := newFieldsTestServer(t)
	code, created := callJSON(t, srv, "POST", "/v1/harnesses", `{
		"name": "story", "base": "catalog", "default_model": "m-two",
		"system_prompt": "v1", "max_step": 7, "timeout_seconds": 90,
		"disabled_tools": ["Bash"],
		"mcp_servers": [{"name": "docs", "url": "https://mcp.example/docs"}]}`)
	if code != 200 {
		t.Fatalf("create: %d %v", code, created)
	}
	id := created["id"].(string)

	_, read := callJSON(t, srv, "GET", "/v1/harnesses/"+id, "")
	// The whole object goes back — id, object, createdAt, baseLabel and this
	// server's models, capabilities and status included — with one change.
	read["systemPrompt"] = "v2"
	sent, err := json.Marshal(read)
	if err != nil {
		t.Fatal(err)
	}
	code, saved := callJSON(t, srv, "PUT", "/v1/harnesses/"+id, string(sent))
	if code != 200 {
		t.Fatalf("PUT of a harness read back = %d %v; §5.1 says it saves", code, saved)
	}
	if saved["systemPrompt"] != "v2" {
		t.Errorf("systemPrompt = %v, want the edit", saved["systemPrompt"])
	}
	// The fields whose names differ between read and write are the ones that
	// used to vanish.
	if saved["defaultModel"] != "m-two" || saved["maxStep"] != 7.0 || saved["timeoutSeconds"] != 90.0 {
		t.Errorf("defaultModel/maxStep/timeoutSeconds = %v/%v/%v, want m-two/7/90 kept",
			saved["defaultModel"], saved["maxStep"], saved["timeoutSeconds"])
	}
	if tools, _ := saved["disabledTools"].([]any); len(tools) != 1 || tools[0] != "Bash" {
		t.Errorf("disabledTools = %v, want [Bash] kept", saved["disabledTools"])
	}
	if servers, _ := saved["mcpServers"].([]any); len(servers) != 1 {
		t.Errorf("mcpServers = %v, want the one server kept", saved["mcpServers"])
	}
	if saved["id"] != id {
		t.Errorf("id = %v, want %s", saved["id"], id)
	}
}

func TestTheCamelCaseNamesAreTakenOnTheWayIn(t *testing.T) {
	srv, _ := newFieldsTestServer(t)
	code, h := callJSON(t, srv, "POST", "/v1/harnesses", `{
		"name": "story", "base": "catalog", "systemPrompt": "Write stories.",
		"defaultModel": "m-one", "maxStep": 7, "disabledTools": ["Bash"]}`)
	if code != 200 {
		t.Fatalf("create: %d %v", code, h)
	}
	if h["systemPrompt"] != "Write stories." || h["defaultModel"] != "m-one" || h["maxStep"] != 7.0 {
		t.Errorf("harness = %v, want the camelCase values stored", h)
	}
}

func TestTheSnakeCaseNameWinsWhenABodyCarriesBoth(t *testing.T) {
	srv, _ := newFieldsTestServer(t)
	code, h := callJSON(t, srv, "POST", "/v1/harnesses",
		`{"name": "x", "base": "catalog", "system_prompt": "mine", "systemPrompt": "copied"}`)
	if code != 200 || h["systemPrompt"] != "mine" {
		t.Fatalf("create = %d, systemPrompt %v; want 200 and the snake_case value", code, h["systemPrompt"])
	}
}

func TestAFieldTheHarnessDoesNotHaveIsRefusedByName(t *testing.T) {
	srv, _ := newFieldsTestServer(t)
	before := harnessCount(t, srv)

	code, body := callJSON(t, srv, "POST", "/v1/harnesses",
		`{"name": "x", "base": "catalog", "system_promt": "a typo's value"}`)
	if code != 422 || errorCode(t, body) != "invalid_input" {
		t.Fatalf("typo = %d %v, want 422 invalid_input", code, body)
	}
	if errorField(body, "param") != "system_promt" {
		t.Errorf("param = %v, want the unknown field", errorField(body, "param"))
	}
	msg, _ := errorField(body, "message").(string)
	if !strings.Contains(msg, "did you mean 'system_prompt'") {
		t.Errorf("message = %q, want the nearest field named", msg)
	}
	if strings.Contains(msg, "typo's value") {
		t.Errorf("message repeats the value: %q", msg)
	}

	code, body = callJSON(t, srv, "POST", "/v1/harnesses",
		`{"name": "x", "base": "catalog", "instructions": "do it"}`)
	if code != 422 || errorField(body, "param") != "instructions" {
		t.Fatalf("instructions = %d %v, want 422 naming it", code, body)
	}
	if got := harnessCount(t, srv); got != before {
		t.Fatalf("harness count %d, want %d: a refused write stores nothing", got, before)
	}

	// An update is held to the same rule.
	_, h := callJSON(t, srv, "POST", "/v1/harnesses", `{"name": "y", "base": "catalog"}`)
	code, body = callJSON(t, srv, "PUT", "/v1/harnesses/"+h["id"].(string),
		`{"name": "y", "base": "catalog", "model": "m-one"}`)
	if code != 422 || errorField(body, "param") != "model" {
		t.Fatalf("update with an unknown field = %d %v, want 422 naming it", code, body)
	}
	code, body = callJSON(t, srv, "PATCH", "/v1/harnesses/"+h["id"].(string), `{"nmae": "z"}`)
	if code != 422 || errorField(body, "param") != "nmae" {
		t.Fatalf("patch with an unknown field = %d %v, want 422 naming it", code, body)
	}
}

// A tightening belongs to the version that made it. A client that asked for
// 2026-08-11 gets 2026-08-11's answer: the field ignored, the harness stored.
func TestAnEarlierVersionStillIgnoresAnUnknownField(t *testing.T) {
	srv, _ := newFieldsTestServer(t)
	code, body := callVersion(t, srv, "2026-08-11", "POST", "/v1/harnesses",
		`{"name": "x", "base": "catalog", "system_promt": "ignored"}`)
	if code != 200 {
		t.Fatalf("2026-08-11 create with an unknown field = %d %v, want 200", code, body)
	}
}

func TestAModelTheBaseDoesNotRunIsRefusedWhenTheHarnessIsSaved(t *testing.T) {
	srv, _ := newFieldsTestServer(t)
	before := harnessCount(t, srv)

	code, body := callJSON(t, srv, "POST", "/v1/harnesses",
		`{"name": "x", "base": "catalog", "default_model": "gemini-2.5-flash"}`)
	if code != 422 || errorCode(t, body) != "model_not_available" {
		t.Fatalf("create = %d %v, want 422 model_not_available", code, body)
	}
	if errorField(body, "param") != "default_model" {
		t.Errorf("param = %v, want default_model", errorField(body, "param"))
	}
	detail, _ := errorField(body, "detail").(map[string]any)
	if offered, _ := detail["offered"].([]any); len(offered) != 2 || offered[0] != "m-one" {
		t.Errorf("detail.offered = %v, want the base's models", detail["offered"])
	}
	if got := harnessCount(t, srv); got != before {
		t.Fatalf("harness count %d, want %d", got, before)
	}

	// No model at all is the base's default, and is fine.
	if code, body := callJSON(t, srv, "POST", "/v1/harnesses", `{"name": "x", "base": "catalog"}`); code != 200 {
		t.Fatalf("create with no model = %d %v", code, body)
	}

	// Before 2026-10-19 the code for this was the task's, and still is.
	code, body = callVersion(t, srv, "2026-08-11", "POST", "/v1/harnesses",
		`{"name": "x", "base": "catalog", "default_model": "gemini-2.5-flash"}`)
	if code != 422 || errorCode(t, body) != "model_unavailable" {
		t.Fatalf("2026-08-11 create = %d %v, want 422 model_unavailable", code, body)
	}
}

// A base's catalogue moves, and a harness saved on a model the base has since
// dropped must still take an edit that leaves the model alone — or it can be
// neither renamed nor fixed without first choosing a new model.
func TestAnEditThatLeavesARetiredModelAloneStillSaves(t *testing.T) {
	srv, hs := newFieldsTestServer(t)
	if err := hs.PutHarness(context.Background(), domain.HarnessConfig{
		ID: "chrn_old", Name: "old", Base: "catalog", DefaultModel: "m-retired", CreatedAt: 1,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	code, body := callJSON(t, srv, "PUT", "/v1/harnesses/chrn_old",
		`{"name": "renamed", "base": "catalog", "default_model": "m-retired"}`)
	if code != 200 || body["name"] != "renamed" {
		t.Fatalf("rename keeping the retired model = %d %v, want 200", code, body)
	}
	code, body = callJSON(t, srv, "PUT", "/v1/harnesses/chrn_old",
		`{"name": "renamed", "base": "catalog", "default_model": "m-also-gone"}`)
	if code != 422 || errorCode(t, body) != "model_not_available" {
		t.Fatalf("changing to another unknown model = %d %v, want 422 model_not_available", code, body)
	}
}

// plugins and environment are fields the harness object has, so they are not
// unknown; this server keeps neither, so a non-empty one is refused rather than
// stored as nothing, and an empty one — a harness read from a server that has
// them, carrying none — still saves.
func TestPluginsAndAnEnvironmentAreRefusedRatherThanDropped(t *testing.T) {
	srv, _ := newFieldsTestServer(t)
	for _, tc := range []struct {
		body, param string
		code        int
	}{
		{`{"name": "x", "base": "catalog", "plugins": [{"name": "contract-review", "blob": "plg_1"}]}`, "plugins", 422},
		{`{"name": "x", "base": "catalog", "environment": "henv_7c1d"}`, "environment", 422},
		{`{"name": "x", "base": "catalog", "plugins": []}`, "", 200},
		{`{"name": "x", "base": "catalog", "environment": ""}`, "", 200},
		{`{"name": "x", "base": "catalog", "plugins": null, "environment": null}`, "", 200},
	} {
		code, body := callJSON(t, srv, "POST", "/v1/harnesses", tc.body)
		if code != tc.code {
			t.Errorf("%s = %d %v, want %d", tc.body, code, body, tc.code)
			continue
		}
		if tc.param != "" && errorField(body, "param") != tc.param {
			t.Errorf("%s: param = %v, want %s", tc.body, errorField(body, "param"), tc.param)
		}
	}
}

func TestNearestHarnessField(t *testing.T) {
	for in, want := range map[string]string{
		"system_promt": "system_prompt",
		"systemPromt":  "systemPrompt",
		"max_steps":    "max_step",
		"nmae":         "name",
		"instructions": "",
		"model":        "",
	} {
		if got := nearestHarnessField(in); got != want {
			t.Errorf("nearestHarnessField(%q) = %q, want %q", in, got, want)
		}
	}
}
