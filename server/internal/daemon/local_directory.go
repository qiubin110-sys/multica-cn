package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// localDirectoryResourceType is the project_resource discriminator the daemon
// looks for when deciding whether a task should run against an existing
// user directory rather than a fresh git worktree. Mirrors the server-side
// constant — keep in sync if the type string is ever renamed.
const localDirectoryResourceType = "local_directory"

// Execution modes for local_directory resources. Mirrors the server-side
// constants in handler/project_resource.go — keep in sync. An absent or empty
// value means in_place, so resources created before worktree mode existed keep
// their original behavior.
const (
	localDirectoryModeInPlace  = "in_place"
	localDirectoryModeWorktree = "worktree"
)

// localDirectoryRef mirrors the server-side ref shape for local_directory
// project resources. Defined locally so the daemon does not have to import
// the server handler package.
type localDirectoryRef struct {
	LocalPath     string `json:"local_path"`
	DaemonID      string `json:"daemon_id"`
	Label         string `json:"label,omitempty"`
	ExecutionMode string `json:"execution_mode,omitempty"`
}

// localDirectoryAssignment is the resolved view of a task's local_directory
// resource: the absolute path the daemon will use as the agent's workdir,
// plus the underlying ref for callers that still need the raw label / daemon
// id (validation log messages, mostly). RealPath is the symlink-resolved
// absolute path; the path mutex keys on it so two different routes to the
// same directory are serialised.
type localDirectoryAssignment struct {
	Ref      localDirectoryRef
	AbsPath  string // user-provided path, cleaned but not symlink-resolved
	RealPath string // canonical key for the path mutex
	// AgentHome is true when this assignment is the daemon-managed persistent
	// workspace of one agent rather than a project local_directory resource.
	// Such a workspace is still in-place and takes the per-path lock, but its
	// task env root is disposable and must remain eligible for GC.
	AgentHome bool
	// SharedIssue is true when this assignment is the daemon-managed durable
	// workspace shared by every collaborator on one issue.
	SharedIssue bool
	// LeaderWorkspace is true when this assignment is the per-issue durable
	// coordination workspace for squad leaders, isolated from the workers'
	// shared workspace so leader turns never queue behind worker path locks.
	LeaderWorkspace bool
}

// UsesWorktree reports whether this assignment runs each task in its own git
// worktree instead of in the user's directory. Worktree tasks skip the per-path
// mutex entirely — that is the whole point of the mode — so every caller that
// serialises, cleans up sidecars, or exempts the env root from GC must branch
// on this rather than on "is there a local_directory assignment at all".
func (a *localDirectoryAssignment) UsesWorktree() bool {
	return a != nil && strings.TrimSpace(a.Ref.ExecutionMode) == localDirectoryModeWorktree
}

// DisplayName is the human-facing name for this directory, safe to render in
// UI. It is deliberately NOT the absolute path: the wait reason built from it
// is stored server-side and pushed to every client on the session, and a chip
// in a chat transcript ends up in screen shares and screenshots. Absolute
// paths carry the account name, which is why handler.relativeWorkDir exists
// for the sibling work_dir chip; this is the same contract for the same reason.
//
// The resource's own label wins when the user set one — that is the name they
// chose for this directory. Otherwise the basename, which is what distinguishes
// sibling checkouts ("NuvioTV" vs "multica") without naming their parent.
func (a *localDirectoryAssignment) DisplayName() string {
	if a == nil {
		return ""
	}
	if label := strings.TrimSpace(a.Ref.Label); label != "" {
		return label
	}
	return filepath.Base(a.AbsPath)
}

// ValidateExecutionMode rejects a mode this daemon does not implement.
//
// Falling back to in_place would be the wrong direction, even though it is the
// older and more conservative code path. execution_mode is how a user asks for
// ISOLATION, not merely for concurrency: silently running in_place instead
// would let the agent edit the working copy the user explicitly asked it to
// stay out of. Losing concurrency is a nuisance; ignoring a request to not
// touch someone's files is a broken promise. So an unrecognised mode fails the
// task with a message naming the version skew.
func (a *localDirectoryAssignment) ValidateExecutionMode() error {
	if a == nil {
		return nil
	}
	switch strings.TrimSpace(a.Ref.ExecutionMode) {
	case "", localDirectoryModeInPlace, localDirectoryModeWorktree:
		return nil
	default:
		return fmt.Errorf(
			"local_directory: this daemon does not support execution_mode %q for %q "+
				"(update the daemon, or set the resource's execution mode to %q or %q); "+
				"refusing to run in place, since that would modify a directory the resource asked to isolate",
			a.Ref.ExecutionMode, a.AbsPath, localDirectoryModeInPlace, localDirectoryModeWorktree)
	}
}

// localDirectoryAssignmentForTask returns the local_directory assignment a task
// should execute inside. Squad-leader tasks are coordinators, and quick-create
// tasks only file a new issue: neither should bind to the user's repo worktree,
// write draft files into it, or hold the path mutex while downstream workers
// are ready to write (MUL-11485).
//
// This answers WHERE a task runs, and only that. Its result also drives the
// agent's working directory (daemon.runTask plumbs AbsPath into
// execenv.PrepareParams.LocalWorkDir) and the GC-meta stamp that exempts a
// user-owned path from env-root cleanup. Whether the task additionally takes
// the per-path mutex is a SEPARATE question, answered by
// localDirectoryLockExempt — collapsing the two is what made a read-only chat
// turn queue behind a 20-minute build (issue #7344), and answering "no
// assignment" there to free the lock would have silently moved chat out of the
// user's directory as well.
func localDirectoryAssignmentForTask(task Task, daemonID string) (*localDirectoryAssignment, error) {
	if task.IsLeaderTask || task.QuickCreatePrompt != "" {
		return nil, nil
	}
	return findLocalDirectoryAssignment(task.ProjectResources, daemonID)
}

// localDirectoryAssignmentForTask resolves where a task should run.
//
// Resolution order:
//  1. A project-level local_directory resource pinned to this daemon (the
//     project's shared workspace). Squad leaders and quick-create runs skip
//     this user-owned directory for the upstream MUL-11485 reasons.
//  2. For an issue-bound worker task, the durable per-issue shared workspace
//     under the daemon's workspaces root, so every worker collaborating on the
//     issue sees the same files. Squad-leader tasks get their own durable
//     per-issue coordination workspace instead, so they never queue behind a
//     worker holding the shared workspace mutex.
//  3. For a personal (non-issue, non-doc) chat task, the agent's own durable
//     workspace.
func (d *Daemon) localDirectoryAssignmentForTask(task Task) (*localDirectoryAssignment, error) {
	if task.QuickCreatePrompt == "" && !task.IsLeaderTask {
		assignment, err := findLocalDirectoryAssignment(task.ProjectResources, d.cfg.DaemonID)
		if err != nil || assignment != nil {
			return assignment, err
		}
	}
	if task.IssueID != "" {
		if task.IsLeaderTask {
			return leaderIssueAssignmentForTask(task, d.cfg.WorkspacesRoot, d.cfg.DaemonID)
		}
		return sharedIssueAssignmentForTask(task, d.cfg.WorkspacesRoot, d.cfg.DaemonID)
	}
	return agentHomeAssignmentForTask(task, d.cfg.WorkspacesRoot, d.cfg.DaemonID)
}

// localDirectoryLockExempt reports whether a task may run inside an in_place
// local_directory WITHOUT serialising on the per-path mutex. It is asked only
// after an assignment has been resolved and validated, so an exempt task still
// runs in the user's directory — it just doesn't queue for it.
//
// What the mutex actually protects: two long coding runs interleaving two sets
// of edits into one working tree. It was never a general write barrier and
// cannot become one — the user's own editor, their terminal, and any external
// script write to that same tree unsynchronised, and always have. So the
// question a task must answer to earn the lock is not "could it ever write?"
// (everything could) but "is it a second heavyweight writer?".
//
// A chat turn is not. It is a conversation that reads the tree to answer
// questions and at most saves a file the way the user's own Cmd+S does — the
// risk class the lock already declines to cover. Serialising it bought nothing
// and muted the squad leader for the length of every build (issue #7344).
//
// Keyed on ChatSessionID because that is the daemon's only chat discriminator
// (see Task.ChatSessionID). IsLeaderTask cannot serve here even though the
// comment above it describes chat's semantics exactly: the server never writes
// that column on the chat-task insert path (service.EnqueueChatTask →
// db.CreateChatTaskParams has no such field), so it is false on every chat
// turn ever dispatched.
func localDirectoryLockExempt(task Task) bool {
	return task.ChatSessionID != ""
}

// findLocalDirectoryAssignment scans the task's project resources for one of
// type local_directory whose daemon_id matches this daemon. Returns nil
// (without error) when no such resource exists — the task takes the regular
// github_repo / worktree code path. Returns an error only when the matching
// resource is structurally broken (bad JSON, missing fields) OR when more
// than one resource is pinned to this daemon — that's a server-side
// invariant violation, and silently picking the first match would let the
// agent write into an arbitrary directory the user didn't intend.
//
// Server-side `findLocalDirectoryConflict` enforces a single local_directory
// per (project, daemon), so two matches here means either the constraint
// was bypassed (older API client) or the data was corrupted. Either way,
// fail fast rather than guess.
func findLocalDirectoryAssignment(resources []ProjectResourceData, daemonID string) (*localDirectoryAssignment, error) {
	var match *localDirectoryAssignment
	for _, r := range resources {
		if r.ResourceType != localDirectoryResourceType {
			continue
		}
		var ref localDirectoryRef
		if err := json.Unmarshal(r.ResourceRef, &ref); err != nil {
			return nil, fmt.Errorf("local_directory: parse resource_ref: %w", err)
		}
		ref.DaemonID = strings.TrimSpace(ref.DaemonID)
		if ref.DaemonID == "" {
			return nil, errors.New("local_directory: resource_ref missing daemon_id")
		}
		if ref.DaemonID != daemonID {
			// A different daemon owns this resource. Skip silently; the
			// project may have multiple local_directory resources, one
			// per daemon, and other daemons will resolve their own row.
			continue
		}
		if match != nil {
			// Server-side invariant: at most one local_directory per
			// (project, daemon). Two matches here means the constraint
			// was bypassed by an older API client or by direct DB writes.
			// Either way, refuse to guess which directory the user meant.
			return nil, fmt.Errorf(
				"local_directory: project has multiple local_directory resources for this daemon (%q and %q); remove the extra in project settings",
				match.AbsPath,
				strings.TrimSpace(ref.LocalPath),
			)
		}
		absPath, err := normalizeLocalPath(ref.LocalPath)
		if err != nil {
			return nil, err
		}
		realPath, err := resolveRealPath(absPath)
		if err != nil {
			return nil, err
		}
		match = &localDirectoryAssignment{
			Ref:      ref,
			AbsPath:  absPath,
			RealPath: realPath,
		}
	}
	return match, nil
}

// normalizeLocalPath strips whitespace and resolves the path to an absolute
// cleaned form. It does NOT touch the filesystem (no symlink resolution, no
// existence check) — callers do that separately via validateLocalPath.
func normalizeLocalPath(p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "", errors.New("local_directory: local_path is empty")
	}
	if !filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("local_directory: local_path must be absolute, got %q", trimmed)
	}
	return filepath.Clean(trimmed), nil
}

// resolveRealPath returns the symlink-resolved absolute form of path. The
// path mutex keys on this value so a task on `/Users/u/proj` and another on
// `/private/var/folders/.../proj-symlink → /Users/u/proj` collapse to one
// lock. When EvalSymlinks fails (path is missing or not yet a real link),
// fall back to the cleaned absolute form so callers can still proceed to
// the existence-check stage which surfaces a clearer error.
func resolveRealPath(absPath string) (string, error) {
	real, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		// validateLocalPath will surface the underlying error with better
		// context; for the mutex key the cleaned absolute path is a safe
		// fallback (it just slightly weakens the dedup on broken symlinks).
		return absPath, nil
	}
	return real, nil
}

// errLocalDirectoryMissing marks a linked directory that no longer exists on
// this machine — the user deleted or moved it after linking it to the project.
// acquireLocalDirectoryLockIfNeeded reports it as local_directory_missing
// rather than the generic local_directory_error, so the run says what to fix.
// The message text is also the server's witness for upgrading older daemons'
// reports (taskfailure.NormalizeDaemonReason); keep its prefix stable.
var errLocalDirectoryMissing = errors.New("local_directory: path does not exist")

// validateLocalPath enforces the daemon-side preconditions for running an
// agent against a user-supplied directory:
//
//   - the path is absolute and not in the system blacklist (root, $HOME,
//     /Users, /home, the current user's $HOME — picking one of those would
//     scope the agent to the entire account, which is never what the user
//     intended);
//   - the symlink-resolved target is ALSO not in the blacklist — without
//     this a symlink like /Users/me/proj/home -> /Users/me would slip the
//     literal-equality check above while still routing every daemon write
//     into $HOME;
//   - the path exists, is a directory (not a regular file or device);
//   - the daemon process can read and write inside it (the agent will need
//     both — read for context discovery, write for the issue's edits).
//
// Each failure returns a typed error message so the daemon can forward it
// onto the task's fail comment verbatim.
func validateLocalPath(absPath string) error {
	if absPath == "" {
		return errors.New("local_directory: local_path is empty")
	}
	if !filepath.IsAbs(absPath) {
		return fmt.Errorf("local_directory: local_path must be absolute, got %q", absPath)
	}
	if reason, blocked := isBlacklistedLocalPath(absPath); blocked {
		return fmt.Errorf("local_directory: %s (%q)", reason, absPath)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %q", errLocalDirectoryMissing, absPath)
		}
		return fmt.Errorf("local_directory: stat %q: %w", absPath, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("local_directory: path is not a directory: %q", absPath)
	}
	// Re-check the blacklist after resolving symlinks. Two ways the
	// literal check can be bypassed even when absPath itself is clean:
	//
	//   1. A user-created symlink (or a parent component) routes writes
	//      into a banned target. Example: ~/proj/home-link -> /Users/me.
	//   2. The user directly selects a canonical OS path that aliases a
	//      banned root via an OS-level symlink. Example on macOS: typing
	//      /private/tmp slips past the /tmp entry because the literal
	//      strings don't match, and EvalSymlinks is a no-op since the
	//      input is already canonical. This must be checked
	//      unconditionally — not gated on realPath != absPath — or the
	//      direct-canonical case is silently allowed.
	//
	// EvalSymlinks walks intermediate components too, so a non-symlink
	// absPath whose parent is a symlink also fails closed.
	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return fmt.Errorf("local_directory: resolve symlinks for %q: %w", absPath, err)
	}
	realPath = filepath.Clean(realPath)
	if reason, blocked := isBlacklistedRealPath(realPath); blocked {
		if realPath != filepath.Clean(absPath) {
			return fmt.Errorf("local_directory: %s (symlink target of %q is %q)", reason, absPath, realPath)
		}
		return fmt.Errorf("local_directory: %s (canonical path %q)", reason, absPath)
	}
	if err := checkDirReadWrite(absPath); err != nil {
		return fmt.Errorf("local_directory: %w", err)
	}
	return nil
}

// isBlacklistedLocalPath rejects paths that map to the whole machine or an
// entire user profile. The intent is to keep the daemon from accidentally
// stamping context files (.agent_context/, .claude/skills/, .multica/) at
// the root of a user's account or the OS — a misconfiguration on the UI
// side should fail fast rather than litter the user's home.
//
// The check is by literal equality after Clean(), not prefix containment:
// a legitimate project under /Users/<user>/code/proj should pass.
func isBlacklistedLocalPath(absPath string) (reason string, blocked bool) {
	cleaned := filepath.Clean(absPath)
	if isDriveRoot(cleaned) {
		return fmt.Sprintf("path is a drive root %q", cleaned), true
	}
	for _, banned := range systemRootBlacklist() {
		if cleaned == banned {
			return fmt.Sprintf("path is a protected system root %q", banned), true
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		if cleaned == filepath.Clean(home) {
			return "path is the user's home directory", true
		}
	}
	return "", false
}

// isBlacklistedRealPath is the canonical-aware variant of
// isBlacklistedLocalPath. It compares the symlink-resolved realPath against
// the symlink-resolved form of each blacklist entry so OS-level redirects
// (notably macOS's /etc -> /private/etc, /tmp -> /private/tmp, /var ->
// /private/var) cannot be used to slip a candidate past the literal
// blacklist — whether the redirect is reached via a user-created symlink
// (~/proj/home-link -> /Users/me) or by directly typing the canonical form
// (/private/tmp), which is identical to the OS view of /tmp.
func isBlacklistedRealPath(realPath string) (reason string, blocked bool) {
	realClean := filepath.Clean(realPath)
	if isDriveRoot(realClean) {
		return fmt.Sprintf("path is a drive root %q", realClean), true
	}
	for _, banned := range systemRootBlacklist() {
		bannedClean := filepath.Clean(banned)
		if realClean == bannedClean {
			return fmt.Sprintf("path is a protected system root %q", banned), true
		}
		if r, err := filepath.EvalSymlinks(banned); err == nil {
			if filepath.Clean(r) == realClean {
				return fmt.Sprintf("path is a protected system root %q", banned), true
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		homeClean := filepath.Clean(home)
		if realClean == homeClean {
			return "path is the user's home directory", true
		}
		if r, err := filepath.EvalSymlinks(home); err == nil {
			if filepath.Clean(r) == realClean {
				return "path is the user's home directory", true
			}
		}
	}
	return "", false
}

// isDriveRoot reports whether absPath is the root of a Windows volume — any
// of `C:\`, `D:\`, ..., `Z:\`, plus less common cases like `\\server\share`
// (filepath.VolumeName treats UNC roots as volumes too). On non-Windows
// this is always false because POSIX has no concept of drive letters and
// `/` is covered by systemRootBlacklist.
//
// We rely on filepath.VolumeName rather than enumerating drive letters
// statically: removable / network drives can be mounted at any letter
// (`G:\`, `H:\`, ...), and Windows installs are increasingly happy to put
// the user profile on a non-C drive. A static list (C..F) would miss them
// all.
func isDriveRoot(absPath string) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	vol := filepath.VolumeName(absPath)
	if vol == "" {
		return false
	}
	// VolumeName returns the volume without trailing separator (`C:` or
	// `\\srv\share`). A drive root is volume + one separator (or, after
	// filepath.Clean, just the volume on bare-volume input).
	rest := absPath[len(vol):]
	return rest == "" || rest == `\` || rest == "/"
}

// systemRootBlacklist returns the per-OS list of paths the daemon never
// allows as a local_directory root. POSIX systems get `/`, `/Users`, `/home`
// (and macOS's `/Users/Shared` for good measure); Windows gets the
// well-known account / shared trees under C:. Drive roots themselves are
// handled by isDriveRoot so we don't have to enumerate G:\, H:\, etc.
// The list is intentionally conservative — it errs on the side of
// rejecting more, since the desktop UI is expected to surface a friendly
// picker that never produces these values.
func systemRootBlacklist() []string {
	if runtime.GOOS == "windows" {
		return []string{`C:\Users`, `C:\ProgramData`, `C:\Program Files`, `C:\Program Files (x86)`, `C:\Windows`}
	}
	return []string{"/", "/Users", "/Users/Shared", "/home", "/root", "/var", "/etc", "/tmp", "/usr", "/opt"}
}

// checkDirReadWrite verifies the daemon process can both read directory
// contents and create/remove a probe file inside dir. The probe filename is
// long, hidden, and unlikely to clash with user files; we delete it
// immediately and ignore the delete error (best-effort cleanup is fine —
// the worst case is leaving a 0-byte file the user can ignore).
func checkDirReadWrite(dir string) error {
	if _, err := os.ReadDir(dir); err != nil {
		return fmt.Errorf("read %q: %w", dir, err)
	}
	probe, err := os.CreateTemp(dir, ".multica-rwcheck-*")
	if err != nil {
		return fmt.Errorf("write %q: %w", dir, err)
	}
	probePath := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probePath)
	return nil
}

// LocalPathLocker serialises agent tasks that share the same on-disk path.
// The lock is owned for the entire lifetime of a task (claim → context
// write → agent execution → result report), not just the agent execution
// window, because the context files and skill scratch directories the
// daemon writes at task-prepare time can race with a sibling task on the
// same path.
//
// Each path has an explicit FIFO waiter queue. Releasing a lock hands ownership
// straight to the head waiter instead of unlocking a sync.Mutex for the Go
// scheduler to arbitrate. Cancelling a waiter removes it from the queue under
// the locker mutex, so a timed-out task can never leave behind a "phantom"
// goroutine that briefly acquires the lock later. Ownership metadata (task,
// agent, issue) is kept for user-facing wait reasons and /health diagnostics
// without exposing the filesystem path.
type LocalPathLocker struct {
	mu    sync.Mutex
	locks map[string]*pathLockEntry
}

// LocalPathLockOwner identifies the task currently waiting for or holding a
// local-directory lock. AgentName and IssueIdentifier are optional display
// hints; TaskID is required.
type LocalPathLockOwner struct {
	TaskID          string
	AgentName       string
	IssueIdentifier string
}

// Label returns a short, path-free label suitable for wait reasons and logs.
// Prefer the agent + issue pair; fall back to the shortened task id when older
// callers/tests don't provide metadata.
func (o LocalPathLockOwner) Label() string {
	agent := strings.TrimSpace(o.AgentName)
	issue := strings.TrimSpace(o.IssueIdentifier)
	switch {
	case agent != "" && issue != "":
		return agent + " · " + issue
	case issue != "":
		return issue
	case agent != "":
		return agent
	case strings.TrimSpace(o.TaskID) != "":
		return shortID(o.TaskID)
	default:
		return ""
	}
}

// LocalPathLockWaitInfo describes the queue state a waiter joins. Position is
// one-based (1 means next in line); QueueLen includes this waiter.
type LocalPathLockWaitInfo struct {
	Holder   LocalPathLockOwner
	Position int
	QueueLen int
}

// LocalPathLockSnapshot is a path-free, point-in-time diagnostic view of one
// contended path lock. Used by /health; callers must never include realPath.
type LocalPathLockSnapshot struct {
	HolderTaskID          string `json:"holder_task_id,omitempty"`
	HolderAgentName       string `json:"holder_agent_name,omitempty"`
	HolderIssueIdentifier string `json:"holder_issue_identifier,omitempty"`
	HolderLabel           string `json:"holder_label,omitempty"`
	HoldAgeMs             int64  `json:"hold_age_ms,omitempty"`
	WaiterCount           int    `json:"waiter_count"`
	OldestWaitMs          int64  `json:"oldest_wait_ms,omitempty"`
}

type pathLockEntry struct {
	holder      *LocalPathLockOwner
	holderSince time.Time
	waiters     []*pathLockWaiter
}

type pathLockWaiter struct {
	owner      LocalPathLockOwner
	enqueuedAt time.Time
	granted    chan struct{}
	grantedTo  bool // guarded by LocalPathLocker.mu
}

// NewLocalPathLocker returns an empty locker. Safe for concurrent use.
func NewLocalPathLocker() *LocalPathLocker {
	return &LocalPathLocker{locks: make(map[string]*pathLockEntry)}
}

// Holder returns the task id currently holding the lock for realPath, or
// "" if no task holds it. Used to populate the wait_reason hint the daemon
// posts to the server when it parks a task.
func (l *LocalPathLocker) Holder(realPath string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry, ok := l.locks[realPath]
	if !ok || entry.holder == nil {
		return ""
	}
	return entry.holder.TaskID
}

// Snapshot returns path-free diagnostics for every held or contended lock.
// Entries are sorted for stable /health output.
func (l *LocalPathLocker) Snapshot() []LocalPathLockSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	out := make([]LocalPathLockSnapshot, 0, len(l.locks))
	for _, entry := range l.locks {
		if entry.holder == nil && len(entry.waiters) == 0 {
			continue
		}
		snap := LocalPathLockSnapshot{WaiterCount: len(entry.waiters)}
		if entry.holder != nil {
			snap.HolderTaskID = entry.holder.TaskID
			snap.HolderAgentName = entry.holder.AgentName
			snap.HolderIssueIdentifier = entry.holder.IssueIdentifier
			snap.HolderLabel = entry.holder.Label()
			if !entry.holderSince.IsZero() {
				if ms := now.Sub(entry.holderSince).Milliseconds(); ms > 0 {
					snap.HoldAgeMs = ms
				}
			}
		}
		if len(entry.waiters) > 0 {
			oldest := entry.waiters[0].enqueuedAt
			for _, waiter := range entry.waiters[1:] {
				if waiter.enqueuedAt.Before(oldest) {
					oldest = waiter.enqueuedAt
				}
			}
			if !oldest.IsZero() {
				if ms := now.Sub(oldest).Milliseconds(); ms > 0 {
					snap.OldestWaitMs = ms
				}
			}
		}
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].HolderTaskID != out[j].HolderTaskID {
			return out[i].HolderTaskID < out[j].HolderTaskID
		}
		return out[i].OldestWaitMs > out[j].OldestWaitMs
	})
	return out
}

// Acquire takes the lock for realPath on behalf of taskID. If the lock is
// already held, onWait is invoked (synchronously, before this goroutine
// blocks) with the current holder id so callers can flip the task into the
// server-side waiting_local_directory state. onWait may be nil for callers
// that don't need the side effect.
//
// Returns a release func that the caller must invoke (typically deferred)
// to free the lock. The release is idempotent.
//
// Acquire returns ctx.Err() without transferring ownership if cancellation
// is observed before granting the lock, including on the uncontended path.
func (l *LocalPathLocker) Acquire(ctx context.Context, realPath, taskID string, onWait func(holder string)) (func(), error) {
	var waitCallback func(LocalPathLockWaitInfo)
	if onWait != nil {
		waitCallback = func(info LocalPathLockWaitInfo) {
			onWait(info.Holder.TaskID)
		}
	}
	return l.AcquireWithOwner(ctx, realPath, LocalPathLockOwner{TaskID: taskID}, waitCallback)
}

// AcquireWithOwner is Acquire with optional task/agent/issue metadata so wait
// notifications and queue diagnostics can name the holder without exposing the
// contended path. Existing callers can keep using Acquire.
func (l *LocalPathLocker) AcquireWithOwner(ctx context.Context, realPath string, owner LocalPathLockOwner, onWait func(LocalPathLockWaitInfo)) (func(), error) {
	if realPath == "" {
		return nil, errors.New("local_directory: realpath required for lock")
	}
	if strings.TrimSpace(owner.TaskID) == "" {
		return nil, errors.New("local_directory: taskID required for lock")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	l.mu.Lock()
	if l.locks == nil {
		l.locks = make(map[string]*pathLockEntry)
	}
	entry, ok := l.locks[realPath]
	if !ok {
		entry = &pathLockEntry{}
		l.locks[realPath] = entry
	}
	// Fast path only when nobody holds the lock AND nobody is queued ahead of
	// us. Skipping the queue when it is non-empty would let a fresh caller barge
	// past earlier waiters.
	if entry.holder == nil && len(entry.waiters) == 0 {
		if err := ctx.Err(); err != nil {
			delete(l.locks, realPath)
			l.mu.Unlock()
			return nil, err
		}
		holder := owner
		entry.holder = &holder
		entry.holderSince = time.Now()
		l.mu.Unlock()
		return l.releaser(realPath, entry, owner), nil
	}

	waiter := &pathLockWaiter{
		owner:      owner,
		enqueuedAt: time.Now(),
		granted:    make(chan struct{}),
	}
	entry.waiters = append(entry.waiters, waiter)
	var waitInfo LocalPathLockWaitInfo
	if entry.holder != nil {
		waitInfo.Holder = *entry.holder
	}
	waitInfo.Position = len(entry.waiters)
	waitInfo.QueueLen = len(entry.waiters)
	l.mu.Unlock()

	if onWait != nil {
		onWait(waitInfo)
	}

	select {
	case <-waiter.granted:
		// Ownership was transferred directly to us. If cancellation landed at
		// the same moment, hand the lock straight to the next waiter rather than
		// returning a release the caller will never see.
		if err := ctx.Err(); err != nil {
			l.mu.Lock()
			l.releaseLocked(realPath, entry, owner)
			l.mu.Unlock()
			return nil, err
		}
		return l.releaser(realPath, entry, owner), nil
	case <-ctx.Done():
		l.mu.Lock()
		if waiter.grantedTo {
			// Release already handed ownership to this waiter; recycle it for the
			// next queued task because this caller is bailing out on ctx.Err().
			l.releaseLocked(realPath, entry, owner)
			l.mu.Unlock()
			return nil, ctx.Err()
		}
		for i, queued := range entry.waiters {
			if queued == waiter {
				entry.waiters = append(entry.waiters[:i], entry.waiters[i+1:]...)
				break
			}
		}
		if entry.holder == nil && len(entry.waiters) == 0 {
			delete(l.locks, realPath)
		}
		l.mu.Unlock()
		return nil, ctx.Err()
	}
}

// releaseLocked hands ownership to the next waiter (or frees the entry).
// Caller must hold l.mu.
func (l *LocalPathLocker) releaseLocked(realPath string, entry *pathLockEntry, owner LocalPathLockOwner) {
	if entry.holder == nil || entry.holder.TaskID != owner.TaskID {
		return
	}
	entry.holder = nil
	entry.holderSince = time.Time{}
	for len(entry.waiters) > 0 {
		next := entry.waiters[0]
		entry.waiters = entry.waiters[1:]
		// Waiters are removed from the queue immediately on cancellation, so the
		// head is always live. Keep the guard nonetheless for defensive safety.
		select {
		case <-next.granted:
			continue
		default:
		}
		holder := next.owner
		entry.holder = &holder
		entry.holderSince = time.Now()
		next.grantedTo = true
		close(next.granted)
		return
	}
	// Keep no stale entry once the path is idle and unqueued.
	delete(l.locks, realPath)
}

// releaser returns the unlock callback. Idempotent via a once flag so a
// deferred release is safe even when the caller has already explicitly
// released after task completion.
func (l *LocalPathLocker) releaser(realPath string, entry *pathLockEntry, owner LocalPathLockOwner) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.releaseLocked(realPath, entry, owner)
			l.mu.Unlock()
		})
	}
}
