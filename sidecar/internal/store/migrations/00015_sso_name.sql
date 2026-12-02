-- +goose Up
-- The provider's name for the sign-in button ("Sign in with Pocket ID"); empty keeps "Sign in with SSO". A separate
-- migration because 14 already ran on a test install.
ALTER TABLE sso_config ADD COLUMN name TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sso_config DROP COLUMN name;
