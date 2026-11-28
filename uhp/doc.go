// Package uhp is the wire vocabulary of the Unified Harness Protocol, version
// 2026-10-19.
//
// It models the protocol, not the server that ships alongside it. Every one of
// the ninety-nine objects in uhp-2026-10-19.schema.json has a type here, with
// every property the schema gives it, including properties this repository's
// server ignores — a client author reading godoc is entitled to the protocol,
// not to one implementation's subset of it. Where this server is narrower than
// the specification, the shortfall is recorded in docs/conformance.md rather
// than hidden by leaving a field out.
//
// That includes the three chapters this server does not implement at all —
// Plugins (plugin.go), Environments (environment.go) and Memories (memory.go)
// — and the Bases listing (base.go). Each is behind a capability the server
// reports false, and each is here anyway, because a client of some other UHP
// server is entitled to them too.
//
// # The schema's names win
//
// The types are named as the schema names them: [Response], not "Task";
// [File], not "Artifact"; [SessionList], not "SessionPage". The words this
// repository uses internally are its own and are recorded in CONTEXT.md; they
// have no standing here.
//
// # This package is the protocol, uhpgo is not
//
// Every object in the schema is additionalProperties: true, so a server may add
// fields — and this one does. Those additions live in the subpackage
// [github.com/aenawi/uhp-go/uhp/uhpgo], never here, so that the boundary
// between "the protocol says so" and "this server does so" is a fact the
// compiler can see rather than a claim in a comment.
//
// # What is here that the schema does not name
//
// The sentence above says every schema object has a type here. It does not say
// the reverse, because the reverse is not quite true, and the difference is
// worth a client author's attention rather than a silence.
//
// Thirty shapes are the schema's but unnamed by it — [Implementation],
// [ModelCatalogBackend], [InputRequestOption], [SessionBranch], and twenty-six
// inside the newer chapters, such as [MemoryRecordTime]. Each is described
// inline inside its parent, so the fields are the protocol's and only the Go
// name is this package's; each type's godoc says which parent.
//
// Two names are this package's old spellings of shapes the schema has since
// named: [Turn] and [Share] are deprecated aliases of [TurnItem] and
// [SessionShare], kept so code written before the rename still compiles.
//
// The rest — [Client], [Stream], [EventDecoder] and the errors they raise — is
// the apparatus for exchanging documents rather than a document, and the schema
// has no more to say about it than about net/http.Client.
//
// That list is a test rather than a promise: schema_test.go sorts every
// exported type into one of those groups and fails on a type in none of them,
// so a shape outside them is a line someone writes on purpose.
//
// # Use keyed struct literals
//
// UHP permits a server to add response fields within a published version, and
// this package will follow when one is added. Go permits adding a struct field
// too — but an unkeyed composite literal, uhp.Response{a, b, c}, stops
// compiling the moment one appears. Write uhp.Response{ID: …} and an addition
// costs you nothing. There is no other mitigation available, which is why this
// is stated rather than merely implied.
//
// # Versions are dates
//
// UHP versions are dates, not semantic versions, and a published version is
// immutable in structure: within 2026-10-19 a server may add fields, event
// types and vendor-prefixed error codes, and may not rename a field, change its
// type or meaning, or remove an event type. See
// docs/adr/0002-uhp-package-models-the-protocol.md.
//
// Immutable in structure is not frozen, though. A version gains objects after
// the day it is published — 2026-08-11 gained two — so the vendored schema is
// re-read whenever the specification repository moves, not only when a new
// version appears. See [SchemaJSON].
//
// Each version since 2026-08-11 has been additive to the one before, so these
// shapes decode a document written to any of them; [Versions] lists them.
//
// A conformant client must ignore unknown fields, unknown event types and
// unknown output-item types, and must treat an unrecognised error code as its
// [Error].Type. Nothing in this package will break those rules on your behalf,
// and [EventDecoder] is built so that following the second one is the path of
// least resistance rather than a thing you have to remember.
package uhp

// Version is the protocol version these types describe.
//
// It is a date because UHP versions are dates. It is not this package's version
// and it is not the server's; it names the specification the shapes below were
// mirrored from, and it is what belongs in a UHP-Version header.
const Version = "2026-10-19"

// Versions returns every published UHP version these types can decode, newest
// first: [Version] and each version before it.
//
// That is a fact about the protocol rather than about any server. Every
// version from 2026-09-12 to 2026-10-19 was published additive to the one
// before — every object valid under the earlier version is valid under the
// later — so a document a server writes to an older version is a document
// these shapes read. The one rule 2026-10-19 changed (Harnesses §5.3, harness
// retirement) changes what a server may do, not what a document looks like.
//
// A fresh slice on every call, so no caller can edit the list another reads.
func Versions() []string {
	return []string{"2026-10-19", "2026-10-04", "2026-09-28", "2026-09-12", "2026-08-11"}
}
