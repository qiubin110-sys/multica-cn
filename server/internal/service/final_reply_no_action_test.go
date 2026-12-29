package service

import (
	"encoding/json"
	"strings"
	"testing"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func taskWithOutput(output string, leader bool) db.AgentTaskQueue {
	raw, _ := json.Marshal(protocol.TaskCompletedPayload{TaskID: "t1", Output: output})
	return db.AgentTaskQueue{Result: raw, IsLeaderTask: leader}
}

func TestFinalReplySuppressesLeaderNoActionSentinel(t *testing.T) {
	t.Parallel()
	for _, output := range []string{
		"no_action: waiting for worker",
		"NO_ACTION：nothing to do",
		"  no_action  ",
	} {
		if got := finalReplyFromOutput(taskWithOutput(output, true)); got != "" {
			t.Fatalf("leader output %q should be suppressed, got %q", output, got)
		}
	}
	if got := finalReplyFromOutput(taskWithOutput("no_action: worker role", false)); !strings.Contains(got, "no_action") {
		t.Fatalf("non-leader output should not be suppressed as leader no_action, got %q", got)
	}
	if got := finalReplyFromOutput(taskWithOutput("已整理完毕，下一步请 @Antigravity 复核", true)); !strings.Contains(got, "Antigravity") {
		t.Fatalf("normal leader output should be posted, got %q", got)
	}
}