-- Official accounts (e.g. PakkaOfficial), per-account official-notification /
-- event-gift preferences, and silent friend_changed invalidation events (#588).

ALTER TABLE accounts
    ADD COLUMN IF NOT EXISTS is_official BOOLEAN NOT NULL DEFAULT false;

CREATE INDEX IF NOT EXISTS idx_accounts_official
    ON accounts(id) WHERE is_official;

-- Mark canonical PakkaOfficial account when present in this database.
UPDATE accounts
SET is_official = true
WHERE id = '5904a05f-bd4e-4bb6-ac01-444247624e29'
   OR lower(handle) = 'pakkaofficial';

CREATE TABLE IF NOT EXISTS account_preferences (
    account_id                  UUID PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    mute_official_notifications BOOLEAN NOT NULL DEFAULT false,
    opt_out_official_gifts      BOOLEAN NOT NULL DEFAULT false,
    updated_at                  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Allow silent friend_changed refreshes (no push or console toast) on the
-- durable invalidation event stream.
ALTER TABLE invalidation_events DROP CONSTRAINT IF EXISTS invalidation_events_type_check;
ALTER TABLE invalidation_events ADD CONSTRAINT invalidation_events_type_check
    CHECK (type IN (
        'account_banned','account_unbanned','link_unlinked','account_delete_started','account_deleted',
        'credential_revoked','friend_requested','friend_accepted','friend_removed','invitation_sent',
        'message','email_changed','presence_changed','account_created','handle_assigned',
        'account_restored','leaderboard.record','achievement.unlocked','profile_updated',
        'entitlement_changed','friend_changed'
    ));
