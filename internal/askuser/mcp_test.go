package askuser

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// serve runs one session of the server over the given lines and returns each
// response, decoded.
func serve(t *testing.T, lines ...string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := Serve(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	var got []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("a response is not one JSON object per line: %q", line)
		}
		got = append(got, m)
	}
	return got
}

func result(t *testing.T, resp map[string]any) map[string]any {
	t.Helper()
	r, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result in %v", resp)
	}
	return r
}

// The handshake a runtime makes, start to finish: initialize, the initialized
// notification (which is answered with nothing), the tool list, and a call.
func TestTheServerAnswersAHandshakeAndACall(t *testing.T) {
	got := serve(t,
		`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"2"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":"two","method":"tools/call","params":{"name":"ask_user","arguments":{"kind":"choice","prompt":"Which colour?","options":[{"id":"red","label":"Red"},{"id":"blue","label":"Blue"}]}}}`,
	)
	if len(got) != 3 {
		t.Fatalf("got %d responses, want 3 (the notification is not answered): %v", len(got), got)
	}

	init := result(t, got[0])
	if init["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion = %v, want the one the client asked for", init["protocolVersion"])
	}
	if info, _ := init["serverInfo"].(map[string]any); info["name"] != ServerName {
		t.Errorf("serverInfo = %v", init["serverInfo"])
	}
	if caps, _ := init["capabilities"].(map[string]any); caps["tools"] == nil {
		t.Errorf("capabilities do not offer tools: %v", init["capabilities"])
	}

	tools, _ := result(t, got[1])["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools/list offered %d tools, want ask_user alone", len(tools))
	}
	tool, _ := tools[0].(map[string]any)
	if tool["name"] != ToolName {
		t.Errorf("the tool is named %v", tool["name"])
	}
	schema, _ := tool["inputSchema"].(map[string]any)
	props, _ := schema["properties"].(map[string]any)
	for _, field := range []string{"kind", "prompt", "options"} {
		if props[field] == nil {
			t.Errorf("the schema has no %q: §3.2 says the tool takes the request's fields", field)
		}
	}

	if got[2]["id"] != "two" {
		t.Errorf("the call's response has id %v; a string id comes back as it was sent", got[2]["id"])
	}
	call := result(t, got[2])
	if call["isError"] != false {
		t.Errorf("a valid question was refused: %v", call)
	}
	if !Accepted(text(t, call)) {
		t.Errorf("the accepted call's text %q is not read as accepted", text(t, call))
	}
}

func text(t *testing.T, call map[string]any) string {
	t.Helper()
	content, _ := call["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v", call["content"])
	}
	part, _ := content[0].(map[string]any)
	if part["type"] != "text" {
		t.Fatalf("content part = %v", part)
	}
	s, _ := part["text"].(string)
	return s
}

// A question that breaks a rule goes back to the model as the tool's error, in
// words it can fix, and is not accepted — so it does not end the turn.
func TestARefusedQuestionIsAToolErrorTheModelCanFix(t *testing.T) {
	got := serve(t,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_user","arguments":{"kind":"choice","prompt":"Which?","options":["only"]}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask_user"}}`,
	)
	for i, resp := range got {
		call := result(t, resp)
		if call["isError"] != true {
			t.Errorf("call %d was accepted: %v", i, call)
		}
		if Accepted(text(t, call)) {
			t.Errorf("call %d's refusal reads as accepted: %q", i, text(t, call))
		}
	}
	if s := text(t, result(t, got[0])); !strings.Contains(s, "at least two options") {
		t.Errorf("the refusal does not say what to change: %q", s)
	}
}

func TestTheServerRefusesWhatItDoesNotServe(t *testing.T) {
	got := serve(t,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rm_rf","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"resources/list"}`,
		`not json`,
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":4,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`,
	)
	if len(got) != 5 {
		t.Fatalf("got %d responses, want 5: %v", len(got), got)
	}
	wantCodes := []float64{rpcInvalidParams, rpcMethodNotFound, rpcParseError}
	for i, code := range wantCodes {
		e, _ := got[i]["error"].(map[string]any)
		if e == nil || e["code"] != code {
			t.Errorf("response %d: error %v, want code %v", i, got[i]["error"], code)
		}
	}
	if got[2]["id"] != nil {
		t.Errorf("a parse error answers id null, got %v", got[2]["id"])
	}
	if r := result(t, got[3]); len(r) != 0 {
		t.Errorf("ping answers an empty result, got %v", r)
	}
	if v := result(t, got[4])["protocolVersion"]; v != protocolVersions[len(protocolVersions)-1] {
		t.Errorf("an unknown version is answered with %v, want the newest this server knows", v)
	}
}

func TestAnOversizedMessageEndsTheServerWithAReason(t *testing.T) {
	huge := `{"jsonrpc":"2.0","id":1,"method":"ping","params":"` + strings.Repeat("x", maxMessageBytes) + `"}`
	err := Serve(strings.NewReader(huge+"\n"), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("Serve = %v, want a refusal naming the bound", err)
	}
}
