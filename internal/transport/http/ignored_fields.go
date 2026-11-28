package http

import (
	"bytes"
	"encoding/json"
)

// droppedStatus says why a field is on the droppable list. The two are not the
// same fact and were read as one for as long as the list was only names:
// `pending` is work nobody has done, and `declined` is a decision somebody made
// — see ADR-0007.
//
// Nothing on the wire distinguishes them. `metadata.ignored_fields` names both
// kinds identically, because the difference is about this server's intentions
// and the caller asked about their request.
type droppedStatus string

const (
	// declined: this server will not implement the field. The reason is in
	// ADR-0007, per field, and it is the same obstacle each time — this server
	// drives five CLIs rather than talking to a model, so a sampling parameter
	// has nowhere to go, an undescribed object cannot be honoured without
	// inventing protocol, and there is no extra content to return.
	declined droppedStatus = "declined"

	// pending: no decision against the field, just not built yet. Expect this
	// one to move; that is the whole difference from declined.
	//
	// Nothing carries it today. `max_step` was the only entry and left the list
	// by being implemented (#72), which is exactly what this status predicted
	// and is the reason it is kept rather than deleted with its last member: a
	// list of nothing but declines would make "declined" look like the only
	// answer a dropped field can get.
	pending droppedStatus = "pending"
)

// droppedField is one entry: the schema property name, and whether it is on the
// list by decision or by omission.
//
// asks, when set, is what makes a value of the field a request this server did
// not honour. Most fields ask for something by being present at all, which is
// carriesInstruction; a boolean whose default is false asks for nothing when it
// is false, and saying it was ignored would be saying something untrue.
type droppedField struct {
	name   string
	status droppedStatus
	asks   func(json.RawMessage) bool
}

// droppableFields are the schema's request properties this server accepts and
// does not act on, in the order the schema declares them.
//
// Dropping them is the specified behaviour rather than a defect: Tasks §1.1
// marks every field but `input` optional and requires a server to *ignore* a
// field it does not understand rather than reject it. What was missing was any
// way for the caller to find out — a request setting `max_step: 5` got
// unbounded work and silence, which is the complaint #48 was written about.
//
// The list is deliberately short and hand-maintained rather than derived from
// the schema. A `pending` field leaves it by being implemented, a `declined`
// one does not leave it at all, and the compiler notices neither; a test that
// names them and both statuses is what does. Two have left it by being
// implemented: `background` (ADR-0005, #78) and `max_step` (ADR-0009, #72).
//
// Three of what remains are ADR-0007's declines, and they are decisions: the
// obstacle is the same one three times over — this server drives five CLIs
// rather than talking to a model — and none of the three is waiting on
// somebody's afternoon.
//
// The fourth is `branch`, which 2026-10-19 added, and it is pending rather
// than declined. It asks for a capability, session_branching, that this server
// reports false and has not decided against: branching needs a checkpoint of
// the working directory at every response, which nothing here keeps yet.
// Sessions §1.1 lets a server without the capability ignore the field and
// continue the original session, and this server does — so a client that sent
// `branch: true` anyway is told so here, rather than left to notice that
// `metadata.session_id` did not change.
var droppableFields = []droppedField{
	{"max_output_tokens", declined, nil}, // ADR-0007: no base takes it, and nothing
	// can count tokens before the run that generated them is over.
	{"tools", declined, nil}, // ADR-0007: the schema does not describe these
	// objects, and guessing what they are would be inventing protocol.
	{"include", declined, nil}, // ADR-0007: no agreed vocabulary, and no extra
	// content to return even if there were one.
	{"branch", pending, isTrue}, // session_branching, reported false. Only
	// `true` asks for a branch; `false` and null are the continuation this
	// server performs anyway.
}

// ignoredFields names which of the above this request actually sent, for
// `metadata.ignored_fields`. It returns nil when there is nothing to report,
// because the key is absent rather than empty in that case: a client can then
// test presence, and a request that asked for nothing unread looks exactly as
// it always did.
//
// Only fields this server knows and does not act on. Unrecognised fields are
// deliberately not reported: §1.1's ignore-don't-reject rule exists so a newer
// client can talk to an older server, and a server that named every field it
// did not recognise would turn forward compatibility into a stream of warnings
// about perfectly valid protocol.
func ignoredFields(present map[string]json.RawMessage) []string {
	var out []string
	for _, field := range droppableFields {
		raw, sent := present[field.name]
		asks := field.asks
		if asks == nil {
			asks = carriesInstruction
		}
		if !sent || !asks(raw) {
			continue
		}
		out = append(out, field.name)
	}
	return out
}

// isTrue reports whether a value is the JSON literal true, which is the only
// value of a false-by-default flag that asks for anything.
func isTrue(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("true"))
}

// carriesInstruction reports whether a field's value asks for something this
// server did not do. `null` is a key with no value in it, so reporting one
// would tell a client its request was diminished when nothing in it was.
//
// There used to be a second case here, `"background": false`, which named the
// behaviour this server already provided and so was honoured rather than
// dropped. It went when `background` did (#78): a field this server implements
// is not on the droppable list at all, and neither of its two values is
// reported.
//
// Nothing replaced it, and the three that remain are reported on presence alone.
// That is not quite exact — `"tools": []` and `"include": []` ask for nothing
// and are still named — but an empty list is a client saying something it could
// have said by omission, where `background: false` was a client saying the one
// thing this server actually did. Naming an empty list overstates by a word;
// naming `background: false` would have been false.
func carriesInstruction(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}
