-- CN-only: add the BYOK OpenAI-compatible runtime family and its encrypted
-- endpoint configuration. command_name stays NOT NULL but is the empty string
-- for this family: there is no local CLI to launch.
ALTER TABLE runtime_profile
    DROP CONSTRAINT IF EXISTS runtime_profile_protocol_family_check,
    ADD CONSTRAINT runtime_profile_protocol_family_check
    CHECK (protocol_family IN (
        'claude',
        'codebuddy',
        'workbuddy',
        'codex',
        'copilot',
        'opencode',
        'codearts',
        'openclaw',
        'hermes',
        'pi',
        'cursor',
        'kimi',
        'reasonix',
        'dsh',
        'kiro',
        'antigravity',
        'qoder',
        'qoderclicn',
        'traecli',
        'deveco',
        'grok',
        'doubao',
        'qwen',
        'qwenpaw',
        'mcode',
        'muse',
        'dim',
        'zeroclaw',
        'devin',
        'zcode',
        'droid',
        'amp',
        'openai_compatible'
    )) NOT VALID;

CREATE TABLE IF NOT EXISTS runtime_profile_byok (
    profile_id UUID PRIMARY KEY,
    workspace_id UUID NOT NULL,
    base_url TEXT NOT NULL,
    -- Sealed with agentsecret.FieldRuntimeProfileAPIKey. There is deliberately
    -- no plaintext key column: list/get APIs only ever expose api_key_last4.
    api_key_sealed BYTEA NOT NULL,
    api_key_last4 TEXT NOT NULL,
    default_model TEXT NOT NULL,
    model_allowlist JSONB NOT NULL DEFAULT '[]',
    max_output_tokens INTEGER NOT NULL DEFAULT 4096 CHECK (max_output_tokens BETWEEN 1 AND 131072),
    timeout_sec INTEGER NOT NULL DEFAULT 600 CHECK (timeout_sec BETWEEN 5 AND 86400),
    capability_level TEXT NOT NULL DEFAULT 'L1' CHECK (capability_level IN ('L0', 'L1')),
    allow_private BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_runtime_profile_byok_workspace
    ON runtime_profile_byok(workspace_id);
