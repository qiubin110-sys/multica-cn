package execenv

import (
	"strings"
	"testing"
)

func TestRuntimeBriefAllowsRealWorkBeforeCommentDelivery(t *testing.T) {
	t.Parallel()

	issue := buildMetaSkillContent("claude", TaskContextForEnv{IssueID: "11111111-2222-3333-4444-555555555555"})
	for _, want := range []string{
		"Your workspace and tools are for doing the work",
		"do not stop at describing what you would do or posting a text reply",
		"Final results MUST be delivered via `multica issue comment add`",
		"comments are the reporting channel, not a cap on the tools you may use",
	} {
		if !strings.Contains(issue, want) {
			t.Errorf("issue brief missing work-before-report guidance %q", want)
		}
	}

	chat := buildMetaSkillContent("claude", TaskContextForEnv{ChatSessionID: "chat-1"})
	if !strings.Contains(chat, "Your workspace and tools are for doing the work") {
		t.Error("chat brief missing work-before-report guidance")
	}
}
