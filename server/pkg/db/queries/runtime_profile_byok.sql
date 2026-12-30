-- BYOK OpenAI-compatible runtime configuration. Kept out of runtime_profile
-- so existing generated scans and SELECT * queries do not change.

-- name: UpsertRuntimeProfileBYOK :one
INSERT INTO runtime_profile_byok (
    profile_id,
    workspace_id,
    base_url,
    api_key_sealed,
    api_key_last4,
    default_model,
    model_allowlist,
    max_output_tokens,
    timeout_sec,
    capability_level,
    allow_private
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (profile_id) DO UPDATE SET
    base_url         = EXCLUDED.base_url,
    api_key_sealed   = EXCLUDED.api_key_sealed,
    api_key_last4    = EXCLUDED.api_key_last4,
    default_model    = EXCLUDED.default_model,
    model_allowlist  = EXCLUDED.model_allowlist,
    max_output_tokens = EXCLUDED.max_output_tokens,
    timeout_sec      = EXCLUDED.timeout_sec,
    capability_level = EXCLUDED.capability_level,
    allow_private    = EXCLUDED.allow_private,
    updated_at       = now()
RETURNING *;

-- name: GetRuntimeProfileBYOK :one
SELECT * FROM runtime_profile_byok
WHERE profile_id = $1 AND workspace_id = $2;

-- name: DeleteRuntimeProfileBYOK :exec
DELETE FROM runtime_profile_byok
WHERE profile_id = $1 AND workspace_id = $2;
