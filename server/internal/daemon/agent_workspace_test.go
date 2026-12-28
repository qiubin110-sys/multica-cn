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
	task := Task{WorkspaceID: "ws-1", AgentID: "agent-a", Agent: &AgentData{Name: "豆包"}}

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
	leader := Task{WorkspaceID: "ws-1", AgentID: "agent-a", IsLeaderTask: true}
	if got, err := agentHomeAssignmentForTask(leader, root, "daemon-1"); err != nil || got != nil {
		t.Fatalf("leader = (%+v, %v), want nil", got, err)
	}
	quick := Task{WorkspaceID: "ws-1", AgentID: "agent-a", QuickCreatePrompt: "file an issue"}
	if got, err := agentHomeAssignmentForTask(quick, root, "daemon-1"); err != nil || got != nil {
		t.Fatalf("quick create = (%+v, %v), want nil", got, err)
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
	home := buildWorkspaceRoleBlock(true, false)
	if !strings.Contains(home, "persistent agent workspace") || !strings.Contains(home, "skills") {
		t.Fatalf("agent home block missing persistence/skills guidance: %q", home)
	}
	shared := buildWorkspaceRoleBlock(false, true)
	if !strings.Contains(shared, "project's shared workspace") || !strings.Contains(shared, "skills") {
		t.Fatalf("project shared block missing collaboration/skills guidance: %q", shared)
	}
}
