// Package wfdir owns the on-disk shape of a synced folder — a workflow's or a
// data app's: what is committed to the customer's git (ronja.json), what is
// purely local sync bookkeeping (.ronja/state.json), and which local files are
// candidates for sync at all.
//
// The two kinds share this whole model because they ARE the same shape: a
// feature-owned resource whose content is a set of source files under a
// per-user draft/commit lifecycle, with identical server-side path rules. What
// differs is carried by Kind, and by the two kind-specific manifest blocks
// (Parameters for a workflow, Access for a data app). The package name predates
// data apps and is left alone rather than churning every import.
//
// The split is the whole design, and it is a THREE-way one: what a human
// decided, what a deploy recorded, and what belongs to one person.
//
//   - ronja.json describes the RESOURCE — its title, its entrypoint, its
//     parameters — plus the STACKS it deploys to: named environments, each
//     saying where it points and which feature its resources live in. Every one
//     of those is a decision somebody made, which is what a pull request is
//     about. Committed, human-edited.
//   - ronja.lock.json is what the deploys DISCOVERED: the row ids they created
//     and the live fingerprints they last agreed with, per stack. Committed too
//     — that is what finally gives a fresh CI checkout a baseline — but
//     machine-owned and expected to churn.
//   - .ronja/state.json is this CHECKOUT's per-USER baseline: which draft is
//     mine and what did I last write into it. Drafts are per-user, so a
//     colleague cloning the repo must not inherit someone else's — hence never
//     committed, and hence clone/init drop a .ronja/.gitignore that excludes the
//     whole directory rather than trusting anyone to add it.
//
// A folder written before stacks existed keeps its instances[] list, ids and
// all, and no push rewrites it into the new shape: see Manifest.FormatVersion
// and SaveLock for how "v1 stays v1" is actually enforced rather than intended.
//
// Nothing here talks to the network, and the only non-stdlib import is
// internal/config — for NormalizeURL alone, because the manifest's per-instance
// keys have to fold exactly the way the credential store's do or the same
// instance ends up spelled two ways. That keeps the folder model unit-testable
// without a server.
package wfdir

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The folder's fixed filenames.
const (
	// ManifestName is the committed manifest at the folder root.
	ManifestName = "ronja.json"
	// LockName is the committed, machine-owned STATE file beside it. Committed,
	// deliberately: it is what gives a fresh CI checkout a baseline at all. See
	// Lock.
	LockName = "ronja.lock.json"
	// StateDirName holds everything local-only.
	StateDirName = ".ronja"
	// StateFileName is the sync baseline inside StateDirName.
	StateFileName = "state.json"
	// GitignoreName is written inside StateDirName with "*" in it, so the
	// baseline cannot be committed by accident.
	GitignoreName = ".gitignore"
)

// The manifest kinds this CLI understands. An unknown value is refused rather
// than ignored: the folder types are different resources with different
// semantics, and a command that pushed one's files into the other would be
// actively destructive.
const (
	KindWorkflow = "workflow"
	KindDataApp  = "dataapp"
	// KindPipeline is a folder of derived-table SQL files. Unlike the other two
	// it binds MANY resources — one table per .sql file — which is why Binding
	// carries a Tables map and why the single-id helpers refuse this kind rather
	// than answering with a workflow's field.
	KindPipeline = "pipeline"
	// KindModule is a folder of shared Python package sources — the `{{ module }}`
	// library a workflow imports instead of copying helper files between folders.
	//
	// Shaped exactly like a workflow folder (one resource, source files, a
	// per-user draft/commit lifecycle) minus the two things a workflow has and a
	// library does not: an entrypoint and anything runnable.
	KindModule = "module"

	// KindAutomation is a folder of automation .json files, one per automation.
	// Many-resource like KindPipeline, and refused by the single-id helpers for
	// the same reason.
	KindAutomation = "automation"

	// KindAgent is a folder of Saved Agents: per Agent a `<name>.json` settings
	// file and a `<name>.md` prompt beside it. Many-resource, keyed by the
	// settings file, like KindAutomation.
	KindAgent = "agent"
)

// Kind is the resource a synced folder describes, plus the rules that differ
// between them.
//
// A single VALUE rather than a handful of parameters, because these rules have
// to travel TOGETHER. If Enumerate decides a path is not syncable while
// CheckLocalPaths thinks it is, the folder ends up with a baseline claiming a
// file is on disk that the walk will never see again — `status` invents a
// deletion and the next push acts on it by deleting the file server-side. One
// Kind threaded through every entry point makes that mismatch unrepresentable,
// where "remember to pass the same exclusion list to both" would not.
type Kind struct {
	// Name is the manifest's `kind` value, and the default directory name when a
	// title slugifies to nothing.
	Name string
	// Label is how the kind is spoken about in messages: "workflow", "data app".
	Label string
	// Command is the CLI command group that drives folders of this kind —
	// "ronja wf", "ronja app", "ronja pipeline".
	//
	// It lives ON the Kind rather than in a lookup beside it because it was
	// previously spelled twice: once in this package (for LoadManifest's
	// wrong-kind refusal, which names the command that WOULD work) and once in
	// internal/commands (for "run this inside a folder created by …"). Both were
	// binary if/else on KindDataApp, so a third kind would have been routed to
	// `ronja wf` by BOTH of them — silently, in exactly the messages a lost
	// caller reads. Declared here, a new kind cannot be added without answering
	// the question.
	Command string
	// DefaultEntrypoint matches the server's own default for a new resource of
	// this kind. EMPTY is a legitimate value (a pipeline folder has no
	// entrypoint at all): LoadManifest falls back to it, so an empty default
	// simply leaves Manifest.Entrypoint empty.
	DefaultEntrypoint string
	// SkipDirs are directory names this kind never syncs, on top of the dot-name
	// rule every folder shares. Matched by SEGMENT at any depth.
	//
	// Empty for workflows: a Python folder has no conventional build output, and
	// excluding a directory nobody has would only be a rule to trip over. A data
	// app is a TSX folder, where node_modules/ and dist/ are ordinary — and where
	// their absence from this list is expensive: they would count against the
	// organization's limit on an app's files, and the refusal names no file.
	SkipDirs []string
	// SyncExt, when non-empty, is the ONE file extension a folder of this kind
	// synchronises; every other file in it is ignored, silently, so the folder
	// can be an ordinary repo directory.
	//
	// It lives on the Kind — beside SkipDirs and for the same reason — because
	// this is a rule Enumerate and CheckLocalPaths must answer IDENTICALLY: a
	// walk that drops a path the baseline keeps produces a baseline claiming a
	// file no later walk will see, which status reports as a deletion and a push
	// acts on. Threaded as one value, that mismatch is unrepresentable. See
	// NotSyncable, which is where both sides read it.
	SyncExt string
}

var (
	// WorkflowKind is a Python workflow folder, and the kind every workflow
	// command opens a folder as; Kind.ForManifest narrows it to WorkflowJSKind
	// once the manifest says the folder is JavaScript.
	WorkflowKind = Kind{
		Name:              KindWorkflow,
		Label:             "workflow",
		Command:           "ronja wf",
		DefaultEntrypoint: "main.py",
	}
	// WorkflowJSKind is a JavaScript workflow folder. The same manifest kind as
	// WorkflowKind — the language is a property of the workflow, not a second
	// folder type — plus the directories a Node project grows, for DataAppKind's
	// reason: node_modules/ alone is thousands of files the server would refuse
	// late, by count.
	WorkflowJSKind = Kind{
		Name:              KindWorkflow,
		Label:             "workflow",
		Command:           "ronja wf",
		DefaultEntrypoint: "main.js",
		SkipDirs:          []string{"node_modules", "dist", "build"},
	}
	// DataAppKind is a data-app folder.
	//
	// The entrypoint is the server's fixed default AND its only value: a data
	// app's entrypoint is stamped at create and rdataapp.Patch carries no field
	// to change it, so unlike a workflow's this is not a preference the manifest
	// can move.
	DataAppKind = Kind{
		Name:              KindDataApp,
		Label:             "data app",
		Command:           "ronja app",
		DefaultEntrypoint: "App.tsx",
		SkipDirs:          []string{"node_modules", "dist", "build"},
	}
	// PipelineKind is a folder of derived-table SQL files.
	//
	// No entrypoint: the other two kinds have ONE file the server runs, while a
	// pipeline folder is a SET of tables with no distinguished member — so the
	// concept has nothing to name here. Empty is carried deliberately rather
	// than defaulted to something harmless, because "" is what LoadManifest
	// falls back to and what SaveManifest round-trips.
	//
	// No SkipDirs, because SyncExt already covers what they would: a folder that
	// syncs `.sql` and nothing else has no reason to name node_modules/ or
	// venv/ — their contents are ruled out by extension, before anything is read
	// off disk.
	PipelineKind = Kind{
		Name:    KindPipeline,
		Label:   "pipeline",
		Command: "ronja pipeline",
		SyncExt: ".sql",
	}
	// ModuleKind is a folder of shared Python package sources.
	//
	// No entrypoint, for the reason PipelineKind has none and a different one: a
	// pipeline folder has no DISTINGUISHED member, while a module has no
	// runnable member at all. `import <name>` resolves through `__init__.py`,
	// which is seeded server-side at create and is a file like any other here —
	// naming it as an entrypoint would invite `ronja module` to grow a run verb
	// for something that is not a program.
	//
	// SyncExt is `.py` because the SERVER accepts nothing else (V1, plan §3.9):
	// a module is a Python package, and the runtime's own module-name grammar
	// mangles a non-.py path (`data.csv` is written as `data/csv.py`). Declaring
	// it here means a README or a fixture in the folder is skipped locally
	// rather than PUT and refused mid-push — and, because SyncExt is threaded
	// through NotSyncable, both Enumerate and CheckLocalPaths answer the same
	// way, which is what stops a `.md` file the server somehow holds from being
	// written once and then read as a local deletion.
	//
	// No SkipDirs, matching PipelineKind: a folder that syncs `.py` and nothing
	// else already rules out node_modules/ and dist/ by extension, and a
	// Python-shaped folder's venv/ is a dot-name or full of non-.py files.
	// ⚠️ `__pycache__/` is NOT excluded by name, and does not need to be — its
	// contents are `.pyc`, which SyncExt drops.
	ModuleKind = Kind{
		Name:    KindModule,
		Label:   "module",
		Command: "ronja module",
		SyncExt: ".py",
	}

	// AutomationKind is a folder of automation files — one .json per automation,
	// each the curated (trigger, action) shape the create/update bodies take.
	//
	// No entrypoint, for PipelineKind's reason exactly: a folder of automations
	// is a SET with no distinguished member, so there is nothing for the concept
	// to name. Empty is carried deliberately rather than defaulted.
	//
	// SkipDirs is REQUIRED here, and the contrast with PipelineKind is the
	// point: a pipeline gets away without one because `.sql` is an extension
	// nothing else in a repository carries, so node_modules/ and dist/ are ruled
	// out by SyncExt before anything is read. `.json` is the opposite — a
	// JavaScript dependency tree is MADE of it. Enumerate prunes by DIRECTORY
	// (StructuralExclusion) and only then by extension, so without this list an
	// automation folder living anywhere in a JS repository walks the entire
	// dependency tree and offers every package.json in it as an automation to
	// push. Same three names DataAppKind carries, for the same reason.
	//
	// ⚠️ SyncExt ".json" is safe ONLY because StructuralExclusion refuses
	// ronja.json, ronja.lock.json and .ronja/ BEFORE NotSyncable consults the
	// extension. Without that ordering this folder would push its own manifest
	// and its own recorded state into the customer's automations, and a later
	// read-back would write the server's stale copy over the real lock file. The
	// ordering is pinned by TestAutomationFolderNeverSyncsItsOwnMachinery.
	AutomationKind = Kind{
		Name:     KindAutomation,
		Label:    "automation",
		Command:  "ronja automation",
		SkipDirs: []string{"node_modules", "dist", "build"},
		SyncExt:  ".json",
	}

	// AgentKind is a folder of Saved Agents. Its rows are the .json settings
	// files; each one's prompt is the .md file of the same stem, read beside it
	// (the commands package pairs them), so SyncExt stays the address's
	// extension. SkipDirs for AutomationKind's reason.
	//
	// Command is `ronja sync`: an Agent has no command group of its own, and
	// `ronja sync pull` is its pull. Every message that would name another verb
	// of a kind's group says the Agent's own remedy instead.
	AgentKind = Kind{
		Name:     KindAgent,
		Label:    "Agent",
		Command:  "ronja sync",
		SkipDirs: []string{"node_modules", "dist", "build"},
		SyncExt:  ".json",
	}
)

// The workflow languages a folder may declare. An ABSENT `language` is python,
// on every manifest and every instance.
const (
	LanguagePython = "python"
	LanguageJS     = "js"
)

// LabelWithArticle is Label after its indefinite article: "a workflow", "an
// Agent".
func (k Kind) LabelWithArticle() string { return WithArticle(k.Label) }

// WithArticle is a noun after its indefinite article: "a table", "an agent".
func WithArticle(noun string) string {
	if noun != "" && strings.ContainsRune("AEIOUaeiou", rune(noun[0])) {
		return "an " + noun
	}
	return "a " + noun
}

// ForManifest is the kind a folder of this kind is synced as once its manifest
// is known: a workflow manifest declaring js is WorkflowJSKind, and everything
// else is k unchanged.
//
// Every workflow command opens a folder as WorkflowKind, because the language is
// in the file being opened; the narrowing has to happen before anything
// enumerates, or a JavaScript folder pushes its node_modules/.
func (k Kind) ForManifest(m *Manifest) Kind {
	if k.Name == KindWorkflow && m != nil && m.IsJS() {
		return WorkflowJSKind
	}
	return k
}

// IsJSSource reports whether path is a file a JavaScript workflow can run as
// its entrypoint. The suffix is matched case-sensitively, as the server does:
// main.JS is a different file, which it refuses as an entrypoint.
func IsJSSource(path string) bool {
	return strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".mjs")
}

// The workflow runtime versions a folder may declare.
//
// RuntimeDefault is the runtime a folder may still DECLARE, and its behaviour is
// frozen: v1 runs stay bit-identical. It is NOT what a workflow gets when the
// create body says nothing — that is the instance's create default, which GET
// /workflow/defaults names. It stays the value an ABSENT
// `runtime` key means to THIS CLI (see Manifest.RuntimeVersion), which is a
// separate question from what the server stamps. RuntimeDurable journals
// every @tools.step result, which is what makes a failed run resumable.
// RuntimeQuery is a SUPERSET of Durable: it keeps the journal and additionally
// withholds every table credential from the container, so the workflow's code
// reads a Ronja table only through tools.query.
//
// Runtime 1 and 2 are RETIRED on the instance: nothing new is created on them
// and 1 → 2 is refused, so a push creates or raises only to a runtime above them
// (see RetiredRuntime). A folder still DECLARING 1 or 2 stays loadable all the
// same — `wf clone` of a legacy workflow records its true runtime, and that
// folder keeps pushing files to the workflow's draft. RuntimeDefault keeps its
// name and its value because it is still what an ABSENT key means to a folder
// this CLI opens, which is a fact about old folders, not a recommendation.
//
// Listed rather than range-checked, because the CLI has to refuse a value it
// does not know: the manifest is committed, and a folder declaring a runtime the
// instance has never heard of would create a workflow whose runtime nobody can
// name — discovered at the first run, not at the push. That refusal is
// ValidRuntime, and LoadManifest applies it to every folder it opens.
//
// RuntimeMain (4) is a runtime whose meaning is the instance's to say; the CLI
// models it as Durable, like 3.
const (
	RuntimeDefault = 1
	RuntimeDurable = 2
	RuntimeQuery   = 3
	RuntimeMain    = 4
)

// ValidRuntime reports whether n is a runtime this CLI knows how to declare.
//
// Zero is valid: a manifest may simply not mention a runtime, and the push that
// creates its workflow pins the instance's default. Everything else is refused
// at load, so a hand-edited `"runtime": 5` fails at the push that would have
// created it rather than at the first unattended run.
func ValidRuntime(n int) bool {
	return n == 0 || n == RuntimeDefault || n == RuntimeDurable || n == RuntimeQuery || n == RuntimeMain
}

// CreatableRuntime reports whether a new workflow may be created on n: a runtime
// this CLI knows that is not retired. Zero is not creatable — it names nothing.
func CreatableRuntime(n int) bool {
	return n != 0 && ValidRuntime(n) && !RetiredRuntime(n)
}

// RetiredRuntime reports whether n is runtime 1 or 2, which an instance no
// longer creates a workflow on or raises one to. Zero is not retired: it is a
// folder that declares nothing, and the instance then creates on its default,
// which `wf init` and the first push pin.
func RetiredRuntime(n int) bool {
	return n == RuntimeDefault || n == RuntimeDurable
}

// Runtimes is every runtime a folder may declare, for the messages that have to
// list them. Derived from the constants so another cannot be added to one
// without the other.
var Runtimes = []int{RuntimeDefault, RuntimeDurable, RuntimeQuery, RuntimeMain}

// JoinInts renders a list of runtimes for a message — "1, 2, 3 or 4". The one
// rendering every message listing runtimes uses (the refusal at load, the hint
// under an instance's runtime refusal), so a reader who sees two of them never
// has to wonder whether they are the same list.
func JoinInts(ns []int) string {
	parts := make([]string, 0, len(ns))
	for _, n := range ns {
		parts = append(parts, strconv.Itoa(n))
	}
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	default:
		return strings.Join(parts[:len(parts)-1], ", ") + " or " + parts[len(parts)-1]
	}
}

// DefaultEntrypoint matches the server's own default for a new workflow.
//
// Retained as a package-level constant because it is what `wf init` writes and
// what a manifest missing an entrypoint falls back to; new code should prefer
// Kind.DefaultEntrypoint.
const DefaultEntrypoint = "main.py"

// ManifestPath and StatePath locate the two files inside a folder root.
//
// Both are pure joins, for naming a path in a message. Anything that WRITES
// inside StateDirName goes through StateDir instead.
func ManifestPath(root string) string { return filepath.Join(root, ManifestName) }
func StatePath(root string) string    { return filepath.Join(root, StateDirName, StateFileName) }

// ModuleInitName is the file that makes a MODULE folder an importable Python
// package, and ModuleInitPath locates it.
//
// It lives here rather than beside the module commands because two packages
// need the same answer: the commands seed it and refuse to push a folder
// without one, and this package has to know it is a name no exclusion rule may
// ever drop. It is an ordinary `.py` file, so SyncExt keeps it — the constant
// exists so nobody has to spell "__init__.py" in two places and get one of them
// wrong.
const ModuleInitName = "__init__.py"

func ModuleInitPath(root string) string { return filepath.Join(root, ModuleInitName) }

// StateDir locates the folder's local-only state directory — or a path inside
// it, when sub is given — and refuses one a symlink puts OUTSIDE root.
//
// Everything under .ronja/ is written, overwritten and (for `app test`'s
// artefacts) deleted by the CLI at paths the CLI itself chose, not ones anybody
// typed. A folder is an ordinary git checkout, so `.ronja` — or any component
// under it — can arrive as a COMMITTED SYMLINK, and following one hands whoever
// wrote that repository the ability to point this CLI's writes and its deletes
// at any path on the machine running it.
//
// The check resolves the longest EXISTING prefix of the path and asserts the
// result is still inside root. Resolving the LEAF alone is not enough, which is
// the bug this replaced: os.Lstat follows every component before the last, so a
// link at `.ronja` itself answered "not a symlink" for `.ronja/test` and the
// guard passed. Components that do not exist yet cannot be links; they are the
// caller's to create. Both sides are resolved, because root itself routinely
// arrives through one (/var → /private/var on macOS, and every t.TempDir).
func StateDir(root string, sub ...string) (string, error) {
	dir := filepath.Join(append([]string{root, StateDirName}, sub...)...)
	realRoot, err := resolveExistingPrefix(root)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", root, err)
	}
	real, err := resolveExistingPrefix(dir)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", dir, err)
	}
	if !underPath(realRoot, real) {
		return "", fmt.Errorf("%s is reached through a symlink that leaves the folder — it resolves to %s, so writing there would put files, and delete files, somewhere else entirely.\n  Remove the symlink to continue", dir, real)
	}
	return dir, nil
}

// resolveExistingPrefix resolves path's symlinks as far as path exists, then
// re-attaches whatever is not there yet.
//
// filepath.EvalSymlinks fails outright on a path whose last components are
// missing, which is the ordinary case here — the state directory is often
// created by the very command asking about it.
func resolveExistingPrefix(path string) (string, error) {
	cur := filepath.Clean(path)
	rest := ""
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			if rest == "" {
				return resolved, nil
			}
			return filepath.Join(resolved, rest), nil
		}
		// Only a MISSING component is walked past. Anything else (a file where a
		// directory should be, a permission failure) is reported rather than
		// stepped over, since it means the answer is unknown rather than "not
		// there yet".
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// underPath reports whether path is root itself or something inside it.
func underPath(root, path string) bool {
	if path == root {
		return true
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Hash is the content fingerprint used everywhere in this package: sha256 over
// the raw bytes, lowercase hex. ⚠️ It must stay byte-identical to the server's
// rworkflow.ContentSHA256: push sends these as baseSha256 preconditions, so any
// drift answers every push with a 409. It takes a []byte because both sides
// hash BYTES, never characters.
func Hash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// HashString fingerprints content that arrived as a string (i.e. from the API).
func HashString(body string) string { return Hash([]byte(body)) }

// writeAtomic writes a file via a temp file in the same directory plus a
// rename, so an interrupted write cannot leave a half-written manifest or
// baseline that the next command refuses to parse.
//
// Unlike config.Save this deliberately does NOT fsync. The credential store
// fsyncs because a lost token is unrecoverable — it was displayed nowhere and
// exists only on that disk. Everything here is recoverable: the manifest is in
// the user's git, and a lost baseline is re-derived by the next clone or push.
// Paying for durability we do not need would only make every command slower.
func writeAtomic(path string, body []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename succeeds

	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

// Slug turns a title into a directory name: lowercase, ASCII alphanumerics and
// dashes, no runs of dashes, no leading or trailing dash.
//
// Used only to pick a default clone directory, so a title made entirely of
// characters this drops (an emoji, a non-Latin script) must still produce
// something — fallback — rather than an empty path.
func Slug(title, fallback string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(title)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return fallback
	}
	// Directory names have their own limits, and a 400-character title is a
	// plausible thing for a human to write.
	if len(slug) > 60 {
		slug = strings.Trim(slug[:60], "-")
	}
	if slug == "" {
		return fallback
	}
	return slug
}

// FileSlug turns a resource's NAME into a filename stem. It is Slug plus two
// rules: an underscore survives, and so does CASE.
//
// The two are deliberately separate functions rather than one with a flag,
// because they name different things and only one of them round-trips. Slug
// names a clone DIRECTORY — a local choice, made once, that nothing compares
// against later. FileSlug names a file inside a folder that lives in the
// customer's git, and that file's stem is also the table's display name, so the
// name goes out and has to come back the same way. Folding `_` into `-` broke
// exactly that loop: an author writing orders_clean.sql got orders-clean.sql
// back from `pipeline clone`, which is a second file for one table and a
// phantom deletion the moment either is pushed.
//
// Everything outside [a-z0-9_-] becomes a separator, and a literal `-` is
// treated as one too rather than as an allowed character — so runs collapse
// ("Sales / Revenue" and "sales---revenue" both give one dash) exactly as they
// do in Slug. Underscores are NOT collapsed: they are content here, and
// orders__clean is a filename somebody typed on purpose.
//
// Only dashes are trimmed from the ends, not underscores. A leading `_` is a
// real naming convention for staging tables, and stripping it would be this
// same round-trip bug in a smaller font.
//
// Case survives for that same round trip, and it is the last place the loop
// folded: a table named `Orders` came back as orders.sql, so the file git was
// already tracking as Orders.sql became a SECOND file for one table — visible
// only on a case-SENSITIVE filesystem, which is where CI runs. Collisions are
// still resolved case-INSENSITIVELY by uniqueSQLPath, because `Orders` and
// `orders` are one file on macOS and Windows.
func FileSlug(name, fallback string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.TrimSpace(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return fallback
	}
	// The same cap Slug applies, and for the same reason: a 400-character table
	// name is a plausible thing for a human to write, and a filename is not the
	// place to find out what the filesystem's limit is.
	if len(slug) > 60 {
		slug = strings.Trim(slug[:60], "-")
	}
	if slug == "" {
		return fallback
	}
	return slug
}
