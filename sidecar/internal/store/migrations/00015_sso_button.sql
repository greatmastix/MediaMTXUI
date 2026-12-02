-- +goose Up
-- The sign-in button's text ("Login with example.com"); empty keeps "Sign in with SSO". A separate migration because
-- 14 already ran on a test install.
ALTER TABLE sso_config ADD COLUMN button_text TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sso_config DROP COLUMN button_text;
