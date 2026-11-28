package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/aenawi/uhp-go/internal/service"
	"github.com/aenawi/uhp-go/uhp"
)

// harnessBody is the create and replace body (Harnesses §5.1 and §5.2).
//
// The top-level field names are snake_case going in and camelCase coming out.
// That asymmetry is the specification's, not a mistake here: `HarnessCreate`
// names `default_model` while the harness object returns `defaultModel`.
//
// Both spellings are accepted on the way in, and that used to be refused as
// "a dialect no other implementation speaks". It is now the protocol's rule
// rather than a dialect: since 2026-10-19 a harness read and sent back MUST
// save (§5.1), and a read comes back camelCase. Before, sending one back
// answered 200 and quietly reset its default model, prompt, servers, tool
// list and budgets — every field whose name differs between the two shapes —
// which is the exact failure §5.1 was written to end. When a body carries both
// spellings of one field the snake_case one wins, as on the reference server.
// See decodeHarnessBody.
//
// The asymmetry stops at the top level, which is why the nested objects are the
// domain types rather than transport copies of them: `McpServer` and `Skill`
// are spelled identically in both directions — `content_b64`, `enabled`, `auth`
// — so a second set of structs would be five more places to forget a field in
// exchange for nothing.
type harnessBody struct {
	Name           string          `json:"name"`
	Base           string          `json:"base"`
	DefaultModel   string          `json:"default_model"`
	SystemPrompt   string          `json:"system_prompt"`
	McpServers     []uhp.McpServer `json:"mcp_servers"`
	Skills         []uhp.Skill     `json:"skills"`
	DisabledTools  []string        `json:"disabled_tools"`
	MaxStep        *int            `json:"max_step"`
	TimeoutSeconds *int            `json:"timeout_seconds"`
}

// patch reads the same body as a partial update. `present` carries which keys
// the client actually sent, which is the only way to tell `{"max_step": null}`
// — clear it — from a body that never mentioned it.
func (b harnessBody) patch(present map[string]json.RawMessage) service.HarnessPatch {
	set := func(key string) bool { _, ok := present[key]; return ok }
	return service.HarnessPatch{
		Name:           service.Optional[string]{Set: set("name"), Value: b.Name},
		Base:           service.Optional[string]{Set: set("base"), Value: b.Base},
		DefaultModel:   service.Optional[string]{Set: set("default_model"), Value: b.DefaultModel},
		SystemPrompt:   service.Optional[string]{Set: set("system_prompt"), Value: b.SystemPrompt},
		McpServers:     service.Optional[[]uhp.McpServer]{Set: set("mcp_servers"), Value: b.McpServers},
		Skills:         service.Optional[[]uhp.Skill]{Set: set("skills"), Value: b.Skills},
		DisabledTools:  service.Optional[[]string]{Set: set("disabled_tools"), Value: b.DisabledTools},
		MaxStep:        service.Optional[*int]{Set: set("max_step"), Value: b.MaxStep},
		TimeoutSeconds: service.Optional[*int]{Set: set("timeout_seconds"), Value: b.TimeoutSeconds},
	}
}

func (b harnessBody) spec() service.HarnessSpec {
	return service.HarnessSpec{
		Name:           b.Name,
		Base:           b.Base,
		DefaultModel:   b.DefaultModel,
		SystemPrompt:   b.SystemPrompt,
		McpServers:     b.McpServers,
		Skills:         b.Skills,
		DisabledTools:  b.DisabledTools,
		MaxStep:        b.MaxStep,
		TimeoutSeconds: b.TimeoutSeconds,
	}
}

// handleCreateHarness answers POST /v1/harnesses.
//
// The created harness comes back with 200 rather than 201. A harness is not
// addressed by a Location header anywhere in this protocol — the id in the
// body is how a client refers to it — and the conformance suite reads 200 as
// the success of a create, so 201 would be a private convention with no
// upside.
func (s *Server) handleCreateHarness(w http.ResponseWriter, r *http.Request) {
	body, _, ok := s.decodeHarnessBody(w, r)
	if !ok {
		return
	}
	if body.Base == "" {
		// Answered here rather than left to the service so the refusal can name
		// the wire field. Errors §1 requires the dotted path whenever there is
		// one, and only this layer knows the request spells it `base` while the
		// harness object spells its default model `defaultModel`.
		writeErrorParam(w, http.StatusBadRequest, typeInvalidRequest, "invalid_input",
			"`base` is required and must name a harness runtime this server supports", "base")
		return
	}
	h, err := s.tasks.CreateHarness(r.Context(), body.spec())
	if err != nil {
		writeHarnessWriteError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

// handleReplaceHarness answers PUT /v1/harnesses/{id}.
//
// Replace, not merge: Harnesses §5.2 defines the update as a replacement of
// the mutable configuration, so a field the client left out is one it no
// longer wants. A client that means to change one field reads the harness
// first and sends it back whole — which is why an unrelated rename must not
// destroy a skill folder, and why the MCP credential it was never given is
// carried forward for it.
func (s *Server) handleReplaceHarness(w http.ResponseWriter, r *http.Request) {
	body, _, ok := s.decodeHarnessBody(w, r)
	if !ok {
		return
	}
	h, err := s.tasks.UpdateHarness(r.Context(), r.PathValue("id"), body.spec())
	if err != nil {
		writeHarnessWriteError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

// handlePatchHarness answers PATCH /v1/harnesses/{id}.
//
// An extension, not a protocol requirement: §5.2 defines only the PUT. It is
// offered because replacement alone makes the safe edit the expensive one — a
// rename means resending every skill file the harness owns, and a client that
// gets that wrong empties a folder nobody notices is gone. `base` is refused
// here exactly as it is on PUT.
func (s *Server) handlePatchHarness(w http.ResponseWriter, r *http.Request) {
	body, present, ok := s.decodeHarnessBody(w, r)
	if !ok {
		return
	}
	h, err := s.tasks.PatchHarness(r.Context(), r.PathValue("id"), body.patch(present))
	if err != nil {
		writeHarnessWriteError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

// writeHarnessWriteError answers a failed harness create or update.
//
// It differs from writeServiceError in one case. A default model the base does
// not run is `model_unavailable` there, which is the task's refusal; on a
// harness write, from 2026-10-19, it is `model_not_available`, naming the
// field and listing what the base does run (§5.1, Errors §3.1). The two codes
// tell a client to fix different things — the task's model, or the harness —
// so they are not interchangeable. A request on an earlier version gets the
// code that version has, which is the old one.
func writeHarnessWriteError(w http.ResponseWriter, r *http.Request, err error) {
	var um *service.UnsupportedModelError
	if errors.As(err, &um) && servedAtLeast(r, harnessWritesRefuseVersion) {
		writeErrorFull(w, http.StatusUnprocessableEntity, typeInvalidRequest, "model_not_available",
			fmt.Sprintf("model %q is not one the %s base runs; use one of: %s",
				um.Model, um.Base, strings.Join(um.Offered, ", ")),
			"default_model", map[string]any{"offered": um.Offered})
		return
	}
	writeServiceError(w, err)
}

// handleDeleteHarness answers DELETE /v1/harnesses/{id}.
//
// The sessions and responses that ran on it are left alone (Harnesses §5.3):
// history that disappears when configuration changes cannot be audited.
func (s *Server) handleDeleteHarness(w http.ResponseWriter, r *http.Request) {
	// Resolved before the delete, so the response can name the canonical id
	// even when the request used a friendly base-name alias. The canonical one
	// is the id the client will not be able to look up any more, which makes it
	// the useful half of the answer.
	id := r.PathValue("id")
	if h, ok, err := s.tasks.GetHarness(r.Context(), id); err == nil && ok {
		id = h.ID
	}

	if err := s.tasks.DeleteHarness(r.Context(), r.PathValue("id")); err != nil {
		writeServiceError(w, err)
		return
	}

	// 200 with a body, not the 204 this used to answer (issue #59). The
	// OpenAPI specifies `{id, deleted}` here and on DELETE /v1/responses/{id},
	// so it is the protocol's deletion envelope rather than one endpoint's
	// preference — and a client written against it decodes a body on a 2xx,
	// which a 204 answers with an EOF.
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}

// harnessWritesRefuseVersion is the first version whose §5.1 has a harness
// write refuse what it cannot store. A request on an earlier one is answered
// as that version was: an unknown field ignored, and a bad default model
// called `model_unavailable`.
//
// Gated rather than applied to every version, because both refusals are
// tightenings — input an earlier version accepted is now an error — and
// VERSIONING reserves a tightening for a new version. The reference server
// applied them to every version it serves and recorded that as a compromise;
// this server can keep the rule instead, because it knows which version each
// request is in.
const harnessWritesRefuseVersion = "2026-10-19"

// harnessFieldAliases maps each camelCase name a harness comes back with to
// the snake_case name a create gives the same field (§5.1: a harness read and
// sent back saves).
var harnessFieldAliases = map[string]string{
	"defaultModel":   "default_model",
	"systemPrompt":   "system_prompt",
	"mcpServers":     "mcp_servers",
	"disabledTools":  "disabled_tools",
	"maxStep":        "max_step",
	"timeoutSeconds": "timeout_seconds",
}

// harnessWritable is every field a harness write reads, by its HarnessCreate
// name, in the order a refusal lists them.
//
// `plugins` and `environment` are protocol fields and so are not unknown; this
// server keeps neither, because it reports both capabilities false, and a
// non-empty value is refused below rather than stored as nothing.
var harnessWritable = []string{
	"name", "base", "default_model", "system_prompt", "mcp_servers", "skills",
	"disabled_tools", "max_step", "timeout_seconds", "plugins", "environment",
}

// harnessReadOnly is what a harness comes back with and a write cannot change:
// the protocol's id, object, createdAt and baseLabel, and this server's own
// models, capabilities and status (uhpgo.Harness). §5.1 requires them accepted
// and ignored, so that a harness read and sent back saves.
var harnessReadOnly = map[string]bool{
	"id": true, "object": true, "createdAt": true, "baseLabel": true,
	"models": true, "capabilities": true, "status": true,
}

// decodeHarnessBody reads a create or update body, and refuses what Harnesses
// §5.1 says a write must not store as nothing.
//
// It reads the body twice: once into a map of raw keys, which is where names
// are checked and camelCase is folded onto snake_case, and once into the typed
// struct. The map is also returned, because a partial update can tell an
// absent field from one explicitly set to null only from the keys that were
// sent; the typed decode alone cannot answer that.
//
// On 2026-10-19 and later, two things are refused with 422 before anything is
// written:
//
//   - a field the harness object does not have, by name, with the nearest one
//     it does have when one is close. Its value is never repeated, because a
//     mistyped field is as likely as any other to be carrying a credential.
//   - a non-empty `plugins` or `environment`, which are fields the object has
//     and this server cannot keep: it reports `plugins` and `environments`
//     false. Empty is accepted, so a harness read from a server that has them
//     and sent back with none still saves.
//
// On an earlier version both are ignored, as they always were.
func (s *Server) decodeHarnessBody(
	w http.ResponseWriter, r *http.Request,
) (harnessBody, map[string]json.RawMessage, bool) {
	// A skill bundle carries file contents, so the body is bounded for the
	// same reason an upload is.
	r.Body = http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		if writeIfTooLarge(w, err, s.maxBodyBytes) {
			return harnessBody{}, nil, false
		}
		writeError(w, http.StatusBadRequest, typeInvalidRequest, "invalid_input",
			"the request body could not be read")
		return harnessBody{}, nil, false
	}
	sent := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &sent); err != nil {
		writeError(w, http.StatusBadRequest, typeInvalidRequest, "invalid_input",
			"the request body must be a JSON object")
		return harnessBody{}, nil, false
	}

	present := make(map[string]json.RawMessage, len(sent))
	for k, v := range sent {
		if harnessReadOnly[k] {
			continue
		}
		if snake, ok := harnessFieldAliases[k]; ok {
			if _, both := sent[snake]; both {
				continue // the snake_case spelling wins
			}
			k = snake
		}
		present[k] = v
	}

	if servedAtLeast(r, harnessWritesRefuseVersion) {
		if !refuseWhatCannotBeKept(w, present) {
			return harnessBody{}, nil, false
		}
	}
	// What remains that this server does not keep is dropped here, so the
	// typed decode, the partial update and the rest of the server never see
	// it. On 2026-10-19 that is only an empty `plugins` or `environment`.
	for _, k := range []string{"plugins", "environment"} {
		delete(present, k)
	}

	normalised, err := json.Marshal(present)
	if err != nil {
		writeError(w, http.StatusBadRequest, typeInvalidRequest, "invalid_input",
			"the request body could not be read")
		return harnessBody{}, nil, false
	}
	var body harnessBody
	if err := json.Unmarshal(normalised, &body); err != nil {
		writeError(w, http.StatusBadRequest, typeInvalidRequest, "invalid_input",
			"the request body could not be parsed: a field has the wrong type")
		return harnessBody{}, nil, false
	}
	return body, present, true
}

// refuseWhatCannotBeKept answers 422 for the first thing in a 2026-10-19
// harness body that §5.1 says must not be stored as nothing, and reports
// whether the body survived.
func refuseWhatCannotBeKept(w http.ResponseWriter, present map[string]json.RawMessage) bool {
	var unknown []string
	for k := range present {
		if !slices.Contains(harnessWritable, k) {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		field := unknown[0]
		hint := ""
		if near := nearestHarnessField(field); near != "" {
			hint = fmt.Sprintf(" (did you mean '%s'?)", near)
		}
		more := ""
		if len(unknown) > 1 {
			more = fmt.Sprintf(", and %d more: %s", len(unknown)-1, strings.Join(unknown[1:], ", "))
		}
		writeErrorParam(w, http.StatusUnprocessableEntity, typeInvalidRequest, "invalid_input",
			fmt.Sprintf("unknown harness field '%s'%s%s. A harness takes: %s (the camelCase names it "+
				"comes back with are accepted too).", field, hint, more, strings.Join(harnessWritable, ", ")),
			field)
		return false
	}

	if raw, ok := present["plugins"]; ok && !emptyJSON(raw) {
		writeErrorParam(w, http.StatusUnprocessableEntity, typeInvalidRequest, "invalid_input",
			"this server does not install plugins (capabilities.plugins is false), so it cannot keep these",
			"plugins")
		return false
	}
	if raw, ok := present["environment"]; ok && !emptyJSON(raw) {
		writeErrorParam(w, http.StatusUnprocessableEntity, typeInvalidRequest, "invalid_input",
			"this server has no environments (capabilities.environments is false), so a harness cannot name one",
			"environment")
		return false
	}
	return true
}

// emptyJSON reports whether a raw value carries nothing: null, an empty
// string, an empty array or an empty object.
func emptyJSON(raw json.RawMessage) bool {
	switch strings.TrimSpace(string(raw)) {
	case "null", `""`, "[]", "{}":
		return true
	}
	return false
}

// nearestHarnessField is the field name an unknown one was probably meant to
// be, or "" when none is close: the most similar of every name a write
// accepts, snake_case and camelCase, at a similarity of at least 0.6 — the
// cutoff the reference server's difflib uses, measured here as edit distance
// over the longer name's length.
func nearestHarnessField(field string) string {
	candidates := append([]string(nil), harnessWritable...)
	for camel := range harnessFieldAliases {
		candidates = append(candidates, camel)
	}
	sort.Strings(candidates)
	best, bestScore := "", 0.6
	for _, c := range candidates {
		longer := max(len(field), len(c))
		if longer == 0 {
			continue
		}
		score := 1 - float64(editDistance(field, c))/float64(longer)
		if score >= bestScore && (best == "" || score > bestScore) {
			best, bestScore = c, score
		}
	}
	return best
}

// editDistance is the number of single-character edits between two strings —
// an insertion, a deletion, a substitution, or two neighbours swapped — by
// byte, since field names are ASCII. The swap is what makes `nmae` one typo
// away from `name` rather than two, which is how a person counts it.
func editDistance(a, b string) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}

// handleHarnessSkillFiles answers GET /v1/harnesses/{id}/skills/{skill_id}/files
// with the complete bundle (Harnesses §4.2).
//
// A skill that exists but is empty is a 200 with an empty list, not a 404: the
// client asked whether the folder round-tripped, and "it is there and it is
// empty" is the answer that lets it find out.
func (s *Server) handleHarnessSkillFiles(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	files, ok, err := s.tasks.HarnessSkillFiles(r.Context(), id, r.PathValue("skill_id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if !ok {
		// One answer for "no such harness" and "no such skill in it": the
		// client's next move is the same either way, and separating them lets
		// a caller enumerate harness ids it was not given.
		writeError(w, http.StatusNotFound, typeInvalidRequest, vendorCodeSkillNotFound,
			"no such skill on harness "+id)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}
