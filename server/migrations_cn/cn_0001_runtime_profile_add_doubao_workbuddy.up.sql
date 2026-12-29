-- CN dedicated migration channel. Keep this out of server/migrations so the
-- upstream numeric migration sequence never collides with CN-only runtimes.
-- Expand the runtime profile whitelist for Doubao Work (doubao) and WorkBuddy
-- (uses the CodeBuddy stream-json backend through the WorkBuddy lite wrapper).
-- Both values are added in one migration because this migration runs after all
-- upstream migrations and must be idempotent for databases that already
-- applied the former 1059/1060 CN migrations.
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
        'amp'
    )) NOT VALID;