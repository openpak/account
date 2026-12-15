-- A silent refresh when an accepted friendship becomes hidden or visible.
-- No block direction, reason or message is added to the event stream.
ALTER TABLE invalidation_events DROP CONSTRAINT invalidation_events_type_check;
ALTER TABLE invalidation_events ADD CONSTRAINT invalidation_events_type_check
 CHECK(type IN ('account_banned','account_unbanned','link_unlinked','account_delete_started','account_deleted',
 'credential_revoked','friend_requested','friend_accepted','friend_removed','invitation_sent','message','email_changed',
 'presence_changed','account_created','handle_assigned','account_restored',
 'leaderboard.record','achievement.unlocked','profile_updated','entitlement_changed','friend_changed'));

-- Accepted friendships survive a block, but neither side should see them.
-- Also hide outstanding requests made before block cancellation was introduced.
CREATE VIEW visible_friendships AS
SELECT f.* FROM friendships f
WHERE f.state <> 'removed'
  AND NOT EXISTS (
    SELECT 1 FROM account_blocks b
    WHERE (b.blocker_id = f.requester_id AND b.blocked_id = f.addressee_id)
       OR (b.blocker_id = f.addressee_id AND b.blocked_id = f.requester_id)
  );
