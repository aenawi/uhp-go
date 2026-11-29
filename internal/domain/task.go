// Package domain contains the core entities a run is made of: Task, Session
// and Artifact.
//
// The wire objects they are reported as live in
// [github.com/aenawi/uhp-go/uhp] and are embedded here rather than restated.
// Where this package keeps a word of its own it is because the internal concept
// is genuinely a different thing — a Task is the unit of work and a Response is
// what goes on the wire; an Artifact is a file a run produced and a File is any
// file. Both halves of each pair are recorded in CONTEXT.md.
package domain

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// Task is the internal unit of work: an input, the harness that runs it, and
// the run's bookkeeping — carrying the [uhp.Response] it will be reported as.
//
// # Marshalling is the embedded type's, deliberately
//
// There is no MarshalJSON here. [uhp.Response] has one and Go promotes it, so
// a Task marshals as exactly the response object a client would produce from
// the published type. Overriding it would mean [uhp.Response] marshalled by a
// client produced different JSON than this server emits, and a published type
// that does not round-trip to the wire format defeats the reason for publishing
// it.
//
// That promotion is also the hazard. A promoted marshaller renders only the
// fields it can see — the embedded ones — so anything the wire needs that lives
// on the outer struct is dropped silently, and the compiler cannot object
// because the code is correct Go. The three fields below that used to be
// computed at marshal time are exactly that case, which is why they are
// projected by [Task.SyncMetadata] instead. See
// docs/adr/0003-internal-types-embed-the-wire-types.md.
type Task struct {
	uhp.Response

	// SessionID, HarnessID and RequestedModel are bookkeeping that *feeds* the
	// wire rather than bookkeeping that is absent from it.
	//
	// An earlier comment here called all three "not part of the wire object",
	// and that was wrong in a way that mattered: they reach a client inside
	// `metadata`, and metadata.session_id is a MUST (Tasks §3). The schema has
	// nowhere else to put them — Response has twelve properties and none of
	// them is session_id — so they are contents of the metadata object, not
	// fields beside it. [Task.SyncMetadata] is what puts them there.
	SessionID      string
	HarnessID      string
	RequestedModel string

	// TimeoutSeconds is the wall-clock budget this run was given, and reaches
	// a client the same way the three above do — inside `metadata`, because
	// Response has nowhere else to put it.
	//
	// It is reported because the resolved value is not necessarily the one the
	// client asked for: a request may narrow the deployment's bound and not
	// widen it, so a caller that asked for a day and was given half an hour
	// finds that out here rather than by watching a task stop early.
	//
	// Zero means no budget, which nothing in this server produces: every task
	// gets one, and service.budgetSeconds rounds a sub-second budget up to one
	// rather than truncating it away — a bound enforced and not reported is the
	// reporting half of #54 undone. The projection below therefore omits the
	// key only for a Task nothing ever ran.
	TimeoutSeconds int

	// MaxStep is the step ceiling this run was given, or nil for none, and
	// reaches a client inside `metadata` the same way TimeoutSeconds does (#72).
	//
	// Reported for the reason the wall clock is: the resolved value is not
	// necessarily the one asked for, so a caller that requested 100 against a
	// harness capped at 10 reads 10 here rather than discovering it by being
	// stopped early.
	//
	// A pointer where TimeoutSeconds is a plain int, because their zeroes mean
	// opposite things. Every task has a wall clock, so zero there can only be
	// "no budget was resolved" and the key is omitted; `max_step: 0` is a real
	// ceiling a client can ask for — run, but call no tools — and reporting it
	// as absent would tell that client its bound was dropped.
	//
	// The *unit* deliberately stays off the wire. The schema calls the field a
	// "tool-call round" budget and defines a round no further, and this server
	// counts calls on four bases while grok counts its own turns; naming which
	// on the response would mean inventing the vocabulary the schema lacks,
	// which is what got `include` declined in ADR-0007. It is in the README,
	// per base.
	MaxStep *int

	// IgnoredFields names the request fields this server accepted and did not
	// act on, and reaches a client the same way the four above do — inside
	// `metadata`, because Response has nowhere else to put it.
	//
	// It is what makes a dropped field audible. Tasks §1.1 requires a server to
	// ignore a request field it does not implement rather than reject it, which
	// is why the fields are dropped; nothing required the dropping to be silent,
	// and silence is what left a caller setting `max_step: 5` with unbounded
	// work and no way to learn why (#48). Which fields can appear here is the
	// transport's list, not this package's — only the transport sees the raw
	// body, and "sent" is a fact about the body rather than about the task.
	//
	// Empty for almost every task, and the projection below omits the key
	// entirely rather than reporting an empty array: absent means "nothing of
	// yours was dropped", which is a different statement from "here is the
	// empty list of things that were".
	IgnoredFields []string

	// VoidedInputRequests names the question this task passed over: the
	// session's pending question (Tasks §3.2), when this task continued the
	// session with anything but its answer. It reaches a client inside
	// `metadata`, as `voided_input_requests`, which §3.2 makes a MUST — the
	// client that asked is owed the news that its question no longer stands.
	// Empty for every other task, and then the key is omitted.
	VoidedInputRequests []string

	// The genuinely internal five: nothing below reaches a client on the
	// response object. InputItems reaches one on its own endpoint.
	Input string

	// InputItems is the `input` the client sent, normalised to an array and
	// otherwise untouched, so GET /v1/responses/{id}/input_items can answer
	// with what was sent rather than with this server's paraphrase of it.
	//
	// Input, beside it, is the flattened prompt the harness was given. The two
	// are deliberately both kept: a client asking what it sent is not asking
	// what the CLI received, and answering the first with the second loses
	// every file item — which is most of what the endpoint exists for.
	//
	// json.RawMessage rather than a decoded shape, because the schema declines
	// to type an input item (`additionalProperties: true`) and a decode-encode
	// round trip would reorder keys and drop the ones this server has no field
	// for. Verbatim is the only faithful answer.
	InputItems []json.RawMessage

	Artifacts       []Artifact
	NativeSessionID string

	// InputRequestState is what became of the question this task ended on, if
	// it ended on one (Tasks §3.2): empty while the question stands, and one of
	// the InputRequest* states once a later task in the session has run. A task
	// that ended on no question never has one.
	//
	// It is kept on the task that asked, rather than worked out from which task
	// is the session's newest, because the newest can go backwards: a later
	// task sent with `store: false` is deleted when it ends, and the question it
	// answered would then read as pending again and take a second answer.
	InputRequestState string

	// ResumeState is what became of this task once it was interrupted (Tasks
	// §3.3): empty while it can still be resumed, and one of the Resume*
	// states once a later task in the session has run. A task that was not
	// interrupted never has one.
	//
	// Kept on the interrupted task for the reason InputRequestState is: the
	// session's newest task can go backwards, when a later task sent with
	// `store: false` is deleted as it ends, and the turn it resumed would then
	// read as resumable again and be resumed twice.
	ResumeState string

	// UpdatedAt is internal too — the response object has no such field. It is
	// a time.Time where the embedded CreatedAt is Unix seconds, because only
	// one of the two has a wire format to match.
	UpdatedAt time.Time
}

// SyncMetadata folds this task's bookkeeping into the wire `metadata` object.
//
// It must be called whenever one of its three inputs becomes known or changes.
// There are two such points and they are named in ADR-0003: task creation, and
// mid-run model resolution — where an adapter replaces the harness default with
// the model its own output names, which is the #43 fix. Miss one and a response
// goes out without a substitution it should have declared, or worse, without
// the session id the specification requires.
//
// Computing this at marshal time, which is what it replaced, needed no such
// discipline. That cost is real and is accepted for one reason: the alternative
// was overriding MarshalJSON on Task, which would make [uhp.Response] a lie
// about what this server emits. The schema test in uhp/schema_test.go is what
// makes the cost bearable — a missed call produces a response whose metadata is
// wrong, which is what marshalling each public type and validating it exists to
// catch.
//
// It is idempotent, and it never mutates the map a caller handed in: the copy
// is what lets it run twice without the client's own metadata acquiring fields
// it did not send.
func (t *Task) SyncMetadata() {
	meta := make(map[string]any, len(t.Metadata)+5)
	for k, v := range t.Metadata {
		meta[k] = v
	}

	// Tasks §3: the session id MUST be reported in metadata.session_id.
	if t.SessionID != "" {
		meta["session_id"] = t.SessionID
	}
	if t.HarnessID != "" {
		meta["harness_id"] = t.HarnessID
	}
	// Security §5 makes bounding a task this server's obligation; reporting the
	// bound is what makes it something the client can act on rather than a
	// silent truncation it has to infer.
	if t.TimeoutSeconds > 0 {
		meta["timeout_seconds"] = t.TimeoutSeconds
	}
	// The step ceiling actually applied, when there is one (#72). Deleted
	// rather than left alone when there is not, for the reason ignored_fields
	// below is: a client may have sent `max_step` in its own metadata, and this
	// server's answer to the question has to be the one on the response.
	if t.MaxStep != nil {
		meta["max_step"] = *t.MaxStep
	} else {
		delete(meta, "max_step")
	}

	// Deleted when empty for the same reason the two model keys below are: a
	// client may have sent `ignored_fields` in its own metadata, and this
	// server's answer to the question has to be the one on the response.
	if len(t.IgnoredFields) > 0 {
		meta["ignored_fields"] = t.IgnoredFields
	} else {
		delete(meta, "ignored_fields")
	}
	// The same, for the question this task passed over.
	if len(t.VoidedInputRequests) > 0 {
		meta["voided_input_requests"] = t.VoidedInputRequests
	} else {
		delete(meta, "voided_input_requests")
	}

	// Tasks §1.3: a client must always be able to answer "did the model I
	// asked for actually run?" by comparing model with requested_model.
	//
	// Deleted rather than left alone when the answer is no. This runs more than
	// once and the model it compares against can change between calls, so a
	// projection that only ever added would leave a stale `model_fallback:
	// true` behind — a claim that a substitution happened, on a task where it
	// did not. Making the result a function of the current state is what keeps
	// the second call as correct as the first.
	if t.RequestedModel != "" && t.RequestedModel != t.Model {
		meta["requested_model"] = t.RequestedModel
		meta["model_fallback"] = true
	} else {
		delete(meta, "requested_model")
		delete(meta, "model_fallback")
	}

	t.Metadata = meta
}

// Text returns the assistant text assembled from the output items, which is
// what most callers and tests actually want to assert on.
func (t *Task) Text() string {
	var b []byte
	for _, it := range t.Output {
		if it.Type != "message" {
			continue
		}
		for _, c := range it.Content {
			b = append(b, c.Text...)
		}
	}
	return string(b)
}

// AppendText appends a text delta to the task's single assistant message item,
// creating it if this is the first delta. It returns the item's index and id.
func (t *Task) AppendText(delta string) (outputIndex int, itemID string) {
	for i := range t.Output {
		if t.Output[i].Type == "message" {
			if len(t.Output[i].Content) == 0 {
				t.Output[i].Content = []uhp.ContentPart{{Type: "output_text", Annotations: []uhp.Annotation{}}}
			}
			t.Output[i].Content[0].Text += delta
			return i, t.Output[i].ID
		}
	}
	item := uhp.OutputItem{
		ID:      "msg_" + t.ID,
		Type:    "message",
		Status:  "in_progress",
		Role:    "assistant",
		Content: []uhp.ContentPart{{Type: "output_text", Text: delta, Annotations: []uhp.Annotation{}}},
	}
	t.Output = append(t.Output, item)
	return len(t.Output) - 1, item.ID
}

// AppendToolCall records one tool call as a `function_call` item (Tasks §3.1)
// and returns its index and the item.
//
// The item id is derived from the call's own id, so a replayed or re-read
// response names it the same way. A base that gave no id gets one numbered
// within the task; its result cannot be matched to it, which AppendToolResult
// treats as a result with nothing to answer.
func (t *Task) AppendToolCall(callID, name, arguments string) (int, uhp.OutputItem) {
	if callID == "" {
		n := 0
		for _, it := range t.Output {
			if it.Type == "function_call" {
				n++
			}
		}
		callID = fmt.Sprintf("call_%d", n+1)
	}
	if arguments == "" {
		arguments = "{}"
	}
	item := uhp.OutputItem{
		ID: "fc_" + callID, Type: "function_call", Status: "completed",
		CallID: callID, Name: name, Arguments: arguments,
	}
	t.Output = append(t.Output, item)
	return len(t.Output) - 1, item
}

// AppendToolResult records a call's result as a `function_call_output` item,
// matched to its call by id, and reports false — appending nothing — when no
// reported call has that id or the call already has its result.
//
// The refusal is the point. An adapter's parser is stateless, so it emits a
// result for every call the base narrates, including calls it chose not to
// report; a result published without its call would be an answer to nothing.
func (t *Task) AppendToolResult(callID, output string) (int, uhp.OutputItem, bool) {
	if callID == "" {
		return -1, uhp.OutputItem{}, false
	}
	called := false
	for _, it := range t.Output {
		if it.CallID != callID {
			continue
		}
		switch it.Type {
		case "function_call":
			called = true
		case "function_call_output":
			return -1, uhp.OutputItem{}, false
		}
	}
	if !called {
		return -1, uhp.OutputItem{}, false
	}
	item := uhp.OutputItem{
		ID: "fco_" + callID, Type: "function_call_output", Status: "completed",
		CallID: callID, Output: output,
	}
	t.Output = append(t.Output, item)
	return len(t.Output) - 1, item, true
}

// What became of a question a task ended on; see [Task].InputRequestState.
const (
	// InputRequestAnswered: a later task carried its answer.
	InputRequestAnswered = "answered"
	// InputRequestVoided: a later task carried something else, and named the
	// question in its `metadata.voided_input_requests`.
	InputRequestVoided = "voided"
	// InputRequestExpired: a later task ran after the question's expires_at,
	// when there was nothing left standing to void.
	InputRequestExpired = "expired"
)

// What became of an interrupted task; see [Task].ResumeState.
const (
	// ResumeResumed: a later task resumed it, with a `resume` item.
	ResumeResumed = "resumed"
	// ResumePassedOver: a later task ran in the session with anything else,
	// which Tasks §3.3 treats as a normal task that leaves the cut turn behind.
	ResumePassedOver = "passed_over"
)

// Interrupted reports whether this task is one the server itself cut short — a
// restart, a crash, a shutdown — rather than one that failed on its own (Tasks
// §3.3): `failed`, with error.detail.reason `interrupted`. A budget stop, a
// question and a client's cancel are none of them.
func (t *Task) Interrupted() bool {
	return t.Status == uhp.StatusFailed && t.Error != nil && t.Error.Detail["reason"] == uhp.ReasonInterrupted
}

// InputRequest returns the question this task ended on — its last
// `input_request` item — or nil when it ended on none. Only an `incomplete`
// task whose reason is `input_required` ended on one; an item on any other is
// not a question anybody is waiting on.
func (t *Task) InputRequest() *uhp.OutputItem {
	if t.Status != uhp.StatusIncomplete || t.IncompleteDetails["reason"] != uhp.ReasonInputRequired {
		return nil
	}
	for i := len(t.Output) - 1; i >= 0; i-- {
		if t.Output[i].Type == "input_request" {
			return &t.Output[i]
		}
	}
	return nil
}

// MessageItem returns the assistant message item, if one exists.
func (t *Task) MessageItem() (int, *uhp.OutputItem) {
	for i := range t.Output {
		if t.Output[i].Type == "message" {
			return i, &t.Output[i]
		}
	}
	return -1, nil
}
