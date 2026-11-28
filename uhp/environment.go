package uhp

// Environment is a project as one object: its files and its installed
// dependencies, built once and read by every session that names it
// (Environments §2).
//
// A session sees it at Mount, read-only, beside its own working directory,
// which stays writable, private, and the only place artifacts come from. A
// build snapshots the source into a numbered version, and a session reads the
// active one; writing the source changes nothing a session sees until the next
// build.
//
// Its own timestamps are camelCase Unix milliseconds, as a harness's are,
// while the [EnvironmentVersion] entries it carries spell started_at and
// finished_at. Both spellings are the schema's.
type Environment struct {
	// ID is "henv_"-prefixed.
	ID string `json:"id"`
	// Object is always "environment", and is omitted when unset for the
	// reason [Session].Object is.
	Object string `json:"object,omitempty"`
	// Name is human-readable, and must begin with a letter or digit.
	Name string `json:"name"`
	// Slug is the path segment sessions see, derived from Name at creation
	// and fixed after: a session's instructions name it.
	Slug string `json:"slug"`
	// Description says what the project is.
	Description string `json:"description,omitempty"`
	// Entry is how the project is run, in the owner's words, repeated to the
	// agent verbatim.
	Entry string `json:"entry,omitempty"`

	// Status is "empty" (nothing built yet), "building" (a build is running;
	// a task keeps reading the active version meanwhile), "ready" (a built
	// version is active and tasks may read it) or "failed" (the latest build
	// failed and no version is active).
	Status string `json:"status"`
	// Mount is where a session finds the environment, read-only: /env/<slug>
	// on the reference server. A server may choose another root, and keeps it
	// constant for the environment's lifetime.
	Mount string `json:"mount"`

	// Version is the active build, the one sessions read. The schema makes it
	// null until one is ready.
	Version *int `json:"version,omitempty"`
	// LatestVersion is the newest build, active or not.
	LatestVersion *int `json:"latestVersion,omitempty"`

	// Files is the source's size: what the owner put in, before any build.
	Files *EnvironmentFiles `json:"files,omitempty"`
	// Packages are what the active build installed, as the package managers
	// report it.
	Packages []EnvironmentPackage `json:"packages,omitempty"`
	// Declared is what the owner declared, per manager, read back with each
	// spec's parsed name and version. It is written as
	// [EnvironmentCreate].Packages.
	Declared *EnvironmentDeclared `json:"declared,omitempty"`
	// Runtime is the interpreter a build makes the virtual environment with;
	// empty means the server's default.
	Runtime *EnvironmentRuntime `json:"runtime,omitempty"`

	// Versions is every build.
	Versions []EnvironmentVersion `json:"versions,omitempty"`
	// Build is the latest build's status, and null before the first.
	//
	// The schema types it as an [EnvironmentVersion], while the chapter says
	// it also carries the build's stage while it runs — a field only
	// [EnvironmentBuild] names. A server may send it anyway, since every
	// object is open; this type cannot read it.
	Build *EnvironmentVersion `json:"build,omitempty"`

	// CreatedAt is Unix milliseconds.
	CreatedAt int64 `json:"createdAt,omitempty"`
	// UpdatedAt is Unix milliseconds.
	UpdatedAt int64 `json:"updatedAt,omitempty"`
}

// EnvironmentFiles is the files object of an [Environment]: the source's size.
// It is not [EnvironmentFileList], which lists the files themselves.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type EnvironmentFiles struct {
	// Count is how many files the source holds.
	Count int `json:"count,omitempty"`
	// Bytes is their total size.
	Bytes int64 `json:"bytes,omitempty"`
}

// EnvironmentDeclared is the declared object of an [Environment]: the packages
// the owner declared, per manager, which the build installs beside the
// project's own manifests.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type EnvironmentDeclared struct {
	// Pip are pip specs, written "moviepy==2.1.1".
	Pip []DeclaredPackage `json:"pip,omitempty"`
	// Npm are npm specs, written "sharp@0.33.5".
	Npm []DeclaredPackage `json:"npm,omitempty"`
	// Apt are apt package names, written "ffmpeg".
	Apt []DeclaredPackage `json:"apt,omitempty"`
}

// EnvironmentRuntime is the runtime object of an [Environment]: the
// interpreter its builds use. It is not [EnvironmentRuntimes], which is what
// this server can build with.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type EnvironmentRuntime struct {
	// Python is the interpreter version, such as "3.12": one of
	// [EnvironmentRuntimes].Python, or empty for the server's default.
	Python string `json:"python,omitempty"`
}

// DeclaredPackage is one package an environment's owner declared: the spec as
// written, and the name and version parsed from it.
type DeclaredPackage struct {
	// Spec is the spec as written: "moviepy==2.1.1", "sharp@0.33.5",
	// "ffmpeg".
	Spec string `json:"spec"`
	// Name is the package name parsed from Spec.
	Name string `json:"name,omitempty"`
	// Version is the version parsed from Spec.
	Version string `json:"version,omitempty"`
}

// EnvironmentPackage is one package a build installed, as its package manager
// reports it.
type EnvironmentPackage struct {
	// Manager is the package manager. "pip" and "npm" are the schema's
	// examples, not an enum.
	Manager string `json:"manager"`
	// Name is the package's name.
	Name string `json:"name"`
	// Version is the installed version.
	Version string `json:"version,omitempty"`
}

// EnvironmentList is what GET /v1/environments answers: the environments of
// the caller's own scope. Environments are scoped as harnesses are, and a
// harness may name only an environment of its own scope.
type EnvironmentList struct {
	// Environments are the environments, each as [Environment] describes it.
	Environments []Environment `json:"environments"`
}

// EnvironmentCreate is the body of an environment create or update: POST
// /v1/environments, and PUT /v1/environments/{id}.
type EnvironmentCreate struct {
	// Name must start with a letter or digit. The slug derives from it at
	// creation and stays fixed after.
	Name string `json:"name"`
	// Description says what the project is.
	Description string `json:"description,omitempty"`
	// Entry is how the project is run, in the owner's words.
	Entry string `json:"entry,omitempty"`
	// Packages declares packages per manager, as spec strings. Omitted on
	// update means unchanged.
	Packages *EnvironmentCreatePackages `json:"packages,omitempty"`
	// Runtime picks the interpreter builds use; [EnvironmentRuntimes] says
	// what this server has.
	Runtime *EnvironmentCreateRuntime `json:"runtime,omitempty"`
}

// EnvironmentCreatePackages is the packages object of an [EnvironmentCreate]:
// declared packages per manager, as spec strings.
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type EnvironmentCreatePackages struct {
	// Pip are pip specs: "moviepy==2.1.1".
	Pip []string `json:"pip,omitempty"`
	// Npm are npm specs: "sharp@0.33.5".
	Npm []string `json:"npm,omitempty"`
	// Apt are apt package names: "ffmpeg".
	Apt []string `json:"apt,omitempty"`
}

// EnvironmentCreateRuntime is the runtime object of an [EnvironmentCreate].
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type EnvironmentCreateRuntime struct {
	// Python is the interpreter version a build makes the virtual environment
	// with.
	Python string `json:"python,omitempty"`
}

// EnvironmentFileEntry is one file or directory in an environment's source.
type EnvironmentFileEntry struct {
	// Path is relative to the environment's root.
	Path string `json:"path"`
	// Dir is true for a directory.
	Dir bool `json:"dir"`
	// Bytes is the file's size.
	Bytes int64 `json:"bytes,omitempty"`
	// Mtime is the modification time, in Unix seconds.
	Mtime int64 `json:"mtime,omitempty"`
}

// EnvironmentFileList is what GET /v1/environments/{id}/files answers: the
// source's tree, every file and directory, with sizes.
type EnvironmentFileList struct {
	// Entries are the tree's files and directories.
	Entries []EnvironmentFileEntry `json:"entries"`
	// Count is how many files the tree holds, not counting directories.
	Count int `json:"count,omitempty"`
	// Bytes is their total size.
	Bytes int64 `json:"bytes,omitempty"`
}

// EnvironmentImport is the JSON form of POST /v1/environments/{id}/import: a
// git repository to import.
//
// The other form is the archive itself as the request body — a zip or a tar,
// under any content type but application/json — and has no type here because
// it is not a JSON document.
type EnvironmentImport struct {
	// Git names the repository.
	Git *EnvironmentImportGit `json:"git,omitempty"`
	// Replace clears the source before importing; without it, the import
	// lands over what is there.
	Replace bool `json:"replace,omitempty"`
}

// EnvironmentImportGit is the git object of an [EnvironmentImport].
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type EnvironmentImportGit struct {
	// URL is the repository's address.
	URL string `json:"url"`
	// Ref is a branch or tag; the default branch when omitted.
	Ref string `json:"ref,omitempty"`
}

// EnvironmentImportResult is what an import answers.
//
// The tree lands as it was in the archive or repository, except that a single
// directory wrapping everything is stripped, so the project's root is the
// environment's root.
type EnvironmentImportResult struct {
	// Written is how many members were written.
	Written int `json:"written,omitempty"`
	// Skipped is how many members were dropped because they must not land:
	// links, and paths that escape the root.
	Skipped int `json:"skipped,omitempty"`
	// Count is a file count the schema does not describe further.
	// [Environment].Files uses the same name for the source's file count.
	Count int `json:"count,omitempty"`
	// Bytes is a size the schema does not describe further.
	// [Environment].Files uses the same name for the source's total size.
	Bytes int64 `json:"bytes,omitempty"`
}

// EnvironmentBuild is one build's record, as POST
// /v1/environments/{id}/build and GET /v1/environments/{id}/builds/{version}
// answer it.
//
// A server writes the record as steps end, not only at the end of the build,
// so a client can show progress rather than a spinner. One build runs at a
// time per environment, and a failed build changes nothing: the previous
// active version stays active.
type EnvironmentBuild struct {
	// ID is the build's id.
	ID string `json:"id"`
	// Object is always "environment.build", and is omitted when unset for the
	// reason [Session].Object is.
	Object string `json:"object,omitempty"`
	// Version is the version this build makes.
	Version int `json:"version"`
	// Status is "building", then "ready" or "failed".
	Status string `json:"status"`
	// StartedAt is when the build started. The schema gives no unit; the
	// chapter's examples are Unix seconds, where [Environment].CreatedAt is
	// milliseconds.
	StartedAt *int64 `json:"started_at,omitempty"`
	// FinishedAt is when the build finished, in StartedAt's unit.
	FinishedAt *int64 `json:"finished_at,omitempty"`
	// Error is the failure's reason, in words.
	Error string `json:"error,omitempty"`
	// Stage is the step a running build is on — on the reference server,
	// "copying files", "python packages", "node packages", "system packages",
	// "setup.sh", "finishing" — and empty once it ended.
	Stage string `json:"stage,omitempty"`
	// Log is the installers' own output, capped by the server, and the log so
	// far while the build runs.
	Log string `json:"log,omitempty"`
	// Packages are what the build installed.
	Packages []EnvironmentPackage `json:"packages,omitempty"`
	// Files is the build's file count.
	Files int `json:"files,omitempty"`
	// Bytes is the build's size.
	Bytes int64 `json:"bytes,omitempty"`
}

// EnvironmentVersion is one build of an environment, as [Environment].Versions
// lists it.
//
// A version that never finished cannot be activated. Rolling back is
// activating an earlier finished one; nothing is rebuilt.
type EnvironmentVersion struct {
	// Version counts from 1.
	Version int `json:"version"`
	// Status is "building", "ready", "failed" or "unknown".
	Status string `json:"status"`
	// StartedAt is when the build started, in the unit
	// [EnvironmentBuild].StartedAt uses.
	StartedAt *int64 `json:"started_at,omitempty"`
	// FinishedAt is when the build finished.
	FinishedAt *int64 `json:"finished_at,omitempty"`
	// Error is the failure's reason, in words.
	Error string `json:"error,omitempty"`
	// Files is the version's file count.
	Files int `json:"files,omitempty"`
	// Bytes is the version's size.
	Bytes int64 `json:"bytes,omitempty"`
	// Packages is how many packages the build installed: a count here, where
	// [EnvironmentBuild].Packages lists them.
	Packages int `json:"packages,omitempty"`
}

// EnvironmentPackageCheck is what GET /v1/environments/packages/check answers:
// what a manager's registry says about a spec, before any build.
//
// The route is optional. A client that offers it can refuse a typo where it is
// typed instead of failing a build minutes later; a client MUST NOT require
// it, and a server without it answers 404.
type EnvironmentPackageCheck struct {
	// Object is always "environment.package", and is omitted when unset for
	// the reason [Session].Object is.
	Object string `json:"object,omitempty"`
	// Manager is "pip", "npm" or "apt".
	Manager string `json:"manager"`
	// Name is the package's name.
	Name string `json:"name"`
	// Spec is the spec asked about.
	Spec string `json:"spec"`

	// Exists is whether the registry has the name, and null when the registry
	// could not be asked. Required and nullable, so it is a pointer without
	// omitempty: null is an answer here, not an absence.
	Exists *bool `json:"exists"`

	// Latest is the newest version the registry has.
	Latest string `json:"latest,omitempty"`
	// Version is the exact pin when it is published; empty otherwise.
	Version string `json:"version,omitempty"`
	// Error says in words why the spec was refused, or why the registry could
	// not be asked.
	Error string `json:"error,omitempty"`
}

// EnvironmentRuntimes is what GET /v1/environments/runtimes answers: what a
// build can be made with on this server, and nothing that is not there.
type EnvironmentRuntimes struct {
	// Python lists the Python minor versions a build can use, such as "3.12".
	Python []string `json:"python,omitempty"`
	// Node lists the Node major versions, such as "22".
	Node []string `json:"node,omitempty"`
	// OS is the operating system builds run on.
	OS *EnvironmentRuntimesOS `json:"os,omitempty"`
	// Apt is whether apt packages can be declared here.
	Apt bool `json:"apt,omitempty"`
}

// EnvironmentRuntimesOS is the os object of an [EnvironmentRuntimes].
//
// The schema declares this inline rather than as one of its named objects, so
// the name is this package's rather than the protocol's.
type EnvironmentRuntimesOS struct {
	// Name is the operating system's name.
	Name string `json:"name,omitempty"`
	// Version is its version.
	Version string `json:"version,omitempty"`
}
