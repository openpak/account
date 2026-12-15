//go:build integration

package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openpak/account/internal/events"
	"openpak/account/internal/social"
)

// Fail the second notification, after the first has been written.
type failSecondFriendEvent struct {
	*events.Service
	calls int
}

func (e *failSecondFriendEvent) EmitTx(ctx context.Context, tx pgx.Tx, kind, account, namespace, subject string) error {
	e.calls++
	if e.calls == 2 {
		return errors.New("test event failure")
	}
	return e.Service.EmitTx(ctx, tx, kind, account, namespace, subject)
}

func TestBlockFriendEvents(t *testing.T) {
	ident, _, ev, soc, sessions := newEnvAll(t)
	ctx := context.Background()
	a, _ := registerAndLogin(t, ident, "a@example.com", "correct horse battery")
	b, _ := registerAndLogin(t, ident, "b@example.com", "correct horse battery")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cursor := uint64(0)
	check := func(kind string) {
		t.Helper()
		page, err := ev.Poll(ctx, cursor, 100)
		must(err)
		cursor = page.MaxVersion
		if kind == "" {
			if len(page.Events) != 0 {
				t.Fatalf("unexpected events: %v", page.Events)
			}
			return
		}
		want := map[string]string{a: b, b: a}
		for _, e := range page.Events {
			if e.Type != kind || e.Namespace != "" || e.SubjectId == "" || want[e.AccountId] != e.SubjectId {
				t.Fatalf("expected %s on both sides: %v", kind, page.Events)
			}
			delete(want, e.AccountId)
		}
		if len(want) != 0 {
			t.Fatalf("missing %s events: %v", kind, want)
		}
	}
	reset := func() {
		t.Helper()
		page, err := ev.Poll(ctx, cursor, 100)
		must(err)
		cursor = page.MaxVersion
	}
	checkPending := func(n int) {
		t.Helper()
		in, err := soc.ListIncomingRequests(ctx, b)
		must(err)
		out, err := soc.ListOutgoingRequests(ctx, a)
		must(err)
		if len(in) != n || len(out) != n {
			t.Fatalf("want %d requests on each side, got %d and %d", n, len(in), len(out))
		}
	}
	checkFriends := func(n int) {
		t.Helper()
		for _, id := range []string{a, b} {
			list, err := soc.ListFriends(ctx, id)
			must(err)
			if len(list) != n {
				t.Fatalf("want %d friends, got %d", n, len(list))
			}
		}
	}
	checkRollback := func() {
		t.Helper()
		broken := &failSecondFriendEvent{Service: ev}
		if err := social.New(ident.Pool(), broken).Block(ctx, b, a); err == nil || broken.calls != 2 {
			t.Fatalf("expected second event failure, got %v after %d calls", err, broken.calls)
		}
		blocks, err := soc.ListBlocks(ctx, b)
		must(err)
		if len(blocks) != 0 {
			t.Fatal("event failure committed a block")
		}
		check("")
	}

	first, err := soc.RequestFriend(ctx, a, b, "")
	must(err)
	reset()
	must(soc.Unblock(ctx, b, a)) // no existing block
	checkRollback()
	checkPending(1)
	must(soc.Block(ctx, b, a))
	check("friend_removed")
	checkPending(0)
	must(soc.Block(ctx, b, a))
	if _, err := soc.AcceptFriend(ctx, b, a, ""); !errors.Is(err, social.ErrBlocked) {
		t.Fatalf("accept during block: %v", err)
	}
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		if _, err := soc.RequestFriend(ctx, pair[0], pair[1], ""); !errors.Is(err, social.ErrBlocked) {
			t.Fatalf("request during block: %v", err)
		}
	}
	must(soc.Unblock(ctx, b, a))
	checkPending(0)
	if _, err := soc.AcceptFriend(ctx, b, a, ""); !errors.Is(err, social.ErrNotPending) {
		t.Fatalf("stale acceptance: %v", err)
	}
	check("")

	fresh, err := soc.RequestFriend(ctx, a, b, "")
	must(err)
	if fresh.ID != first.ID {
		t.Fatal("reopened request lost its persisted ID")
	}
	// Legacy blocks can coexist with pending rows. Hide them immediately
	// and clear the stale request when the old block is lifted.
	_, err = ident.Pool().Exec(ctx, "INSERT INTO account_blocks(blocker_id, blocked_id) VALUES ($1,$2)", a, b)
	must(err)
	reset()
	checkPending(0)
	if _, err := soc.AcceptFriend(ctx, b, a, ""); !errors.Is(err, social.ErrBlocked) {
		t.Fatalf("accepted legacy blocked request: %v", err)
	}
	must(soc.Unblock(ctx, a, b))
	check("friend_removed")
	checkPending(0)

	_, err = soc.RequestFriend(ctx, a, b, "")
	must(err)
	_, err = soc.AcceptFriend(ctx, b, a, "")
	must(err)
	_, _, err = sessions.Register(ctx, b, "switch", "", "ref", "home", time.Minute, "switch", "")
	must(err)
	reset()
	checkRollback()
	checkFriends(1)
	must(soc.Block(ctx, a, b))
	check("friend_changed")
	checkFriends(0)
	if _, err := soc.AcceptFriend(ctx, b, a, ""); !errors.Is(err, social.ErrBlocked) {
		t.Fatalf("accepted retry under block: %v", err)
	}
	must(ev.PresenceChanged(ctx, a))
	must(soc.Block(ctx, b, a))
	must(soc.Unblock(ctx, a, b))
	checkFriends(0)
	check("")
	must(soc.Unblock(ctx, b, a))
	check("friend_changed")
	checkFriends(1)
	must(soc.Unblock(ctx, b, a))
	check("")
}

func TestConcurrentFriendBlock(t *testing.T) {
	ident, _, _, soc, _ := newEnvAll(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, _ := registerAndLogin(t, ident, "a@example.com", "correct horse battery")
	b, _ := registerAndLogin(t, ident, "b@example.com", "correct horse battery")
	for i := 0; i < 24; i++ {
		accept := i%2 == 0
		if accept {
			if _, err := soc.RequestFriend(ctx, a, b, ""); err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			<-start
			var err error
			if accept {
				_, err = soc.AcceptFriend(ctx, b, a, "")
			} else {
				_, err = soc.RequestFriend(ctx, a, b, "")
			}
			done <- err
		}()
		close(start)
		if err := soc.Block(ctx, b, a); err != nil {
			t.Fatal(err)
		}
		err := <-done
		if err != nil && !errors.Is(err, social.ErrBlocked) {
			t.Fatal(err)
		}
		if err := soc.Unblock(ctx, b, a); err != nil {
			t.Fatal(err)
		}
		want := social.RelNone
		if accept && err == nil {
			want = social.RelFriends // acceptance committed before the block
		}
		if rel, err := soc.GetRelationship(ctx, a, b); err != nil || rel != want {
			t.Fatalf("after unblock: %v, %v, want %v", rel, err, want)
		}
		if err := soc.RemoveFriend(ctx, a, b); err != nil {
			t.Fatal(err)
		}
	}
}
