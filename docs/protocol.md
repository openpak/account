# Protocol: account

## Contracts added for the phone and the status page (2026-09-08)

| RPC | Why it could not reuse what existed |
| --- | --- |
| `Sessions.GetPresence` | who is online and in which title, from the live session leases — so a friends list and a status page can never disagree |
| `Sessions.GetPlayerCounts` | players per title and per network. Counts **accounts, not sessions**: someone with a console and an emulator open is one person, so the total is its own query rather than a sum |
| `Invitations.ListInvitations` | `PollInvitations` is namespace-scoped, starts a redelivery window and is consumed by `AckInvitations` — a phone calling it would take an invitation away from the console that has to receive it. This one consumes nothing and carries neither payload nor nonce |
| `Invitations.RejectInvitation` | the decline button, scoped to the recipient |
| `POST /v1/profile` | country, birthday and display name were settable at sign-up and never afterwards |

Two events were added because push had nothing to hang on: `friend_requested` and
`invitation_sent`, both emitted **inside the transaction that creates the thing** — a
notification is never promised for something that did not commit. `invalidation_events.type` is
a closed set, so migration `0009` had to admit them; that constraint did its job and is worth
keeping closed.

## Contracts added for the website (2026-09-19)

The website's contract requests CR-2..CR-6, plus the account-security routes it
needed. gRPC is internal-key authenticated like everything else; the rows
marked *home* also refuse region-node keys.

| Contract | What |
| --- | --- |
| `GET /v1/whoami` (CR-4) | account_id, email, display_name, status (`active`/`banned`/`deletion-pending`), email_verified, two_factor_enabled for the session. Every authenticated route also takes the session as `Authorization: Bearer`; `POST /v1/login` now answers `account_id` too |
| `Moderation.SearchAccounts`, `SetAccountBanned` (CR-5, *home*) | search by id, email, display name or link subject; bans revoke sessions, emit `account_banned`/`account_unbanned`, and record reason + actor in `moderation_actions` |
| `Moderation.FileReport`, `ListReports`, `ResolveReport` (CR-6) | the reports queue; listing and resolving are *home* |
| `Links.SetLinkPublicCode`, `ListAccountLinks`, `GetLinkByPublicCode` (CR-3) | the adapter publishes the code it mints (the Switch friend code); `public_code` also rides on `GetActiveLinkByAccount`. See [public-codes.md](public-codes.md) |
| `Mii.PutMii` (*home*), `GetMii`, `DeleteMii` (*home*) | the primary Mii, one row per account: Ver3 canonical plus cached Wii RFL and Switch CharInfo; PutMii takes any of the three formats, GetMii returns any; conditional fetch by version; removed at erasure |
| `Media.PutAvatar` (*home*), `GetAvatar`, `DeleteAvatar` (*home*) (CR-2) | 256 and 512 px PNGs in Postgres (≤256 KiB / ≤1 MiB), one row per account, conditional fetch by version |
| `Social.ListBlocks` | the blocker's own list |
| `POST /v1/verify/resend` | new verification link for the signed-in account, one per 10 minutes, one answer for every outcome |
| `POST /v1/email/change`, `/v1/email/confirm` | link to the new address, notice to the old; applying it emits `email_changed` |
| `POST /v1/2fa/setup`, `/enable`, `/disable`, `/v1/login/2fa`; `Identity.VerifySecondFactor` | TOTP + recovery codes. `VerifyPassword`/`VerifyPasswordByID` fail closed for 2FA accounts unless the caller sets `second_factor_supported`. See [two-factor.md](two-factor.md) |

## Contracts

The internal contracts live in `proto/openpak/account/v1` (Identity, Links, Social, Sessions, Invitations, Events, Registration, Federation, Moderation, Media, Mii); stubs are committed. Regenerate with:

```sh
protoc -I proto --go_out=. --go_opt=module=openpak/account --go-grpc_out=. --go-grpc_opt=module=openpak/account proto/openpak/account/v1/<file>.proto
```

The core never imports console protocol code (a guard test in `internal/architecture` enforces it); Wii U/3DS protocols live in `nn-account`. Link state machine: pending, active, revoking, revoked.

## The `entitlement_changed` event

The rewards service emits it through `EmitEvent` when what an account owns or has equipped in a hosted game changes (a purchase, a mission or
event reward, a revoke, an equip, a ban or unban): `account_id` is the player, no namespace, `subject_id` is the game id (`dst`, `stumble-guys`).
A game adapter that caches the player's inventory drops that entry and reads rewards' `/internal/v1/adapter/inventory` again (its ETag is the
revision). The 60 second cache time-out stays as the repair if an event is missed. Added in migration 0032.

## Profile language and timezone, and the `profile_updated` event

`language` (BCP 47 style tag, `en`, `pt-BR`) and `timezone` (IANA name, `Europe/Dublin`) are core-owned for every network and returned by
`GetAccount` and `ListAccounts`; gender stays per network. Any change to display name, country, birthday, bio, motto, language or timezone
emits the durable invalidation event `profile_updated` (`account_id` set, no namespace, no subject) in the same transaction. Adapters
that cache profile data subscribe to events and, on `profile_updated`, call `GetAccount` for that account (`profile_version` tells whether
the cache is stale). Both fields live on the `accounts` row and go with account erasure.

## Official accounts, preferences, and `friend_changed` (migration 0034)

Canonical OpenPak official accounts (such as `PakkaOfficial`, marked by `accounts.is_official = true` or `ACCOUNT_OFFICIAL_ACCOUNT_ID`) are automatically added as accepted friends during `RegisterWithProfile` and backfilled idempotently at startup (`BackfillOfficialFriends`) using silent `friend_changed` events (no push or console request/accept toast).

- `GetAccountResponse.is_official` and `Friend.is_official` identify official accounts to downstream surfaces (ordered first in `ListFriends`).
- `Social.RemoveFriend`, `Social.Block`, `Moderation.SetAccountBanned` (ban), `Identity.RequestAccountDeletion`, and `Identity.FinalizeAccountDeletion` fail with `PermissionDenied` for official accounts.
- `Social.CheckInteraction` rejects `INTERACTION_KIND_MESSAGE` involving an official account with `DENIAL_REASON_OFFICIAL_ACCOUNT` (keeping 1:1 DMs disabled in favor of Ask Pakka), while allowing `DISCOVER` and `INVITE`.
- `Events.PresenceChanged` skips global fan-out when the moving account is official.
- `Identity.GetPreferences` and `Identity.UpdatePreferences` manage per-account `mute_official_notifications` and `opt_out_official_gifts` flags stored in `account_preferences` (erased on `FinalizeDeletion`).
