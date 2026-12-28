package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// agentWorkspacesDirName stores one durable, per-agent working directory under
// the daemon's workspaces root. The leading dot keeps the directory out of the
// GC and disk-usage scans, which treat every dot-prefixed child of
// WorkspacesRoot as daemon-owned cache metadata.
const agentWorkspacesDirName = ".agent-workspaces"

// agentWorkspaceMarkerFile documents ownership of a persistent agent
// workspace. It is intentionally small and non-secret: it lets a person tell
// which agent owns the folder and lets future maintenance detect a directory
// that was repurposed outside Multica.
const agentWorkspaceMarkerFile = ".multica-agent-workspace.json"

type agentWorkspaceMarker struct {
	ManagedBy   string `json:"managed_by"`
	WorkspaceID string `json:"workspace_id"`
	AgentID     string `json:"agent_id"`
	AgentName   string `json:"agent_name,omitempty"`
}

// agentHomeAssignmentForTask returns the persistent home workspace for an
// agent when the task has no project-level shared workspace. Skills remain
// agent-scoped in execenv: they are injected into whichever workdir this
// assignment selects, so switching from the agent home to a shared project
// directory never drops the agent's own capabilities.
func agentHomeAssignmentForTask(task Task, workspacesRoot, daemonID string) (*localDirectoryAssignment, error) {
	if task.AgentID == "" || workspacesRoot == "" || task.IsLeaderTask || task.QuickCreatePrompt != "" {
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

func writeAgentWorkspaceMarker(markerPath string, marker agentWorkspaceMarker) error {
	data, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return fmt.Errorf("agent workspace: encode marker: %w", err)
	}
	f, err := os.OpenFile(markerPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if os.IsExist(err) {
			// Another task for the same agent created the workspace first.
			return nil
		}
		return fmt.Errorf("agent workspace: create marker: %w", err)
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("agent workspace: write marker: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("agent workspace: close marker: %w", err)
	}
	return nil
}

func safeWorkspaceSegment(segment string) bool {
	if segment == "" || segment == "." || segment == ".." {
		return false
	}
	return !strings.ContainsAny(segment, `/\`)
}
