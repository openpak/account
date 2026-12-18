// Package social implements the canonical friend graph and interaction
// enforcement (PRD SW-05): the core owns relationships and blocks; adapters
// receive projections and answers, never another authoritative store.
package social

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrInvalid           = errors.New("social: invalid request")
	ErrAccountUnknown    = errors.New("social: account unknown or inactive")
	ErrSelfRequest       = errors.New("social: self-interaction not permitted")
	ErrBlocked           = errors.New("social: blocked")
	ErrNotPending        = errors.New("social: request not pending")
	ErrReversePending    = errors.New("social: addressee already requested")
	ErrOfficialProtected = errors.New("social: official account is protected")
)

type State string

const (
	Pending  State = "pending"
	Accepted State = "accepted"
	Removed  State = "removed"
)

type Friendship struct {
	ID     string
	State  State
	Other  string // the other account's ID
	WithID string
}

type Friend struct {
	AccountID    string
	DisplayName  string
	LastSeenUnix int64
	// FriendsSinceUnix is when the friendship was accepted (the accepted row's updated_at: a
	// request is created pending and only changes when it is answered).
	FriendsSinceUnix int64
	IsOfficial       bool
}

// Relationship is the viewpoint of account on other.
type Relationship int

const (
	RelNone Relationship = iota
	RelFriends
	RelPendingIncoming
	RelPendingOutgoing
	RelBlockedBySelf
	RelBlockedByOther
)

// Emitter is the events stream, so a friend request can wake a companion app.
// Emitting inside the request's own transaction means a notification is never
// promised for a request that failed to commit.
type Emitter interface {
	EmitTx(ctx context.Context, tx pgx.Tx, typ, accountID, namespace, subjectID string) error
}

type Service struct {
	pool    *pgxpool.Pool
	emitter Emitter
}

func New(pool *pgxpool.Pool, emitter Emitter) *Service {
	return &Service{pool: pool, emitter: emitter}
}

// RequestFriend creates a pending friendship request. Idempotent while
// pending or accepted for the same pair and direction.
func (s *Service) RequestFriend(ctx context.Context, requesterID, addresseeID, idempotencyKey string) (*Friendship, error) {
	if !uuidRe.MatchString(requesterID) || !uuidRe.MatchString(addresseeID) {
		return nil, ErrInvalid
	}
	if requesterID == addresseeID {
		return nil, ErrSelfRequest
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := requireActivePair(ctx, tx, requesterID, addresseeID); err != nil {
		return nil, err
	}
	if err := requireNoBlock(ctx, tx, requesterID, addresseeID); err != nil {
		return nil, err
	}

	// Canonical pair rule (review P2 #7): one relationship row per unordered
	// pair, enforced by friendships_unordered_active for non-removed states.
	// Any active row in EITHER direction is the relationship.

	// Active same-direction row: idempotent.
	var id string
	var state State
	err = tx.QueryRow(ctx, `SELECT id, state FROM friendships
		WHERE requester_id=$1 AND addressee_id=$2 AND state IN ('pending','accepted')
		FOR UPDATE`, requesterID, addresseeID).Scan(&id, &state)
	switch {
	case err == nil:
		return &Friendship{ID: id, State: state, WithID: addresseeID}, tx.Commit(ctx)
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, err
	}
	// Active reverse-direction row: pending → surface for accept;
	// accepted → they are already friends (idempotent success).
	err = tx.QueryRow(ctx, `SELECT id, state FROM friendships
		WHERE requester_id=$1 AND addressee_id=$2 AND state IN ('pending','accepted')
		FOR UPDATE`, addresseeID, requesterID).Scan(&id, &state)
	switch {
	case err == nil && state == Accepted:
		return &Friendship{ID: id, State: Accepted, WithID: addresseeID}, tx.Commit(ctx)
	case err == nil:
		return nil, ErrReversePending
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, err
	}

	// No active rows either direction: re-open this direction's removed row,
	// or insert fresh. The partial unique index guards concurrent racers.
	f := &Friendship{ID: newUUID(), State: Pending, WithID: addresseeID}
	tag, err := tx.Exec(ctx, `INSERT INTO friendships (id, requester_id, addressee_id, state, idempotency_key)
		VALUES ($1,$2,$3,'pending',$4)
		ON CONFLICT (requester_id, addressee_id) DO UPDATE
		SET state='pending', idempotency_key=EXCLUDED.idempotency_key, updated_at=now()
		WHERE friendships.state='removed'`, f.ID, requesterID, addresseeID, idempotencyKey)
	if err != nil {
		return nil, fmt.Errorf("social: request: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return nil, ErrNotPending // a removed row could not be re-opened
	}
	// The addressee is who needs to hear about this, so they are the event's
	// account; the requester is its subject. Every path that returns earlier is
	// idempotent, so asking twice cannot notify twice.
	if s.emitter != nil {
		if err := s.emitter.EmitTx(ctx, tx, "friend_requested", addresseeID, "", requesterID); err != nil {
			return nil, err
		}
	}
	return f, tx.Commit(ctx)
}

// AcceptFriend accepts a pending incoming request. Idempotent when already
// accepted.
func (s *Service) AcceptFriend(ctx context.Context, addresseeID, requesterID, _ string) (State, error) {
	if !uuidRe.MatchString(addresseeID) || !uuidRe.MatchString(requesterID) {
		return "", ErrInvalid
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `UPDATE friendships SET state='accepted', updated_at=now()
		WHERE requester_id=$1 AND addressee_id=$2 AND state='pending'`, requesterID, addresseeID)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 1 {
		// The requester is who has been waiting; every surface they use (console
		// friends servers, the phone) learns of the acceptance through this event.
		if s.emitter != nil {
			if err := s.emitter.EmitTx(ctx, tx, "friend_accepted", requesterID, "", addresseeID); err != nil {
				return "", err
			}
		}
		return Accepted, tx.Commit(ctx)
	}
	var state State
	err = s.pool.QueryRow(ctx, `SELECT state FROM friendships
		WHERE requester_id=$1 AND addressee_id=$2`, requesterID, addresseeID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if state == Accepted {
		return Accepted, nil
	}
	return "", ErrNotPending
}

var ErrNotFound = errors.New("social: not found")

// RemoveFriend ends a pending or accepted friendship from either side.
// Idempotent when absent or already removed.
func (s *Service) RemoveFriend(ctx context.Context, accountID, otherID string) error {
	if !uuidRe.MatchString(accountID) || !uuidRe.MatchString(otherID) {
		return ErrInvalid
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if official, err := anyOfficial(ctx, tx, accountID, otherID); err != nil {
		return err
	} else if official {
		return ErrOfficialProtected
	}
	tag, err := tx.Exec(ctx, `UPDATE friendships SET state='removed', updated_at=now()
		WHERE state IN ('pending','accepted')
		AND ((requester_id=$1 AND addressee_id=$2) OR (requester_id=$2 AND addressee_id=$1))`,
		accountID, otherID)
	if err != nil {
		return err
	}
	// Both sides lose a list entry (or a pending request); tell both, each with
	// the other as subject, so every surface can drop it without a full resync.
	if tag.RowsAffected() == 1 && s.emitter != nil {
		if err := s.emitter.EmitTx(ctx, tx, "friend_removed", accountID, "", otherID); err != nil {
			return err
		}
		if err := s.emitter.EmitTx(ctx, tx, "friend_removed", otherID, "", accountID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ListFriends returns accepted friends with minimal profile projection.
// Official accounts (e.g. PakkaOfficial) stay accepted friends in the canonical
// graph (GetRelationship, CheckInteraction, RemoveFriend/Block protection) but
// are omitted from players' visible friend lists so consoles, web, and the app
// stay uncluttered.
func (s *Service) ListFriends(ctx context.Context, accountID string) ([]Friend, error) {
	if !uuidRe.MatchString(accountID) {
		return nil, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `SELECT other, acc.display_name,
		coalesce(extract(epoch FROM greatest(
		 (SELECT max(created_at) FROM sessions WHERE account_id=fr.other),
		 (SELECT max(updated_at) FROM adapter_sessions WHERE account_id=fr.other),
		 (SELECT max(ended_at) FROM play_sessions WHERE account_id=fr.other)
		))::bigint,0), extract(epoch FROM fr.since)::bigint, acc.is_official FROM (
		SELECT CASE WHEN requester_id=$1 THEN addressee_id ELSE requester_id END AS other, updated_at AS since
		FROM friendships WHERE state='accepted' AND (requester_id=$1 OR addressee_id=$1)
	) fr JOIN accounts acc ON acc.id = fr.other AND acc.status NOT IN ('deleted','deletion_pending') AND acc.is_official = false ORDER BY acc.display_name`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Friend
	for rows.Next() {
		var f Friend
		if err := rows.Scan(&f.AccountID, &f.DisplayName, &f.LastSeenUnix, &f.FriendsSinceUnix, &f.IsOfficial); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListIncomingRequests returns accounts with a pending request to accountID.
func (s *Service) ListIncomingRequests(ctx context.Context, accountID string) ([]Friend, error) {
	if !uuidRe.MatchString(accountID) {
		return nil, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `SELECT f.requester_id, acc.display_name, acc.is_official
		FROM friendships f JOIN accounts acc ON acc.id = f.requester_id AND acc.status NOT IN ('deleted','deletion_pending')
		WHERE f.addressee_id=$1 AND f.state='pending' ORDER BY f.created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Friend
	for rows.Next() {
		var f Friend
		if err := rows.Scan(&f.AccountID, &f.DisplayName, &f.IsOfficial); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetRelationship returns account's relationship viewpoint on other. Blocks
// take precedence over friendship rows.
func (s *Service) GetRelationship(ctx context.Context, accountID, otherID string) (Relationship, error) {
	if !uuidRe.MatchString(accountID) || !uuidRe.MatchString(otherID) {
		return RelNone, ErrInvalid
	}
	var bSelf, bOther bool
	if err := s.pool.QueryRow(ctx, `SELECT
			EXISTS(SELECT 1 FROM account_blocks WHERE blocker_id=$1 AND blocked_id=$2),
			EXISTS(SELECT 1 FROM account_blocks WHERE blocker_id=$2 AND blocked_id=$1)`,
		accountID, otherID).Scan(&bSelf, &bOther); err != nil {
		return RelNone, err
	}
	if bSelf {
		return RelBlockedBySelf, nil
	}
	if bOther {
		return RelBlockedByOther, nil
	}
	// Deterministic row selection (review P2 #7 + follow-up): the LIVE
	// relationship is the pair's non-removed row. Removed rows must never
	// shadow it — migration dedupe stamps them with updated_at=now(), which
	// would otherwise win a newest-row sort and report RelNone while
	// CheckInteraction sees an accepted friendship.
	var state State
	err := s.pool.QueryRow(ctx, `SELECT state FROM friendships
		WHERE state <> 'removed'
		  AND ((requester_id=$1 AND addressee_id=$2) OR (requester_id=$2 AND addressee_id=$1))
		ORDER BY updated_at DESC, created_at DESC
		LIMIT 1`,
		accountID, otherID).Scan(&state)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return RelNone, nil
	case err != nil:
		return RelNone, err
	case state == Accepted:
		return RelFriends, nil
	case state == Pending:
		// Direction: pending row with requester=account is outgoing.
		var outgoing bool
		if err := s.pool.QueryRow(ctx, `SELECT requester_id=$1 FROM friendships
			WHERE state <> 'removed'
			  AND ((requester_id=$1 AND addressee_id=$2) OR (requester_id=$2 AND addressee_id=$1))
			ORDER BY updated_at DESC, created_at DESC
			LIMIT 1`,
			accountID, otherID).Scan(&outgoing); err != nil {
			return RelNone, err
		}
		if outgoing {
			return RelPendingOutgoing, nil
		}
		return RelPendingIncoming, nil
	}
	return RelNone, nil
}

// Querier is the minimal query surface shared by pool connections and
// transactions, letting callers run policy checks inside their own
// transaction instead of checking out a second pool connection.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// CheckInteraction answers whether actor may interact with target. v1 rule:
// every kind requires an accepted friendship, no block in either direction,
// and both accounts active (friends-only discovery and invitations match the
// first-wave titles; privacy broadening is future work — SP-5).
func (s *Service) CheckInteraction(ctx context.Context, actorID, targetID string) (bool, string, error) {
	return CheckInteractionKindQ(ctx, s.pool, actorID, targetID, "")
}

// CheckInteractionKind checks interaction permission taking kind into account.
// Direct 1:1 messages ("message") to or from an official account are denied so
// players use the dedicated Ask Pakka / updates surfaces instead.
func (s *Service) CheckInteractionKind(ctx context.Context, actorID, targetID, kind string) (bool, string, error) {
	return CheckInteractionKindQ(ctx, s.pool, actorID, targetID, kind)
}

// CheckInteractionTx implements invitations.Checker's transaction-aware form.
func (s *Service) CheckInteractionTx(ctx context.Context, tx pgx.Tx, actorID, targetID string) (bool, string, error) {
	return CheckInteractionKindQ(ctx, tx, actorID, targetID, "")
}

// CheckInteractionQ is CheckInteraction against an explicit querier so it can
// run inside a caller's transaction (pool-exhaustion safety in Poll).
func CheckInteractionQ(ctx context.Context, q Querier, actorID, targetID string) (bool, string, error) {
	return CheckInteractionKindQ(ctx, q, actorID, targetID, "")
}

// CheckInteractionKindQ is the kind-aware form of CheckInteractionQ.
func CheckInteractionKindQ(ctx context.Context, q Querier, actorID, targetID, kind string) (bool, string, error) {
	if !uuidRe.MatchString(actorID) || !uuidRe.MatchString(targetID) {
		return false, "invalid", ErrInvalid
	}
	if actorID == targetID {
		return false, "self", ErrSelfRequest
	}
	actorOK, err := accountActive(ctx, q, actorID)
	if err != nil {
		return false, "", err
	}
	targetOK, err := accountActive(ctx, q, targetID)
	if err != nil {
		return false, "", err
	}
	if !actorOK || !targetOK {
		return false, "account_inactive", nil
	}
	if kind == "message" {
		official, err := anyOfficial(ctx, q, actorID, targetID)
		if err != nil {
			return false, "", err
		}
		if official {
			return false, "official_account", nil
		}
	}
	var blocked bool
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM account_blocks
			WHERE (blocker_id=$1 AND blocked_id=$2) OR (blocker_id=$2 AND blocked_id=$1))`,
		actorID, targetID).Scan(&blocked); err != nil {
		return false, "", err
	}
	if blocked {
		return false, "blocked", nil
	}
	var friends bool
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM friendships
			WHERE state='accepted'
			AND ((requester_id=$1 AND addressee_id=$2) OR (requester_id=$2 AND addressee_id=$1)))`,
		actorID, targetID).Scan(&friends); err != nil {
		return false, "", err
	}
	if !friends {
		return false, "not_friends", nil
	}
	return true, "", nil
}

// Block records a directional block. Idempotent. Rejects blocking official accounts.
func (s *Service) Block(ctx context.Context, blockerID, blockedID string) error {
	if !uuidRe.MatchString(blockerID) || !uuidRe.MatchString(blockedID) {
		return ErrInvalid
	}
	if blockerID == blockedID {
		return ErrSelfRequest
	}
	if official, err := anyOfficial(ctx, s.pool, blockerID, blockedID); err != nil {
		return err
	} else if official {
		return ErrOfficialProtected
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO account_blocks (blocker_id, blocked_id)
		VALUES ($1,$2) ON CONFLICT DO NOTHING`, blockerID, blockedID); err != nil {
		return err
	}
	return nil
}

// BlockedAccount is one entry of an account's block list.
type BlockedAccount struct {
	AccountID   string
	DisplayName string
	CreatedAt   time.Time
}

// ListBlocks returns the accounts accountID has blocked, newest block first.
// Only the blocker's own list: who blocked you is never answered here.
// Deleted accounts drop out of the list.
func (s *Service) ListBlocks(ctx context.Context, accountID string) ([]BlockedAccount, error) {
	if !uuidRe.MatchString(accountID) {
		return nil, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `SELECT b.blocked_id, acc.display_name, b.created_at
		FROM account_blocks b JOIN accounts acc ON acc.id = b.blocked_id
		WHERE b.blocker_id=$1 AND acc.status NOT IN ('deleted','deletion_pending') ORDER BY b.created_at DESC`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BlockedAccount
	for rows.Next() {
		var b BlockedAccount
		if err := rows.Scan(&b.AccountID, &b.DisplayName, &b.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Unblock removes a directional block. Idempotent.
func (s *Service) Unblock(ctx context.Context, blockerID, blockedID string) error {
	if !uuidRe.MatchString(blockerID) || !uuidRe.MatchString(blockedID) {
		return ErrInvalid
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM account_blocks WHERE blocker_id=$1 AND blocked_id=$2`,
		blockerID, blockedID)
	return err
}

func requireActivePair(ctx context.Context, tx pgx.Tx, a, b string) error {
	for _, id := range []string{a, b} {
		ok, err := accountActive(ctx, tx, id)
		if err != nil {
			return err
		}
		if !ok {
			return ErrAccountUnknown
		}
	}
	return nil
}

func requireNoBlock(ctx context.Context, tx pgx.Tx, a, b string) error {
	var blocked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM account_blocks
			WHERE (blocker_id=$1 AND blocked_id=$2) OR (blocker_id=$2 AND blocked_id=$1))`,
		a, b).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return ErrBlocked
	}
	return nil
}

func accountActive(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, id string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM accounts WHERE id=$1 AND status='active')`, id).Scan(&ok)
	return ok, err
}

func anyOfficial(ctx context.Context, q Querier, a, b string) (bool, error) {
	if !uuidRe.MatchString(a) || !uuidRe.MatchString(b) {
		return false, nil
	}
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM accounts WHERE id IN ($1, $2) AND is_official = true)`, a, b).Scan(&ok)
	return ok, err
}

// BackfillOfficialFriends idempotently ensures every active or deletion-pending
// non-official account has an accepted friendship with every active official
// account (e.g. PakkaOfficial), clears any stray blocks involving official
// accounts, and emits silent friend_changed events for each newly linked pair.
func (s *Service) BackfillOfficialFriends(ctx context.Context) (int, error) {
	type pair struct{ userID, officialID string }
	var changed []pair
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM account_blocks b
			USING accounts o
			WHERE o.is_official = true AND o.status = 'active'
			  AND (b.blocker_id = o.id OR b.blocked_id = o.id)`); err != nil {
			return err
		}
		// Promote any existing pending request between an official account and a
		// non-official account to accepted so we never collide on the unordered
		// active-pair unique index.
		pendingRows, err := tx.Query(ctx, `UPDATE friendships f
			SET state = 'accepted', updated_at = now()
			FROM accounts o, accounts u
			WHERE f.state = 'pending'
			  AND o.is_official = true AND o.status = 'active'
			  AND u.is_official = false AND u.status IN ('active', 'deletion_pending')
			  AND ((f.requester_id = o.id AND f.addressee_id = u.id)
			    OR (f.requester_id = u.id AND f.addressee_id = o.id))
			RETURNING u.id, o.id`)
		if err != nil {
			return err
		}
		for pendingRows.Next() {
			var p pair
			if err := pendingRows.Scan(&p.userID, &p.officialID); err != nil {
				pendingRows.Close()
				return err
			}
			changed = append(changed, p)
		}
		pendingRows.Close()
		if err := pendingRows.Err(); err != nil {
			return err
		}

		// Insert accepted friendships (or re-open removed rows) for every pair
		// that does not already have an accepted friendship in either direction.
		insRows, err := tx.Query(ctx, `INSERT INTO friendships (id, requester_id, addressee_id, state)
			SELECT gen_random_uuid(), o.id, u.id, 'accepted'
			FROM accounts o
			JOIN accounts u ON u.id <> o.id
			WHERE o.is_official = true AND o.status = 'active'
			  AND u.is_official = false AND u.status IN ('active', 'deletion_pending')
			  AND NOT EXISTS (
				SELECT 1 FROM friendships f
				WHERE f.state = 'accepted'
				  AND ((f.requester_id = o.id AND f.addressee_id = u.id)
				    OR (f.requester_id = u.id AND f.addressee_id = o.id))
			  )
			ON CONFLICT (requester_id, addressee_id) DO UPDATE
			  SET state = 'accepted', updated_at = now()
			RETURNING addressee_id, requester_id`)
		if err != nil {
			return err
		}
		for insRows.Next() {
			var p pair
			if err := insRows.Scan(&p.userID, &p.officialID); err != nil {
				insRows.Close()
				return err
			}
			changed = append(changed, p)
		}
		insRows.Close()
		if err := insRows.Err(); err != nil {
			return err
		}

		if s.emitter != nil {
			for _, p := range changed {
				if err := s.emitter.EmitTx(ctx, tx, "friend_changed", p.userID, "", p.officialID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("social: backfill official friends: %w", err)
	}
	return len(changed), nil
}

// ListOutgoingRequests returns pending requests the account sent.
func (s *Service) ListOutgoingRequests(ctx context.Context, accountID string) ([]Friend, error) {
	if !uuidRe.MatchString(accountID) {
		return nil, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `SELECT f.addressee_id, acc.display_name, acc.is_official
		FROM friendships f JOIN accounts acc ON acc.id = f.addressee_id AND acc.status NOT IN ('deleted','deletion_pending')
		WHERE f.requester_id=$1 AND f.state='pending' ORDER BY f.created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Friend
	for rows.Next() {
		var f Friend
		if err := rows.Scan(&f.AccountID, &f.DisplayName, &f.IsOfficial); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
