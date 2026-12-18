package social

import (
	"context"
	"errors"
	"testing"
)

func TestInvalidUUIDRejectedBeforeDB(t *testing.T) {
	// A nil pool panics if any SQL query is attempted, proving validation
	// rejects non-UUID inputs before hitting Postgres.
	svc := New(nil, nil)
	ctx := context.Background()
	const valid = "11111111-1111-4111-8111-111111111111"

	badIDs := []string{"", "pakka", "openverse:fC3kiGLbokriQTzzDjT2R", "not-a-uuid"}
	for _, bad := range badIDs {
		if _, err := svc.GetRelationship(ctx, valid, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("GetRelationship(valid, %q) err = %v, want ErrInvalid", bad, err)
		}
		if _, err := svc.GetRelationship(ctx, bad, valid); !errors.Is(err, ErrInvalid) {
			t.Fatalf("GetRelationship(%q, valid) err = %v, want ErrInvalid", bad, err)
		}
		if _, _, err := svc.CheckInteraction(ctx, valid, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("CheckInteraction(valid, %q) err = %v, want ErrInvalid", bad, err)
		}
		if _, err := svc.RequestFriend(ctx, valid, bad, ""); !errors.Is(err, ErrInvalid) {
			t.Fatalf("RequestFriend(valid, %q) err = %v, want ErrInvalid", bad, err)
		}
		if _, err := svc.AcceptFriend(ctx, valid, bad, ""); !errors.Is(err, ErrInvalid) {
			t.Fatalf("AcceptFriend(valid, %q) err = %v, want ErrInvalid", bad, err)
		}
		if err := svc.RemoveFriend(ctx, valid, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("RemoveFriend(valid, %q) err = %v, want ErrInvalid", bad, err)
		}
		if err := svc.Block(ctx, valid, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Block(valid, %q) err = %v, want ErrInvalid", bad, err)
		}
		if err := svc.Unblock(ctx, valid, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Unblock(valid, %q) err = %v, want ErrInvalid", bad, err)
		}
		if _, err := svc.ListFriends(ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ListFriends(%q) err = %v, want ErrInvalid", bad, err)
		}
		if _, err := svc.ListIncomingRequests(ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ListIncomingRequests(%q) err = %v, want ErrInvalid", bad, err)
		}
		if _, err := svc.ListOutgoingRequests(ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ListOutgoingRequests(%q) err = %v, want ErrInvalid", bad, err)
		}
		if _, err := svc.ListBlocks(ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ListBlocks(%q) err = %v, want ErrInvalid", bad, err)
		}
	}
}
