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
	ErrInvalid        = errors.New("social: invalid request")
	ErrAccountUnknown = errors.New("social: account unknown or inactive")
	ErrSelfRequest    = errors.New("social: self-interaction not permitted")
	ErrBlocked        = errors.New("social: blocked")
	ErrNotPending     = errors.New("social: request not pending")
	ErrReversePending = errors.New("social: addressee already requested")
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

// lockPair serializes all writers for the unordered UUID pair, even when
// neither table has a row to lock yet. Take it in its own statement before
// the block check so READ COMMITTED sees the preceding writer's commit.
func lockPair(ctx context.Context, tx pgx.Tx, a, b string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(
		'social:' || LEAST($1::uuid, $2::uuid)::text || GREATEST($1::uuid, $2::uuid)::text, 0))`, a, b)
	return err
}

func (s *Service) emitPair(ctx context.Context, tx pgx.Tx, kind, a, b string) error {
	if s.emitter == nil {
		return nil
	}
	// Keep event order independent of which account initiated a block.
	if a > b {
		a, b = b, a
	}
	if err := s.emitter.EmitTx(ctx, tx, kind, a, "", b); err != nil {
		return err
	}
	return s.emitter.EmitTx(ctx, tx, kind, b, "", a)
}

// RequestFriend creates a pending friendship request. Idempotent while
// pending or accepted for the same pair and direction.
func (s *Service) RequestFriend(ctx context.Context, requesterID, addresseeID, idempotencyKey string) (*Friendship, error) {
	if requesterID == "" || addresseeID == "" {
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
	if err := lockPair(ctx, tx, requesterID, addresseeID); err != nil {
		return nil, err
	}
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
	err = tx.QueryRow(ctx, `INSERT INTO friendships (id, requester_id, addressee_id, state, idempotency_key)
		VALUES ($1,$2,$3,'pending',$4)
		ON CONFLICT (requester_id, addressee_id) DO UPDATE
		SET state='pending', idempotency_key=EXCLUDED.idempotency_key, updated_at=now()
		WHERE friendships.state='removed' RETURNING id`, f.ID, requesterID, addresseeID, idempotencyKey).Scan(&f.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotPending // a removed row could not be re-opened
	}
	if err != nil {
		return nil, fmt.Errorf("social: request: %w", err)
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if err := lockPair(ctx, tx, requesterID, addresseeID); err != nil {
		return "", err
	}
	if err := requireNoBlock(ctx, tx, requesterID, addresseeID); err != nil {
		return "", err
	}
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
	err = tx.QueryRow(ctx, `SELECT state FROM friendships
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

// DeclineFriend cancels a pending request from either side. An acceptance
// that wins the race must never be undone by this operation.
func (s *Service) DeclineFriend(ctx context.Context, accountID, otherID string) error {
	return s.removeFriend(ctx, accountID, otherID, true)
}

// RemoveFriend ends a pending or accepted friendship from either side.
// Idempotent when absent or already removed.
func (s *Service) RemoveFriend(ctx context.Context, accountID, otherID string) error {
	return s.removeFriend(ctx, accountID, otherID, false)
}

func (s *Service) removeFriend(ctx context.Context, accountID, otherID string, pendingOnly bool) error {
	if accountID == "" || otherID == "" {
		return ErrInvalid
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockPair(ctx, tx, accountID, otherID); err != nil {
			return err
		}
		removed, err := s.removeFriendTx(ctx, tx, accountID, otherID, pendingOnly)
		if err == nil && pendingOnly && !removed {
			return ErrNotPending
		}
		return err
	})
}

// Caller holds the pair lock. Only an actual removal invalidates both lists.
func (s *Service) removeFriendTx(ctx context.Context, tx pgx.Tx, a, b string, pendingOnly bool) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE friendships SET state='removed', updated_at=now()
		WHERE (state='pending' OR (NOT $3 AND state='accepted'))
		AND ((requester_id=$1 AND addressee_id=$2) OR (requester_id=$2 AND addressee_id=$1))`,
		a, b, pendingOnly)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	return true, s.emitPair(ctx, tx, "friend_removed", a, b)
}

// ListFriends returns accepted friends with minimal profile projection.
func (s *Service) ListFriends(ctx context.Context, accountID string) ([]Friend, error) {
	rows, err := s.pool.Query(ctx, `SELECT other, acc.display_name,
		coalesce(extract(epoch FROM greatest(
		 (SELECT max(created_at) FROM sessions WHERE account_id=fr.other),
		 (SELECT max(updated_at) FROM adapter_sessions WHERE account_id=fr.other),
		 (SELECT max(ended_at) FROM play_sessions WHERE account_id=fr.other)
		))::bigint,0), extract(epoch FROM fr.since)::bigint FROM (
		SELECT CASE WHEN requester_id=$1 THEN addressee_id ELSE requester_id END AS other, updated_at AS since
		FROM visible_friendships WHERE state='accepted' AND (requester_id=$1 OR addressee_id=$1)
	) fr JOIN accounts acc ON acc.id = fr.other AND acc.status NOT IN ('deleted','deletion_pending') ORDER BY acc.display_name`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Friend
	for rows.Next() {
		var f Friend
		if err := rows.Scan(&f.AccountID, &f.DisplayName, &f.LastSeenUnix, &f.FriendsSinceUnix); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListIncomingRequests returns accounts with a pending request to accountID.
func (s *Service) ListIncomingRequests(ctx context.Context, accountID string) ([]Friend, error) {
	rows, err := s.pool.Query(ctx, `SELECT f.requester_id, acc.display_name
		FROM visible_friendships f JOIN accounts acc ON acc.id = f.requester_id AND acc.status NOT IN ('deleted','deletion_pending')
		WHERE f.addressee_id=$1 AND f.state='pending' ORDER BY f.created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Friend
	for rows.Next() {
		var f Friend
		if err := rows.Scan(&f.AccountID, &f.DisplayName); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetRelationship returns account's relationship viewpoint on other. Blocks
// take precedence over friendship rows.
func (s *Service) GetRelationship(ctx context.Context, accountID, otherID string) (Relationship, error) {
	// One snapshot for blocks, state and direction. A concurrent cancellation
	// cannot leave a second query looking for a request that no longer exists.
	var bSelf, bOther, outgoing bool
	var state State
	err := s.pool.QueryRow(ctx, `SELECT
		EXISTS(SELECT 1 FROM account_blocks WHERE blocker_id=$1 AND blocked_id=$2),
		EXISTS(SELECT 1 FROM account_blocks WHERE blocker_id=$2 AND blocked_id=$1),
		COALESCE(f.state, 'removed'), COALESCE(f.requester_id=$1, false)
		FROM (VALUES (1)) AS pair(n)
		LEFT JOIN friendships f ON f.state <> 'removed'
			AND ((f.requester_id=$1 AND f.addressee_id=$2) OR (f.requester_id=$2 AND f.addressee_id=$1))`,
		accountID, otherID).Scan(&bSelf, &bOther, &state, &outgoing)
	switch {
	case err != nil:
		return RelNone, err
	case bSelf:
		return RelBlockedBySelf, nil
	case bOther:
		return RelBlockedByOther, nil
	case state == Accepted:
		return RelFriends, nil
	case state == Pending && outgoing:
		return RelPendingOutgoing, nil
	case state == Pending:
		return RelPendingIncoming, nil
	default:
		return RelNone, nil
	}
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
	return CheckInteractionQ(ctx, s.pool, actorID, targetID)
}

// CheckInteractionTx implements invitations.Checker's transaction-aware form.
func (s *Service) CheckInteractionTx(ctx context.Context, tx pgx.Tx, actorID, targetID string) (bool, string, error) {
	return CheckInteractionQ(ctx, tx, actorID, targetID)
}

// CheckInteractionQ is CheckInteraction against an explicit querier so it can
// run inside a caller's transaction (pool-exhaustion safety in Poll).
func CheckInteractionQ(ctx context.Context, q Querier, actorID, targetID string) (bool, string, error) {
	if actorID == "" || targetID == "" {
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
	// Read both conditions in one snapshot, including when a block races
	// with an invitation or a message.
	var blocked, friends bool
	if err := q.QueryRow(ctx, `SELECT
		EXISTS(SELECT 1 FROM account_blocks
			WHERE (blocker_id=$1 AND blocked_id=$2) OR (blocker_id=$2 AND blocked_id=$1)),
		EXISTS(SELECT 1 FROM friendships
			WHERE state='accepted'
			AND ((requester_id=$1 AND addressee_id=$2) OR (requester_id=$2 AND addressee_id=$1)))`,
		actorID, targetID).Scan(&blocked, &friends); err != nil {
		return false, "", err
	}
	if blocked {
		return false, "blocked", nil
	}
	if !friends {
		return false, "not_friends", nil
	}
	return true, "", nil
}

// Block cancels pending requests and hides accepted friends until both
// directions are unblocked.
func (s *Service) Block(ctx context.Context, blockerID, blockedID string) error {
	return s.setBlock(ctx, blockerID, blockedID, true)
}

// Unblock removes a directional block. Idempotent.
func (s *Service) Unblock(ctx context.Context, blockerID, blockedID string) error {
	return s.setBlock(ctx, blockerID, blockedID, false)
}

func (s *Service) setBlock(ctx context.Context, blockerID, blockedID string, block bool) error {
	if blockerID == "" || blockedID == "" {
		return ErrInvalid
	}
	if blockerID == blockedID {
		return ErrSelfRequest
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockPair(ctx, tx, blockerID, blockedID); err != nil {
			return err
		}
		stmt := `DELETE FROM account_blocks WHERE blocker_id=$1 AND blocked_id=$2`
		if block {
			stmt = `INSERT INTO account_blocks (blocker_id, blocked_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`
		}
		tag, err := tx.Exec(ctx, stmt, blockerID, blockedID)
		if err != nil || (tag.RowsAffected() == 0 && !block) {
			return err
		}

		// Also cancel stale requests under legacy blocks when either side
		// touches the block. An unrelated unblock above never cancels a request.
		cancelled, err := s.removeFriendTx(ctx, tx, blockerID, blockedID, true)
		if err != nil || cancelled || tag.RowsAffected() == 0 || s.emitter == nil {
			return err
		}
		// Only the first block and last unblock change visibility. Never
		// synthesize another friend_accepted notification on unblock.
		var changed bool
		err = tx.QueryRow(ctx, `SELECT
			NOT EXISTS (SELECT 1 FROM account_blocks WHERE blocker_id=$2 AND blocked_id=$1)
			AND EXISTS (SELECT 1 FROM friendships WHERE state='accepted'
				AND ((requester_id=$1 AND addressee_id=$2) OR (requester_id=$2 AND addressee_id=$1)))`,
			blockerID, blockedID).Scan(&changed)
		if err != nil || !changed {
			return err
		}
		return s.emitPair(ctx, tx, "friend_changed", blockerID, blockedID)
	})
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

// ListOutgoingRequests returns pending requests the account sent.
func (s *Service) ListOutgoingRequests(ctx context.Context, accountID string) ([]Friend, error) {
	rows, err := s.pool.Query(ctx, `SELECT f.addressee_id, acc.display_name
		FROM visible_friendships f JOIN accounts acc ON acc.id = f.addressee_id AND acc.status NOT IN ('deleted','deletion_pending')
		WHERE f.requester_id=$1 AND f.state='pending' ORDER BY f.created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Friend
	for rows.Next() {
		var f Friend
		if err := rows.Scan(&f.AccountID, &f.DisplayName); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
