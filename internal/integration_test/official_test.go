//go:build integration

package integration_test

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"openpak/account/internal/events"
	"openpak/account/internal/social"
	"openpak/account/internal/storage"
	accountv1 "openpak/account/proto/openpak/account/v1"
)

func TestOfficialAccountLifecycleAndProtection(t *testing.T) {
	idC, _, socC, sessC, _, evC, ident := startGRPC(t)
	ctx := authCtx()
	modC := accountv1.NewModerationClient(lastConn)

	// 1. Register an existing user BEFORE any official account exists.
	alice, _, err := ident.Register(ctx, "alice-off@example.com", "correct horse battery", "Alice")
	if err != nil {
		t.Fatalf("register alice: %v", err)
	}
	// 2. Register PakkaOfficial and mark it official.
	pakka, _, err := ident.Register(ctx, "pakka-off@example.com", "correct horse battery", "Pakka")
	if err != nil {
		t.Fatalf("register pakka: %v", err)
	}
	if err := ident.SetOfficial(ctx, pakka.ID, true); err != nil {
		t.Fatalf("SetOfficial: %v", err)
	}

	// Verify GetAccount exposes IsOfficial.
	ga, err := idC.GetAccount(ctx, &accountv1.GetAccountRequest{AccountId: pakka.ID})
	if err != nil || !ga.GetIsOfficial() {
		t.Fatalf("GetAccount IsOfficial = %v, err = %v", ga.GetIsOfficial(), err)
	}

	// 3. Register a new user AFTER official exists -> auto-friended silently.
	evBefore, err := evC.PollEvents(ctx, &accountv1.PollEventsRequest{SinceVersion: 0, Limit: 100})
	if err != nil {
		t.Fatalf("PollEvents before: %v", err)
	}
	bob, _, err := ident.Register(ctx, "bob-off@example.com", "correct horse battery", "Bob")
	if err != nil {
		t.Fatalf("register bob: %v", err)
	}
	bobFriends, err := socC.ListFriends(ctx, &accountv1.ListFriendsRequest{AccountId: bob.ID})
	if err != nil {
		t.Fatalf("ListFriends bob: %v", err)
	}
	if len(bobFriends.GetFriends()) != 0 {
		t.Fatalf("bob visible friends = %+v, want empty (official friend hidden)", bobFriends.GetFriends())
	}
	bobRel, err := socC.GetRelationship(ctx, &accountv1.GetRelationshipRequest{AccountId: bob.ID, OtherId: pakka.ID})
	if err != nil || bobRel.GetRelationship() != accountv1.Relationship_RELATIONSHIP_FRIENDS {
		t.Fatalf("bob->pakka relationship = (%+v, %v), want FRIENDS", bobRel, err)
	}
	pakkaFriends, err := socC.ListFriends(ctx, &accountv1.ListFriendsRequest{AccountId: pakka.ID})
	if err != nil || len(pakkaFriends.GetFriends()) != 1 || pakkaFriends.GetFriends()[0].GetAccountId() != bob.ID {
		t.Fatalf("pakka friends = (%+v, %v), want [bob]", pakkaFriends.GetFriends(), err)
	}
	// Verify no friend_requested / friend_accepted toast events fired for Bob.
	evAfterBob, err := evC.PollEvents(ctx, &accountv1.PollEventsRequest{SinceVersion: evBefore.GetMaxVersion(), Limit: 100})
	if err != nil {
		t.Fatalf("PollEvents after bob: %v", err)
	}
	for _, ev := range evAfterBob.GetEvents() {
		if ev.GetType() == "friend_requested" || ev.GetType() == "friend_accepted" {
			t.Fatalf("unexpected toast event on signup auto-friend: %+v", ev)
		}
	}

	// 4. Backfill existing accounts (Alice) -> links Alice silently with friend_changed, idempotent on second run.
	pool, err := storage.Connect(ctx, testDBURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	evSvc := events.New(pool)
	socSvc := social.New(pool, evSvc)
	n, err := socSvc.BackfillOfficialFriends(ctx)
	if err != nil || n != 1 {
		t.Fatalf("BackfillOfficialFriends first = (%d, %v), want (1, nil)", n, err)
	}
	n2, err := socSvc.BackfillOfficialFriends(ctx)
	if err != nil || n2 != 0 {
		t.Fatalf("BackfillOfficialFriends second = (%d, %v), want (0, nil)", n2, err)
	}
	aliceFriends, err := socC.ListFriends(ctx, &accountv1.ListFriendsRequest{AccountId: alice.ID})
	if err != nil || len(aliceFriends.GetFriends()) != 0 {
		t.Fatalf("alice visible friends = (%+v, %v), want empty (official friend hidden)", aliceFriends.GetFriends(), err)
	}
	aliceRel, err := socC.GetRelationship(ctx, &accountv1.GetRelationshipRequest{AccountId: alice.ID, OtherId: pakka.ID})
	if err != nil || aliceRel.GetRelationship() != accountv1.Relationship_RELATIONSHIP_FRIENDS {
		t.Fatalf("alice->pakka relationship = (%+v, %v), want FRIENDS", aliceRel, err)
	}
	pakkaFriends2, err := socC.ListFriends(ctx, &accountv1.ListFriendsRequest{AccountId: pakka.ID})
	if err != nil || len(pakkaFriends2.GetFriends()) != 2 {
		t.Fatalf("pakka friends after backfill = (%+v, %v), want 2", pakkaFriends2.GetFriends(), err)
	}
	evAfterBackfill, err := evC.PollEvents(ctx, &accountv1.PollEventsRequest{SinceVersion: evAfterBob.GetMaxVersion(), Limit: 100})
	if err != nil {
		t.Fatalf("PollEvents after backfill: %v", err)
	}
	sawChanged := false
	for _, ev := range evAfterBackfill.GetEvents() {
		if ev.GetType() == "friend_changed" && ev.GetAccountId() == alice.ID && ev.GetSubjectId() == pakka.ID {
			sawChanged = true
		}
		if ev.GetType() == "friend_requested" || ev.GetType() == "friend_accepted" {
			t.Fatalf("unexpected toast event on backfill: %+v", ev)
		}
	}
	if !sawChanged {
		t.Fatalf("expected silent friend_changed event for alice, got %+v", evAfterBackfill.GetEvents())
	}

	// 5. RemoveFriend and Block rejected with PermissionDenied.
	if _, err := socC.RemoveFriend(ctx, &accountv1.RemoveFriendRequest{AccountId: alice.ID, OtherId: pakka.ID}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("RemoveFriend err = %v, want PermissionDenied", err)
	}
	if _, err := socC.Block(ctx, &accountv1.BlockRequest{BlockerId: alice.ID, BlockedId: pakka.ID}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Block err = %v, want PermissionDenied", err)
	}

	// 6. Ban and deletion rejected on official account.
	if _, err := modC.SetAccountBanned(ctx, &accountv1.SetAccountBannedRequest{AccountId: pakka.ID, Banned: true, Reason: "test", Actor: "admin"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("SetAccountBanned official err = %v, want PermissionDenied", err)
	}
	if _, err := idC.RequestAccountDeletion(ctx, &accountv1.RequestAccountDeletionRequest{AccountId: pakka.ID}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("RequestAccountDeletion official err = %v, want PermissionDenied", err)
	}

	// 7. CheckInteraction: DISCOVER & INVITE allowed, MESSAGE denied with OFFICIAL_ACCOUNT.
	for _, kind := range []accountv1.InteractionKind{
		accountv1.InteractionKind_INTERACTION_KIND_DISCOVER,
		accountv1.InteractionKind_INTERACTION_KIND_INVITE,
	} {
		chk, err := socC.CheckInteraction(ctx, &accountv1.CheckInteractionRequest{
			ActorId: alice.ID, TargetId: pakka.ID, Kind: kind,
		})
		if err != nil || !chk.GetAllowed() {
			t.Fatalf("CheckInteraction(%v) = (%+v, %v), want allowed", kind, chk, err)
		}
	}
	chkMsg, err := socC.CheckInteraction(ctx, &accountv1.CheckInteractionRequest{
		ActorId: alice.ID, TargetId: pakka.ID, Kind: accountv1.InteractionKind_INTERACTION_KIND_MESSAGE,
	})
	if err != nil || chkMsg.GetAllowed() || chkMsg.GetReason() != accountv1.DenialReason_DENIAL_REASON_OFFICIAL_ACCOUNT {
		t.Fatalf("CheckInteraction(MESSAGE) = (%+v, %v), want denied OFFICIAL_ACCOUNT", chkMsg, err)
	}

	// 8. PresenceChanged skips global fan-out for official accounts.
	if _, err := sessC.RegisterSession(ctx, &accountv1.RegisterSessionRequest{
		AccountId: alice.ID, Namespace: "switch", TitleId: "01006f8002326000", EndpointRef: "127.0.0.1:1", LeaseSeconds: 60,
	}); err != nil {
		t.Fatalf("RegisterSession alice: %v", err)
	}
	beforePres, err := evC.PollEvents(ctx, &accountv1.PollEventsRequest{SinceVersion: 0, Limit: 1000})
	if err != nil {
		t.Fatalf("PollEvents before presence: %v", err)
	}
	if err := evSvc.PresenceChanged(ctx, pakka.ID); err != nil {
		t.Fatalf("PresenceChanged pakka: %v", err)
	}
	afterPres, err := evC.PollEvents(ctx, &accountv1.PollEventsRequest{SinceVersion: beforePres.GetMaxVersion(), Limit: 100})
	if err != nil {
		t.Fatalf("PollEvents after presence: %v", err)
	}
	if len(afterPres.GetEvents()) != 0 {
		t.Fatalf("expected 0 presence_changed fan-out events for official account, got %+v", afterPres.GetEvents())
	}

	// 9. Preferences default false and support partial updates.
	prefs, err := idC.GetPreferences(ctx, &accountv1.GetPreferencesRequest{AccountId: alice.ID})
	if err != nil || prefs.GetMuteOfficialNotifications() || prefs.GetOptOutOfficialGifts() {
		t.Fatalf("default GetPreferences = (%+v, %v)", prefs, err)
	}
	tr := true
	prefs, err = idC.UpdatePreferences(ctx, &accountv1.UpdatePreferencesRequest{
		AccountId:                 alice.ID,
		MuteOfficialNotifications: &tr,
	})
	if err != nil || !prefs.GetMuteOfficialNotifications() || prefs.GetOptOutOfficialGifts() {
		t.Fatalf("partial UpdatePreferences(mute=true) = (%+v, %v)", prefs, err)
	}
	prefs, err = idC.UpdatePreferences(ctx, &accountv1.UpdatePreferencesRequest{
		AccountId:           alice.ID,
		OptOutOfficialGifts: &tr,
	})
	if err != nil || !prefs.GetMuteOfficialNotifications() || !prefs.GetOptOutOfficialGifts() {
		t.Fatalf("partial UpdatePreferences(optOut=true) = (%+v, %v)", prefs, err)
	}
}
