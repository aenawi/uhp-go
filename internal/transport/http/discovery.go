package http

import (
	"context"
	"net/http"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// UHPVersion is the protocol version this server implements, and the one it
// serves a request that names none.
//
// Taken from the package whose types describe it, rather than spelled again
// here: a server that served one version and published the shapes of another
// would be wrong in a way no test in this package could see.
const UHPVersion = uhp.Version

// supportedVersions is every version this server can serve: all five published
// versions, from one code path.
//
// That is honest only because each is additive to the one before and none of
// the additions is something this server must do. Every new obligation of
// 2026-09-12 through 2026-10-19 sits behind a capability — plugins,
// environments, memories, branching, imported history and an idempotent
// harness create, all reported false; questions for the person, which an older
// client never sees because it never sends an answer and reads a question as an
// `incomplete` response with the question in its text; and resuming an
// interrupted turn, which an older client never asks for and which an
// interrupted response already described, as `failed` with a reason — except two rules of
// 2026-10-19 itself: harness writes refuse what they cannot store (§5.1), which
// is applied to requests on 2026-10-19 and not to earlier ones (see
// harness_handlers.go), and harness retirement (§5.3), which only a server
// reporting harness_retirement can reach. VERSIONING asks a server to keep the
// previous version for six months after a new one; this keeps all of them,
// because keeping them costs nothing.
var supportedVersions = uhp.Versions()

// versionKey carries the version a request is being served in, so a handler
// whose rules differ between versions can tell which one it owes.
type versionKey struct{}

// servedVersion is the version withVersion negotiated for r.
func servedVersion(r *http.Request) string {
	if v, ok := r.Context().Value(versionKey{}).(string); ok {
		return v
	}
	return UHPVersion
}

// servedAtLeast reports whether r is being served in version v or a later one.
// Versions are dates in YYYY-MM-DD form, so they order as strings do.
func servedAtLeast(r *http.Request, v string) bool {
	return servedVersion(r) >= v
}

// conformanceClass is what this server claims, read off the document it claims
// it in.
//
// It takes the capability struct rather than the three configuration booleans
// so that the class and the list cannot disagree: they are computed from one
// value, and the value is the one that goes on the wire. It used to be
// `const ConformanceClass = "core"`, which was safe only by accident — `core`
// requires streaming, sessions and cancellation, and all three are
// unconditionally true here. Three of the capabilities above `core` are not:
// files need UHP_WORKSPACE, harness management needs a harness store, and
// sharing needs an operator to ask for it. A constant `full` would have been a
// claim the same document contradicts two fields later, and the suite's D-05
// check ("conformance_class agrees with capabilities") exists to catch exactly
// that.
//
// **Session sharing gates `full` here, and D-05 does not require it.** That is
// the one real decision in this function, so it is written down rather than
// left to be inferred: the specification's Sessions §5 is what makes sharing a
// `full` feature, while the suite's list at revision
// 22077576ad40abc824c3350af5340d100380d506 (suite 2026.10.19.post11) still stops
// at harness_management — unchanged since that sentence was first written (#107),
// across four protocol versions. The
// stricter reading cannot be wrong — a server that satisfies it satisfies the
// suite's too — and the looser one would let a deployment with sharing switched
// off claim the class the specification reserves for one that has it. The next
// person will assume the other; this is the answer.
//
// None of the capabilities 2026-09-12 through 2026-10-19 added moves the class.
// Each is optional at every class, so a `full` server may report all of them
// false. This one reports two of them true, input_requests and resume, and
// its class is what it would be without them.
//
// There is no class below `core`, so it is the floor rather than a fourth
// branch. If any of its three requirements ever becomes conditional, this
// function is where that has to be answered, because a `core` claim would then
// be as unfounded as a constant `full` was.
func conformanceClass(c uhp.Capabilities) string {
	files := c.FilesInput && c.FilesOutput
	switch {
	case files && c.SessionListing && c.HarnessManagement && c.SessionSharing:
		return "full"
	case files && c.SessionListing:
		return "extended"
	default:
		return "core"
	}
}

// capabilities reports what this server actually implements.
//
// It returns [uhp.Capabilities] rather than the map[string]bool this used to
// build, and the difference is not cosmetic. Every capability must be present
// with an explicit boolean, never omitted, so that a client can tell "not
// supported" from "this server is older than the field" — and a map is a shape
// in which forgetting a key is possible. A struct reports the full set or does
// not compile.
//
// The two file capabilities are computed rather than asserted, because they
// depend on configuration: file input and artifact capture both need a
// per-session working directory, and without UHP_WORKSPACE there is nowhere to
// put a client's file and nothing to diff for artifacts.
//
// Session sharing is computed for a different reason. It needs no storage a
// deployment might not have; what it needs is consent, because it is the one
// capability that makes this server answer a request carrying no credential.
// So it is off unless an operator asked for it, and reporting it means
// reporting that answer rather than what the code is capable of.
//
// Questions for the person are computed too, from whether this deployment can
// start the ask_user tool a harness asks with (Tasks §3.2). uhpd always can,
// since the tool is uhpd itself, so the false case is a server assembled
// without it rather than a setting an operator turns.
func capabilities(files, harnessManagement, sessionSharing, inputRequests bool) uhp.Capabilities {
	return uhp.Capabilities{
		Streaming:         true,
		Sessions:          true,
		Cancellation:      true,
		FilesInput:        files,
		FilesOutput:       files,
		SessionListing:    true,
		HarnessManagement: harnessManagement,
		SessionSharing:    sessionSharing,
		// Unconditional, unlike the two file capabilities: an idempotency key
		// needs no configuration, only somewhere to remember it, and this
		// server always has that. It is remembered in memory, so a restart
		// forgets every key — and every task, in the default store, so a key
		// that survived would point at a response that did not.
		Idempotency: true,

		// A task can end on a question for the person, on the harnesses that
		// list `input_requests` (Tasks §3.2).
		InputRequests: inputRequests,

		// A turn this server cut short — a restart, a crash, a shutdown — can
		// be carried on with a `resume` item (Tasks §3.3). Unconditional, like
		// idempotency: a resume is a continuation, which every base here can
		// run, and it needs no configuration. Without UHP_WORKSPACE the
		// interrupted response says nothing about a working directory, and the
		// resume carries on from the conversation.
		Resume: true,

		// The rest of what those versions added, none of it implemented here.
		// Written out although false is the zero value, because Lifecycle §2
		// makes reporting false a requirement rather than a default, and a line
		// per capability is where the next person looks for which ones this
		// server declines. Each is optional at every class.
		//
		// HarnessRetirement false is the rule this server follows rather than
		// a feature it lacks: a deleted harness's sessions are kept (§5.3).
		HarnessRetirement:  false,
		InputHistory:       false,
		SessionBranching:   false,
		HarnessIdempotency: false,
		Plugins:            false,
		Environments:       false,
		Memories:           false,
	}
}

func (s *Server) handleDiscovery(w http.ResponseWriter, _ *http.Request) {
	// One value, published and graded. Computing the class from the same
	// struct the document carries is what makes "the class agrees with the
	// capabilities" a property of this code rather than a thing to remember.
	caps := capabilities(
		s.tasks.FilesEnabled(),
		s.tasks.HarnessManagementEnabled(),
		s.tasks.SessionSharingEnabled(),
		s.tasks.InputRequestsEnabled(),
	)
	writeJSON(w, http.StatusOK, uhp.Discovery{
		Object:           "uhp.discovery",
		Protocol:         "uhp",
		Versions:         supportedVersions,
		DefaultVersion:   UHPVersion,
		ConformanceClass: conformanceClass(caps),
		Capabilities:     caps,
		Implementation:   &uhp.Implementation{Name: "uhp-go", Version: Version},
	})
}

// Version is the implementation version, set at build time.
var Version = "dev"

// withVersion negotiates the protocol version and stamps it on every response,
// including errors.
//
// Lifecycle §1: a server MUST NOT silently serve a version other than the one
// asked for — a client that asked for a version it can parse should not
// receive one it cannot.
func withVersion(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		requested := r.Header.Get("UHP-Version")
		if requested != "" && !supports(requested) {
			w.Header().Set("UHP-Version", UHPVersion)
			writeErrorDetail(w, http.StatusBadRequest, typeInvalidRequest,
				"unsupported_protocol_version",
				"this server cannot serve UHP version "+requested,
				map[string]any{"supported": supportedVersions})
			return
		}
		served := UHPVersion
		if requested != "" {
			served = requested
		}
		w.Header().Set("UHP-Version", served)
		next(w, r.WithContext(context.WithValue(r.Context(), versionKey{}, served)))
	}
}

func supports(v string) bool {
	for _, s := range supportedVersions {
		if s == v {
			return true
		}
	}
	return false
}

// handleListHarnesses answers GET /v1/harnesses.
func (s *Server) handleListHarnesses(w http.ResponseWriter, r *http.Request) {
	hs, err := s.tasks.ListHarnesses(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if hs == nil {
		hs = []uhpgo.Harness{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"harnesses": hs})
}

// handleGetHarness answers GET /v1/harnesses/{id}.
func (s *Server) handleGetHarness(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	h, ok, err := s.tasks.GetHarness(r.Context(), id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if !ok {
		writeHarnessNotFound(w, id)
		return
	}
	writeJSON(w, http.StatusOK, h)
}

func writeHarnessNotFound(w http.ResponseWriter, id string) {
	writeError(w, http.StatusNotFound, typeInvalidRequest, "harness_not_found",
		"no harness with id "+id)
}

// modelsFor builds one harness's model entries.
//
// Available is computed rather than asserted, and the schema is unusually
// pointed about why: listing a model as available and then failing the task is
// the worst outcome for a client, because a user has already chosen it.
func (s *Server) modelsFor(r *http.Request, h uhpgo.Harness) []uhp.Model {
	entries := make([]uhp.Model, 0, len(h.Models))
	for _, m := range h.Models {
		entries = append(entries, uhp.Model{
			ID: m, Label: m, Backend: h.Base,
			Available: s.tasks.ModelAvailable(r.Context(), h.ID, m),
			Default:   m == h.DefaultModel,
		})
	}
	return entries
}

// handleListModels answers GET /v1/models with the catalogue, keyed by backend.
func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	harnesses, err := s.tasks.ListHarnesses(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	backends := map[string]uhp.ModelCatalogBackend{}
	for _, h := range harnesses {
		backends[h.Base] = uhp.ModelCatalogBackend{
			Default: h.DefaultModel,
			Models:  s.modelsFor(r, h),
		}
	}
	writeJSON(w, http.StatusOK, uhp.ModelCatalog{Backends: backends})
}

// handleHarnessModels answers GET /v1/harnesses/{id}/models.
func (s *Server) handleHarnessModels(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	h, ok, err := s.tasks.GetHarness(r.Context(), id)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if !ok {
		writeHarnessNotFound(w, id)
		return
	}
	writeJSON(w, http.StatusOK, uhp.HarnessModels{
		HarnessID: h.ID,
		Backend:   h.Base,
		Default:   h.DefaultModel,
		// This server does not substitute: an unavailable model is refused
		// with model_unavailable rather than quietly replaced, so the only
		// model it would ever fall back to is the default it already named.
		//
		// Deprecated since 2026-10-19 for exactly that reason — it only ever
		// repeats `default` — and still sent, because Harnesses §3 says
		// servers keep sending it until the version that removes it.
		Fallback: h.DefaultModel, //nolint:staticcheck // deliberate: see above
		Models:   s.modelsFor(r, h),
	})
}
