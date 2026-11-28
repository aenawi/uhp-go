package uhp

// BaseCatalog is what GET /v1/bases answers: the bases a harness can be built
// on, so that a client which creates harnesses can offer a base's models and
// tools before any harness on it exists (Harnesses §3.2).
//
// The route is optional — a server MAY list its bases — but a server that
// serves it answers with this shape. Like [Harness], it is camelCase, one of
// this version's known compromises; Capabilities is the exception, because it
// repeats names the discovery document already spells in snake_case.
type BaseCatalog struct {
	// Bases are the bases a harness can be built on. A base the server knows
	// but does not hold is listed too; see [Base].Status.
	Bases []Base `json:"bases"`
	// RuntimeDefaults are the limits a task gets when neither the request nor
	// the harness sets one.
	RuntimeDefaults *BaseCatalogRuntimeDefaults `json:"runtimeDefaults,omitempty"`
	// Capabilities is what every base on this server takes, as the same
	// booleans GET /v1/uhp reports under these names.
	Capabilities *BaseCatalogCapabilities `json:"capabilities,omitempty"`
}

// BaseCatalogRuntimeDefaults is the runtimeDefaults object of a [BaseCatalog]:
// the budgets a task runs under when neither the request nor its harness sets
// one.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type BaseCatalogRuntimeDefaults struct {
	// MaxStep is the step budget a task gets by default.
	MaxStep int `json:"maxStep,omitempty"`
	// TimeoutSeconds is the time budget a task gets by default, in seconds.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// BaseCatalogCapabilities is the capabilities object of a [BaseCatalog]: what
// every base on this server takes, as the same booleans GET /v1/uhp reports
// under these names.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type BaseCatalogCapabilities struct {
	// InputHistory is whether a request that starts a session may carry
	// earlier turns, given to the harness as the conversation so far (Tasks
	// §2.1).
	InputHistory bool `json:"input_history,omitempty"`
	// InputRequests is whether a harness can end its turn by asking the person
	// something (Tasks §3.2).
	InputRequests bool `json:"input_requests,omitempty"`
}

// Base is one runtime a harness can be built on, as a [BaseCatalog] lists it.
//
// A base the server knows but does not hold is listed anyway, with Status
// "not_installed" and a StatusReason in words, so that a client can show it
// without offering it.
type Base struct {
	// ID is the value a harness names in `base`. It is opaque to a client
	// (Harnesses §2), for the reason [Harness].Base is a plain string.
	ID string `json:"id"`
	// Object is always "harness.base".
	Object string `json:"object"`
	// Label is the base's display name.
	Label string `json:"label"`
	// Backend is the key this base's models are grouped under in GET
	// /v1/models.
	Backend string `json:"backend"`

	// Status is "ready" when this server can run a task on the base and
	// "not_installed" when it does not hold it. Those are the schema's
	// examples, not an enum: a client treats any other value as not ready.
	Status string `json:"status"`
	// StatusReason says, in words, why the base is not ready. Present only
	// when Status is not "ready".
	StatusReason string `json:"statusReason,omitempty"`

	// SystemPrompt is the base's own system prompt.
	SystemPrompt string `json:"systemPrompt,omitempty"`
	// DefaultModel is the model a harness on this base runs when it names
	// none; empty when the server has no default for it.
	DefaultModel string `json:"defaultModel,omitempty"`

	// Models is the same computed view GET /v1/models gives for Backend.
	Models []BaseModel `json:"models"`
	// Tools is the base's own tool catalogue, which is where the names
	// disabled_tools takes come from.
	Tools []BaseTool `json:"tools"`
	// BuiltinSkills are the skills the base brings of its own.
	BuiltinSkills []BaseSkill `json:"builtinSkills,omitempty"`
	// BuiltinSkillsEnumerable is false when the base also discovers skills of
	// its own at run time that cannot be listed from outside a task, so
	// BuiltinSkills is not everything the agent has.
	BuiltinSkillsEnumerable bool `json:"builtinSkillsEnumerable,omitempty"`

	// TakesSkills is whether a harness on this base takes `skills`.
	TakesSkills bool `json:"takesSkills,omitempty"`
	// TakesEnvironments is whether a harness on this base takes an
	// `environment`; a task that names one on a base that does not is
	// refused.
	TakesEnvironments bool `json:"takesEnvironments,omitempty"`
	// TakesInputRequests is whether a task on this base can end by asking the
	// person (Tasks §3.2).
	TakesInputRequests bool `json:"takesInputRequests,omitempty"`
}

// BaseModel is one model a [Base] can run.
type BaseModel struct {
	// ID is the model's id.
	ID string `json:"id"`
	// Available is computed, not asserted, exactly as on [Model]: true means
	// the server can serve this model right now.
	Available bool `json:"available"`
	// Default marks the model a harness on this base runs when it names none.
	Default bool `json:"default,omitempty"`
	// Reasoning lists the reasoning levels the model takes, lowest first;
	// empty when none is known.
	Reasoning []string `json:"reasoning,omitempty"`
}

// BaseTool is one tool in a base's own catalogue (Harnesses §4.3).
type BaseTool struct {
	// Name is the tool's own name: the value disabled_tools takes.
	Name string `json:"name"`
	// Label is the tool's display name.
	Label string `json:"label,omitempty"`

	// Enforcement is "hard" or "instruction", and says what disabling the tool
	// actually does: "hard" withholds it from the agent, "instruction" only
	// tells the agent not to use it — and the agent can. A client that needs a
	// guaranteed block reads this rather than assuming disabledTools is always
	// hard.
	Enforcement string `json:"enforcement"`
}

// BaseSkill is a skill a base brings of its own, before a harness adds any.
type BaseSkill struct {
	// Name is the skill's name.
	Name string `json:"name"`
	// Title is the skill's display title.
	Title string `json:"title,omitempty"`
	// Description says what the skill is for.
	Description string `json:"description,omitempty"`
	// DefaultEnabled is whether the skill is enabled by default. A harness can
	// still suppress it: `enabled: false` reaches a skill inherited from the
	// base (Harnesses §4.2).
	DefaultEnabled bool `json:"defaultEnabled,omitempty"`
	// Origin says where the skill comes from. The schema does not enumerate
	// it.
	Origin string `json:"origin,omitempty"`
}
