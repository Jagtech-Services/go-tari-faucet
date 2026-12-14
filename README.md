# go-tari-faucet

This Go HTTP service dispenses test Tari through a wallet connected to the
intended L1 network. It limits requests by both canonical address and client IP
and keeps a PostgreSQL audit trail in `dispenses`. Use a plain, one-sided
payment address without a payment ID. The form accepts base58, hex and emoji.

## Running

Use Go 1.24 or later. For a new database, apply
[`migrations/tables.sql`](migrations/tables.sql) once. An existing database
with this schema needs no migration. Before upgrading, read
[Resolving uncertain transfers](#resolving-uncertain-transfers).

Set `PSQL_SERVER` to the faucet database DSN. Confirm the wallet endpoint,
network and amount before enabling requests. This example builds the executable
used in the [sample systemd unit](deploy/tari-faucet.service) and explicitly
selects a local wallet and a fixed amount of one token.

```sh
go build -o tari-faucet .
./tari-faucet -listen-addr=127.0.0.1:8091 -wallet-grpc-address=127.0.0.1:18143 -dispense-amount=1000000
```

The service speaks plain HTTP. The reference deployment uses Caddy to terminate
TLS and forward requests. The wallet client uses the existing one-sided payment
mode with a fee per gram of 5. Confirm support for this mode on the target
wallet version. Changing display labels does not switch the wallet network.

## Configuration

**The default is 10,000 tokens per successful request.** One token equals
1,000,000 microMinotari. A fixed amount preserves all six decimal places.
With a larger maximum, the faucet chooses uniformly among whole tokens in the
inclusive range. For instance, 1,500,000 through 3,500,000 permits 2 or 3 tokens.
Startup rejects an empty whole-token range, a zero minimum, amounts outside
PostgreSQL's signed bigint range and nonpositive timing settings.

| Flag | Default or environment | Purpose |
|---|---|---|
| `-listen-addr` | `0.0.0.0:8091` | HTTP listener |
| `-wallet-grpc-address` | See `./tari-faucet -help` | Set explicitly to the intended wallet host and port |
| `-psql-server` | `PSQL_SERVER` required | PostgreSQL DSN |
| `-sentry-server` | `SENTRY_SERVER` optional | Sentry DSN |
| `-dispense-amount` | `10000000000` | Fixed amount or minimum in microMinotari |
| `-dispense-max-amount` | `0` | Maximum in microMinotari. At or below the minimum, the amount remains fixed. |
| `-rate-limit-window` | `24h` | Minimum time between accepted requests for either the same address or IP |
| `-status-poll-interval` | `30s` | Wallet balance and connectivity refresh interval |
| `-ticker` | `tXTM` | Display unit for balances, amounts and receipts |
| `-network-label` | `Testnet` | Display name |
| `-network-nickname` | `Esme` | Optional nickname. Use an empty string to omit it. |
| `-turnstile-enabled` | `false` | Enable Cloudflare Turnstile verification on requests |
| `-turnstile-site-key` | Empty | Widget site key when enabled |
| `-turnstile-secret-key` | `TURNSTILE_SECRET_KEY` | Set through the environment when enabled |
| `-debug-enabled` | `false` | Enable debug logging |

## HTTP behavior

- `GET /` serves the request form. A failed or stale balance poll displays
  “balance unavailable”.
- `GET /healthz` returns 200 when PostgreSQL responds within three seconds
  and a fresh wallet reading reports online. Otherwise it returns 503.
  Wallet reads run concurrently at startup and each interval, with a deadline
  of one interval or five seconds, whichever is shorter. A sample expires
  two intervals after its poll began.
- `POST /request` allows five seconds to reserve the amount in PostgreSQL.
  The rate limit starts after the reservation locks are acquired. A transfer
  has a 30-second deadline. The audit update gets a separate five seconds.
  A disconnect after dispatch does not stop either operation.

| Response to a request | Meaning |
|---|---|
| 200 | The wallet accepted the transfer and the faucet recorded it. This is not a mining confirmation. |
| 202 with transaction ID | The wallet accepted the transfer and broadcast is pending. The normal limit applies. |
| 202 without a receipt | The transfer or its audit update is uncertain. Do not resubmit. |
| 400 | The request was invalid or failed before any confirmed acceptance. A definite rejection permits a new request. |
| 429 | A prior acceptance is inside the limit window, or a matching request is still unresolved. Only a timed limit has a retry time. |

## Resolving uncertain transfers

**Do not resend a transfer to find out whether it worked.** A lost response
can follow wallet acceptance. An unresolved row blocks that address and IP
across restarts, even after the normal rate limit expires. An interrupted
request can also leave a reservation before the wallet sees it.

1. Pause new requests and drain in-flight requests on all instances before
   manual changes. During an upgrade, retire older writers first. Older
   binaries can age out holds and may have recorded transport errors as
   ordinary failures. Review those historical failures against wallet
   history separately. The new code cannot infer their outcomes.
2. Find the reservation using its logged `reservation_id`. The following
   query lists both in-flight and unresolved rows. Age alone proves nothing.

   ```sql
   SELECT id, created_at, address, amount, tx_id
   FROM dispenses
   WHERE NOT success AND error IS NULL
   ORDER BY created_at, id;
   ```

3. Compare the destination, amount, time and any logged transaction ID with
   the sending wallet's records. Check whether an audit write committed
   even if its response was lost. If evidence is missing or conflicting,
   keep the hold and investigate. A missing or already finalized row needs
   investigation too.
4. With a confirmed result, update only the matching reservation in a
   transaction. Guard the update with `WHERE id = $1 AND NOT success AND
   error IS NULL` and require exactly one changed row. For acceptance set
   `success = true`, `error = ''` and `tx_id` to the exact unsigned decimal
   ID, including zero if returned. For a verified no-send or definitive
   rejection leave `success = false`, record a nonempty reason in `error`
   and retain any verified rejected transaction ID. Preserve `created_at`.
   Check the result before committing. Roll back if the row or count differs.
5. Verify the recorded outcome before resuming. A resolved acceptance uses
   the original reservation time for the rate limit. Reconcile remaining
   holds before rolling back to a version that allows them to expire.

## Testing

```sh
go build ./...
go vet ./...
gofmt -l .
go test -count=1 ./...
go test -race -count=1 ./...
```

Set `FAUCET_TEST_DSN` to a **disposable** PostgreSQL database before testing
to run the database cases. The role needs permission to create schemas. Each
test applies the real schema in a fresh namespace and removes that namespace
on cleanup. Local runs without a DSN skip database cases. GitHub Actions
requires a DSN and runs both suites against its PostgreSQL 16 service.
Wallet tests run in memory without a live wallet or funds.
