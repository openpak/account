# Account Server

OpenPak's Account Server.

| | |
| --- | --- |
| Network | Console-agnostic (no console protocol code) |
| Role | Account core: accounts, web sessions, email verification and recovery, generic adapter links, moderation, and the canonical friend graph |
| Depends on | PostgreSQL |
| Image | `ghcr.io/openpak/account` |
| Based on | [Pretendo `account`](https://github.com/PretendoNetwork/account) (AGPL-3.0) |
| Licence | AGPL-3.0-only |

## What it serves

| Endpoint | What |
| --- | --- |
| gRPC (internal) | Identity, Links, Social, Sessions, Invitations, Events, Registration, Federation, Moderation, Media and Mii contracts, internal-key authenticated |
| HTTP | JSON web and API routes: register, verify, login, sessions, recovery, whoami, email change, 2FA |

For web sign-in, send the account email address or permanent handle in the
existing `email` field of `POST /v1/login`. See [Handles](docs/handles.md#web-sign-in)
for matching and recovery rules.

## Friend requests and blocks

Use `Social.DeclineFriend` to decline an incoming request or cancel an outgoing
one. It cannot remove a friendship accepted in the meantime. Blocking cancels
pending requests. Accepted friends are hidden until both sides remove their
blocks. The [event contract](docs/protocol.md#friend-requests-and-blocks)
covers silent refreshes, retries and deployment order.

## Operational anomalies

`internal/grpclog` emits a single zero-PII admin-only marker (`[ANOMALY] code=account_heartbeat_not_found_spike sev=warn audience=admin`) on threshold crossings when `/openpak.account.v1.Sessions/Heartbeat` returns `NotFound` at least 20 times in a sliding 1-minute window (at most once per window while sustained).

## Run

```sh
cp example.env .env   # fill in required values
set -a; source .env; set +a
go run ./cmd/account
```

## Docs

- [Protocol](docs/protocol.md)
- [Deploy](docs/deploy.md)
- [Handles](docs/handles.md)
- [Public codes](docs/public-codes.md)
- [Routing](docs/routing.md)
- [Two-factor](docs/two-factor.md)

PRDs: openpak/prds (private)

## Local testing and contributing

Run the clean-checkout check without owner credentials or production access:

```sh
GOWORK=off go vet ./... && GOWORK=off go test -race ./...
```

Run against local throwaway PostgreSQL for `-tags integration`; never copy production secrets into `.env`.

- **Quickstart & starter tasks:** [Repository quickstarts](https://docs.openpak.org/contributors/quickstarts/) · [Contributor backlog](https://docs.openpak.org/contributors/backlog/) · [Ports](https://docs.openpak.org/contributors/ports/)
- **Owner & triage:** `core` team · [Issues](https://github.com/openpak/account/issues) · [CONTRIBUTING.md](https://github.com/openpak/.github/blob/main/CONTRIBUTING.md) · [SECURITY.md](https://github.com/openpak/.github/blob/main/SECURITY.md)

## Licence

AGPL-3.0-only. See [LICENSE](LICENSE).
