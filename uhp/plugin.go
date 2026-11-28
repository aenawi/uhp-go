package uhp

// Plugin is an Agent Plugins package installed into a harness: plugin.json at
// its root, MCP servers declared in mcp.json, skills under skills/ (Plugins
// §2). Plugins are part of the harness object, under `plugins`, and need the
// plugins capability.
//
// A client writes Files, or passes back Blob, and optionally Name and Enabled.
// Everything else is derived by the server from the package on every write
// and ignored on input. A client MAY send the derived fields back unchanged,
// which is what a PUT of what it read does, but editing them changes nothing:
// the package is the source, and mcp.json is where the servers are.
//
// A refused package leaves the harness unchanged. A plugin is installed whole
// or not at all.
type Plugin struct {
	// Name is the manifest's name, unique among the harness's plugins.
	//
	// The schema lists it as required and, in its own description, as optional
	// on write: if sent, it must equal the manifest's. It is omitted when
	// empty, for the second reason: an empty name is not the manifest's and
	// would be refused, and Plugins §3 installs by Files alone. A server
	// always returns it.
	Name string `json:"name,omitempty"`
	// Enabled defaults to true; false keeps the plugin installed and inert,
	// with nothing in it materialised, contacted or launched. A pointer for
	// the reason [McpServer].Enabled is one.
	Enabled *bool `json:"enabled,omitempty"`
	// Files is the package, as paths relative to the plugin root, and must
	// contain plugin.json at the root. The rules are a skill folder's
	// (Harnesses §4.2): nested directories are supported, a path that escapes
	// the root is refused, and content and content_b64 are preserved byte for
	// byte.
	Files []SkillFile `json:"files,omitempty"`
	// Blob is a server-assigned handle for a package stored out of line. A
	// client passes it back unchanged and reads the files from GET
	// /v1/harnesses/{harness_id}/plugins/{plugin_name}/files.
	Blob string `json:"blob,omitempty"`

	// Manifest is plugin.json, parsed. Derived.
	Manifest *PluginManifest `json:"manifest,omitempty"`
	// McpServers are the servers mcp.json declares. Derived: placeholders are
	// reported unexpanded, and each entry's enabled is always true, because
	// the plugin's own Enabled is what governs them.
	McpServers []PluginMcpServer `json:"mcpServers,omitempty"`
	// Skills are the skills under skills/, one per immediate child directory
	// that contains a SKILL.md. Derived.
	Skills []PluginSkill `json:"skills,omitempty"`

	// Skipped is what the server found in the package and could not load,
	// each with its reason. Derived.
	//
	// A server MUST return it on every plugin object, empty when nothing was
	// skipped, so that a client can tell "nothing skipped" from "this server
	// does not report skips". The schema still lists it as optional, so it
	// carries omitzero rather than omitempty: nil is omitted, as a client's
	// write may leave it, and a non-nil empty slice is sent as []. A server
	// sets the empty slice.
	Skipped []PluginSkipped `json:"skipped,omitzero"`
}

// PluginManifest is plugin.json, parsed: the Agent Plugins 1.0.0 manifest
// (https://agent-plugins.org/schemas/1.0.0/plugin.schema.json), field for
// field.
//
// The schema the manifest's own $schema names is authoritative, and a server
// validates against that one, not against this mirror. An unknown top-level
// field, or an `extensions` that is not an object, is not fatal: it is ignored
// and recorded in [Plugin].Skipped. Any other violation refuses the write with
// plugin_invalid.
type PluginManifest struct {
	// Schema is the manifest's $schema: the identifier of the Agent Plugins
	// manifest schema it was written against. A server refuses one it does
	// not support with unsupported_plugin_schema, and lists the ones it does
	// in the discovery document's plugin_schemas.
	Schema string `json:"$schema"`
	// Name is 1 to 64 lowercase letters, digits, dots and hyphens, beginning
	// and ending with a letter or digit, with no "--" or ".." anywhere.
	Name string `json:"name"`
	// Version is the package's version.
	Version string `json:"version,omitempty"`
	// Description says what the package is for.
	Description string `json:"description,omitempty"`
	// Author names who wrote the package.
	Author *PluginManifestAuthor `json:"author,omitempty"`
	// Homepage is the package's home page.
	Homepage string `json:"homepage,omitempty"`
	// Repository is where the package's source is kept.
	Repository string `json:"repository,omitempty"`
	// License is the package's licence.
	License string `json:"license,omitempty"`
	// Keywords describe the package.
	Keywords []string `json:"keywords,omitempty"`
	// Extensions is client-specific data keyed by reverse-domain namespace,
	// per Agent Plugins §8. Every value is an object.
	Extensions map[string]map[string]any `json:"extensions,omitempty"`
}

// PluginManifestAuthor is the author object of a [PluginManifest].
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type PluginManifestAuthor struct {
	// Name is the author's name.
	Name string `json:"name,omitempty"`
	// Email is the author's email address.
	Email string `json:"email,omitempty"`
	// URL is the author's web address.
	URL string `json:"url,omitempty"`
}

// PluginMcpServer is one MCP server a plugin's mcp.json declares, as the
// server derives it (Plugins §2.2).
//
// It is [McpServer] plus the stdio transport. URL and Headers belong to
// "http" and "sse"; Command, Args, Env and Cwd belong to "stdio". The schema
// requires URL for the first two and Command for the third. Stdio is declared
// only inside a plugin because a process needs a root to run from and a
// directory to keep state in, and a plugin is what provides both.
type PluginMcpServer struct {
	// Name identifies the server to the agent.
	Name string `json:"name"`
	// Transport is "http" (Streamable HTTP, streamable-http in mcp.json), "sse"
	// (the older HTTP+SSE transport) or "stdio" (a process the server
	// launches inside the agent's sandbox). "http" is the default.
	Transport string `json:"transport,omitempty"`

	// URL is the endpoint, for "http" and "sse". It is never subject to
	// placeholder expansion.
	URL string `json:"url,omitempty"`
	// Headers are fixed request headers, for "http" and "sse". They are never
	// subject to placeholder expansion.
	Headers map[string]string `json:"headers,omitempty"`

	// Command is one executable token, for "stdio": a bare name resolved on
	// the sandbox's search path, or a plugin-relative path beginning with
	// "./". Never a shell string, and never expanded.
	Command string `json:"command,omitempty"`
	// Args are the process's arguments, for "stdio". ${PLUGIN_ROOT} and
	// ${PLUGIN_DATA} expand at run time and are reported here as written.
	Args []string `json:"args,omitempty"`
	// Env overlays the process's environment, for "stdio". It must not name
	// PLUGIN_ROOT or PLUGIN_DATA, which the server sets; its values expand at
	// run time.
	Env map[string]string `json:"env,omitempty"`
	// Cwd is the working directory, for "stdio". It defaults to the plugin
	// root and must stay within the plugin root or PLUGIN_DATA.
	Cwd string `json:"cwd,omitempty"`

	// Enabled defaults to true, and is always true on a derived server: the
	// plugin's own Enabled is what turns its servers off, together.
	Enabled *bool `json:"enabled,omitempty"`
}

// PluginSkill is one skill found under a plugin's skills/: its SKILL.md
// frontmatter name and description.
type PluginSkill struct {
	// Name is the SKILL.md frontmatter name, which must equal the skill's
	// directory name. A skill whose two disagree is recorded in
	// [Plugin].Skipped rather than loaded.
	Name string `json:"name"`
	// Description is the SKILL.md frontmatter description.
	Description string `json:"description,omitempty"`
}

// PluginSkipped is one component of a plugin package that the server found
// and could not load.
//
// Recording it rather than refusing the package is deliberate. A failure
// isolated to one component must not stop the rest from loading, and ignoring
// is allowed where ignoring silently is not, so what did not load is written
// here, where the person configuring the harness can see it. The manifest is
// the exception: a fatal manifest error refuses the write.
type PluginSkipped struct {
	// Path locates the component in the package: "skills/broken",
	// "mcp.json#/mcpServers/redline", "plugin.json#/vendorField".
	Path string `json:"path"`
	// Reason is one sentence.
	Reason string `json:"reason"`
}
