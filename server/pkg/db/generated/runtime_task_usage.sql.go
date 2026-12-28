package db

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"
)

const listRuntimeTaskUsageDaily = `-- name: ListRuntimeTaskUsageDaily :many
SELECT
    DATE(atq.started_at AT TIME ZONE $2::text) AS date,
    atq.agent_id,
    COALESCE(a.model, '')::text AS model,
    COUNT(*)::int AS task_count,
    COALESCE(SUM(GREATEST(EXTRACT(EPOCH FROM (COALESCE(atq.completed_at, atq.started_at) - atq.started_at)), 0)), 0)::bigint AS duration_seconds
FROM agent_task_queue atq
LEFT JOIN agent a ON a.id = atq.agent_id
WHERE atq.runtime_id = $1
  AND atq.started_at IS NOT NULL
  AND atq.started_at >= $3::timestamptz
GROUP BY DATE(atq.started_at AT TIME ZONE $2::text), atq.agent_id, COALESCE(a.model, '')
ORDER BY DATE(atq.started_at AT TIME ZONE $2::text) DESC, task_count DESC
`

type ListRuntimeTaskUsageDailyParams struct {
	RuntimeID pgtype.UUID        `json:"runtime_id"`
	Tz        string             `json:"tz"`
	Since     pgtype.Timestamptz `json:"since"`
}

type ListRuntimeTaskUsageDailyRow struct {
	Date            pgtype.Date `json:"date"`
	AgentID         pgtype.UUID `json:"agent_id"`
	Model           string      `json:"model"`
	TaskCount       int32       `json:"task_count"`
	DurationSeconds int64       `json:"duration_seconds"`
}

// Daily task-run aggregates scoped to one runtime. Used for providers whose
// CLI does not report per-task tokens (currently Doubao): the runtime detail
// page still gets a runtime-scoped "when / by agent / by model" view, based on
// the tasks this runtime actually executed rather than account-wide points.
func (q *Queries) ListRuntimeTaskUsageDaily(ctx context.Context, arg ListRuntimeTaskUsageDailyParams) ([]ListRuntimeTaskUsageDailyRow, error) {
	rows, err := q.db.Query(ctx, listRuntimeTaskUsageDaily, arg.RuntimeID, arg.Tz, arg.Since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ListRuntimeTaskUsageDailyRow{}
	for rows.Next() {
		var i ListRuntimeTaskUsageDailyRow
		if err := rows.Scan(
			&i.Date,
			&i.AgentID,
			&i.Model,
			&i.TaskCount,
			&i.DurationSeconds,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
