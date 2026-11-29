package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/aenawi/uhp-go/internal/askuser"
	"github.com/aenawi/uhp-go/internal/domain"
	"github.com/aenawi/uhp-go/internal/harness"
	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// Errors the transport maps onto UHP status codes.
var (
	// ErrHarnessManagementUnsupported is a deployment that has no harness
	// store. It is deliberately distinct from a bad request: nothing about the
	// request is wrong, this server is simply not configured to keep what it
	// would create.
	ErrHarnessManagementUnsupported = errors.New(
		"service: harness management requires a configured harness store")

	// ErrHarnessNotManaged is an attempt to change a harness that came from
	// this server's own configuration rather than from the API.
	ErrHarnessNotManaged = errors.New("service: harness is not managed over the API")

	// ErrBaseImmutable is an update that would change a harness's base.
	ErrBaseImmutable = errors.New("service: a harness base cannot be changed")

	ErrInvalidSkill     = errors.New("service: invalid skill bundle")
	ErrInvalidMcpServer = errors.New("service: invalid mcp server")

	// ErrMcpUndeliverable is a harness configured with MCP servers on a base
	// that has no way to connect them for a turn.
	ErrMcpUndeliverable = errors.New("service: mcp servers cannot be delivered by this base")
)

// UnsupportedBaseError is a create naming a base this server cannot run.
//
// It carries the list of bases that would work, because Errors §1 requires the
// dotted path and structured context whenever there is one, and a client told
// only "unsupported" has to guess. Harnesses §5.1 makes this a 422 rather than
// an acceptance: a base accepted here and discovered to be unrunnable at the
// first task fails after the client has already committed to it.
type UnsupportedBaseError struct {
	Base      string
	Supported []string
}

func (e *UnsupportedBaseError) Error() string {
	return fmt.Sprintf("service: harness base %q is not supported by this server", e.Base)
}

// UnsupportedModelError is a harness default model its base does not run,
// refused when the harness is written rather than at its first task.
//
// It carries the models the base does run, so the refusal can list them:
// Harnesses §5.1 (2026-10-19) makes this `422 model_not_available`, and a
// client fixing a harness needs to know what to fix it to. It is still
// [harness.ErrUnsupportedModel] underneath, which is what a request on a
// version before 2026-10-19 is answered with — see the harness handlers.
type UnsupportedModelError struct {
	Model   string
	Base    string
	Offered []string
}

func (e *UnsupportedModelError) Error() string {
	return fmt.Sprintf("%v %q for base %q (supported: %v)",
		harness.ErrUnsupportedModel, e.Model, e.Base, e.Offered)
}

func (e *UnsupportedModelError) Unwrap() error { return harness.ErrUnsupportedModel }

// HarnessSpec is the configuration a client supplies on create or update.
//
// There is no "absent" for an optional field, because Harnesses §5.2 defines
// update as a replacement of the mutable configuration: a field the client did
// not send is a field it does not want. The two immutable fields — id and
// createdAt — are not here at all, so no code path can even express changing
// them.
type HarnessSpec struct {
	Name           string
	Base           string
	DefaultModel   string
	SystemPrompt   string
	McpServers     []uhp.McpServer
	Skills         []uhp.Skill
	DisabledTools  []string
	MaxStep        *int
	TimeoutSeconds *int
}

// Optional distinguishes the three states a JSON field has in a partial
// update: absent, present-and-null, and present-with-a-value.
//
// A plain pointer collapses the first two, which is exactly the distinction a
// PATCH needs: `{"max_step": null}` clears a budget and `{}` leaves it alone,
// and a client that cannot say the difference can set a budget but never
// remove one.
type Optional[T any] struct {
	Set   bool
	Value T
}

// Given returns v when the field was sent and fallback when it was not.
func (o Optional[T]) Given(fallback T) T {
	if !o.Set {
		return fallback
	}
	return o.Value
}

// HarnessPatch is a partial update: every field it does not carry is left as
// it was.
//
// PATCH is not in the specification — §5.2 defines the update as a PUT that
// replaces the mutable configuration — but replacement alone makes the safe
// edit the expensive one: renaming a harness means resending every skill file
// it owns, and a client that gets that wrong silently empties a folder. PATCH
// is offered alongside PUT, not instead of it.
type HarnessPatch struct {
	Name           Optional[string]
	Base           Optional[string]
	DefaultModel   Optional[string]
	SystemPrompt   Optional[string]
	McpServers     Optional[[]uhp.McpServer]
	Skills         Optional[[]uhp.Skill]
	DisabledTools  Optional[[]string]
	MaxStep        Optional[*int]
	TimeoutSeconds Optional[*int]
}

// HarnessManagementEnabled reports whether this server can create harnesses.
//
// Discovery reports this rather than a hardcoded value, for the same reason it
// computes the file capabilities: it depends on configuration, and a
// capability advertised unconditionally is one a client believes right up
// until the request fails.
func (s *TaskService) HarnessManagementEnabled() bool { return s.harnesses != nil }

// SupportedBases lists the harness runtimes this server can actually run,
// ordered so that successive callers get the same answer.
func (s *TaskService) SupportedBases() []string {
	seen := make(map[string]bool)
	var out []string
	for _, h := range s.registry.List() {
		if h.Base == "" || seen[h.Base] {
			continue
		}
		seen[h.Base] = true
		out = append(out, h.Base)
	}
	sort.Strings(out)
	return out
}

// ListHarnesses answers GET /v1/harnesses with both the harnesses compiled
// into this server and the ones a client created.
func (s *TaskService) ListHarnesses(ctx context.Context) ([]uhpgo.Harness, error) {
	out := s.registry.List()
	for i := range out {
		out[i] = s.withRouterCapabilities(out[i])
	}
	if s.harnesses == nil {
		return out, nil
	}
	configs, err := s.harnesses.ListHarnesses(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: list harnesses: %v", ErrStorage, err)
	}
	for _, cfg := range configs {
		out = append(out, s.harnessView(cfg))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// NoDefaultHarnessError is a task that named no harness on a server that
// cannot choose one for it.
//
// It carries the ids that were candidates, because this refusal is the one a
// client can act on immediately: Tasks §1.2 entitles it to omit `harness_id`,
// so being refused is a surprise, and the only useful answer is the list it
// should have picked from. Errors §1 asks for structured context whenever there
// is one, and here there always is.
type NoDefaultHarnessError struct {
	// Candidates is every harness on this server, ready or not. An unavailable
	// one is still worth naming: "unavailable" is a state that changes when
	// somebody logs the CLI in, so a client told only about the ready ones
	// would be told a harness it can see in GET /v1/harnesses does not exist.
	Candidates []string

	// Ready is how many of them could actually run a task, and it is what
	// decides which of three quite different problems this is. Reporting the
	// wrong one sends the operator to the wrong fix: "name a harness" is
	// useless advice when the real answer is "log one of them in".
	Ready int
}

func (e *NoDefaultHarnessError) Error() string {
	switch {
	case len(e.Candidates) == 0:
		return "service: this server has no harnesses configured, so it cannot run a task"
	case e.Ready == 0:
		return "service: no harness on this server is ready, so there is no default to fall back to; " +
			"name one in metadata.harness_id or make one available"
	default:
		return "service: more than one harness is ready and no default is configured, " +
			"so a task must name one in metadata.harness_id"
	}
}

// DefaultHarness is the harness a first task that names none runs on; a
// follow-up stays on its session's (see harnessForUnnamed). Tasks §1.2:
// "If `harness_id` is absent, the server MUST use a default harness and MUST
// report which one it used in the response `metadata`."
//
// Two rules, in order:
//
//  1. A configured default wins. An operator who named one has answered the
//     question, and no inference should be able to override that answer.
//  2. Otherwise, the sole ready harness. This is the case that matters for a
//     first run — one CLI installed, nothing configured, `{"input":"hi"}` works
//     — and "sole" is doing the load-bearing work: with two ready harnesses
//     there is no way to guess which the client meant, and guessing would run
//     an agent the caller did not ask for and bill them for it.
//
// Unavailable harnesses are excluded from the count rather than from the
// candidate list. A server with one ready CLI and four that are merely
// configured should still start; a client that has to choose should still be
// told all five exist, because "unavailable" is a state that changes when
// somebody logs in.
//
// The reporting half of the MUST is already handled: startTask writes the
// resolved id onto the task, and [domain.Task.SyncMetadata] projects it into
// wire `metadata.harness_id` on every response.
func (s *TaskService) DefaultHarness(ctx context.Context) (string, error) {
	if s.defaultHarnessID != "" {
		return s.defaultHarnessID, nil
	}

	all, err := s.ListHarnesses(ctx)
	if err != nil {
		return "", err
	}

	ids := make([]string, 0, len(all))
	ready := ""
	found := 0
	for _, h := range all {
		ids = append(ids, h.ID)
		if h.Status == uhpgo.HarnessReady {
			ready = h.ID
			found++
		}
	}
	if found == 1 {
		return ready, nil
	}
	return "", &NoDefaultHarnessError{Candidates: ids, Ready: found}
}

// GetHarness answers GET /v1/harnesses/{id}, accepting an id or an alias.
func (s *TaskService) GetHarness(ctx context.Context, id string) (uhpgo.Harness, bool, error) {
	if a, ok := s.registry.Get(id); ok {
		return s.withRouterCapabilities(a.Info()), true, nil
	}
	cfg, ok, err := s.managedConfig(ctx, id)
	if err != nil || !ok {
		return uhpgo.Harness{}, false, err
	}
	return s.harnessView(cfg), true, nil
}

// HarnessFeed answers GET /v1/harnesses/{id}/events: the live event stream of
// one harness, for a client that wants to follow the work rather than the
// request that started it.
//
// The harness is resolved first so that a stream is only ever opened against
// one that exists. Opening one for an unknown id would look identical to a
// harness that has nothing to say, and a client would wait on it indefinitely
// for events that can never arrive.
func (s *TaskService) HarnessFeed(ctx context.Context, id string) (*Feed, bool, error) {
	h, ok, err := s.GetHarness(ctx, id)
	if err != nil || !ok {
		return nil, false, err
	}
	return s.runs.feed(h.ID), true, nil
}

// canonicalHarnessID is the id a harness answers to, whichever alias a request
// used to name it. A managed harness carries its own; a compiled-in one is
// resolved through the registry, which knows the base name as an alias.
func canonicalHarnessID(cfg domain.HarnessConfig, requested string, reg Registry) string {
	if cfg.ID != "" {
		return cfg.ID
	}
	if canonical, ok := reg.Resolve(requested); ok {
		return canonical
	}
	return requested
}

// HarnessSkillFiles answers GET /v1/harnesses/{id}/skills/{skill_id}/files.
//
// Harnesses §4.2 requires the complete file list, and requires that a round
// trip through GET and PUT not lose skill contents. That is the failure the
// endpoint exists to make visible: an unrelated edit silently emptying a skill
// folder that the user cannot tell is gone until an agent behaves oddly weeks
// later. Reading it back is how a client checks.
//
// The skill is addressed by name, which is what a client has: this server
// stores bundles inline rather than out of line, so it issues no `blob`
// handles and has no separate skill id to hand out.
func (s *TaskService) HarnessSkillFiles(
	ctx context.Context, harnessID, skillID string,
) ([]uhp.SkillFile, bool, error) {
	cfg, ok, err := s.managedConfig(ctx, harnessID)
	if err != nil || !ok {
		return nil, false, err
	}
	for _, sk := range cfg.Skills {
		if sk.Name != skillID {
			continue
		}
		files := filesOf(sk)
		if files == nil {
			files = []uhp.SkillFile{}
		}
		return files, true, nil
	}
	return nil, false, nil
}

// ModelAvailable reports whether a harness can serve a model right now.
func (s *TaskService) ModelAvailable(ctx context.Context, harnessID, model string) bool {
	a, _, ok, err := s.adapterFor(ctx, harnessID)
	if err != nil || !ok {
		return false
	}
	if av, ok := a.(interface{ Available(string) bool }); ok {
		return av.Available(model)
	}
	return true
}

// CreateHarness implements POST /v1/harnesses (Harnesses §5.1).
func (s *TaskService) CreateHarness(ctx context.Context, spec HarnessSpec) (uhpgo.Harness, error) {
	if s.harnesses == nil {
		return uhpgo.Harness{}, ErrHarnessManagementUnsupported
	}
	if spec.Base == "" {
		return uhpgo.Harness{}, fmt.Errorf("%w: `base` is required", ErrInvalidInput)
	}
	base, ok := s.baseAdapter(spec.Base)
	if !ok {
		return uhpgo.Harness{}, &UnsupportedBaseError{Base: spec.Base, Supported: s.SupportedBases()}
	}
	cfg, err := s.applySpec(spec, domain.HarnessConfig{
		ID:        newHarnessID(),
		Base:      spec.Base,
		CreatedAt: time.Now().UnixMilli(),
	}, base)
	if err != nil {
		return uhpgo.Harness{}, err
	}
	if err := s.harnesses.PutHarness(ctx, cfg); err != nil {
		return uhpgo.Harness{}, fmt.Errorf("%w: persist harness: %v", ErrStorage, err)
	}
	return s.harnessView(cfg), nil
}

// UpdateHarness implements PUT /v1/harnesses/{id} (Harnesses §5.2): it
// replaces the mutable configuration and leaves id, base and createdAt alone.
func (s *TaskService) UpdateHarness(ctx context.Context, id string, spec HarnessSpec) (uhpgo.Harness, error) {
	existing, err := s.managedForWrite(ctx, id)
	if err != nil {
		return uhpgo.Harness{}, err
	}
	// Refused rather than silently ignored. Changing a base would change the
	// behaviour of every session already attached to the harness, and a client
	// that asked for it and was answered 200 would believe it happened.
	if spec.Base != "" && spec.Base != existing.Base {
		return uhpgo.Harness{}, fmt.Errorf("%w: %q is on base %q; create a separate harness for %q",
			ErrBaseImmutable, id, existing.Base, spec.Base)
	}
	// The base is looked up but its absence is not fatal here. §5.2 forbids
	// changing a base, not editing a harness whose base has since been removed
	// from the deployment: refusing would strand every such harness as
	// readable, unrunnable and uneditable, and would report `unsupported_base`
	// for a base the client never sent.
	base, _ := s.baseAdapter(existing.Base)
	return s.writeHarness(ctx, existing, spec, base)
}

// PatchHarness implements PATCH /v1/harnesses/{id}: the same write as
// UpdateHarness, over a spec built from what the harness already is.
func (s *TaskService) PatchHarness(ctx context.Context, id string, p HarnessPatch) (uhpgo.Harness, error) {
	existing, err := s.managedForWrite(ctx, id)
	if err != nil {
		return uhpgo.Harness{}, err
	}
	if p.Base.Set && p.Base.Value != "" && p.Base.Value != existing.Base {
		return uhpgo.Harness{}, fmt.Errorf("%w: %q is on base %q; create a separate harness for %q",
			ErrBaseImmutable, id, existing.Base, p.Base.Value)
	}
	base, _ := s.baseAdapter(existing.Base)
	return s.writeHarness(ctx, existing, p.onto(specOf(existing)), base)
}

// writeHarness validates a spec against a harness's immutable fields and
// persists the result. Both update verbs end here, so neither can grow a rule
// the other is missing.
func (s *TaskService) writeHarness(
	ctx context.Context, existing domain.HarnessConfig, spec HarnessSpec, base harness.Adapter,
) (uhpgo.Harness, error) {
	cfg, err := s.applySpec(spec, domain.HarnessConfig{
		ID:        existing.ID,
		Base:      existing.Base,
		CreatedAt: existing.CreatedAt,
		// Carried in so applySpec can tell a *new* step ceiling from the one
		// this harness already has (#72). Everything else in `keep` is an
		// immutable field, and this is not one — applySpec overwrites it from
		// the spec either way. It is here only to be compared against, which is
		// what keeps a value stored before the field was enforced from making
		// every later edit a `400`.
		MaxStep: existing.MaxStep,
		// The same, for the default model: compared against, never kept.
		DefaultModel: existing.DefaultModel,
	}, base)
	if err != nil {
		return uhpgo.Harness{}, err
	}
	cfg.McpServers = carryForwardCredentials(cfg.McpServers, existing.McpServers)
	if err := s.harnesses.PutHarness(ctx, cfg); err != nil {
		return uhpgo.Harness{}, fmt.Errorf("%w: persist harness: %v", ErrStorage, err)
	}
	return s.harnessView(cfg), nil
}

// specOf reads a stored configuration back as the spec that would produce it,
// which is the starting point a patch merges onto.
func specOf(cfg domain.HarnessConfig) HarnessSpec {
	return HarnessSpec{
		Name:           cfg.Name,
		Base:           cfg.Base,
		DefaultModel:   cfg.DefaultModel,
		SystemPrompt:   cfg.SystemPrompt,
		McpServers:     cfg.McpServers,
		Skills:         cfg.Skills,
		DisabledTools:  cfg.DisabledTools,
		MaxStep:        cfg.MaxStep,
		TimeoutSeconds: cfg.TimeoutSeconds,
	}
}

// onto folds the fields the patch carries over a spec, leaving the rest.
func (p HarnessPatch) onto(spec HarnessSpec) HarnessSpec {
	spec.Name = p.Name.Given(spec.Name)
	spec.DefaultModel = p.DefaultModel.Given(spec.DefaultModel)
	spec.SystemPrompt = p.SystemPrompt.Given(spec.SystemPrompt)
	spec.McpServers = p.McpServers.Given(spec.McpServers)
	spec.Skills = p.Skills.Given(spec.Skills)
	spec.DisabledTools = p.DisabledTools.Given(spec.DisabledTools)
	spec.MaxStep = p.MaxStep.Given(spec.MaxStep)
	spec.TimeoutSeconds = p.TimeoutSeconds.Given(spec.TimeoutSeconds)
	// Base is deliberately not folded: PatchHarness has already refused a
	// patch that names a different one, and the stored base is authoritative.
	return spec
}

// DeleteHarness implements DELETE /v1/harnesses/{id} (Harnesses §5.3).
//
// The sessions and responses that used the harness are deliberately left
// alone: history that disappears when configuration changes cannot be audited.
// A later turn in such a session is refused with harness_not_found, which is
// the truthful answer.
func (s *TaskService) DeleteHarness(ctx context.Context, id string) error {
	if _, err := s.managedForWrite(ctx, id); err != nil {
		return err
	}
	if err := s.harnesses.DeleteHarness(ctx, id); err != nil {
		return fmt.Errorf("%w: delete harness: %v", ErrStorage, err)
	}
	// Anyone following this harness is told, by their stream ending. Leaving it
	// open would leave them waiting on something that cannot produce another
	// event, and the history they were watching is still readable through the
	// sessions and responses this delete deliberately keeps.
	s.runs.closeFeed(id)
	return nil
}

// managedForWrite resolves a harness that a write may touch, distinguishing
// the three ways it can be absent: management is off, there is no such
// harness, or there is one but this server owns it.
func (s *TaskService) managedForWrite(ctx context.Context, id string) (domain.HarnessConfig, error) {
	if s.harnesses == nil {
		return domain.HarnessConfig{}, ErrHarnessManagementUnsupported
	}
	cfg, ok, err := s.managedConfig(ctx, id)
	if err != nil {
		return domain.HarnessConfig{}, err
	}
	if ok {
		return cfg, nil
	}
	if _, isBuiltIn := s.registry.Get(id); isBuiltIn {
		return domain.HarnessConfig{}, fmt.Errorf(
			"%w: %q comes from this server's own configuration", ErrHarnessNotManaged, id)
	}
	return domain.HarnessConfig{}, fmt.Errorf("%w: %q", ErrHarnessNotFound, id)
}

func (s *TaskService) managedConfig(ctx context.Context, id string) (domain.HarnessConfig, bool, error) {
	if s.harnesses == nil {
		return domain.HarnessConfig{}, false, nil
	}
	cfg, ok, err := s.harnesses.GetHarness(ctx, id)
	if err != nil {
		return domain.HarnessConfig{}, false, fmt.Errorf("%w: read harness: %v", ErrStorage, err)
	}
	return cfg, ok, nil
}

// applySpec validates a spec and folds it onto `keep` — the id, base and
// createdAt of the harness being written, which no spec can reach.
//
// A nil base means this server no longer has the runtime this harness was
// built on. The structural checks still run; only the model check is skipped,
// because there is no catalogue left to check against and inventing a refusal
// would be worse than storing a value for a harness that cannot run anyway.
func (s *TaskService) applySpec(spec HarnessSpec, keep domain.HarnessConfig, base harness.Adapter) (domain.HarnessConfig, error) {
	// Checked only when the model is changing, for the reason the step
	// ceiling below is: a base's catalogue moves — a CLI upgrade drops a model
	// — and a harness saved on the old one would otherwise refuse every edit
	// until somebody chose a new model, including a rename that never touched
	// it. The reference server draws the line in the same place.
	if base != nil && spec.DefaultModel != keep.DefaultModel {
		if err := validateDefaultModel(base, spec.DefaultModel); err != nil {
			return domain.HarnessConfig{}, err
		}
	}
	servers, err := normalizeMcpServers(spec.McpServers)
	if err != nil {
		return domain.HarnessConfig{}, err
	}
	// Harnesses §4.1: "A server MUST NOT advertise MCP support it cannot
	// deliver. If the harness runtime behind it cannot speak the configured
	// transport, that is a broken installation, and reporting it only in a log
	// file inside the workspace is indistinguishable — to the user — from the
	// model refusing to use the tool." So it is refused here, where the client
	// is still listening, rather than dropped at run time.
	if len(servers) > 0 && base != nil && !deliveryOf(base).MCPServers {
		return domain.HarnessConfig{}, fmt.Errorf(
			"%w: base %q has no per-run MCP mechanism, so this server cannot connect these for a turn",
			ErrMcpUndeliverable, keep.Base)
	}
	skills, err := normalizeSkills(spec.Skills)
	if err != nil {
		return domain.HarnessConfig{}, err
	}
	// The same two refusals a task's own `max_step` gets, applied where the
	// number is *stored* rather than where it is used (#72). Both exist because
	// this field is no longer inert: a harness written with one now bounds every
	// task that runs on it, so a value that cannot be enforced is a bound
	// advertised and not held — the defect the whole field exists to remove, one
	// level up.
	//
	// Reported as `invalid_input` rather than as the task path's
	// `uhpgo_step_budget_unsupported`, because the two answer different
	// questions: there, a client's *task* named a ceiling and the harness it
	// chose cannot hold it, and here the harness itself is what is wrong.
	//
	// Checked only when the value is *changing*, and that guard is the whole
	// reason this is not two bare `if`s. PATCH rebuilds a full spec from what
	// the harness already is, so a stored value that predates #72 would
	// otherwise flow back through here and refuse an unrelated edit — a client
	// renaming a harness told `400` about a field it never sent, with no way to
	// fix it, because the fix is a PATCH this rule has just refused. An existing
	// value is dropped at run time instead (enforceableStepBudget) and named at
	// startup, which is where somebody who can change it is looking.
	if changingStepBudget(spec.MaxStep, keep.MaxStep) {
		if *spec.MaxStep < 0 {
			return domain.HarnessConfig{}, fmt.Errorf(
				"%w: `max_step` must not be negative; 0 permits no tool calls and null "+
					"leaves the agent's steps unbounded", ErrInvalidInput)
		}
		if base != nil {
			if err := requireStepBudget(spec.MaxStep, stepEdgeOf(base), keep.Base); err != nil {
				return domain.HarnessConfig{}, fmt.Errorf("%w: `max_step` cannot be enforced "+
					"on base %q: %v", ErrInvalidInput, keep.Base, err)
			}
		}
	}

	keep.Name = spec.Name
	if keep.Name == "" && base != nil {
		keep.Name = base.Info().Name
	}
	keep.DefaultModel = spec.DefaultModel
	keep.SystemPrompt = spec.SystemPrompt
	keep.McpServers = servers
	keep.Skills = skills
	keep.DisabledTools = append([]string(nil), spec.DisabledTools...)
	keep.MaxStep = spec.MaxStep
	keep.TimeoutSeconds = spec.TimeoutSeconds
	return keep, nil
}

// changingStepBudget reports whether a write is setting a step ceiling that is
// not already the harness's, which is the only case worth validating.
//
// Clearing one (`nil`) is always allowed: removing a bound this server cannot
// enforce is the fix, and refusing the fix would be absurd. Re-sending the value
// a harness already carries is allowed too — PATCH does exactly that for every
// field the client did not touch, and treating it as a new assertion would make
// a legacy row uneditable.
func changingStepBudget(want, have *int) bool {
	if want == nil {
		return false
	}
	return have == nil || *have != *want
}

// baseAdapter resolves a base name to the adapter that runs it.
//
// The Info().Base check is what stops a `chrn_` id being accepted as a base:
// the registry answers to both, but a harness id is not a runtime name, and
// storing one in `base` would hand a client an opaque string where the
// specification promises the name of a runtime.
func (s *TaskService) baseAdapter(base string) (harness.Adapter, bool) {
	if base == "" {
		return nil, false
	}
	a, ok := s.registry.Get(base)
	if !ok || a.Info().Base != base {
		return nil, false
	}
	return a, true
}

// harnessView renders a stored configuration as the harness object a client
// sees. Managed.Info recomputes the base-derived fields and strips the MCP
// credentials; withRouterCapabilities adds what this router delivers rather
// than the base, so a managed harness answers the file question the same way
// the base it was built on does.
func (s *TaskService) harnessView(cfg domain.HarnessConfig) uhpgo.Harness {
	base, _ := s.baseAdapter(cfg.Base)
	return s.withRouterCapabilities(harness.NewManaged(cfg, base).Info())
}

// adapterFor resolves a harness id — compiled-in or managed, canonical or
// alias — to something that can run a task, plus the configuration behind it.
//
// The configuration comes back because a run has to materialize it before the
// harness starts, and only a managed harness has any: for a compiled-in one
// the returned config is the zero value, which prepareRuntime turns into no
// files, no argv and no instructions.
func (s *TaskService) adapterFor(
	ctx context.Context, id string,
) (harness.Adapter, domain.HarnessConfig, bool, error) {
	if a, ok := s.registry.Get(id); ok {
		return a, domain.HarnessConfig{}, true, nil
	}
	cfg, ok, err := s.managedConfig(ctx, id)
	if err != nil || !ok {
		return nil, domain.HarnessConfig{}, false, err
	}
	base, _ := s.baseAdapter(cfg.Base)
	// A nil base is passed through deliberately: the harness exists and must
	// resolve, and Managed reports the missing base rather than pretending the
	// harness is gone.
	return harness.NewManaged(cfg, base), cfg, true, nil
}

// runtimeAdapter is the adapter whose delivery capabilities decide how a
// harness's configuration is conveyed. For a managed harness that is the base
// underneath it, not the wrapper.
func (s *TaskService) runtimeAdapter(a harness.Adapter, cfg domain.HarnessConfig) harness.Adapter {
	if cfg.Base == "" {
		return a
	}
	if base, ok := s.baseAdapter(cfg.Base); ok {
		return base
	}
	return a
}

// newHarnessID mints an opaque `chrn_` id.
//
// Random, unlike the compiled-in harnesses whose ids are derived from their
// base: two harnesses can share a base, so a derived id would collide, and a
// client that deleted one and created another with the same name and base
// would find the old id still resolving.
func newHarnessID() string {
	return "chrn_" + strings.ReplaceAll(uuid.NewString(), "-", "")
}

func validateDefaultModel(base harness.Adapter, model string) error {
	if model == "" {
		return nil
	}
	info := base.Info()
	// An empty catalogue is not a refusal, for the reason spelled out in
	// harness.CLIHarness.validateModel: the base has not said it cannot serve
	// this model, only that it does not know what it serves.
	if len(info.Models) == 0 {
		return nil
	}
	for _, m := range info.Models {
		if m == model {
			return nil
		}
	}
	// Same reasoning as an unsupported base: a default the runtime cannot
	// serve is a configuration that fails at the first task, once the client
	// has committed to it.
	return &UnsupportedModelError{Model: model, Base: info.Base, Offered: append([]string(nil), info.Models...)}
}

// normalizeMcpServers validates the MCP entries and makes their defaults
// explicit, so a client never has to infer whether an entry is enabled.
func normalizeMcpServers(servers []uhp.McpServer) ([]uhp.McpServer, error) {
	if len(servers) == 0 {
		return nil, nil
	}
	out := make([]uhp.McpServer, 0, len(servers))
	for i, m := range servers {
		if strings.TrimSpace(m.Name) == "" {
			return nil, fmt.Errorf("%w: mcp_servers[%d] has no name", ErrInvalidMcpServer, i)
		}
		// The question tool is served under this name beside the harness's
		// own servers, and two entries of one name are one entry to a runtime.
		if sanitizeSkillName(m.Name) == askuser.ServerName {
			return nil, fmt.Errorf("%w: mcp_servers[%d] is named %q, which this server keeps for "+
				"its own ask_user tool; choose another name", ErrInvalidMcpServer, i, m.Name)
		}
		if strings.TrimSpace(m.URL) == "" {
			return nil, fmt.Errorf("%w: mcp_servers[%d] has no url", ErrInvalidMcpServer, i)
		}
		if m.Transport == "" {
			m.Transport = "http"
		}
		if m.Transport != "http" && m.Transport != "sse" {
			return nil, fmt.Errorf("%w: mcp_servers[%d] names transport %q, which is neither http nor sse",
				ErrInvalidMcpServer, i, m.Transport)
		}
		if m.Enabled == nil {
			enabled := true
			m.Enabled = &enabled
		}
		out = append(out, m)
	}
	return out, nil
}

// normalizeSkills validates a skill bundle at configuration time.
//
// Harnesses §4.2: "A bundle MUST contain a SKILL.md; a server MUST reject one
// that does not, at configuration time rather than at run time." The timing is
// the whole point. A bundle refused here is a mistake the client can still
// fix; one accepted and ignored later looks like the agent behaving oddly,
// weeks afterwards, to someone who has no reason to suspect the skill.
func normalizeSkills(skills []uhp.Skill) ([]uhp.Skill, error) {
	if len(skills) == 0 {
		return nil, nil
	}
	out := make([]uhp.Skill, 0, len(skills))
	for i, sk := range skills {
		if strings.TrimSpace(sk.Name) == "" {
			return nil, fmt.Errorf("%w: skills[%d] has no name", ErrInvalidSkill, i)
		}
		if err := validateSkillFiles(i, sk); err != nil {
			return nil, err
		}
		if sk.Enabled == nil {
			enabled := true
			sk.Enabled = &enabled
		}
		sk.Files = append([]uhp.SkillFile(nil), sk.Files...)
		out = append(out, sk)
	}
	return out, nil
}

func validateSkillFiles(idx int, sk uhp.Skill) error {
	// `content` is the shorthand for a bundle whose only member is SKILL.md,
	// so it satisfies the manifest requirement by itself.
	if len(sk.Files) == 0 {
		if sk.Content != "" {
			return nil
		}
		return fmt.Errorf("%w: skills[%d] (%q) carries no files and no content", ErrInvalidSkill, idx, sk.Name)
	}

	var manifest bool
	for j, f := range sk.Files {
		if err := validSkillPath(f.Path); err != nil {
			return fmt.Errorf("%w: skills[%d].files[%d] (%q): %v", ErrInvalidSkill, idx, j, sk.Name, err)
		}
		if f.Path == "SKILL.md" {
			manifest = true
		}
		if f.ContentB64 != "" {
			if _, err := base64.StdEncoding.DecodeString(f.ContentB64); err != nil {
				// Stored as-is it would be materialised as garbage, and the
				// only symptom would be the agent misreading its own skill.
				return fmt.Errorf("%w: skills[%d].files[%d] (%q) is not valid base64",
					ErrInvalidSkill, idx, j, sk.Name)
			}
		}
	}
	if !manifest {
		return fmt.Errorf("%w: skills[%d] (%q) has no SKILL.md, so it would be stored and then ignored",
			ErrInvalidSkill, idx, sk.Name)
	}
	return nil
}

// validSkillPath refuses anything that is not a plain relative path inside the
// skill's own folder. The folder is materialised on disk where the agent can
// read it, so a member that escapes it writes wherever it likes.
func validSkillPath(p string) error {
	if p == "" {
		return errors.New("the path is empty")
	}
	if strings.ContainsAny(p, "\\\x00") {
		return errors.New("the path contains a backslash or a NUL byte")
	}
	if strings.HasPrefix(p, "/") {
		return errors.New("the path is absolute")
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return errors.New("the path escapes the skill folder")
	}
	return nil
}

// carryForwardCredentials keeps an MCP credential the client cannot resend.
//
// Two of the specification's rules meet here and cannot both be taken
// literally. §5.2 makes an update a replacement of the mutable configuration,
// while §4.1 forbids ever returning a resolved credential — so a client that
// reads a harness and PUTs it back has no `auth` to send, because it was never
// given one. Treating that absence as "remove it" would disconnect a working
// MCP server on an unrelated rename, which is the round-trip loss §4.2 calls
// out for skills, landing on the one field a client is structurally unable to
// echo. So an absent `auth` keeps the stored one; an entry that does send one
// replaces it, and deleting the entry removes it with the entry.
func carryForwardCredentials(next, previous []uhp.McpServer) []uhp.McpServer {
	if len(next) == 0 || len(previous) == 0 {
		return next
	}
	stored := make(map[string]string, len(previous))
	for _, m := range previous {
		if m.Auth != "" {
			stored[m.Name] = m.Auth
		}
	}
	for i := range next {
		if next[i].Auth == "" {
			next[i].Auth = stored[next[i].Name]
		}
	}
	return next
}
