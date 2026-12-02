package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Single sign-on (D15): the provider's settings and the accounts linked to it.

// SSOConfig is the OpenID Connect provider an admin set up. The zero value is "not set up".
type SSOConfig struct {
	Issuer   string
	ClientID string
	// ButtonText is the sign-in button's whole text; empty means "Sign in with SSO".
	ButtonText string
	Enabled    bool
	UpdatedAt  time.Time
}

// SSOLink ties an account to a subject at the provider.
type SSOLink struct {
	UserID     int64
	Issuer     string
	ClientID   string
	Subject    string
	LinkedAt   time.Time
	LastUsedAt *time.Time
}

// Active reports whether the link counts under cfg: SSO is on, with the issuer and client id the link was made with.
// Only an active link replaces the person's other ways of signing in.
func (l SSOLink) Active(cfg SSOConfig) bool {
	return cfg.Enabled && l.Issuer == cfg.Issuer && l.ClientID == cfg.ClientID
}

// ErrSSOSubjectTaken is returned by LinkSSO when the subject is linked to another account.
var ErrSSOSubjectTaken = errors.New("this SSO account is linked to another person")

// SSOConfig returns the provider's settings (the zero value when none were ever saved).
func (s *Store) SSOConfig(ctx context.Context) (SSOConfig, error) {
	var c SSOConfig
	var updated int64
	err := s.db.QueryRowContext(ctx, `SELECT issuer, client_id, button_text, enabled, updated_at FROM sso_config WHERE id = 1`).
		Scan(&c.Issuer, &c.ClientID, &c.ButtonText, &c.Enabled, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return SSOConfig{}, nil
	}
	if err != nil {
		return SSOConfig{}, err
	}
	c.UpdatedAt = fromMS(updated)
	return c, nil
}

// SetSSOConfig saves the provider's settings.
func (s *Store) SetSSOConfig(ctx context.Context, c SSOConfig) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO sso_config (id, issuer, client_id, button_text, enabled, updated_at) VALUES (1, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET issuer = excluded.issuer, client_id = excluded.client_id, button_text = excluded.button_text,
		enabled = excluded.enabled, updated_at = excluded.updated_at`, c.Issuer, c.ClientID, c.ButtonText, c.Enabled, ms(s.now()))
	return err
}

// DisableSSO switches SSO off, keeping its settings and links (the break-glass command). It reports whether it was on.
func (s *Store) DisableSSO(ctx context.Context) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE sso_config SET enabled = 0, updated_at = ? WHERE id = 1 AND enabled = 1`, ms(s.now()))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

const ssoLinkSelect = `SELECT user_id, issuer, client_id, subject, linked_at, last_used_at FROM sso_links`

func scanSSOLink(row scanner) (SSOLink, error) {
	var l SSOLink
	var linked int64
	var used sql.NullInt64
	err := row.Scan(&l.UserID, &l.Issuer, &l.ClientID, &l.Subject, &linked, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return SSOLink{}, ErrNotFound
	}
	if err != nil {
		return SSOLink{}, err
	}
	l.LinkedAt, l.LastUsedAt = fromMS(linked), fromNullMS(used)
	return l, nil
}

// SSOLinkOf returns a user's link (ErrNotFound when they have none).
func (s *Store) SSOLinkOf(ctx context.Context, userID int64) (SSOLink, error) {
	return scanSSOLink(s.db.QueryRowContext(ctx, ssoLinkSelect+` WHERE user_id = ?`, userID))
}

// SSOLinkBySubject returns the link of a subject at an issuer (ErrNotFound when nobody linked it).
func (s *Store) SSOLinkBySubject(ctx context.Context, issuer, subject string) (SSOLink, error) {
	return scanSSOLink(s.db.QueryRowContext(ctx, ssoLinkSelect+` WHERE issuer = ? AND subject = ?`, issuer, subject))
}

// SSOLinks returns every link.
func (s *Store) SSOLinks(ctx context.Context) ([]SSOLink, error) {
	rows, err := s.db.QueryContext(ctx, ssoLinkSelect+` ORDER BY user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SSOLink
	for rows.Next() {
		l, err := scanSSOLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// LinkSSO links a user to a subject, replacing a link they had. A subject linked to someone else is refused
// (ErrSSOSubjectTaken).
func (s *Store) LinkSSO(ctx context.Context, l SSOLink) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // after Commit, a no-op
	var other int64
	err = tx.QueryRowContext(ctx, `SELECT user_id FROM sso_links WHERE issuer = ? AND subject = ?`, l.Issuer, l.Subject).Scan(&other)
	switch {
	case err == nil && other != l.UserID:
		return ErrSSOSubjectTaken
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sso_links (user_id, issuer, client_id, subject, linked_at, last_used_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET issuer = excluded.issuer, client_id = excluded.client_id,
		subject = excluded.subject, linked_at = excluded.linked_at, last_used_at = excluded.last_used_at`,
		l.UserID, l.Issuer, l.ClientID, l.Subject, ms(s.now()), ms(s.now())); err != nil {
		return err
	}
	return tx.Commit()
}

// UnlinkSSO removes a user's link (ErrNotFound when they had none).
func (s *Store) UnlinkSSO(ctx context.Context, userID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sso_links WHERE user_id = ?`, userID)
	return affected(res, err)
}

// SSOLinkUsed records a sign-in with a link.
func (s *Store) SSOLinkUsed(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sso_links SET last_used_at = ? WHERE user_id = ?`, ms(s.now()), userID)
	return err
}

// DeleteNonSSOSessions ends the sessions of the users whose links are active under cfg that did not start with SSO
// (all users with an active link when userID is 0, else only that user). It returns how many ended.
func (s *Store) DeleteNonSSOSessions(ctx context.Context, cfg SSOConfig, userID int64) (int64, error) {
	if !cfg.Enabled {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE auth_method != 'sso' AND user_id IN
		(SELECT user_id FROM sso_links WHERE issuer = ? AND client_id = ? AND (? = 0 OR user_id = ?))`,
		cfg.Issuer, cfg.ClientID, userID, userID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
