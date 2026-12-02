-- +goose Up
-- Single sign-on (OpenID Connect, optional, off by default). sso_config holds the one provider an admin set up: its
-- issuer URL and the public client's id (authorization code with PKCE, no secret), and whether it is on.
-- sso_links ties an account to the provider's subject, made only after a successful sign-in round trip; a link counts
-- only while SSO is on with the issuer and client id it was made with. A counting link replaces the person's
-- password, passkey and authenticator-app sign-in; none of those is ever deleted by linking.
CREATE TABLE sso_config (
  id         INTEGER PRIMARY KEY CHECK (id = 1),
  issuer     TEXT NOT NULL,
  client_id  TEXT NOT NULL,
  enabled    INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
  updated_at INTEGER NOT NULL
) STRICT;

CREATE TABLE sso_links (
  user_id      INTEGER PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
  issuer       TEXT NOT NULL,
  client_id    TEXT NOT NULL,
  subject      TEXT NOT NULL,
  linked_at    INTEGER NOT NULL,
  last_used_at INTEGER,
  UNIQUE (issuer, subject)
) STRICT;

-- +goose Down
DROP TABLE sso_links;
DROP TABLE sso_config;
