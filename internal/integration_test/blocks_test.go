//go:build integration

package integration_test

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	accountv1 "openpak/account/proto/openpak/account/v1"
)

// The website could block and unblock but never show the list it built.
func TestListBlocks(t *testing.T) {
	_, _, sc, _, _, _, ident := startGRPC(t)
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-internal-key", grpcInternalKey)
	me, _, _ := ident.Register(ctx, "me@example.com", "correct horse battery", "Me")
	a, _, _ := ident.Register(ctx, "a@example.com", "correct horse battery", "Alpha")
	b, _, _ := ident.Register(ctx, "b@example.com", "correct horse battery", "Bravo")

	empty, err := sc.ListBlocks(ctx, &accountv1.ListBlocksRequest{AccountId: me.ID})
	if err != nil || len(empty.GetBlocked()) != 0 {
		t.Fatalf("empty list: %+v %v", empty, err)
	}
	for _, other := range []string{a.ID, b.ID} {
		if _, err := sc.Block(ctx, &accountv1.BlockRequest{BlockerId: me.ID, BlockedId: other}); err != nil {
			t.Fatal(err)
		}
	}
	// Someone blocking me does not show on my list.
	if _, err := sc.Block(ctx, &accountv1.BlockRequest{BlockerId: a.ID, BlockedId: me.ID}); err != nil {
		t.Fatal(err)
	}
	got, err := sc.ListBlocks(ctx, &accountv1.ListBlocksRequest{AccountId: me.ID})
	if err != nil || len(got.GetBlocked()) != 2 {
		t.Fatalf("list: %+v %v", got, err)
	}
	names := map[string]string{}
	for _, e := range got.GetBlocked() {
		names[e.GetAccountId()] = e.GetDisplayName()
		if e.GetBlockedAtUnix() == 0 {
			t.Fatalf("blocked_at missing: %+v", e)
		}
	}
	if names[a.ID] != "Alpha" || names[b.ID] != "Bravo" {
		t.Fatalf("names: %v", names)
	}
	if _, err := sc.Unblock(ctx, &accountv1.UnblockRequest{BlockerId: me.ID, BlockedId: a.ID}); err != nil {
		t.Fatal(err)
	}
	got, _ = sc.ListBlocks(ctx, &accountv1.ListBlocksRequest{AccountId: me.ID})
	if len(got.GetBlocked()) != 1 || got.GetBlocked()[0].GetAccountId() != b.ID {
		t.Fatalf("after unblock: %+v", got.GetBlocked())
	}
	if _, err := sc.ListBlocks(ctx, &accountv1.ListBlocksRequest{AccountId: "not-a-uuid"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad id: %v", err)
	}
}

func TestDeclineFriendRace(t *testing.T) {
	_, _, soc, _, _, ev, ident := startGRPC(t)
	ctx := authCtx()
	a, _ := registerAndLogin(t, ident, "requester@example.com", "correct horse battery")
	b, _ := registerAndLogin(t, ident, "recipient@example.com", "correct horse battery")
	request := &accountv1.RequestFriendRequest{RequesterId: a, AddresseeId: b}
	accept := &accountv1.AcceptFriendRequest{RequesterId: a, AddresseeId: b}
	cancel := &accountv1.RemoveFriendRequest{AccountId: a, OtherId: b}
	decline := &accountv1.RemoveFriendRequest{AccountId: b, OtherId: a}
	if _, err := soc.DeclineFriend(context.Background(), decline); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated decline: %v", err)
	}
	for _, req := range []*accountv1.RemoveFriendRequest{cancel, decline} {
		if _, err := soc.RequestFriend(ctx, request); err != nil {
			t.Fatal(err)
		}
		since := latestEventVersion(t, ev)
		if _, err := soc.DeclineFriend(ctx, req); err != nil {
			t.Fatal(err)
		}
		if _, err := soc.DeclineFriend(ctx, req); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("duplicate decline: %v", err)
		}
		got := eventsSince(t, ev, since)
		if len(got) != 2 || got[0].Type != "friend_removed" || got[1].Type != "friend_removed" ||
			got[0].AccountId != got[1].SubjectId || got[0].SubjectId != got[1].AccountId {
			t.Fatalf("missing paired removal events: %v", got)
		}
	}
	for i := 0; i < 12; i++ {
		if _, err := soc.RequestFriend(ctx, request); err != nil {
			t.Fatal(err)
		}
		since := latestEventVersion(t, ev)
		accepted := make(chan error, 1)
		acceptRequest := func() {
			_, err := soc.AcceptFriend(ctx, accept)
			accepted <- err
		}
		if i == 0 {
			// Guarantee one stale decline after a successful acceptance.
			acceptRequest()
		} else {
			go acceptRequest()
		}
		_, declineErr := soc.DeclineFriend(ctx, decline)
		acceptErr := <-accepted
		got := eventsSince(t, ev, since)
		switch {
		case acceptErr == nil && status.Code(declineErr) == codes.FailedPrecondition:
			if len(got) != 1 || got[0].Type != "friend_accepted" {
				t.Fatalf("stale decline changed acceptance: %v", got)
			}
			list, err := soc.ListFriends(ctx, &accountv1.ListFriendsRequest{AccountId: b})
			if err != nil || len(list.Friends) != 1 || list.Friends[0].AccountId != a {
				t.Fatalf("lost accepted friendship: %v %v", list, err)
			}
			if _, err := soc.RemoveFriend(ctx, cancel); err != nil {
				t.Fatal(err)
			}
		case declineErr == nil && status.Code(acceptErr) == codes.FailedPrecondition:
			if len(got) != 2 || got[0].Type != "friend_removed" || got[1].Type != "friend_removed" {
				t.Fatalf("decline emitted unexpected events: %v", got)
			}
		default:
			t.Fatalf("expected one winner: accept=%v decline=%v", acceptErr, declineErr)
		}
	}
}
