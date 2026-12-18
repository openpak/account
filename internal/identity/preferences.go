package identity

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Preferences holds player-controlled opt-outs for canonical official accounts
// (such as PakkaOfficial).
type Preferences struct {
	AccountID                 string
	MuteOfficialNotifications bool
	OptOutOfficialGifts       bool
}

// SetOfficial marks or unmarks an account as a canonical OpenPak official
// account (e.g. PakkaOfficial). Returns ErrNotFound when the account does not
// exist or has been deleted.
func (s *Service) SetOfficial(ctx context.Context, accountID string, official bool) error {
	if accountID == "" {
		return ErrNotFound
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE accounts SET is_official = $2, updated_at = now() WHERE id = $1 AND status <> 'deleted'`,
		accountID, official)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// GetPreferences returns an account's official-account notification and event
// gift preferences, defaulting to both false when no row has been written yet.
func (s *Service) GetPreferences(ctx context.Context, accountID string) (Preferences, error) {
	if accountID == "" {
		return Preferences{}, ErrNotFound
	}
	var exists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM accounts WHERE id = $1 AND status <> 'deleted')`,
		accountID).Scan(&exists); err != nil {
		return Preferences{}, err
	}
	if !exists {
		return Preferences{}, ErrNotFound
	}
	p := Preferences{AccountID: accountID}
	err := s.pool.QueryRow(ctx,
		`SELECT mute_official_notifications, opt_out_official_gifts FROM account_preferences WHERE account_id = $1`,
		accountID).Scan(&p.MuteOfficialNotifications, &p.OptOutOfficialGifts)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return Preferences{}, err
	}
	return p, nil
}

// UpdatePreferences updates whichever preference fields are non-nil and
// returns the resulting preference state.
func (s *Service) UpdatePreferences(ctx context.Context, accountID string, muteOfficial, optOutGifts *bool) (Preferences, error) {
	cur, err := s.GetPreferences(ctx, accountID)
	if err != nil {
		return Preferences{}, err
	}
	if muteOfficial != nil {
		cur.MuteOfficialNotifications = *muteOfficial
	}
	if optOutGifts != nil {
		cur.OptOutOfficialGifts = *optOutGifts
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO account_preferences (account_id, mute_official_notifications, opt_out_official_gifts, updated_at)
		VALUES ($1, $2, $3, now())
		ON CONFLICT (account_id) DO UPDATE
		SET mute_official_notifications = EXCLUDED.mute_official_notifications,
		    opt_out_official_gifts = EXCLUDED.opt_out_official_gifts,
		    updated_at = now()`,
		accountID, cur.MuteOfficialNotifications, cur.OptOutOfficialGifts); err != nil {
		return Preferences{}, err
	}
	return cur, nil
}
