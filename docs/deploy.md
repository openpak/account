# Deploy: account

## Run

```sh
cp example.env .env   # fill in required values
set -a; source .env; set +a
go run ./cmd/account
```

Requires PostgreSQL. Migrations apply automatically at startup.

## Tests


```sh
docker run -d --name openpak-pg-test -e POSTGRES_PASSWORD=test \
  -e POSTGRES_DB=account_test -p 54329:5432 postgres:18-alpine
go vet -tags integration ./...
go test -tags integration -race -count=1 ./...
```

The tests drop and recreate the `public` schema of that database. To use a
different one, set `ACCOUNT_TEST_DATABASE_URL`, for example
`postgres://postgres:x@127.0.0.1:25432/account_test?sslmode=disable`.

## Link retries and read volume

Concurrent reservations for the same subject and account return the same
link. A different owner still receives a conflict. The account server reports
successful reads under one second for GetAccount, GetMii, GetPlayHistory,
GetLinkBySubject and GetActiveLinkByAccount as per-method counts every
minute. Slow calls and errors keep individual log entries.

## Graceful shutdown

Send `SIGTERM` or `SIGINT` and allow at least 10 seconds before a forced stop.
The process drains HTTP requests and gRPC streams for up to six seconds.
Connections still open at the deadline are closed. A normal stop exits with
status zero. Check the logs for interrupted requests before retrying a write.
