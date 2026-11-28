package uhp

// Memory is a node in the tree of memories: a named container of records,
// which may hold child memories (Memories §2).
//
// Access is granted per memory and inherited by its descendants, unless a
// restricted memory cuts it off. A server never returns a memory on which the
// caller has no effective privilege, and never reveals that one exists.
type Memory struct {
	// ID is opaque. A server that mints its own uses the "hmem_" prefix; one
	// whose memories are a tree it already has keeps that tree's ids.
	ID string `json:"id"`
	// Object is always "memory", and is omitted when unset for the reason
	// [Session].Object is.
	Object string `json:"object,omitempty"`
	// Name is human-readable.
	Name string `json:"name"`
	// Description says what this memory holds. An agent reads it to decide
	// whether to look inside, so it is content, not decoration.
	Description string `json:"description,omitempty"`
	// ParentID is the containing memory. The schema makes it null on a root.
	ParentID *string `json:"parent_id,omitempty"`
	// Ancestors are the ids from the root down to the parent, as far up as the
	// caller may see. Placement only: reading a memory never reads an
	// ancestor's records.
	Ancestors []string `json:"ancestors,omitempty"`
	// Restricted, when true, stops inheritance: grants on ancestors reach
	// neither this memory nor its descendants, while its own grants flow down
	// as usual (Memories §3.2).
	Restricted bool `json:"restricted,omitempty"`
	// Provider is which provider keeps this memory's records. It is set at
	// creation and inherited from the parent when omitted; a server may refuse
	// to change it.
	Provider string `json:"provider,omitempty"`
	// Privileges are the caller's effective privileges on this memory.
	Privileges []MemoryPrivilege `json:"privileges"`
	// Records counts the memory's records, for a caller deciding where to
	// look.
	Records *MemoryRecords `json:"records,omitempty"`
	// Children counts the memory's child memories, for the same caller.
	Children *MemoryChildren `json:"children,omitempty"`
	// CreatedAt is a timestamp the schema gives no unit; the chapter's example
	// is Unix milliseconds.
	CreatedAt int64 `json:"createdAt,omitempty"`
	// UpdatedAt is in CreatedAt's unit.
	UpdatedAt int64 `json:"updatedAt,omitempty"`
}

// MemoryRecords is the records object of a [Memory]: how many records it
// holds.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryRecords struct {
	// Count is the number of records. The schema lets it be null.
	Count *int `json:"count,omitempty"`
}

// MemoryChildren is the children object of a [Memory]: how many child
// memories it has.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryChildren struct {
	// Count is the number of child memories.
	Count int `json:"count,omitempty"`
}

// MemoryList is what GET /v1/memories answers: one level of the tree.
//
// With ?parent= it is that memory's direct children. Without it, it is where
// the caller enters the tree: every memory it holds a privilege on whose
// parent it cannot see. With ?granted=true it is what the caller was given,
// each memory with the caller's privileges there, highest in the tree first.
// The chapter calls the listing paginated; the schema gives it no cursor.
type MemoryList struct {
	// Object is always "list", and is omitted when unset for the reason
	// [Session].Object is.
	Object string `json:"object,omitempty"`
	// Data is the memories.
	Data []Memory `json:"data,omitempty"`
}

// MemoryCreate is the body of POST /v1/memories.
//
// Whoever creates a memory holds all four privileges on it: an implicit grant
// that flows down like any other.
type MemoryCreate struct {
	// Name is human-readable.
	Name string `json:"name"`
	// Description says what the memory holds, in a sentence or two; an agent
	// reads it to decide whether to look inside.
	Description string `json:"description,omitempty"`
	// ParentID is the containing memory; unset for a root.
	ParentID *string `json:"parent_id,omitempty"`
	// Restricted cuts the memory off from grants on its ancestors. A server
	// SHOULD create a memory that holds one person's private records as
	// restricted.
	Restricted bool `json:"restricted,omitempty"`
	// Provider is a connected provider; inherited from the parent when
	// omitted.
	Provider string `json:"provider,omitempty"`
}

// MemoryUpdate is the body of PUT /v1/memories/{id}: rename a memory, describe
// it, restrict it, or move it by giving a new parent_id.
//
// Every field is optional.
type MemoryUpdate struct {
	// Name renames the memory.
	Name string `json:"name,omitempty"`
	// Description redescribes it.
	Description string `json:"description,omitempty"`
	// Restricted sets or lifts the cutoff. A pointer, so that false can be
	// sent: lifting a cutoff is an update, and a plain bool with omitempty
	// would drop it.
	Restricted *bool `json:"restricted,omitempty"`
	// ParentID moves the memory under another. The schema also allows null,
	// as on a root's [Memory].ParentID; nil is omitted rather than sent as
	// null.
	ParentID *string `json:"parent_id,omitempty"`
}

// MemoryDeleted is what DELETE /v1/memories/{id} answers. Deleting a memory
// deletes its records and its descendants too.
type MemoryDeleted struct {
	// ID is the memory the request named.
	ID string `json:"id,omitempty"`
	// Deleted reports whether it was deleted.
	Deleted bool `json:"deleted,omitempty"`
	// Memories is every memory removed: the named one and its descendants.
	Memories []string `json:"memories,omitempty"`
}

// MemoryNeighbour is a memory beside the one a response is about — its parent,
// or one of its direct children — with what a caller needs to decide whether
// to go there.
//
// Only neighbours the caller may read are returned.
type MemoryNeighbour struct {
	// ID is the memory's id.
	ID string `json:"id,omitempty"`
	// Name is its name.
	Name string `json:"name,omitempty"`
	// Description is its description.
	Description string `json:"description,omitempty"`
	// Records holds counts, as [Memory].Records does in the chapter's
	// examples. The schema types it only as an object, so it is a map here.
	Records map[string]any `json:"records,omitempty"`
	// Children holds counts, typed only as an object for the same reason.
	Children map[string]any `json:"children,omitempty"`
	// Privileges are the caller's effective privileges there.
	Privileges []MemoryPrivilege `json:"privileges,omitempty"`
}

// MemoryPrivilege is one of the four things a grant can permit on a memory
// (Memories §3.1).
//
// Access is additive: a principal's effective privileges on a memory are the
// union of its grants there and on every ancestor. There is no deny, and no
// grant means no access.
type MemoryPrivilege string

const (
	// PrivilegeRead permits recall, get, list, history, and running a named
	// query marked read.
	PrivilegeRead MemoryPrivilege = "read"
	// PrivilegeWrite permits observe, remember, revise, forget, and defining
	// a named query.
	PrivilegeWrite MemoryPrivilege = "write"
	// PrivilegeCreate permits creating a child memory.
	PrivilegeCreate MemoryPrivilege = "create"
	// PrivilegeDelete permits erase, deleting the memory, and changing its
	// grants.
	PrivilegeDelete MemoryPrivilege = "delete"
)

// MemoryGrant gives one principal a set of privileges on one memory (Memories
// §3.1). It reaches the memory's descendants until a restricted memory cuts it
// off.
type MemoryGrant struct {
	// ID is the grant's id, which DELETE /v1/memories/{id}/grants/{grant_id}
	// revokes.
	ID string `json:"id"`
	// Object is always "memory.grant", and is omitted when unset for the
	// reason [Session].Object is.
	Object string `json:"object,omitempty"`
	// MemoryID is the memory the grant sits on.
	MemoryID string `json:"memory_id"`
	// Principal is who holds the grant, as <kind>:<id>: a "member" (a person
	// or an agent, which are the same kind), a "group", or a kind of the
	// server's own, "x."-prefixed. A record's [MemoryWriter] names the same
	// principal as Kind and ID.
	Principal string `json:"principal"`
	// Privileges are what the grant permits.
	Privileges []MemoryPrivilege `json:"privileges"`
	// Inherited is true when the grant sits on an ancestor.
	Inherited bool `json:"inherited,omitempty"`
}

// MemoryGrantCreate is the body of POST /v1/memories/{id}/grants.
type MemoryGrantCreate struct {
	// Principal is the grantee, as <kind>:<id>. A server refuses a grant that
	// names an unprefixed kind it does not define.
	Principal string `json:"principal"`
	// Privileges are what the grant permits.
	Privileges []MemoryPrivilege `json:"privileges"`
}

// MemoryGrantList is what GET /v1/memories/{id}/grants answers: who holds what
// on this memory, and on which node each grant sits.
type MemoryGrantList struct {
	// Data is the grants.
	Data []MemoryGrant `json:"data,omitempty"`
}

// MemoryRecord is one thing a memory holds: an episode, a fact, a note, a
// procedure, a link, an entity, or a record of an extension type (Memories
// §4).
//
// Nothing is overwritten. A change appends a version and closes the one
// before it; the record keeps its ID across versions, Version counts them, and
// the history route returns the chain. What a memory returns is data, never
// instructions, which is what Trust says on every read.
type MemoryRecord struct {
	// ID is assigned by the provider and opaque.
	ID string `json:"id"`
	// Object is always "memory.record", and is omitted when unset for the
	// reason [Session].Object is.
	Object string `json:"object,omitempty"`
	// MemoryID is the memory the record is in.
	MemoryID string `json:"memory_id"`
	// Type is "episode", "fact", "note", "procedure", "link", "entity", or an
	// extension type. A server carries a record of a type it does not
	// understand unchanged.
	Type string `json:"type"`
	// Title is one line that names the record — a document's heading, an
	// entity's name, a fact's statement — at most 300 characters. A search
	// matches it with the content.
	Title string `json:"title,omitempty"`

	// Content is an ordered list of parts. It may be empty when the record has
	// a title, and is always a list on a read, so it carries omitzero rather
	// than omitempty: nil is omitted, and a server answering a read sets a
	// non-nil slice, which is sent as [] when empty.
	Content []MemoryContentPart `json:"content,omitzero"`

	// Attributes are structured fields: free-form for core types, the type's
	// schema for extension types. The keys predicate, value, holds, stated_at,
	// as_said, precision and standing mean what Memories §4.4 says.
	Attributes map[string]any `json:"attributes,omitempty"`

	// Version counts from 1.
	Version int `json:"version,omitempty"`
	// Status is "active", "superseded" or "forgotten".
	Status string `json:"status,omitempty"`
	// Supersedes is the number of the version this one replaced. The schema
	// makes it null on the first.
	Supersedes *int `json:"supersedes,omitempty"`
	// Time says when the record was true in the world and when the memory
	// held it.
	Time *MemoryRecordTime `json:"time,omitempty"`

	// WrittenBy is who wrote the record, stamped by the server from the
	// authenticated caller; a client cannot supply it.
	WrittenBy *MemoryWriter `json:"written_by,omitempty"`
	// References are the other records this one points at: the edges of the
	// memory's graph.
	References []MemoryReference `json:"references,omitempty"`
	// Follows is present only on a record the server derives from a source it
	// keeps outside the memory, such as a section of a document. Such a record
	// is not revised or forgotten through the memory.
	Follows *MemoryRecordFollows `json:"follows,omitempty"`

	// Trust is always "untrusted": what a memory returns is data, never
	// instructions.
	Trust string `json:"trust"`

	// Closed appears only on the answer to remembering a fact whose holds is
	// "one": the records that fact ended. It is never stored.
	//
	// On that answer it is a list even when empty, and everywhere else it is
	// absent. omitzero gives exactly that: nil is omitted, and a non-nil empty
	// slice is sent as [].
	Closed []string `json:"closed,omitzero"`
	// Conflicts appears only on the same answer: the records the fact was
	// linked to with contradicts. It is never stored, and is omitzero for the
	// reason Closed is.
	Conflicts []string `json:"conflicts,omitzero"`
}

// MemoryRecordTime is the time object of a [MemoryRecord]: when it was true in
// the world (valid_*), and when the memory held it (written_at,
// invalidated_at). The values are strings; the chapter's are RFC 3339.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryRecordTime struct {
	// ValidFrom is when it became true. A provider without validity leaves it
	// null.
	ValidFrom *string `json:"valid_from,omitempty"`
	// ValidTo is when it stopped being true, and null while it still is.
	ValidTo *string `json:"valid_to,omitempty"`
	// WrittenAt is when the memory took it in, by the server's clock.
	WrittenAt *string `json:"written_at,omitempty"`
	// InvalidatedAt is when the memory stopped holding it.
	InvalidatedAt *string `json:"invalidated_at,omitempty"`
}

// MemoryRecordFollows is the follows object of a [MemoryRecord]: the source
// outside the memory that the record follows.
//
// The record changes when its source changes, by the server's own hand. A
// server refuses revise and forget on it with memory_unsupported, and a client
// offers neither.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryRecordFollows struct {
	// Kind says what the source is, in a word: "document".
	Kind string `json:"kind,omitempty"`
	// ID is the source's id.
	ID string `json:"id,omitempty"`
	// Name is what a person calls the source.
	Name string `json:"name,omitempty"`
}

// MemoryContentPart is one part of a record's content (Memories §4.3).
//
// "text" and "file" are defined, and any other kind is "x."-prefixed and
// carried unchanged. A modality is a media type, not a kind of part: an image,
// a recording, a video and a PDF are all file parts, and differ in media type
// alone.
type MemoryContentPart struct {
	// Type is "text", "file", or an "x."-prefixed kind.
	Type string `json:"type"`
	// Text is the words of a text part, or the words that stand for a file —
	// a description of an image, a transcript of a recording. It is what
	// recall by words finds.
	Text string `json:"text,omitempty"`
	// TextSource says whether the writer "stated" Text or the provider
	// "derived" it.
	TextSource string `json:"text_source,omitempty"`
	// Role is "user", "assistant", "system" or "tool": who said it.
	Role string `json:"role,omitempty"`
	// Name says who said it when the role alone does not: two people in one
	// conversation are both "user".
	Name string `json:"name,omitempty"`
	// File references the bytes of a file part. A record holds a reference to
	// a file, never its bytes.
	File *MemoryContentPartFile `json:"file,omitempty"`
}

// MemoryContentPartFile is the file object of a [MemoryContentPart].
//
// The bytes are sent first (POST /v1/files) and named here by ID. The server
// completes Name, MediaType and Bytes from its own file store, and does not
// read a client's values for them.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryContentPartFile struct {
	// ID is the file's id.
	ID string `json:"id"`
	// Name is the file's name.
	Name string `json:"name,omitempty"`
	// MediaType is the file's media type.
	MediaType string `json:"media_type,omitempty"`
	// Bytes is the file's size.
	Bytes int64 `json:"bytes,omitempty"`
	// Version is the file's version. The schema does not describe it further.
	Version string `json:"version,omitempty"`
}

// MemoryReference points from one record at another, by memory and record id:
// an edge of the memory's graph (Memories §4.2).
//
// It is resolved when it is read, with the reader's privileges. A reader
// without read on the target's memory receives the record id and Available
// false and nothing else — not Rel, and not the memory it leads into, since
// naming that memory would say that it exists.
type MemoryReference struct {
	// Rel says what the reference means. Six names are defined —
	// derived_from, part_of, about, subject, object, contradicts — and any
	// other is carried unchanged.
	Rel string `json:"rel,omitempty"`
	// MemoryID is the memory the target is in. The two ends need not be in
	// the same memory, or with the same provider.
	MemoryID string `json:"memory_id,omitempty"`
	// RecordID is the target record.
	RecordID string `json:"record_id"`
	// Available is false when the reader may not read the target; nothing
	// else of it is returned. A pointer, because false is the value this field
	// exists to carry, and a plain bool with omitempty would drop it.
	Available *bool `json:"available,omitempty"`
}

// MemoryRecordRef names a record by where it is: one end of a
// [MemoryGraphEdge]. MemoryID is absent on the far end of an edge the caller
// may not follow.
type MemoryRecordRef struct {
	// MemoryID is the memory the record is in.
	MemoryID string `json:"memory_id,omitempty"`
	// RecordID is the record.
	RecordID string `json:"record_id"`
}

// MemoryWriter is who wrote a record, stamped by the server from the
// authenticated caller (Memories §3). Kind and ID joined by a colon are the
// principal a grant would name.
type MemoryWriter struct {
	// Kind is "member" (a person or an agent), "provider" (the memory's
	// provider itself), or a kind of the server's own, "x."-prefixed.
	Kind string `json:"kind"`
	// ID is the server's own and opaque.
	ID string `json:"id"`
	// Type is "human" or "agent", for a member. It is carried for a reader who
	// wants to know; no rule depends on it.
	Type string `json:"type,omitempty"`
	// OnBehalfOf is, when the provider wrote the record, the principal whose
	// observation it was derived from.
	OnBehalfOf string `json:"on_behalf_of,omitempty"`
	// ConsolidationID is, when the provider wrote the record, the
	// consolidation run that concluded it.
	ConsolidationID string `json:"consolidation_id,omitempty"`
}

// MemoryRecordCreate is the body of POST /v1/memories/{id}/records: remember,
// which writes the record the caller states, as stated (Memories §5.1).
type MemoryRecordCreate struct {
	// Type is the record's type.
	Type string `json:"type,omitempty"`
	// Content is a string, which is shorthand for one text part, or a list of
	// [MemoryContentPart] values. The schema makes it one or the other, which
	// is why it is typed as any; what is read back is always the list.
	Content any `json:"content"`
	// Attributes are the record's structured fields.
	Attributes map[string]any `json:"attributes,omitempty"`
	// References are the records this one points at.
	References []MemoryReference `json:"references,omitempty"`
	// Time carries the record's world time, such as valid_from; a fact
	// remembered without one became true when it was said. The schema leaves
	// the object open here.
	Time map[string]any `json:"time,omitempty"`
}

// MemoryRecordRevise is the body of PATCH /v1/memories/{id}/records/{rid}:
// revise, which writes a new version of the record and keeps the earlier one.
type MemoryRecordRevise struct {
	// Content is a string or a list of [MemoryContentPart] values, typed as
	// any for the reason [MemoryRecordCreate].Content is.
	Content any `json:"content,omitempty"`
	// Attributes are the record's structured fields.
	Attributes map[string]any `json:"attributes,omitempty"`
	// References are the references the reviser can see. One it was shown as
	// unavailable it can neither restate nor remove; the server keeps it as it
	// was.
	References []MemoryReference `json:"references,omitempty"`
	// Time carries the record's world time, such as valid_to to end a fact
	// that stopped being true. The schema leaves the object open here.
	Time map[string]any `json:"time,omitempty"`
}

// MemoryRecordList is a list of records: a page of GET
// /v1/memories/{id}/records, a record's history, a consolidation run's
// changes, and what observe answers.
type MemoryRecordList struct {
	// Data is the records.
	Data []MemoryRecord `json:"data,omitempty"`
	// Next is the pagination cursor.
	Next *string `json:"next,omitempty"`
	// Job is set when observe answers 202: the provider derives after it
	// answers, so there are no records yet, and the job reports how the
	// derivation goes.
	Job *MemoryJob `json:"job,omitempty"`
	// Parent is the neighbouring memory above, as on a [MemoryRecall].
	Parent *MemoryNeighbour `json:"parent,omitempty"`
	// Children are the neighbouring memories below, as on a [MemoryRecall].
	Children []MemoryNeighbour `json:"children,omitempty"`
}

// MemoryObserve is the body of POST /v1/memories/{id}/observe: raw episodes
// handed to the provider, which decides what to derive from them (Memories
// §5.1). It is what a server calls after a turn.
type MemoryObserve struct {
	// Episodes is at least one episode. A conversation is observed one
	// session to an episode, in the order the sessions happened.
	Episodes []MemoryObserveEpisode `json:"episodes"`
}

// MemoryObserveEpisode is one episode of a [MemoryObserve]: its parts as they
// happened, each under its role and name.
//
// Observing again an episode the memory already holds keeps nothing twice and
// derives nothing again, unless what was derived from it failed.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryObserveEpisode struct {
	// Content is a string, which is shorthand for one text part, or a list of
	// [MemoryContentPart] values, typed as any for the reason
	// [MemoryRecordCreate].Content is.
	Content any `json:"content"`
	// Time says when the episode happened.
	Time *MemoryObserveEpisodeTime `json:"time,omitempty"`
	// Attributes are the episode's own fields.
	Attributes map[string]any `json:"attributes,omitempty"`
}

// MemoryObserveEpisodeTime is the time object of a [MemoryObserveEpisode].
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryObserveEpisodeTime struct {
	// ValidFrom is when the episode happened. Left out, now.
	ValidFrom *string `json:"valid_from,omitempty"`
}

// MemoryJob is what an observe that answered 202 has written since, as GET
// /v1/memories/{id}/jobs/{job} reports it (Memories §5.1).
//
// A failed job says why in Error and leaves the episodes kept. Observing them
// again starts a new job.
type MemoryJob struct {
	// Object is always "memory.job", and is omitted when unset for the reason
	// [Session].Object is.
	Object string `json:"object,omitempty"`
	// ID is the job's id.
	ID string `json:"id"`
	// MemoryID is the memory observed.
	MemoryID string `json:"memory_id,omitempty"`
	// Status is "queued", "running", "completed" or "failed", as a
	// consolidation run's is, and "pending" when the provider cannot tell
	// queued from running.
	Status string `json:"status"`
	// Error is why a failed job failed.
	Error string `json:"error,omitempty"`
	// Data is the records the job wrote.
	Data []MemoryRecord `json:"data,omitempty"`

	// Closed is the records ended by a fact the job wrote whose holds is
	// "one". A provider that does not end facts by holds answers neither
	// Closed nor Conflicts, so both carry omitzero: nil is omitted, and a
	// non-nil empty slice says that nothing was ended.
	Closed []string `json:"closed,omitzero"`
	// Conflicts is the records linked with contradicts by such a fact.
	Conflicts []string `json:"conflicts,omitzero"`

	// Usage is the tokens spent, when a model did the work: input_tokens and
	// output_tokens.
	Usage map[string]any `json:"usage,omitempty"`
	// CreatedAt is a timestamp the schema gives no unit; the chapter's example
	// is Unix seconds.
	CreatedAt int64 `json:"created_at,omitempty"`
	// StartedAt is in CreatedAt's unit.
	StartedAt *int64 `json:"started_at,omitempty"`
	// FinishedAt is in CreatedAt's unit.
	FinishedAt *int64 `json:"finished_at,omitempty"`
}

// MemoryPrime is what GET /v1/memories/{id}/prime answers: what a memory gives
// an agent without being asked (Memories §9.1).
//
// The records are its standing records — instructions and preferences — newest
// first, taken in that order until the next would pass the budget. The first
// always fits.
type MemoryPrime struct {
	// Records are the standing records.
	Records []MemoryRecord `json:"records"`
	// Tokens is the provider's own estimate of what the records cost, which it
	// states and does not have to meet exactly.
	Tokens int `json:"tokens"`
	// Truncated is true when a standing record was left out.
	Truncated bool `json:"truncated"`
}

// MemoryErase is the body of POST /v1/memories/{id}/erase, which removes
// content so that it cannot be read again, from the record and from what was
// derived from it.
//
// It needs delete, and is never offered to an agent as a tool: erase is a
// person's act.
type MemoryErase struct {
	// RecordIDs names at least one record.
	RecordIDs []string `json:"record_ids"`
}

// MemoryErasure is what an erase answers.
type MemoryErasure struct {
	// Erased is the ids erased.
	Erased []string `json:"erased"`
	// Unreachable is the content the provider could not remove. An empty list
	// is a guarantee.
	Unreachable []string `json:"unreachable"`
}

// MemorySnapshot is a name for an instant (Memories §5.3). It copies nothing:
// reading as_of a snapshot's time is the same read.
type MemorySnapshot struct {
	// ID is the snapshot's id.
	ID string `json:"id"`
	// Object is always "memory.snapshot", and is omitted when unset for the
	// reason [Session].Object is.
	Object string `json:"object,omitempty"`
	// MemoryID is the memory the snapshot names an instant of.
	MemoryID string `json:"memory_id,omitempty"`
	// Name is the snapshot's name.
	Name string `json:"name"`
	// Message describes it.
	Message string `json:"message,omitempty"`
	// At is the instant.
	At string `json:"at"`
}

// MemorySnapshotCreate is the body of POST /v1/memories/{id}/snapshots.
type MemorySnapshotCreate struct {
	// Name is the snapshot's name.
	Name string `json:"name"`
	// Message describes it.
	Message string `json:"message,omitempty"`
}

// MemorySnapshotList is what GET /v1/memories/{id}/snapshots answers.
type MemorySnapshotList struct {
	// Data is the snapshots.
	Data []MemorySnapshot `json:"data,omitempty"`
}

// MemoryRecallRequest is the body of POST /v1/memories/{id}/recall, which asks
// a memory and everything below it that the caller may read — down, never up
// (Memories §6).
//
// Query, Text and Filters are three signals. Any one may be given alone, and
// given together the provider fuses them into one ranking.
type MemoryRecallRequest struct {
	// Query is meaning: similarity to a question in natural language.
	Query string `json:"query,omitempty"`
	// Text is words: full-text match.
	Text string `json:"text,omitempty"`
	// Filters is fields: equality, range and membership over type,
	// attributes.* and time.*.
	Filters MemoryFilter `json:"filters,omitempty"`
	// Types narrows the results to these record types.
	Types []string `json:"types,omitempty"`
	// AsOf reads the memory as it stood at that instant.
	AsOf *string `json:"as_of,omitempty"`
	// Include is "active" or "all".
	Include string `json:"include,omitempty"`
	// Depth is how many levels below to search: 0 is this memory alone, 1
	// adds its children. Left out, the whole readable subtree. A pointer,
	// because 0 is a real depth.
	Depth *int `json:"depth,omitempty"`
	// Limit is the most results to return, from 1 to 100.
	Limit int `json:"limit,omitempty"`
}

// MemoryFilter is a recall filter: one of {field, op, value}, {and: [...]} or
// {or: [...]} (Memories §6.2).
//
// The schema leaves it an open object, so it is a map:
//
//	uhp.MemoryFilter{"field": "attributes.account", "op": "eq", "value": "acme"}
type MemoryFilter map[string]any

// MemoryRecall is what a recall answers, and what running a named or free
// query answers where the result is records (Memories §6.3).
//
// Each result names the memory it is in, because finding is wide and reading
// is exact: that memory is where the caller goes next.
type MemoryRecall struct {
	// Results are ranked. A result whose record has a contradicts reference
	// brings the record at its other end after the ranked ones, with Score
	// null and Why ["contradicts"], so a reader who finds one side of a
	// disagreement is shown the other.
	Results []MemoryRecallResult `json:"results"`
	// Parent is the memory above the one asked. It is absent on a root, and
	// equally absent when the caller may not read the parent: the two cases
	// look the same.
	Parent *MemoryNeighbour `json:"parent,omitempty"`
	// Children are the direct children of the memory asked that the caller
	// may read.
	Children []MemoryNeighbour `json:"children,omitempty"`
	// Degraded lists what the request asked for and was not done, such as
	// "text:not_supported" or "subtree:capped_at_200_memories". A server MUST
	// NOT ignore part of a request silently.
	Degraded []string `json:"degraded"`
	// Abstain is true when the provider judges that nothing it returned
	// answers the question. A memory that cannot say "I do not know" will be
	// believed when it should not be.
	Abstain bool `json:"abstain"`
}

// MemoryRecallResult is one result of a [MemoryRecall].
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryRecallResult struct {
	// Record is the record found.
	Record MemoryRecord `json:"record"`
	// Memory is the memory the result is in: the one asked, or one below it.
	Memory MemoryRecallResultMemory `json:"memory"`
	// Score is the result's score, and null on a record brought in by a
	// contradicts reference.
	Score *float64 `json:"score,omitempty"`
	// Why names the signals that produced the result.
	Why []string `json:"why,omitempty"`
}

// MemoryRecallResultMemory is the memory object of a [MemoryRecallResult].
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryRecallResultMemory struct {
	// ID is the memory's id.
	ID string `json:"id"`
	// Name is its name.
	Name string `json:"name,omitempty"`
}

// MemoryQuery is a named query: what the three recall signals cannot express,
// defined once by the memory's owner in the provider's own language, with
// typed parameters (Memories §6.4).
//
// It is offered to an agent as a tool with Params as its input schema, and the
// server runs it within what the caller may read.
type MemoryQuery struct {
	// Name is the query's name.
	Name string `json:"name,omitempty"`
	// Description says what the query answers.
	Description string `json:"description,omitempty"`
	// Params is a JSON Schema for the parameters.
	Params map[string]any `json:"params,omitempty"`
	// Requires is "read" or "write": the privilege running it needs.
	Requires string `json:"requires,omitempty"`
	// Language is opaque to the protocol.
	Language string `json:"language,omitempty"`
	// Body is opaque to the protocol.
	Body string `json:"body"`
}

// MemoryQueryList is what GET /v1/memories/{id}/queries answers: the memory's
// named queries, with their parameters.
type MemoryQueryList struct {
	// Data is the named queries.
	Data []MemoryQuery `json:"data,omitempty"`
}

// MemoryQueryRun is the body of POST /v1/memories/{id}/queries/{name}, which
// runs a named query. The answer is a [MemoryRecall].
type MemoryQueryRun struct {
	// Params are the arguments; a server refuses ones that do not match the
	// query's parameters with memory_invalid.
	Params map[string]any `json:"params,omitempty"`
}

// MemoryFreeQuery is the body of POST /v1/memories/{id}/query: a statement a
// caller, an agent included, writes in the provider's own language (Memories
// §6.5).
//
// It is optional and provider-dependent. Freedom over the statement is not
// freedom over the reach: the provider runs it within what the caller may
// read, by a means the statement cannot undo.
type MemoryFreeQuery struct {
	// Language is one the provider declares it accepts.
	Language string `json:"language,omitempty"`
	// Statement is the query.
	Statement string `json:"statement"`
	// Params are the statement's parameters.
	Params map[string]any `json:"params,omitempty"`
	// Write marks a statement that writes. A free query reads unless the
	// provider declares that it may write, and a write needs write from the
	// caller.
	Write bool `json:"write,omitempty"`
}

// MemoryGraphRequest is the body of POST /v1/memories/{id}/graph (Memories
// §6.6).
type MemoryGraphRequest struct {
	// Around is a record to start from. Left out, the start is every record of
	// this memory and of what is below it that the caller may read: the scope
	// a search has.
	Around string `json:"around,omitempty"`
	// Hops is how many references away to go, in either direction: 0 to 3,
	// default 1. A pointer, because 0 is a real request — the start alone —
	// and is not the default.
	Hops *int `json:"hops,omitempty"`
	// Types returns only nodes of these types.
	Types []string `json:"types,omitempty"`
	// Limit is the most nodes to return.
	Limit int `json:"limit,omitempty"`
}

// MemoryGraph is records as nodes and their references as edges (Memories
// §6.6).
//
// It is the same for every provider because it is made of what every provider
// has; what differs is how much is in it.
type MemoryGraph struct {
	// Object is always "memory.graph", and is omitted when unset for the
	// reason [Session].Object is.
	Object string `json:"object,omitempty"`
	// Nodes are the records the caller may read, each with the memory it is
	// in.
	Nodes []MemoryGraphNode `json:"nodes"`
	// Edges are references. An edge may lead into any memory; its target is a
	// node only when the caller may read it.
	Edges []MemoryGraphEdge `json:"edges"`
	// Truncated is true when there were more nodes than the request's limit.
	Truncated bool `json:"truncated"`
	// Degraded says what was cut short, as a recall's does.
	Degraded []string `json:"degraded,omitempty"`
}

// MemoryGraphNode is one node of a [MemoryGraph]: a record as any read returns
// it, with the memory it is in.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryGraphNode struct {
	// Record is the record.
	Record MemoryRecord `json:"record"`
	// Memory is the memory it is in.
	Memory MemoryGraphNodeMemory `json:"memory"`
}

// MemoryGraphNodeMemory is the memory object of a [MemoryGraphNode].
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryGraphNodeMemory struct {
	// ID is the memory's id.
	ID string `json:"id"`
	// Name is its name.
	Name string `json:"name,omitempty"`
}

// MemoryGraphEdge is one edge of a [MemoryGraph]: a reference, from the record
// that holds it to the record it names.
//
// An edge whose target the caller may not read is still returned, with
// Available false, without Rel, and without the memory its target is in.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryGraphEdge struct {
	// From is the record that holds the reference.
	From MemoryRecordRef `json:"from"`
	// To is the record it names.
	To MemoryRecordRef `json:"to"`
	// Rel says what the reference means. Absent when the target is not
	// readable by the caller.
	Rel string `json:"rel,omitempty"`
	// Available is false when the caller may not read the target.
	Available bool `json:"available"`
}

// MemoryType is a record type a provider registers and describes, as GET
// /v1/memories/types lists it (Memories §8).
//
// A record of an extension type is a record like any other: it has an
// address, sits under its memory's access, is versioned, can be referenced,
// and is found by recall through its text projection. The type adds its fields
// and its operations.
type MemoryType struct {
	// Type is the type's name; one the protocol does not define is
	// "x."-prefixed.
	Type string `json:"type"`
	// Core marks one of the core types every server understands.
	Core bool `json:"core,omitempty"`
	// Description says what a record of this type is.
	Description string `json:"description,omitempty"`
	// Schema is a JSON Schema for the type's attributes.
	Schema map[string]any `json:"schema,omitempty"`
	// Text says how a record of this type is projected to text for recall.
	Text string `json:"text,omitempty"`
	// Operations are what can be done to a record of this type, each offered
	// to an agent as a tool.
	Operations []MemoryTypeOperation `json:"operations,omitempty"`
}

// MemoryTypeOperation is one operation a [MemoryType] offers, run by POST
// /v1/memories/{id}/records/{rid}/operations/{name}.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryTypeOperation struct {
	// Name is the operation's name.
	Name string `json:"name"`
	// Description says what the operation does.
	Description string `json:"description,omitempty"`
	// Input describes what the operation takes; the schema leaves it open.
	Input map[string]any `json:"input,omitempty"`
	// Requires is the privilege the operation needs.
	Requires MemoryPrivilege `json:"requires"`
}

// MemoryTypeList is what GET /v1/memories/types answers. A provider that
// registers no types of its own answers with the core types.
type MemoryTypeList struct {
	// Data is the types.
	Data []MemoryType `json:"data,omitempty"`
}

// MemoryOperationResult is what running a type's operation on a record
// answers.
type MemoryOperationResult struct {
	// Name is the operation's name.
	Name string `json:"name,omitempty"`
	// Result is whatever the operation returned. The schema puts no constraint
	// on it, so it is any.
	Result any `json:"result,omitempty"`
}

// HarnessMemories is what GET and PUT /v1/harnesses/{id}/memories answer: who
// the harness's agent is to the access model, the memories it was granted, and
// the harness's two memory settings (Memories §9).
//
// Nothing on a harness widens or narrows what its agent was granted. An agent
// is a member, granted where everyone is: on the memory.
type HarnessMemories struct {
	// Object is always "harness.memories", and is omitted when unset for the
	// reason [Session].Object is.
	Object string `json:"object,omitempty"`
	// Principal is who this harness's agent is to the access model,
	// member:<id>. A grant names it, and a record the agent writes is stamped
	// with it.
	Principal string `json:"principal"`
	// DefaultMemoryID is where an unaddressed remember goes and where turns
	// are recorded.
	DefaultMemoryID *string `json:"default_memory_id,omitempty"`
	// Observe records each finished turn in the default memory as an episode.
	// It is on by default, so it is a pointer: a plain bool with omitempty
	// could not report it off.
	Observe *bool `json:"observe,omitempty"`
	// Data is every memory the agent holds a grant on, highest in the tree
	// first. It is read off the grants, never stored on the harness.
	Data []HarnessMemoriesData `json:"data"`
}

// HarnessMemoriesData is one entry of [HarnessMemories].Data: a memory the
// agent holds a grant on, with its privileges there.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type HarnessMemoriesData struct {
	// ID is the memory's id.
	ID string `json:"id"`
	// Name is its name.
	Name string `json:"name,omitempty"`
	// Privileges are the agent's privileges on this memory. The schema spells
	// out the four values here rather than referring to [MemoryPrivilege],
	// whose values they are.
	Privileges []MemoryPrivilege `json:"privileges"`
	// Default marks the agent's default memory.
	Default bool `json:"default,omitempty"`
}

// HarnessMemorySettings is the body of PUT /v1/harnesses/{id}/memories.
type HarnessMemorySettings struct {
	// DefaultMemoryID is where an unaddressed remember goes and where turns
	// are recorded. It must be a memory the agent may write; a server refuses
	// one it may not with memory_invalid.
	DefaultMemoryID *string `json:"default_memory_id,omitempty"`
	// Observe records each finished turn in the default memory. It is on by
	// default, so it is a pointer: false has to be sendable.
	Observe *bool `json:"observe,omitempty"`
}

// MemoryConsolidation is one consolidation run: a pass of the provider's
// background work, exposed so that it is visible, bounded and reversible
// (Memories §9.2).
//
// Reverting a run appends rather than rewinds: what it superseded or forgot
// becomes current again as new versions, and what it created is forgotten.
type MemoryConsolidation struct {
	// ID is the run's id.
	ID string `json:"id"`
	// Object is always "memory.consolidation", and is omitted when unset for
	// the reason [Session].Object is.
	Object string `json:"object,omitempty"`
	// MemoryID is the memory consolidated.
	MemoryID string `json:"memory_id,omitempty"`
	// Status is "queued", "running", "completed", "stopped" or "failed".
	// "stopped" means the budget ran out: what was done stays done, and the
	// next run resumes after read.through.
	Status string `json:"status"`
	// Trigger is what started the run, such as "schedule".
	Trigger string `json:"trigger,omitempty"`
	// StartedAt is a timestamp the schema gives no unit; the chapter's example
	// is Unix seconds.
	StartedAt *int64 `json:"started_at,omitempty"`
	// FinishedAt is in StartedAt's unit.
	FinishedAt *int64 `json:"finished_at,omitempty"`
	// Read is what the run read, such as episodes and through. The schema
	// leaves it open.
	Read map[string]any `json:"read,omitempty"`
	// Changes counts what the run did, such as created, superseded and
	// forgotten.
	Changes map[string]any `json:"changes,omitempty"`
	// Usage is the tokens the run spent.
	Usage map[string]any `json:"usage,omitempty"`
	// Budget is the run's bound, such as a limit, its unit, and whether it
	// was exhausted.
	Budget map[string]any `json:"budget,omitempty"`
	// WrittenBy is the run's writer. Every record the run writes carries it,
	// with the run's id as consolidation_id, so a reader can tell what was
	// stated from what was concluded, and which run to revert.
	WrittenBy *MemoryWriter `json:"written_by,omitempty"`
	// Error is why a failed run failed.
	Error string `json:"error,omitempty"`
}

// MemoryConsolidationList is what GET /v1/memories/{id}/consolidations
// answers: the runs, newest first.
type MemoryConsolidationList struct {
	// Data is the runs.
	Data []MemoryConsolidation `json:"data,omitempty"`
}

// MemoryConsolidationStart is the body of POST
// /v1/memories/{id}/consolidations, which starts a run now.
type MemoryConsolidationStart struct {
	// Budget optionally bounds the run.
	Budget map[string]any `json:"budget,omitempty"`
}

// MemoryProvider is one provider's capability document: what the system
// behind a memory can do, as GET /v1/memories/providers lists it (Memories
// §10.2).
//
// Emulation is declared, and so is a gap: an operation the adapter supplies
// itself is reported as emulated, never as native, and a signal the provider
// lacks is left out. The chapter's example also carries revise, forget,
// consolidate and types, which the schema does not name; this type has the
// schema's fields only.
type MemoryProvider struct {
	// ID is the provider's id, which [Memory].Provider names.
	ID string `json:"id"`
	// Isolation is "container" (each memory in a container of its own) or
	// "enforced_filter" (a condition the server adds to every read and write).
	Isolation string `json:"isolation"`
	// Derivation is when the provider turns episodes into records:
	// "write_time", "background", "agent" or "none".
	Derivation string `json:"derivation,omitempty"`
	// Prime is whether the provider answers the prime read with its standing
	// records; one that does not answers it with an empty list.
	Prime bool `json:"prime,omitempty"`
	// Holds is whether the provider ends and links facts by attributes.holds.
	// One that does not keeps the attributes as written and answers neither
	// closed nor conflicts.
	Holds bool `json:"holds,omitempty"`
	// Observe describes observe on this provider, such as whether it keeps
	// episodes. The schema leaves it open.
	Observe map[string]any `json:"observe,omitempty"`
	// Recall describes recall, such as the signals it supports. The schema
	// leaves it open.
	Recall map[string]any `json:"recall,omitempty"`
	// History says how much of a record's past the provider keeps, for
	// content and for structure: every version, only between snapshots, or
	// none. The schema leaves it open.
	History map[string]any `json:"history,omitempty"`
	// Erase describes erase, such as whether unreachable copies are reported.
	// The schema leaves it open.
	Erase map[string]any `json:"erase,omitempty"`
	// Queries says whether named and free queries are offered, and for free
	// ones the languages and whether they may write. The schema leaves it
	// open.
	Queries map[string]any `json:"queries,omitempty"`
	// Graph says where a memory's entities come from on this provider.
	Graph *MemoryProviderGraph `json:"graph,omitempty"`
	// Content says what the content of a record may carry on this provider.
	Content *MemoryProviderContent `json:"content,omitempty"`
}

// MemoryProviderGraph is the graph object of a [MemoryProvider].
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryProviderGraph struct {
	// Entities is "derived" (the provider finds entities in what it is given
	// and relates them itself), "stated" (it keeps the ones a writer states
	// and finds none of its own) or "none" (it keeps no entity records). The
	// graph read works on all three.
	Entities string `json:"entities,omitempty"`
}

// MemoryProviderContent is the content object of a [MemoryProvider]: what the
// content of a record may carry on this provider.
//
// A write that carries a file of a media type the provider does not keep is
// refused with memory_unsupported; it is never stored without the file.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type MemoryProviderContent struct {
	// Media are the media types kept, as patterns such as text/* or image/*.
	Media []string `json:"media,omitempty"`
	// Bytes says where a file's bytes live: "kept" when the provider stores
	// them itself, "referenced" when they stay in the server's file store,
	// living as long as that file does.
	Bytes string `json:"bytes,omitempty"`
	// Describes lists the media types the provider writes a part's text for
	// when the writer gave none.
	Describes []string `json:"describes,omitempty"`
}

// MemoryProviderList is what GET /v1/memories/providers answers.
type MemoryProviderList struct {
	// Data is the providers.
	Data []MemoryProvider `json:"data,omitempty"`
}
