package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/logger"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// agentDeleteBlocker reports why an archived agent cannot be permanently
// deleted yet. The rows behind these blockers either have NOT NULL owner
// columns (squad leader, autopilot assignee) or own channel credentials, so
// silently cascading them would either violate the schema or disconnect a
// shared integration without warning.
type agentDeleteBlocker struct {
	reason string
}

func (e agentDeleteBlocker) Error() string { return e.reason }

func checkAgentDeleteBlockers(ctx context.Context, q dbExecutor, agentID pgtype.UUID) error {
	var squadCount, autopilotCount, channelCount, larkCount int
	err := q.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM squad WHERE leader_id = $1),
			(SELECT count(*) FROM autopilot WHERE assignee_type = 'agent' AND assignee_id = $1),
			(SELECT count(*) FROM channel_installation WHERE agent_id = $1),
			(SELECT count(*) FROM lark_installation WHERE agent_id = $1)
	`, agentID).Scan(&squadCount, &autopilotCount, &channelCount, &larkCount)
	if err != nil {
		return err
	}
	switch {
	case squadCount > 0:
		return agentDeleteBlocker{reason: "this agent is still a squad leader; reassign the squad leader before deleting it"}
	case autopilotCount > 0:
		return agentDeleteBlocker{reason: "this agent is still assigned to an autopilot; reassign the autopilot before deleting it"}
	case channelCount > 0:
		return agentDeleteBlocker{reason: "this agent still has a bound channel installation; remove the channel binding before deleting it"}
	case larkCount > 0:
		return agentDeleteBlocker{reason: "this agent still has a bound Lark installation; remove the Lark binding before deleting it"}
	default:
		return nil
	}
}

// deleteArchivedAgentRows removes the agent's private runtime data, then the
// agent row itself. Shared workspace records (issues, projects, docs) stay in
// place; references to the deleted agent are cleared. The order matters because
// this local deployment runs without DB-level foreign key constraints (the
// upstream migrations dropped them for performance), so each dependent family
// must be removed before its parent row.
//
// The caller must hold the agent row lock and must already have verified that
// the agent is archived.
func deleteArchivedAgentRows(ctx context.Context, tx pgx.Tx, agentID pgtype.UUID) error {
	statements := []string{
		// Materialize the sets first: later statements delete the parent rows.
		`CREATE TEMP TABLE _agent_delete_chat_sessions ON COMMIT DROP AS
			SELECT id FROM chat_session WHERE agent_id = $1`,
		`CREATE TEMP TABLE _agent_delete_tasks ON COMMIT DROP AS
			SELECT id FROM agent_task_queue WHERE agent_id = $1`,
		`CREATE TEMP TABLE _agent_delete_comments ON COMMIT DROP AS
			SELECT id FROM comment WHERE author_type = 'agent' AND author_id = $1`,

		// Comments authored by the agent and comment-side dependents.
		`UPDATE comment SET parent_id = NULL
			WHERE parent_id IN (SELECT id FROM _agent_delete_comments)
			  AND id NOT IN (SELECT id FROM _agent_delete_comments)`,
		`UPDATE comment SET question_answer_comment_id = NULL
			WHERE question_answer_comment_id IN (SELECT id FROM _agent_delete_comments)
			  AND id NOT IN (SELECT id FROM _agent_delete_comments)`,
		`DELETE FROM comment_reaction
			WHERE comment_id IN (SELECT id FROM _agent_delete_comments)`,
		`DELETE FROM comment_idempotency_receipt
			WHERE comment_id IN (SELECT id FROM _agent_delete_comments)`,
		`DELETE FROM comment_delivery_obligation
			WHERE agent_id = $1
			   OR authoring_task_id IN (SELECT id FROM _agent_delete_tasks)
			   OR comment_id IN (SELECT id FROM _agent_delete_comments)`,
		`UPDATE task_supplement SET comment_id = NULL
			WHERE comment_id IN (SELECT id FROM _agent_delete_comments)`,
		`DELETE FROM attachment
			WHERE comment_id IN (SELECT id FROM _agent_delete_comments)`,
		`DELETE FROM comment
			WHERE id IN (SELECT id FROM _agent_delete_comments)`,
		`UPDATE comment SET quick_action_id = NULL
			WHERE quick_action_id IN (
				SELECT id FROM quick_action WHERE assignee_type = 'agent' AND assignee_id = $1
			)`,
		`UPDATE comment SET source_task_id = NULL
			WHERE source_task_id IN (SELECT id FROM _agent_delete_tasks)`,

		// Shared records that point at the agent's tasks/comments: detach or
		// remove the agent-owned wakeup/notification state before deleting tasks.
		`UPDATE doc_comment SET source_task_id = NULL
			WHERE source_task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`UPDATE doc_version SET task_id = NULL
			WHERE task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`UPDATE issue_child_event SET source_task_id = NULL
			WHERE source_task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`DELETE FROM issue_wakeup
			WHERE agent_id = $1
			   OR source_task_id IN (SELECT id FROM _agent_delete_tasks)
			   OR last_task_id IN (SELECT id FROM _agent_delete_tasks)
			   OR parent_comment_id IN (SELECT id FROM _agent_delete_comments)`,
		`UPDATE issue_wakeup SET filter_agent_id = NULL WHERE filter_agent_id = $1`,
		`UPDATE issue_wakeup SET filter_task_id = NULL
			WHERE filter_task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`DELETE FROM issue_wakeup_receipt
			WHERE task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`DELETE FROM issue_pending_report
			WHERE request_task_id IN (SELECT id FROM _agent_delete_tasks)
			   OR owed_by_task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`UPDATE issue_source_context SET origin_task_id = NULL
			WHERE origin_task_id IN (SELECT id FROM _agent_delete_tasks)`,

		// Agent-owned environments, unread state, app requests, and usage rows.
		`DELETE FROM issue_environment
			WHERE agent_id = $1 OR task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`DELETE FROM issue_unread
			WHERE agent_id = $1 OR task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`DELETE FROM app_action_request
			WHERE agent_id = $1
			   OR task_id IN (SELECT id FROM _agent_delete_tasks)
			   OR chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`DELETE FROM app_tool_call
			WHERE agent_id = $1
			   OR task_id IN (SELECT id FROM _agent_delete_tasks)
			   OR chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,

		// Chat session children (messages, drafts, bindings, cards, attachments).
		`DELETE FROM chat_draft_restore
			WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)
			   OR task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`DELETE FROM chat_submission_receipt
			WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`DELETE FROM agent_builder_draft
			WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`DELETE FROM chat_task_supplement
			WHERE task_id IN (SELECT id FROM _agent_delete_tasks)
			   OR chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`DELETE FROM lark_outbound_card_message
			WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)
			   OR task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`DELETE FROM channel_outbound_card_message
			WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)
			   OR task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`DELETE FROM lark_chat_session_binding
			WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`DELETE FROM channel_chat_session_binding
			WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`DELETE FROM channel_chat_context_generation
			WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`DELETE FROM chat_wakeup
			WHERE agent_id = $1
			   OR chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`DELETE FROM chat_session_agent_state
			WHERE agent_id = $1
			   OR chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`DELETE FROM chat_pinned_agent WHERE agent_id = $1`,
		`DELETE FROM attachment
			WHERE task_id IN (SELECT id FROM _agent_delete_tasks)
			   OR chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)
			   OR chat_message_id IN (
					SELECT id FROM chat_message
					WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)
			   )
			   OR (uploader_type = 'agent' AND uploader_id = $1)`,

		// Task children and supplemental/context rows.
		`DELETE FROM task_supplement
			WHERE task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`DELETE FROM task_supplement_capability
			WHERE task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`DELETE FROM task_context_receipt
			WHERE task_id IN (SELECT id FROM _agent_delete_tasks)`,

		// Shared work references: keep issues/projects, clear the deleted agent.
		`UPDATE project SET
			chat_session_id = NULL
			WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`UPDATE project SET
			checkin_last_task_id = CASE WHEN checkin_last_task_id IN (SELECT id FROM _agent_delete_tasks) THEN NULL ELSE checkin_last_task_id END,
			checkin_last_silent_task_id = CASE WHEN checkin_last_silent_task_id IN (SELECT id FROM _agent_delete_tasks) THEN NULL ELSE checkin_last_silent_task_id END`,
		`DELETE FROM project_member_chat
			WHERE lead_agent_id = $1
			   OR chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)
			   OR checkin_last_task_id IN (SELECT id FROM _agent_delete_tasks)
			   OR checkin_last_silent_task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`UPDATE project SET lead_agent_id = NULL WHERE lead_agent_id = $1`,
		`UPDATE project SET lead_id = NULL, lead_type = NULL
			WHERE lead_type = 'agent' AND lead_id = $1`,
		`DELETE FROM quick_action
			WHERE assignee_type = 'agent' AND assignee_id = $1`,
		`UPDATE issue SET assignee_id = NULL, assignee_type = NULL
			WHERE assignee_type = 'agent' AND assignee_id = $1`,
		`UPDATE autopilot SET target_chat_session_id = NULL
			WHERE target_chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`UPDATE autopilot_run SET task_id = NULL
			WHERE task_id IN (SELECT id FROM _agent_delete_tasks)`,

		// Detach surviving tasks from doomed rows before deleting the task set.
		`UPDATE agent_task_queue SET parent_task_id = NULL
			WHERE parent_task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`UPDATE agent_task_queue SET delegated_from_task_id = NULL
			WHERE delegated_from_task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`UPDATE agent_task_queue SET escalation_for_task_id = NULL
			WHERE escalation_for_task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`UPDATE agent_task_queue SET rerun_of_task_id = NULL
			WHERE rerun_of_task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`UPDATE agent_task_queue SET retry_of_task_id = NULL
			WHERE retry_of_task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`UPDATE agent_task_queue SET chat_input_task_id = NULL
			WHERE chat_input_task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`UPDATE agent_task_queue SET chat_session_id = NULL
			WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`UPDATE agent_task_queue SET trigger_comment_id = NULL
			WHERE trigger_comment_id IN (SELECT id FROM _agent_delete_comments)`,
		`UPDATE chat_message SET task_id = NULL
			WHERE task_id IN (SELECT id FROM _agent_delete_tasks)`,

		// Agent-owned configuration, credentials, access grants, and analytics.
		`DELETE FROM agent_app WHERE agent_id = $1`,
		`DELETE FROM agent_invocation_target WHERE agent_id = $1`,
		`DELETE FROM agent_mcp_server WHERE agent_id = $1`,
		`DELETE FROM agent_skill WHERE agent_id = $1`,
		`DELETE FROM agent_to_label WHERE agent_id = $1`,
		`DELETE FROM daemon_connection WHERE agent_id = $1`,
		`DELETE FROM task_token
			WHERE agent_id = $1 OR task_id IN (SELECT id FROM _agent_delete_tasks)`,
		`DELETE FROM task_usage_hourly WHERE agent_id = $1`,
		`DELETE FROM task_usage_hourly_dirty WHERE agent_id = $1`,
		`DELETE FROM dingtalk_group_route WHERE agent_id = $1`,
		`DELETE FROM wecom_install_session WHERE agent_id = $1`,
		`DELETE FROM weixin_login_session WHERE agent_id = $1`,

		// Finally remove the agent's conversations, tasks, and row.
		`DELETE FROM chat_message
			WHERE chat_session_id IN (SELECT id FROM _agent_delete_chat_sessions)`,
		`DELETE FROM chat_session WHERE agent_id = $1`,
		`DELETE FROM agent_task_queue WHERE agent_id = $1`,
	}

	for i, stmt := range statements {
		var err error
		if strings.Contains(stmt, "$1") {
			_, err = tx.Exec(ctx, stmt, agentID)
		} else {
			_, err = tx.Exec(ctx, stmt)
		}
		if err != nil {
			return fmt.Errorf("cleanup statement %d: %w", i+1, err)
		}
	}
	return nil
}

// DeleteAgent permanently removes an already-archived user agent and its
// private runtime data. Only archived agents can be deleted; active agents must
// be archived first so the destructive action is always an explicit second step.
func (h *Handler) DeleteAgent(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	agent, ok := h.loadAgentForUser(w, r, id)
	if !ok {
		return
	}
	if !h.canManageAgent(w, r, agent) {
		return
	}
	if agent.SystemKey.Valid && agent.SystemKey.String != "" {
		writeError(w, http.StatusBadRequest, "built-in agents cannot be permanently deleted")
		return
	}
	if !agent.ArchivedAt.Valid {
		writeError(w, http.StatusConflict, "agent must be archived before it can be deleted")
		return
	}

	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		slog.Warn("begin delete agent transaction failed", append(logger.RequestAttrs(r), "error", err, "agent_id", id)...)
		writeError(w, http.StatusInternalServerError, "failed to delete agent")
		return
	}
	defer tx.Rollback(ctx)

	qtx := h.Queries.WithTx(tx)
	locked, err := qtx.GetAgentForUpdate(ctx, agent.ID)
	if err != nil {
		slog.Warn("lock agent for delete failed", append(logger.RequestAttrs(r), "error", err, "agent_id", id)...)
		writeError(w, http.StatusInternalServerError, "failed to delete agent")
		return
	}
	if !locked.ArchivedAt.Valid {
		writeError(w, http.StatusConflict, "agent must be archived before it can be deleted")
		return
	}
	if locked.SystemKey.Valid && locked.SystemKey.String != "" {
		writeError(w, http.StatusBadRequest, "built-in agents cannot be permanently deleted")
		return
	}
	if err := checkAgentDeleteBlockers(ctx, tx, locked.ID); err != nil {
		var blocker agentDeleteBlocker
		if errors.As(err, &blocker) {
			writeError(w, http.StatusConflict, blocker.reason)
			return
		}
		slog.Warn("check agent delete blockers failed", append(logger.RequestAttrs(r), "error", err, "agent_id", id)...)
		writeError(w, http.StatusInternalServerError, "failed to delete agent")
		return
	}
	if err := deleteArchivedAgentRows(ctx, tx, locked.ID); err != nil {
		slog.Warn("delete agent rows failed", append(logger.RequestAttrs(r), "error", err, "agent_id", id)...)
		writeError(w, http.StatusInternalServerError, "failed to delete agent")
		return
	}
	tag, err := tx.Exec(ctx, `DELETE FROM agent WHERE id = $1 AND archived_at IS NOT NULL`, locked.ID)
	if err != nil {
		slog.Warn("delete agent row failed", append(logger.RequestAttrs(r), "error", err, "agent_id", id)...)
		writeError(w, http.StatusInternalServerError, "failed to delete agent")
		return
	}
	if tag.RowsAffected() != 1 {
		writeError(w, http.StatusConflict, "agent is no longer archived")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		slog.Warn("commit delete agent failed", append(logger.RequestAttrs(r), "error", err, "agent_id", id)...)
		writeError(w, http.StatusInternalServerError, "failed to delete agent")
		return
	}

	wsID := uuidToString(agent.WorkspaceID)
	userID := requestUserID(r)
	actorType, actorID := h.resolveActor(r, userID, wsID)
	slog.Info("agent permanently deleted", append(logger.RequestAttrs(r), "agent_id", id, "workspace_id", wsID)...)
	h.publish(protocol.EventAgentDeleted, wsID, actorType, actorID, map[string]any{"agent_id": id})
	h.notifyWorkspaceAgentsChanged(ctx, agent.WorkspaceID)
	w.WriteHeader(http.StatusNoContent)
}
