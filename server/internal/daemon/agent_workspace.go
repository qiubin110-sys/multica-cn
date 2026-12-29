package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// agentWorkspacesDirName stores one durable, per-agent working directory under
// the daemon's workspaces root. The leading dot keeps the directory out of the
// GC and disk-usage scans, which treat every dot-prefixed child of
// WorkspacesRoot as daemon-owned cache metadata.
const agentWorkspacesDirName = ".agent-workspaces"

// sharedIssueWorkspacesDirName stores one durable collaboration directory per
// issue under the daemon's workspaces root. Every agent working on the issue
// runs in this directory; like .agent-workspaces it is dot-prefixed so the GC
// does not mistake it for a disposable task environment.
const sharedIssueWorkspacesDirName = ".shared-workspaces"

// leaderWorkspacesDirName stores one durable coordination directory per issue
// for squad-leader runs. Leaders coordinate through issue comments and do not
// need to hold the workers' shared-workspace mutex; keeping leader files here
// stops a leader turn from blocking (or being blocked by) a worker's run.
const leaderWorkspacesDirName = ".leader-workspaces"

// agentWorkspaceMarkerFile documents ownership of a persistent agent
// workspace. It is intentionally small and non-secret: it lets a person tell
// which agent owns the folder and lets future maintenance detect a directory
// that was repurposed outside Multica.
const agentWorkspaceMarkerFile = ".multica-agent-workspace.json"

// sharedIssueWorkspaceMarkerFile documents ownership of an issue's shared
// collaboration workspace.
const sharedIssueWorkspaceMarkerFile = ".multica-shared-workspace.json"

// leaderWorkspaceMarkerFile documents ownership of an issue's squad-leader
// coordination workspace.
const leaderWorkspaceMarkerFile = ".multica-leader-workspace.json"

type agentWorkspaceMarker struct {
	ManagedBy   string `json:"managed_by"`
	WorkspaceID string `json:"workspace_id"`
	AgentID     string `json:"agent_id"`
	AgentName   string `json:"agent_name,omitempty"`
}

type sharedIssueWorkspaceMarker struct {
	ManagedBy       string `json:"managed_by"`
	WorkspaceID     string `json:"workspace_id"`
	IssueID         string `json:"issue_id"`
	IssueIdentifier string `json:"issue_identifier,omitempty"`
}

type leaderWorkspaceMarker struct {
	ManagedBy       string `json:"managed_by"`
	WorkspaceID     string `json:"workspace_id"`
	IssueID         string `json:"issue_id"`
	IssueIdentifier string `json:"issue_identifier,omitempty"`
	Role            string `json:"role"`
}

// agentHomeAssignmentForTask returns the persistent home workspace for an
// agent working outside an issue collaboration (personal chat, autopilot, and
// other solo runs). Issue-bound work is collaborative and resolves through
// sharedIssueAssignmentForTask instead; quick-create runs only file an issue
// and use the regular disposable task directory. Skills remain agent-scoped in
// execenv: they are injected into whichever workdir this assignment selects.
func agentHomeAssignmentForTask(task Task, workspacesRoot, daemonID string) (*localDirectoryAssignment, error) {
	if task.AgentID == "" || workspacesRoot == "" || task.IssueID != "" || task.IsLeaderTask || task.QuickCreatePrompt != "" {
		return nil, nil
	}
	workspaceID := strings.TrimSpace(task.WorkspaceID)
	agentID := strings.TrimSpace(task.AgentID)
	if !safeWorkspaceSegment(workspaceID) || !safeWorkspaceSegment(agentID) {
		return nil, errors.New("agent workspace: invalid workspace_id or agent_id path segment")
	}

	root := filepath.Join(workspacesRoot, agentWorkspacesDirName, workspaceID, agentID)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("agent workspace: create %s: %w", root, err)
	}

	agentName := ""
	if task.Agent != nil {
		agentName = strings.TrimSpace(task.Agent.Name)
	}
	markerPath := filepath.Join(root, agentWorkspaceMarkerFile)
	if _, err := os.Stat(markerPath); os.IsNotExist(err) {
		marker := agentWorkspaceMarker{
			ManagedBy:   "multica-daemon",
			WorkspaceID: workspaceID,
			AgentID:     agentID,
			AgentName:   agentName,
		}
		if writeErr := writeAgentWorkspaceMarker(markerPath, marker); writeErr != nil {
			return nil, writeErr
		}
	}

	realPath, err := resolveRealPath(root)
	if err != nil {
		return nil, err
	}
	return &localDirectoryAssignment{
		Ref: localDirectoryRef{
			LocalPath: root,
			DaemonID:  strings.TrimSpace(daemonID),
			Label:     "agent workspace",
		},
		AbsPath:   root,
		RealPath:  realPath,
		AgentHome: true,
	}, nil
}

// sharedIssueAssignmentForTask returns the durable workspace shared by every
// agent working on one issue. The directory name uses the human-readable issue
// identifier plus a short hash of the issue UUID so renames stay readable while
// the path remains stable and collision-free.
func sharedIssueAssignmentForTask(task Task, workspacesRoot, daemonID string) (*localDirectoryAssignment, error) {
	if task.IssueID == "" || workspacesRoot == "" || task.QuickCreatePrompt != "" {
		return nil, nil
	}
	workspaceID := strings.TrimSpace(task.WorkspaceID)
	issueID := strings.TrimSpace(task.IssueID)
	if !safeWorkspaceSegment(workspaceID) || !safeWorkspaceSegment(issueID) {
		return nil, errors.New("shared issue workspace: invalid workspace_id or issue_id path segment")
	}

	root := filepath.Join(workspacesRoot, sharedIssueWorkspacesDirName, workspaceID, sharedIssueDirName(task.IssueIdentifier, issueID))
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("shared issue workspace: create %s: %w", root, err)
	}

	markerPath := filepath.Join(root, sharedIssueWorkspaceMarkerFile)
	if _, err := os.Stat(markerPath); os.IsNotExist(err) {
		marker := sharedIssueWorkspaceMarker{
			ManagedBy:       "multica-daemon",
			WorkspaceID:     workspaceID,
			IssueID:         issueID,
			IssueIdentifier: strings.TrimSpace(task.IssueIdentifier),
		}
		if writeErr := writeWorkspaceMarker(markerPath, marker, "shared issue workspace"); writeErr != nil {
			return nil, writeErr
		}
	}

	realPath, err := resolveRealPath(root)
	if err != nil {
		return nil, err
	}
	label := "issue shared workspace"
	if ident := strings.TrimSpace(task.IssueIdentifier); ident != "" {
		label = ident + " shared workspace"
	}
	return &localDirectoryAssignment{
		Ref: localDirectoryRef{
			LocalPath: root,
			DaemonID:  strings.TrimSpace(daemonID),
			Label:     label,
		},
		AbsPath:     root,
		RealPath:    realPath,
		SharedIssue: true,
	}, nil
}

// leaderIssueAssignmentForTask returns the durable per-issue coordination
// workspace for squad-leader runs. Workers keep using the shared issue
// workspace with its path mutex; the leader runs here so its turns neither wait
// on a worker's lock nor overwrite worker runtime config files.
func leaderIssueAssignmentForTask(task Task, workspacesRoot, daemonID string) (*localDirectoryAssignment, error) {
	if task.IssueID == "" || workspacesRoot == "" || task.QuickCreatePrompt != "" {
		return nil, nil
	}
	workspaceID := strings.TrimSpace(task.WorkspaceID)
	issueID := strings.TrimSpace(task.IssueID)
	if !safeWorkspaceSegment(workspaceID) || !safeWorkspaceSegment(issueID) {
		return nil, errors.New("leader workspace: invalid workspace_id or issue_id path segment")
	}

	root := filepath.Join(workspacesRoot, leaderWorkspacesDirName, workspaceID, sharedIssueDirName(task.IssueIdentifier, issueID))
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("leader workspace: create %s: %w", root, err)
	}

	markerPath := filepath.Join(root, leaderWorkspaceMarkerFile)
	if _, err := os.Stat(markerPath); os.IsNotExist(err) {
		marker := leaderWorkspaceMarker{
			ManagedBy:       "multica-daemon",
			WorkspaceID:     workspaceID,
			IssueID:         issueID,
			IssueIdentifier: strings.TrimSpace(task.IssueIdentifier),
			Role:            "squad_leader",
		}
		if writeErr := writeWorkspaceMarker(markerPath, marker, "leader workspace"); writeErr != nil {
			return nil, writeErr
		}
	}

	realPath, err := resolveRealPath(root)
	if err != nil {
		return nil, err
	}
	label := "leader coordination workspace"
	if ident := strings.TrimSpace(task.IssueIdentifier); ident != "" {
		label = ident + " leader workspace"
	}
	return &localDirectoryAssignment{
		Ref: localDirectoryRef{
			LocalPath: root,
			DaemonID:  strings.TrimSpace(daemonID),
			Label:     label,
		},
		AbsPath:         root,
		RealPath:        realPath,
		LeaderWorkspace: true,
	}, nil
}

func sharedIssueDirName(identifier, issueID string) string {
	base := strings.TrimSpace(identifier)
	var b strings.Builder
	for _, r := range base {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_':
			b.WriteRune(unicode.ToLower(r))
		case r == ' ' || r == '/' || r == '\\':
			b.WriteByte('-')
		}
	}
	segment := strings.Trim(b.String(), "-")
	if segment == "" {
		segment = "issue"
	}
	sum := sha256.Sum256([]byte(issueID))
	return segment + "-" + hex.EncodeToString(sum[:6])
}

func writeAgentWorkspaceMarker(markerPath string, marker agentWorkspaceMarker) error {
	return writeWorkspaceMarker(markerPath, marker, "agent workspace")
}

func writeWorkspaceMarker(markerPath string, marker any, scope string) error {
	data, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return fmt.Errorf("%s: encode marker: %w", scope, err)
	}
	f, err := os.OpenFile(markerPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if os.IsExist(err) {
			// Another task for the same workspace created the marker first.
			return nil
		}
		return fmt.Errorf("%s: create marker: %w", scope, err)
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("%s: write marker: %w", scope, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("%s: close marker: %w", scope, err)
	}
	return nil
}

func safeWorkspaceSegment(segment string) bool {
	if segment == "" || segment == "." || segment == ".." {
		return false
	}
	return !strings.ContainsAny(segment, `/\`)
}
