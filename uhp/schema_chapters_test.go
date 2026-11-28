package uhp_test

import (
	"fmt"

	"github.com/aenawi/uhp-go/uhp"
)

// This file carries the schema test's data for the four chapters 2026-10-19
// added: Bases (Harnesses §3.2), Plugins, Environments and Memories. The
// machinery is schema_test.go's; populated() and inlineSchemaObjects take in
// what is here.

func init() {
	for name, obj := range inlineChapterObjects {
		if _, dup := inlineSchemaObjects[name]; dup {
			panic(fmt.Sprintf("inline object %s is listed in both inlineSchemaObjects and inlineChapterObjects", name))
		}
		inlineSchemaObjects[name] = obj
	}
}

// populatedChapters returns one fully-populated value per schema object of the
// four chapters, for the reason populated() gives.
//
// Every field is set, so some values combine in ways no single server would
// answer with — a stdio MCP server that also has a url, a failed build that
// still names its stage. The point is the tags, not the story.
func populatedChapters() map[string]any {
	enabled := true
	record := chapterRecord()
	neighbour := chapterNeighbour()
	version := uhp.EnvironmentVersion{
		Version: 2, Status: "failed",
		StartedAt: ptr(int64(1790570000)), FinishedAt: ptr(int64(1790570094)),
		Error: "setup.sh exited with status 1",
		Files: 16, Bytes: 48213, Packages: 10,
	}
	base := uhp.Base{
		ID: "claude-code", Object: "harness.base", Label: "Claude Code", Backend: "claude",
		Status:       "not_installed",
		StatusReason: "The claude CLI is not installed on this server.",
		SystemPrompt: "You are a coding agent.", DefaultModel: "claude-sonnet-4.6",
		Models: []uhp.BaseModel{{
			ID: "claude-sonnet-4.6", Available: true, Default: true,
			Reasoning: []string{"low", "medium", "high"},
		}},
		Tools: []uhp.BaseTool{{Name: "Bash", Label: "Bash", Enforcement: "hard"}},
		BuiltinSkills: []uhp.BaseSkill{{
			Name: "pdf", Title: "PDF", Description: "Read and fill PDF forms.",
			DefaultEnabled: true, Origin: "builtin",
		}},
		BuiltinSkillsEnumerable: true,
		TakesSkills:             true, TakesEnvironments: true, TakesInputRequests: true,
	}
	manifest := uhp.PluginManifest{
		Schema:      "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json",
		Name:        "contract-review",
		Version:     "1.2.0",
		Description: "Clause extraction and a risk checklist for commercial agreements.",
		Author: &uhp.PluginManifestAuthor{
			Name: "Example Legal Tools", Email: "tools@example.com", URL: "https://example.com",
		},
		Homepage:   "https://example.com/contract-review",
		Repository: "https://github.com/example/contract-review",
		License:    "MIT",
		Keywords:   []string{"legal", "contracts"},
		Extensions: map[string]map[string]any{"com.example.client": {"icon": "scale"}},
	}
	mcpServer := uhp.PluginMcpServer{
		Name: "redline", Transport: "stdio",
		URL:     "https://mcp.example.com/redline",
		Headers: map[string]string{"X-Tenant": "acme"},
		Command: "./bin/redline", Args: []string{"--data", "${PLUGIN_DATA}"},
		Env: map[string]string{"REDLINE_MODE": "strict"}, Cwd: "${PLUGIN_DATA}",
		Enabled: &enabled,
	}
	environment := uhp.Environment{
		ID: "henv_2f1c9d4e8a7b4c3d9e6f5a4b3c2d1e0f", Object: "environment",
		Name: "Content Studio", Slug: "content-studio",
		Description: "The teaser pipeline: episodes in, teasers and thumbnails out.",
		Entry:       "python3 run.py --episode <id>",
		Status:      "ready", Mount: "/env/content-studio",
		Version: ptr(3), LatestVersion: ptr(3),
		Files:    &uhp.EnvironmentFiles{Count: 16, Bytes: 48213},
		Packages: []uhp.EnvironmentPackage{{Manager: "pip", Name: "moviepy", Version: "2.1.1"}},
		Declared: &uhp.EnvironmentDeclared{
			Pip: []uhp.DeclaredPackage{{Spec: "moviepy==2.1.1", Name: "moviepy", Version: "2.1.1"}},
			Npm: []uhp.DeclaredPackage{{Spec: "sharp@0.33.5", Name: "sharp", Version: "0.33.5"}},
			Apt: []uhp.DeclaredPackage{{Spec: "ffmpeg", Name: "ffmpeg"}},
		},
		Runtime:   &uhp.EnvironmentRuntime{Python: "3.12"},
		Versions:  []uhp.EnvironmentVersion{version},
		Build:     &version,
		CreatedAt: 1790560000000, UpdatedAt: 1790570094000,
	}
	memory := uhp.Memory{
		ID: "hmem_7c1e4b9a2d3f4e5a8b6c7d8e9f0a1b2c", Object: "memory", Name: "Sales",
		Description: "What the sales team knows: accounts and pricing decisions.",
		ParentID:    ptr("hmem_0a1b2c3d4e5f60718293a4b5c6d7e8f9"),
		Ancestors:   []string{"hmem_0a1b2c3d4e5f60718293a4b5c6d7e8f9"},
		Restricted:  true, Provider: "example",
		// All four constants, so a misspelling in any of them fails the
		// MemoryPrivilege enum this array refers to.
		Privileges: []uhp.MemoryPrivilege{
			uhp.PrivilegeRead, uhp.PrivilegeWrite, uhp.PrivilegeCreate, uhp.PrivilegeDelete,
		},
		Records:   &uhp.MemoryRecords{Count: ptr(412)},
		Children:  &uhp.MemoryChildren{Count: 3},
		CreatedAt: 1790560000000, UpdatedAt: 1790570094000,
	}
	grant := uhp.MemoryGrant{
		ID: "hgrt_1", Object: "memory.grant", MemoryID: "hmem_7c1e",
		// An x.-prefixed kind, the branch of the principal pattern a server's
		// own kinds take.
		Principal:  "x.team:sales",
		Privileges: []uhp.MemoryPrivilege{uhp.PrivilegeRead, uhp.PrivilegeWrite},
		Inherited:  true,
	}
	provider := uhp.MemoryProvider{
		ID: "example", Isolation: "enforced_filter", Derivation: "background",
		Prime: true, Holds: true,
		Observe: map[string]any{"keeps_episodes": true, "answers": "records"},
		Recall:  map[string]any{"signals": []string{"query", "text", "filters"}, "abstain": true},
		History: map[string]any{"content": "versions", "structure": "versions"},
		Erase:   map[string]any{"unreachable": "reported"},
		Queries: map[string]any{
			"named": true,
			"free":  map[string]any{"languages": []string{"cypher"}, "write": false},
		},
		Graph: &uhp.MemoryProviderGraph{Entities: "derived"},
		Content: &uhp.MemoryProviderContent{
			Media: []string{"text/*", "image/*"}, Bytes: "referenced", Describes: []string{"image/*"},
		},
	}

	return map[string]any{
		// Bases (Harnesses §3.2).
		"BaseCatalog": uhp.BaseCatalog{
			Bases:           []uhp.Base{base},
			RuntimeDefaults: &uhp.BaseCatalogRuntimeDefaults{MaxStep: 400, TimeoutSeconds: 7200},
			Capabilities:    &uhp.BaseCatalogCapabilities{InputHistory: true, InputRequests: true},
		},
		"Base": base,
		"BaseModel": uhp.BaseModel{
			ID: "claude-opus-5", Available: true, Default: true,
			Reasoning: []string{"low", "medium", "high", "max"},
		},
		"BaseTool": uhp.BaseTool{Name: "WebSearch", Label: "Web search", Enforcement: "instruction"},
		"BaseSkill": uhp.BaseSkill{
			Name: "xlsx", Title: "Spreadsheets", Description: "Read and write spreadsheets.",
			DefaultEnabled: true, Origin: "builtin",
		},

		// Plugins.
		"Plugin": uhp.Plugin{
			Name: "contract-review", Enabled: &enabled,
			Files: []uhp.SkillFile{{
				Path:    "plugin.json",
				Content: `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"contract-review"}`,
			}},
			Blob:       "plg_9f2c",
			Manifest:   &manifest,
			McpServers: []uhp.PluginMcpServer{mcpServer},
			Skills: []uhp.PluginSkill{{
				Name: "risk-checklist", Description: "Turn an agreement into a JSON risk checklist.",
			}},
			Skipped: []uhp.PluginSkipped{{
				Path: "plugin.json#/vendorField", Reason: "Agent Plugins defines no such top-level field.",
			}},
		},
		"PluginManifest":  manifest,
		"PluginMcpServer": mcpServer,
		"PluginSkill": uhp.PluginSkill{
			Name: "clause-extractor", Description: "Pull the clauses out of an agreement.",
		},
		"PluginSkipped": uhp.PluginSkipped{
			Path:   "mcp.json#/mcpServers/redline",
			Reason: "mcp.json names a different Agent Plugins version than plugin.json.",
		},

		// Environments.
		"Environment": environment,
		"EnvironmentList": uhp.EnvironmentList{
			Environments: []uhp.Environment{environment},
		},
		"EnvironmentCreate": uhp.EnvironmentCreate{
			Name: "Content Studio", Description: "The teaser pipeline.",
			Entry: "python3 run.py --episode <id>",
			Packages: &uhp.EnvironmentCreatePackages{
				Pip: []string{"moviepy==2.1.1"}, Npm: []string{"sharp@0.33.5"}, Apt: []string{"ffmpeg"},
			},
			Runtime: &uhp.EnvironmentCreateRuntime{Python: "3.12"},
		},
		"DeclaredPackage": uhp.DeclaredPackage{Spec: "sharp@0.33.5", Name: "sharp", Version: "0.33.5"},
		"EnvironmentPackage": uhp.EnvironmentPackage{
			Manager: "npm", Name: "sharp", Version: "0.33.5",
		},
		"EnvironmentFileEntry": uhp.EnvironmentFileEntry{
			Path: "assets/brand", Dir: true, Bytes: 4096, Mtime: 1790569000,
		},
		"EnvironmentFileList": uhp.EnvironmentFileList{
			Entries: []uhp.EnvironmentFileEntry{
				{Path: "run.py", Dir: false, Bytes: 2048, Mtime: 1790569000},
				{Path: "assets", Dir: true},
			},
			Count: 16, Bytes: 48213,
		},
		"EnvironmentImport": uhp.EnvironmentImport{
			Git: &uhp.EnvironmentImportGit{
				URL: "https://github.com/example/content-studio", Ref: "main",
			},
			Replace: true,
		},
		"EnvironmentImportResult": uhp.EnvironmentImportResult{
			Written: 16, Skipped: 2, Count: 16, Bytes: 48213,
		},
		"EnvironmentBuild": uhp.EnvironmentBuild{
			ID: "hbld_3", Object: "environment.build", Version: 3, Status: "failed",
			StartedAt: ptr(int64(1790570000)), FinishedAt: ptr(int64(1790570094)),
			Error:    "pip could not find moviepy==9.9.9",
			Stage:    "python packages",
			Log:      "Collecting moviepy==9.9.9\nERROR: No matching distribution found",
			Packages: []uhp.EnvironmentPackage{{Manager: "npm", Name: "sharp", Version: "0.33.5"}},
			Files:    16, Bytes: 48213,
		},
		"EnvironmentVersion": version,
		"EnvironmentPackageCheck": uhp.EnvironmentPackageCheck{
			Object: "environment.package", Manager: "pip", Name: "moviepy",
			Spec: "moviepy==2.1.1", Exists: ptr(true), Latest: "2.1.2", Version: "2.1.1",
			Error: "the registry answered slowly and was asked once",
		},
		"EnvironmentRuntimes": uhp.EnvironmentRuntimes{
			Python: []string{"3.12", "3.13"}, Node: []string{"22"},
			OS:  &uhp.EnvironmentRuntimesOS{Name: "debian", Version: "12"},
			Apt: true,
		},

		// Memories: the tree and its access.
		"Memory":     memory,
		"MemoryList": uhp.MemoryList{Object: "list", Data: []uhp.Memory{memory}},
		"MemoryCreate": uhp.MemoryCreate{
			Name: "Acme", Description: "What is known about Acme.",
			ParentID: ptr("hmem_7c1e"), Restricted: true, Provider: "example",
		},
		"MemoryUpdate": uhp.MemoryUpdate{
			Name: "Sales EMEA", Description: "What the EMEA sales team knows.",
			// False on purpose: lifting a cutoff is the update the pointer
			// exists for.
			Restricted: ptr(false),
			ParentID:   ptr("hmem_0a1b"),
		},
		"MemoryDeleted": uhp.MemoryDeleted{
			ID: "hmem_7c1e", Deleted: true, Memories: []string{"hmem_7c1e", "hmem_55d1"},
		},
		"MemoryNeighbour":   neighbour,
		"MemoryPrivilege":   uhp.PrivilegeDelete,
		"MemoryGrant":       grant,
		"MemoryGrantCreate": uhp.MemoryGrantCreate{Principal: "group:sales", Privileges: []uhp.MemoryPrivilege{uhp.PrivilegeRead}},
		"MemoryGrantList":   uhp.MemoryGrantList{Data: []uhp.MemoryGrant{grant}},
		"HarnessMemories": uhp.HarnessMemories{
			Object: "harness.memories", Principal: "member:chrn_41c0",
			DefaultMemoryID: ptr("hmem_7c1e"), Observe: &enabled,
			Data: []uhp.HarnessMemoriesData{chapterHarnessMemory()},
		},
		"HarnessMemorySettings": uhp.HarnessMemorySettings{
			DefaultMemoryID: ptr("hmem_7c1e"),
			// False on purpose: observe is on by default, so off is the value
			// the pointer exists to carry.
			Observe: ptr(false),
		},

		// Memories: records.
		"MemoryRecord":      record,
		"MemoryContentPart": chapterFilePart(),
		"MemoryReference": uhp.MemoryReference{
			Rel: "contradicts", MemoryID: "hmem_55d1", RecordID: "hrec_other_city",
			// False on purpose: it is the value the pointer exists to carry.
			Available: ptr(false),
		},
		"MemoryRecordRef": uhp.MemoryRecordRef{MemoryID: "hmem_55d1", RecordID: "hrec_dana"},
		"MemoryWriter": uhp.MemoryWriter{
			Kind: "provider", ID: "native", Type: "agent",
			OnBehalfOf: "member:chrn_41c0", ConsolidationID: "hcon_5d2e",
		},
		// Create carries the string shorthand and Revise the list, so both
		// halves of content's oneOf are exercised.
		"MemoryRecordCreate": uhp.MemoryRecordCreate{
			Type:       "fact",
			Content:    "Acme renews in March and wants its discount kept.",
			Attributes: map[string]any{"account": "acme", "standing": true},
			References: []uhp.MemoryReference{{Rel: "about", MemoryID: "hmem_55d1", RecordID: "hrec_acme"}},
			Time:       map[string]any{"valid_from": "2026-09-30T00:00:00Z"},
		},
		"MemoryRecordRevise": uhp.MemoryRecordRevise{
			Content:    []uhp.MemoryContentPart{{Type: "text", Text: "Acme renews in April."}},
			Attributes: map[string]any{"account": "acme"},
			References: []uhp.MemoryReference{{Rel: "derived_from", RecordID: "hrec_episode_2"}},
			Time:       map[string]any{"valid_to": "2027-04-30T00:00:00Z"},
		},
		"MemoryRecordList": uhp.MemoryRecordList{
			Data: []uhp.MemoryRecord{record}, Next: ptr("hrec_3b9f"),
			Job:    &uhp.MemoryJob{ID: "hjob_41c0", Status: "queued"},
			Parent: &neighbour, Children: []uhp.MemoryNeighbour{neighbour},
		},

		// Memories: operations.
		"MemoryObserve": uhp.MemoryObserve{
			Episodes: []uhp.MemoryObserveEpisode{chapterEpisode(), {Content: "What's its name?"}},
		},
		"MemoryJob": uhp.MemoryJob{
			Object: "memory.job", ID: "hjob_41c0", MemoryID: "hmem_7c1e",
			Status: "pending", Error: "the provider did not answer in time",
			Data:   []uhp.MemoryRecord{record},
			Closed: []string{"hrec_old_city"}, Conflicts: []string{"hrec_other_city"},
			Usage:     map[string]any{"input_tokens": 6200, "output_tokens": 900},
			CreatedAt: 1790570000,
			StartedAt: ptr(int64(1790570002)), FinishedAt: ptr(int64(1790570031)),
		},
		"MemoryPrime": uhp.MemoryPrime{
			Records: []uhp.MemoryRecord{record}, Tokens: 412, Truncated: true,
		},
		"MemoryErase": uhp.MemoryErase{RecordIDs: []string{"hrec_3b9f"}},
		"MemoryErasure": uhp.MemoryErasure{
			Erased: []string{"hrec_3b9f"}, Unreachable: []string{"hrec_derived_copy"},
		},
		"MemorySnapshot": uhp.MemorySnapshot{
			ID: "hsnp_1", Object: "memory.snapshot", MemoryID: "hmem_7c1e",
			Name: "before-q4", Message: "State before the Q4 pricing review.",
			At: "2026-10-01T00:00:00Z",
		},
		"MemorySnapshotCreate": uhp.MemorySnapshotCreate{
			Name: "before-q4", Message: "State before the Q4 pricing review.",
		},
		"MemorySnapshotList": uhp.MemorySnapshotList{
			Data: []uhp.MemorySnapshot{{ID: "hsnp_1", Name: "before-q4", At: "2026-10-01T00:00:00Z"}},
		},

		// Memories: recall, queries and the graph.
		"MemoryRecallRequest": uhp.MemoryRecallRequest{
			Query: "what did Acme say about renewal?", Text: "renewal",
			Filters: uhp.MemoryFilter{"field": "attributes.account", "op": "eq", "value": "acme"},
			Types:   []string{"fact", "note"},
			AsOf:    ptr("2026-10-01T00:00:00Z"), Include: "all",
			// Zero on purpose: this memory alone, which is not what leaving
			// depth out means.
			Depth: ptr(0),
			Limit: 8,
		},
		"MemoryFilter": uhp.MemoryFilter{"and": []any{
			map[string]any{"field": "attributes.account", "op": "eq", "value": "acme"},
			map[string]any{"field": "type", "op": "in", "value": []string{"fact", "note"}},
		}},
		"MemoryRecall": uhp.MemoryRecall{
			Results:  []uhp.MemoryRecallResult{chapterRecallResult()},
			Parent:   &neighbour,
			Children: []uhp.MemoryNeighbour{neighbour},
			Degraded: []string{"text:not_supported"},
			Abstain:  true,
		},
		"MemoryQuery": uhp.MemoryQuery{
			Name: "open_deals_for", Description: "Deals not yet closed for one account.",
			Params: map[string]any{
				"type":       "object",
				"required":   []string{"account"},
				"properties": map[string]any{"account": map[string]any{"type": "string"}},
			},
			Requires: "read", Language: "cypher",
			Body: "MATCH (d:Deal {account: $account}) WHERE d.closed = false RETURN d",
		},
		"MemoryQueryList": uhp.MemoryQueryList{
			Data: []uhp.MemoryQuery{{Name: "open_deals_for", Body: "MATCH (d:Deal) RETURN d"}},
		},
		"MemoryQueryRun": uhp.MemoryQueryRun{Params: map[string]any{"account": "acme"}},
		"MemoryFreeQuery": uhp.MemoryFreeQuery{
			Language: "cypher", Statement: "MATCH (r:Record) RETURN r LIMIT $n",
			Params: map[string]any{"n": 10}, Write: true,
		},
		"MemoryGraphRequest": uhp.MemoryGraphRequest{
			Around: "hrec_dana",
			// Zero on purpose: the start alone, where leaving hops out means 1.
			Hops:  ptr(0),
			Types: []string{"entity", "fact"}, Limit: 200,
		},
		"MemoryGraph": uhp.MemoryGraph{
			Object:    "memory.graph",
			Nodes:     []uhp.MemoryGraphNode{{Record: record, Memory: uhp.MemoryGraphNodeMemory{ID: "hmem_55d1", Name: "Acme"}}},
			Edges:     []uhp.MemoryGraphEdge{chapterEdge()},
			Truncated: true,
			Degraded:  []string{"graph:capped_at_200_nodes"},
		},

		// Memories: types and their operations.
		"MemoryType": uhp.MemoryType{
			Type: "x.calendar.event", Core: true,
			Description: "A meeting or a block of time.",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"starts_at": map[string]any{"type": "string"}},
			},
			Text:       "title, attendees and time as one line, for recall",
			Operations: []uhp.MemoryTypeOperation{chapterOperation()},
		},
		"MemoryTypeList": uhp.MemoryTypeList{Data: []uhp.MemoryType{{Type: "fact", Core: true}}},
		"MemoryOperationResult": uhp.MemoryOperationResult{
			Name: "free_slots", Result: map[string]any{"slots": []string{"2026-10-20T09:00:00Z"}},
		},

		// Memories: consolidation runs and providers.
		"MemoryConsolidation": uhp.MemoryConsolidation{
			ID: "hcon_5d2e", Object: "memory.consolidation", MemoryID: "hmem_7c1e",
			Status: "stopped", Trigger: "schedule",
			StartedAt: ptr(int64(1790570000)), FinishedAt: ptr(int64(1790570094)),
			Read:      map[string]any{"episodes": 240, "through": "2026-10-03T08:00:00Z"},
			Changes:   map[string]any{"created": 31, "superseded": 6, "forgotten": 2},
			Usage:     map[string]any{"input_tokens": 182000, "output_tokens": 9100},
			Budget:    map[string]any{"limit": 250000, "unit": "tokens", "exhausted": true},
			WrittenBy: &uhp.MemoryWriter{Kind: "provider", ID: "native"},
			Error:     "the budget ran out before the run finished",
		},
		"MemoryConsolidationList": uhp.MemoryConsolidationList{
			Data: []uhp.MemoryConsolidation{{ID: "hcon_5d2e", Status: "completed"}},
		},
		"MemoryConsolidationStart": uhp.MemoryConsolidationStart{
			Budget: map[string]any{"limit": 250000, "unit": "tokens"},
		},
		"MemoryProvider":     provider,
		"MemoryProviderList": uhp.MemoryProviderList{Data: []uhp.MemoryProvider{provider}},
	}
}

// The fixtures below are shared by populatedChapters and inlineChapterObjects,
// and are functions rather than variables so that no two tests share a map.

func chapterRecord() uhp.MemoryRecord {
	return uhp.MemoryRecord{
		ID: "hrec_3b9f2a71c4d84e0f9a6b5c4d3e2f1a0b", Object: "memory.record",
		MemoryID: "hmem_7c1e4b9a2d3f4e5a8b6c7d8e9f0a1b2c", Type: "fact",
		Title:      "Acme renews in March and wants its discount kept",
		Content:    []uhp.MemoryContentPart{{Type: "text", Text: "Acme renews in March and wants its discount kept."}},
		Attributes: map[string]any{"account": "acme", "predicate": "renewal_month", "holds": "one"},
		Version:    2, Status: "active", Supersedes: ptr(1),
		Time: &uhp.MemoryRecordTime{
			ValidFrom: ptr("2026-09-30T00:00:00Z"), ValidTo: ptr("2027-03-31T00:00:00Z"),
			WrittenAt: ptr("2026-10-01T17:02:11Z"), InvalidatedAt: ptr("2026-10-02T09:00:00Z"),
		},
		WrittenBy: &uhp.MemoryWriter{Kind: "member", ID: "chrn_41c0", Type: "agent"},
		References: []uhp.MemoryReference{{
			Rel: "derived_from", MemoryID: "hmem_7c1e", RecordID: "hrec_episode_1", Available: ptr(true),
		}},
		Follows:   &uhp.MemoryRecordFollows{Kind: "document", ID: "doc_41c0", Name: "Engineering guide"},
		Trust:     "untrusted",
		Closed:    []string{"hrec_old_month"},
		Conflicts: []string{"hrec_other_month"},
	}
}

func chapterNeighbour() uhp.MemoryNeighbour {
	return uhp.MemoryNeighbour{
		ID: "hmem_0a1b", Name: "Company", Description: "What the whole company knows.",
		Records:    map[string]any{"count": 97},
		Children:   map[string]any{"count": 4},
		Privileges: []uhp.MemoryPrivilege{uhp.PrivilegeRead},
	}
}

func chapterFilePart() uhp.MemoryContentPart {
	return uhp.MemoryContentPart{
		Type: "file", Text: "A blue circle with a white letter A.", TextSource: "stated",
		Role: "user", Name: "Caroline",
		File: &uhp.MemoryContentPartFile{
			ID: "file_9a2c", Name: "logo.png", MediaType: "image/png", Bytes: 48213, Version: "2",
		},
	}
}

func chapterHarnessMemory() uhp.HarnessMemoriesData {
	return uhp.HarnessMemoriesData{
		ID: "hmem_7c1e", Name: "Agent notes",
		Privileges: []uhp.MemoryPrivilege{uhp.PrivilegeRead, uhp.PrivilegeWrite},
		Default:    true,
	}
}

func chapterEpisode() uhp.MemoryObserveEpisode {
	return uhp.MemoryObserveEpisode{
		Content: []uhp.MemoryContentPart{{
			Type: "text", Role: "user", Name: "Caroline", Text: "I adopted a dog last week.",
		}},
		Time:       &uhp.MemoryObserveEpisodeTime{ValidFrom: ptr("2023-05-08T13:56:00Z")},
		Attributes: map[string]any{"session": "s2"},
	}
}

func chapterRecallResult() uhp.MemoryRecallResult {
	return uhp.MemoryRecallResult{
		Record: chapterRecord(),
		Memory: uhp.MemoryRecallResultMemory{ID: "hmem_55d1", Name: "Acme"},
		Score:  ptr(0.91),
		Why:    []string{"query", "filters"},
	}
}

func chapterEdge() uhp.MemoryGraphEdge {
	return uhp.MemoryGraphEdge{
		From:      uhp.MemoryRecordRef{MemoryID: "hmem_55d1", RecordID: "hrec_job"},
		To:        uhp.MemoryRecordRef{MemoryID: "hmem_55d1", RecordID: "hrec_dana"},
		Rel:       "subject",
		Available: true,
	}
}

func chapterOperation() uhp.MemoryTypeOperation {
	return uhp.MemoryTypeOperation{
		Name: "reschedule", Description: "Move to a new time.",
		Input:    map[string]any{"type": "object"},
		Requires: uhp.PrivilegeWrite,
	}
}

// inlineChapterObjects are the shapes these chapters describe inline, for the
// reason inlineSchemaObjects gives. init above merges them into it.
//
// Each invalid document breaks something the subschema itself states — a
// type, a required field, an enum, a minimum — so a ref that stops pointing at
// the shape stops rejecting it.
var inlineChapterObjects = map[string]inlineObject{
	// Bases (Harnesses §3.2).
	"BaseCatalogRuntimeDefaults": {
		ref:     "#/$defs/BaseCatalog/properties/runtimeDefaults",
		value:   uhp.BaseCatalogRuntimeDefaults{MaxStep: 400, TimeoutSeconds: 7200},
		invalid: `{"maxStep": "400"}`,
	},
	"BaseCatalogCapabilities": {
		ref:     "#/$defs/BaseCatalog/properties/capabilities",
		value:   uhp.BaseCatalogCapabilities{InputHistory: true, InputRequests: true},
		invalid: `{"input_requests": "yes"}`,
	},

	// Plugins.
	"PluginManifestAuthor": {
		ref: "#/$defs/PluginManifest/properties/author",
		value: uhp.PluginManifestAuthor{
			Name: "Example Legal Tools", Email: "tools@example.com", URL: "https://example.com",
		},
		invalid: `{"name": 1}`,
	},

	// Environments.
	"EnvironmentFiles": {
		ref:     "#/$defs/Environment/properties/files",
		value:   uhp.EnvironmentFiles{Count: 16, Bytes: 48213},
		invalid: `{"count": -1}`,
	},
	"EnvironmentDeclared": {
		ref: "#/$defs/Environment/properties/declared",
		value: uhp.EnvironmentDeclared{
			Pip: []uhp.DeclaredPackage{{Spec: "moviepy==2.1.1", Name: "moviepy", Version: "2.1.1"}},
			Npm: []uhp.DeclaredPackage{{Spec: "sharp@0.33.5", Name: "sharp", Version: "0.33.5"}},
			Apt: []uhp.DeclaredPackage{{Spec: "ffmpeg", Name: "ffmpeg"}},
		},
		// The written form, bare spec strings, where the read form carries
		// DeclaredPackage objects.
		invalid: `{"pip": ["moviepy==2.1.1"]}`,
	},
	"EnvironmentRuntime": {
		ref:     "#/$defs/Environment/properties/runtime",
		value:   uhp.EnvironmentRuntime{Python: "3.12"},
		invalid: `{"python": 3.12}`,
	},
	"EnvironmentCreatePackages": {
		ref: "#/$defs/EnvironmentCreate/properties/packages",
		value: uhp.EnvironmentCreatePackages{
			Pip: []string{"moviepy==2.1.1"}, Npm: []string{"sharp@0.33.5"}, Apt: []string{"ffmpeg"},
		},
		invalid: `{"apt": "ffmpeg"}`,
	},
	"EnvironmentCreateRuntime": {
		ref:     "#/$defs/EnvironmentCreate/properties/runtime",
		value:   uhp.EnvironmentCreateRuntime{Python: "3.13"},
		invalid: `{"python": 3.13}`,
	},
	"EnvironmentImportGit": {
		ref: "#/$defs/EnvironmentImport/properties/git",
		value: uhp.EnvironmentImportGit{
			URL: "https://github.com/example/content-studio", Ref: "main",
		},
		invalid: `{"ref": "main"}`,
	},
	"EnvironmentRuntimesOS": {
		ref:     "#/$defs/EnvironmentRuntimes/properties/os",
		value:   uhp.EnvironmentRuntimesOS{Name: "debian", Version: "12"},
		invalid: `{"version": 12}`,
	},

	// Memories.
	"HarnessMemoriesData": {
		ref:     "#/$defs/HarnessMemories/properties/data/items",
		value:   chapterHarnessMemory(),
		invalid: `{"id": "hmem_7c1e", "privileges": ["admin"]}`,
	},
	"MemoryRecords": {
		ref:     "#/$defs/Memory/properties/records",
		value:   uhp.MemoryRecords{Count: ptr(412)},
		invalid: `{"count": "412"}`,
	},
	"MemoryChildren": {
		ref:   "#/$defs/Memory/properties/children",
		value: uhp.MemoryChildren{Count: 3},
		// Null, which records.count allows and this count does not.
		invalid: `{"count": null}`,
	},
	"MemoryRecordTime": {
		ref: "#/$defs/MemoryRecord/properties/time",
		value: uhp.MemoryRecordTime{
			ValidFrom: ptr("2026-09-30T00:00:00Z"), ValidTo: ptr("2027-03-31T00:00:00Z"),
			WrittenAt: ptr("2026-10-01T17:02:11Z"), InvalidatedAt: ptr("2026-10-02T09:00:00Z"),
		},
		invalid: `{"valid_to": 20270331}`,
	},
	"MemoryRecordFollows": {
		ref:     "#/$defs/MemoryRecord/properties/follows",
		value:   uhp.MemoryRecordFollows{Kind: "document", ID: "doc_41c0", Name: "Engineering guide"},
		invalid: `{"kind": 7}`,
	},
	"MemoryContentPartFile": {
		ref: "#/$defs/MemoryContentPart/properties/file",
		value: uhp.MemoryContentPartFile{
			ID: "file_9a2c", Name: "logo.png", MediaType: "image/png", Bytes: 48213, Version: "2",
		},
		invalid: `{"name": "logo.png"}`,
	},
	"MemoryObserveEpisode": {
		ref:   "#/$defs/MemoryObserve/properties/episodes/items",
		value: chapterEpisode(),
		// Content is a string or a list of parts, and a number is neither.
		invalid: `{"content": 42}`,
	},
	"MemoryObserveEpisodeTime": {
		ref:     "#/$defs/MemoryObserve/properties/episodes/items/properties/time",
		value:   uhp.MemoryObserveEpisodeTime{ValidFrom: ptr("2023-05-08T13:56:00Z")},
		invalid: `{"valid_from": 1683554160}`,
	},
	"MemoryRecallResult": {
		ref:     "#/$defs/MemoryRecall/properties/results/items",
		value:   chapterRecallResult(),
		invalid: `{"memory": {"id": "hmem_55d1"}, "score": 0.5}`,
	},
	"MemoryRecallResultMemory": {
		ref:     "#/$defs/MemoryRecall/properties/results/items/properties/memory",
		value:   uhp.MemoryRecallResultMemory{ID: "hmem_55d1", Name: "Acme"},
		invalid: `{"name": "Acme"}`,
	},
	"MemoryGraphNode": {
		ref: "#/$defs/MemoryGraph/properties/nodes/items",
		value: uhp.MemoryGraphNode{
			Record: chapterRecord(),
			Memory: uhp.MemoryGraphNodeMemory{ID: "hmem_55d1", Name: "Acme"},
		},
		invalid: `{"memory": {"id": "hmem_55d1"}}`,
	},
	"MemoryGraphNodeMemory": {
		ref:     "#/$defs/MemoryGraph/properties/nodes/items/properties/memory",
		value:   uhp.MemoryGraphNodeMemory{ID: "hmem_55d1", Name: "Acme"},
		invalid: `{"name": "Acme"}`,
	},
	"MemoryGraphEdge": {
		ref:     "#/$defs/MemoryGraph/properties/edges/items",
		value:   chapterEdge(),
		invalid: `{"from": {"record_id": "hrec_job"}, "to": {"record_id": "hrec_dana"}}`,
	},
	"MemoryTypeOperation": {
		ref:     "#/$defs/MemoryType/properties/operations/items",
		value:   chapterOperation(),
		invalid: `{"name": "reschedule", "requires": "admin"}`,
	},
	"MemoryProviderGraph": {
		ref:     "#/$defs/MemoryProvider/properties/graph",
		value:   uhp.MemoryProviderGraph{Entities: "stated"},
		invalid: `{"entities": "inferred"}`,
	},
	"MemoryProviderContent": {
		ref: "#/$defs/MemoryProvider/properties/content",
		value: uhp.MemoryProviderContent{
			Media: []string{"text/*"}, Bytes: "kept", Describes: []string{"image/*"},
		},
		invalid: `{"bytes": "copied"}`,
	},
}
