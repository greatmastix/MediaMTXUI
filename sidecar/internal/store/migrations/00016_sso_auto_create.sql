-- +goose Up
-- Automatic registration (D16, optional, off by default): when on, a first sign-in with SSO by someone who has no
-- account here creates one, with auto_role (never admin), linked to the provider's subject. An existing account is
-- never taken over by name or email.
ALTER TABLE sso_config ADD COLUMN auto_create INTEGER NOT NULL DEFAULT 0 CHECK (auto_create IN (0, 1));
ALTER TABLE sso_config ADD COLUMN auto_role TEXT NOT NULL DEFAULT 'streamer' CHECK (auto_role IN ('streamer', 'viewer', 'operator'));

-- +goose Down
ALTER TABLE sso_config DROP COLUMN auto_role;
ALTER TABLE sso_config DROP COLUMN auto_create;
