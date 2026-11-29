package askuser

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// The tool as the model reads it. The description has to say when to ask and
// that the turn ends at the call, or a model asks in prose and goes on guessing.
const toolDescription = "Ask the person who gave you this task one question, and end your turn. " +
	"Use it when you cannot go on without their answer: before a step that cannot be undone " +
	"(deleting, deploying, sending, paying), to pick between options that are theirs to pick, " +
	"for a value you must not guess, or for a secret you must not invent. Your turn ends as soon " +
	"as the question is accepted, so call it last and do nothing after it. Their answer arrives " +
	"as your next message."

// inputSchema is the tool's arguments, as Parse reads them.
var inputSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"kind": map[string]any{
			"type": "string",
			"enum": []string{KindChoice, KindConfirm, KindFreeText, KindSecret},
			"description": "choice: the person picks one of `options`. confirm: yes or no, or one of " +
				"the `options` you give. free_text: the person types an answer. secret: a password, " +
				"token or key; the answer reaches you outside the conversation, in an environment " +
				"variable your next message names.",
		},
		"prompt": map[string]any{
			"type":        "string",
			"description": "The question, written for the person who will read it.",
		},
		"options": map[string]any{
			"type": "array",
			"description": "The answers to pick from: at least two for a choice, optional for a confirm. " +
				"The person's answer is one option's id.",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":    map[string]any{"type": "string"},
					"label": map[string]any{"type": "string"},
				},
				"required": []string{"id", "label"},
			},
		},
		"expires_in_seconds": map[string]any{
			"type":        "integer",
			"minimum":     1,
			"description": "How long the question stands, when it should not stand until it is answered.",
		},
	},
	"required": []string{"kind", "prompt"},
}

// maxMessageBytes bounds one JSON-RPC message. A question is at most a few
// kilobytes; the bound is there so a runaway client cannot take the memory of a
// process whose whole job is to say yes.
const maxMessageBytes = 1 << 20

// The MCP protocol versions this server can speak. Its surface — initialize,
// tools/list, tools/call — is the same in all of them, so it answers in the
// version the client asked for when it knows it, and in the newest it knows
// otherwise, which the client may then refuse in the open.
var protocolVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}

// JSON-RPC error codes this server uses.
const (
	rpcParseError     = -32700
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
)

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve answers MCP requests read from r — one JSON-RPC message per line, which
// is MCP's stdio transport — writing each response to w as a line of its own,
// until r ends. It serves one tool, ask_user, and nothing else.
//
// A notification gets no response, as JSON-RPC requires. A line that is not
// JSON gets a parse error rather than ending the server, because the runtime on
// the other end is still waiting on the requests it sent before it.
func Serve(r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxMessageBytes)
	enc := json.NewEncoder(w)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			if err := enc.Encode(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"),
				Error: &rpcError{Code: rpcParseError, Message: "not a JSON-RPC message"}}); err != nil {
				return err
			}
			continue
		}
		resp, ok := handle(req)
		if !ok {
			continue
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return fmt.Errorf("askuser: a message is longer than %d bytes", maxMessageBytes)
		}
		return err
	}
	return nil
}

// handle answers one request, reporting false for a notification, which is
// answered with nothing.
func handle(req rpcRequest) (rpcResponse, bool) {
	if len(req.ID) == 0 {
		return rpcResponse{}, false
	}
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		resp.Result = map[string]any{
			"protocolVersion": negotiate(p.ProtocolVersion),
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": ServerName, "version": "1"},
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": []any{map[string]any{
			"name":        ToolName,
			"description": toolDescription,
			"inputSchema": inputSchema,
		}}}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name != ToolName {
			resp.Error = &rpcError{Code: rpcInvalidParams, Message: "this server has one tool, " + ToolName}
			return resp, true
		}
		resp.Result = call(p.Arguments)
	default:
		resp.Error = &rpcError{Code: rpcMethodNotFound, Message: "method not found: " + req.Method}
	}
	return resp, true
}

// call is the tool itself: a question that parses is accepted, and one that
// does not goes back to the model as the tool's error, so it asks again
// properly. Nothing here ends the turn; the supervisor does, at this result.
func call(arguments json.RawMessage) map[string]any {
	// The clock does not matter here: a question accepted now is parsed again,
	// by uhpd and on its own clock, from the stream the runtime writes.
	if _, err := Parse(string(arguments), time.Now()); err != nil {
		return toolResult(fmt.Sprintf("%s did not accept the question: %v. Correct it and call %s again.",
			ToolName, err, ToolName), true)
	}
	return toolResult(acceptedResult, false)
}

func toolResult(text string, isError bool) map[string]any {
	return map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}},
		"isError": isError,
	}
}

func negotiate(asked string) string {
	for _, v := range protocolVersions {
		if v == asked {
			return v
		}
	}
	return protocolVersions[len(protocolVersions)-1]
}
