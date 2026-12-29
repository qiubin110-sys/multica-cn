package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentHomeAssignmentIsPersistentAndPerAgent(t *testing.T) {
	root := t.TempDir()
	task := Task{WorkspaceID: "ws-1", AgentID: "agent-a", ChatSessionID: "chat-1", Agent: &AgentData{Name: "豆包"}}

	first, err := agentHomeAssignmentForTask(task, root, "daemon-1")
	if err != nil {
		t.Fatalf("agentHomeAssignmentForTask: %v", err)
	}
	if first == nil || !first.AgentHome {
		t.Fatalf("expected agent-home assignment, got %+v", first)
	}
	wantDir := filepath.Join(root, agentWorkspacesDirName, "ws-1", "agent-a")
	if first.AbsPath != wantDir {
		t.Fatalf("AbsPath = %q, want %q", first.AbsPath, wantDir)
	}
	if info, err := os.Stat(wantDir); err != nil || !info.IsDir() {
		t.Fatalf("agent workspace was not created: %v", err)
	}
	markerPath := filepath.Join(wantDir, agentWorkspaceMarkerFile)
	data, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	var marker agentWorkspaceMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		t.Fatalf("decode marker: %v", err)
	}
	if marker.AgentID != "agent-a" || marker.WorkspaceID != "ws-1" || marker.AgentName != "豆包" {
		t.Fatalf("unexpected marker: %+v", marker)
	}

	second, err := agentHomeAssignmentForTask(task, root, "daemon-1")
	if err != nil {
		t.Fatalf("second agentHomeAssignmentForTask: %v", err)
	}
	if second.AbsPath != first.AbsPath {
		t.Fatalf("same agent got different home: %q vs %q", first.AbsPath, second.AbsPath)
	}

	otherTask := task
	otherTask.AgentID = "agent-b"
	other, err := agentHomeAssignmentForTask(otherTask, root, "daemon-1")
	if err != nil {
		t.Fatalf("other agentHomeAssignmentForTask: %v", err)
	}
	if other.AbsPath == first.AbsPath {
		t.Fatalf("different agents share home %q", first.AbsPath)
	}
}

func TestAgentHomeAssignmentSkipsCoordinatorAndQuickCreate(t *testing.T) {
	root := t.TempDir()
	leader := Task{WorkspaceID: "ws-1", AgentID: "agent-a", ChatSessionID: "chat-1", IsLeaderTask: true}
	if got, err := agentHomeAssignmentForTask(leader, root, "daemon-1"); err != nil || got != nil {
		t.Fatalf("leader = (%+v, %v), want nil", got, err)
	}
	quick := Task{WorkspaceID: "ws-1", AgentID: "agent-a", ChatSessionID: "chat-1", QuickCreatePrompt: "file an issue"}
	if got, err := agentHomeAssignmentForTask(quick, root, "daemon-1"); err != nil || got != nil {
		t.Fatalf("quick create = (%+v, %v), want nil", got, err)
	}
}

func TestAgentHomeAssignmentSkipsCollaborativeIssueTasks(t *testing.T) {
	root := t.TempDir()
	issueTask := Task{WorkspaceID: "ws-1", AgentID: "agent-a", IssueID: "issue-1"}
	if got, err := agentHomeAssignmentForTask(issueTask, root, "daemon-1"); err != nil || got != nil {
		t.Fatalf("issue task = (%+v, %v), want nil", got, err)
	}
}

func TestSharedIssueAssignmentIsSharedAcrossAgents(t *testing.T) {
	root := t.TempDir()
	base := Task{WorkspaceID: "ws-1", AgentID: "agent-a", IssueID: "issue-1", IssueIdentifier: "AIC-12"}
	first, err := sharedIssueAssignmentForTask(base, root, "daemon-1")
	if err != nil {
		t.Fatalf("sharedIssueAssignmentForTask: %v", err)
	}
	if first == nil || !first.SharedIssue || first.AgentHome {
		t.Fatalf("expected shared-issue assignment, got %+v", first)
	}
	wantPrefix := filepath.Join(root, sharedIssueWorkspacesDirName, "ws-1")
	if filepath.Dir(first.AbsPath) != wantPrefix || !strings.HasPrefix(filepath.Base(first.AbsPath), "aic-12-") {
		t.Fatalf("AbsPath = %q, want %s/aic-12-<hash>", first.AbsPath, wantPrefix)
	}
	if info, err := os.Stat(first.AbsPath); err != nil || !info.IsDir() {
		t.Fatalf("shared issue workspace was not created: %v", err)
	}
	markerData, err := os.ReadFile(filepath.Join(first.AbsPath, sharedIssueWorkspaceMarkerFile))
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	var marker sharedIssueWorkspaceMarker
	if err := json.Unmarshal(markerData, &marker); err != nil {
		t.Fatalf("decode marker: %v", err)
	}
	if marker.IssueID != "issue-1" || marker.IssueIdentifier != "AIC-12" || marker.WorkspaceID != "ws-1" {
		t.Fatalf("unexpected marker: %+v", marker)
	}

	otherAgent := base
	otherAgent.AgentID = "agent-b"
	second, err := sharedIssueAssignmentForTask(otherAgent, root, "daemon-1")
	if err != nil {
		t.Fatalf("second sharedIssueAssignmentForTask: %v", err)
	}
	if second.AbsPath != first.AbsPath {
		t.Fatalf("different agents on one issue got different workspaces: %q vs %q", first.AbsPath, second.AbsPath)
	}

	otherIssue := base
	otherIssue.IssueID = "issue-2"
	otherIssue.IssueIdentifier = "AIC-13"
	third, err := sharedIssueAssignmentForTask(otherIssue, root, "daemon-1")
	if err != nil {
		t.Fatalf("other sharedIssueAssignmentForTask: %v", err)
	}
	if third.AbsPath == first.AbsPath {
		t.Fatalf("different issues share workspace %q", first.AbsPath)
	}
}

func TestDaemonAssignmentRoutesChatToHomeAndIssueToSharedWorkspace(t *testing.T) {
	root := t.TempDir()
	d := &Daemon{cfg: Config{WorkspacesRoot: root, DaemonID: "daemon-1"}}

	chat, err := d.localDirectoryAssignmentForTask(Task{WorkspaceID: "ws-1", AgentID: "agent-a", ChatSessionID: "chat-1"})
	if err != nil {
		t.Fatalf("chat assignment: %v", err)
	}
	if chat == nil || !chat.AgentHome || chat.SharedIssue {
		t.Fatalf("chat assignment = %+v, want agent home", chat)
	}

	issue, err := d.localDirectoryAssignmentForTask(Task{WorkspaceID: "ws-1", AgentID: "agent-a", IssueID: "issue-1", IssueIdentifier: "AIC-12"})
	if err != nil {
		t.Fatalf("issue assignment: %v", err)
	}
	if issue == nil || !issue.SharedIssue || issue.AgentHome {
		t.Fatalf("issue assignment = %+v, want shared issue workspace", issue)
	}
}

func TestLocalDirectoryAssignmentPrefersProjectSharedWorkspace(t *testing.T) {
	root := t.TempDir()
	shared := t.TempDir()
	ref, err := json.Marshal(localDirectoryRef{LocalPath: shared, DaemonID: "daemon-1"})
	if err != nil {
		t.Fatalf("marshal ref: %v", err)
	}
	d := &Daemon{cfg: Config{WorkspacesRoot: root, DaemonID: "daemon-1"}}
	task := Task{
		WorkspaceID:      "ws-1",
		AgentID:          "agent-a",
		ProjectResources: []ProjectResourceData{{ID: "r1", ResourceType: localDirectoryResourceType, ResourceRef: ref}},
	}
	got, err := d.localDirectoryAssignmentForTask(task)
	if err != nil {
		t.Fatalf("localDirectoryAssignmentForTask: %v", err)
	}
	if got == nil || got.AgentHome {
		t.Fatalf("expected project shared assignment, got %+v", got)
	}
	if got.AbsPath != filepath.Clean(shared) {
		t.Fatalf("AbsPath = %q, want %q", got.AbsPath, filepath.Clean(shared))
	}
}

func TestWorkspaceRolePromptBlocks(t *testing.T) {
	home := buildWorkspaceRoleBlock(true, false, false)
	if !strings.Contains(home, "persistent agent workspace") || !strings.Contains(home, "skills") {
		t.Fatalf("agent home block missing persistence/skills guidance: %q", home)
	}
	shared := buildWorkspaceRoleBlock(false, false, true)
	if !strings.Contains(shared, "shared workspace for this issue") || !strings.Contains(shared, "skills") {
		t.Fatalf("shared issue block missing collaboration/skills guidance: %q", shared)
	}
	project := buildWorkspaceRoleBlock(false, true, false)
	if !strings.Contains(project, "project's shared workspace") || !strings.Contains(project, "skills") {
		t.Fatalf("project shared block missing collaboration/skills guidance: %q", project)
	}
}

func TestLeaderIssueAssignmentIsSeparateFromWorkerSharedWorkspace(t *testing.T) {
	root := t.TempDir()
	d := &Daemon{cfg: Config{WorkspacesRoot: root, DaemonID: "daemon-1"}}
	worker := Task{WorkspaceID: "ws-1", AgentID: "agent-worker", IssueID: "issue-1", IssueIdentifier: "AIC-12"}
	leader := Task{WorkspaceID: "ws-1", AgentID: "agent-leader", IssueID: "issue-1", IssueIdentifier: "AIC-12", IsLeaderTask: true}

	leaderAssign, err := d.localDirectoryAssignmentForTask(leader)
	if err != nil {
		t.Fatalf("leader assignment: %v", err)
	}
	if leaderAssign == nil || !leaderAssign.LeaderWorkspace || leaderAssign.SharedIssue || leaderAssign.AgentHome {
		t.Fatalf("leader assignment = %+v, want dedicated leader workspace", leaderAssign)
	}
	if !strings.HasPrefix(leaderAssign.AbsPath, filepath.Join(root, leaderWorkspacesDirName, "ws-1")) {
		t.Fatalf("leader workspace path = %q, want under .leader-workspaces", leaderAssign.AbsPath)
	}
	if _, err := os.Stat(filepath.Join(leaderAssign.AbsPath, leaderWorkspaceMarkerFile)); err != nil {
		t.Fatalf("leader workspace marker missing: %v", err)
	}

	workerAssign, err := d.localDirectoryAssignmentForTask(worker)
	if err != nil {
		t.Fatalf("worker assignment: %v", err)
	}
	if workerAssign == nil || !workerAssign.SharedIssue || workerAssign.LeaderWorkspace {
		t.Fatalf("worker assignment = %+v, want shared issue workspace", workerAssign)
	}
	if leaderAssign.AbsPath == workerAssign.AbsPath {
		t.Fatalf("leader and worker must not share one locked path: %q", leaderAssign.AbsPath)
	}
	// Same issue's leader workspace is stable across leader runs.
	again, err := d.localDirectoryAssignmentForTask(leader)
	if err != nil || again.AbsPath != leaderAssign.AbsPath {
		t.Fatalf("leader workspace not stable: got (%+v, %v), want %q", again, err, leaderAssign.AbsPath)
	}
}
