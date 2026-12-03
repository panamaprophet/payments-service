# Bulk payments service

`POST /payments/bulk` takes a bulk payment request from one paying firm and settles all of its payments in one Postgres transaction: either every payment is recorded and every balance updated (201), or nothing changes (4xx). Correct across several load-balanced instances: all coordination happens in the database through row locks.

Go, `net/http`, `pgx`, `golang-migrate`. Under 400 lines of production code; the rest is tests.

## Run

Requires Docker.

```sh
docker compose up -d --build server
```

This starts Postgres, applies the migrations and starts the server on `localhost:8080`. The Postgres container simulates the existing database: on first start it creates the base schema in `payments` and `payments_test` and seeds `payments` with the three firms from the task.

To run the server outside Docker (requires Go 1.27): `docker compose up migrate`, then `DATABASE_URL=postgres://postgres:postgres@localhost:5432/payments go run ./cmd/server`.

## Verify

The sample request from the task:

```sh
curl -X POST localhost:8080/payments/bulk -d '{
    "payer_firm_uuid": "3f1c9a2e-7b4d-4c1e-9a55-2d8e6f0b7c41",
    "payments": [
        {"amount": "6250", "payee_firm_uuid": "e5f18b3c-2a9d-4c07-8e6b-1d4a7f9c3b25", "description": "Overflow returns, August 2026"},
        {"amount": "5800.5", "payee_firm_uuid": "e5f18b3c-2a9d-4c07-8e6b-1d4a7f9c3b25", "description": "Amended returns, August 2026"},
        {"amount": "1200.75", "payee_firm_uuid": "8b2e4c71-0d3a-4f6e-b1c9-5a7d2e9f4c10", "description": "Bookkeeping cleanup, 3 clients"}
    ]
}'
# 201 {"payment_ids":[1,2,3]}
```

```sh
docker compose exec postgres psql -U postgres -d payments \
    -c "SELECT name, to_char(balance_cents / 100.0, 'FM\$999,999,990.00') AS balance FROM firms ORDER BY id"
```

```
        name         |  balance
---------------------+------------
 Pinecrest CPA Group | $36,748.75
 Lopez Bookkeeping   | $1,700.75
 Nair Tax Services   | $14,050.50
```

A request the payer cannot cover is denied as a whole:

```sh
curl -X POST localhost:8080/payments/bulk -d '{
    "payer_firm_uuid": "8b2e4c71-0d3a-4f6e-b1c9-5a7d2e9f4c10",
    "payments": [
        {"amount": "50000", "payee_firm_uuid": "e5f18b3c-2a9d-4c07-8e6b-1d4a7f9c3b25", "description": "Overflow returns, September 2026"}
    ]
}'
# 422 {"error":"insufficient_funds"}
```

To reset the database to the seed: `docker compose down -v`.

### Responses

201 `{"payment_ids": [...]}`, otherwise `{"error": "<code>"}`:

| status | codes |
|---|---|
| 400 | `invalid_json`, `body_too_large`, `invalid_amount`, `amount_too_large`, `empty_payments`, `too_many_payments`, `same_firm`, `missing_description` |
| 404 | `payer_not_found` |
| 409 | `busy` |
| 422 | `insufficient_funds`, `payee_not_found`, `balance_overflow` |
| 500 | `internal` |

The task defines only 422 (denied) and 201. The rest separates who has to act: 400 is a malformed request the client must fix, 404 means the paying firm does not exist, 422 is a well-formed request the business rules deny, and 409 is transient lock contention that is safe to retry. Every error carries a code, so clients can tell `insufficient_funds` from other 422s.

### Tests

```sh
docker compose up migrate
TEST_DATABASE_URL=postgres://postgres:postgres@localhost:5432/payments_test go test -race -count=1 ./...
```

Without `TEST_DATABASE_URL` only the unit tests run (`go test ./...`).

- **Unit:** amount parsing and the business rules, no database.
- **Integration** (`tests/integration`): real HTTP handler against real Postgres, one process with 32 connections standing in for several instances. Tables are truncated before each test.
- **Financial invariants**, checked after every integration test, including failures and races: no orphan, non-positive or self payments; for every firm, balance change equals payments received minus paid; total balance conserved; no negative balance.
- **Concurrency cases:** double spend (10 competing requests, exactly 3 fit the balance), A↔B cross payments in parallel without deadlocks, 20 payers to one payee all succeed, firms are locked in id order (forced deterministically, not by timing), lock timeout returns 409.

The suite was checked against deliberately broken code: without `FOR UPDATE` the double spend test and the invariants fail, without `ORDER BY id` the lock order test fails (5 of 5 runs), and crediting a repeated payee once fails the sample request test.

## Approach

**Validate, then account.** Request shape, amounts and business rules are checked before touching the database. Amounts are parsed from strings straight to integer cents; floats never appear.

**One transaction, under the request context:**

1. `SET LOCAL lock_timeout = '2s'`
2. Resolve every firm in the request and lock it in one statement: `SELECT id, uuid, balance_cents FROM firms WHERE uuid = ANY($1) ORDER BY id FOR UPDATE`. Locking all involved rows in id order means two requests touching the same firms always queue in the same order, so A paying B while B pays A cannot deadlock.
3. Check that payer and payees exist, and that the payer's balance covers the total. This is the only balance check: it runs under the lock, so it cannot be stale.
4. Insert all payments with one `INSERT ... SELECT FROM unnest(...)`.
5. Apply one `UPDATE firms ... FROM unnest(ids, deltas)` with one net delta per firm: −total for the payer, the sum of its payments for each payee.

**Read Committed is enough:** once `FOR UPDATE` is granted it returns the latest committed row, and every write goes through those locked rows.

**Synchronous endpoint:** the work is a handful of set-based statements in one short transaction, capped at 100 payments, so there is nothing to gain from a queue and the client gets the real outcome.

**Why not `NOWAIT`:** every firm in the request is locked, payees included. With `NOWAIT`, two unrelated payers paying the same popular payee would collide and one would fail immediately, so clients would have to retry routine traffic, and retries are only safe with idempotency. Waiting, bounded by `lock_timeout`, keeps normal contention invisible.

**Code layout:** generic parts composed into one handler, no dependency injection or interfaces.

```
cmd/server/          thin entry point: env, pool, graceful shutdown
internal/server/     route, decoding, error → status mapping
internal/payments/   CreateBulk: rules and the transaction
internal/money/      dollar string → cents
migrations/          what this service adds to the existing schema
db/init/             simulation of the existing database (schema + seed)
tests/integration/   integration suite and invariants
```

`CreateBulk` owns its transaction, so idempotency can be added inside it later without a redesign.

## Issues I ran into

- **The sample request pays Nair twice.** `UPDATE ... FROM (VALUES ...)` updates each target row only once, so one of the two credits would be silently lost. Balance updates are netted per firm before the single `UPDATE`.
- **Locking only the payer deadlocks.** Crediting payees afterwards takes their locks in arbitrary order, and cross payments deadlock. The fix is locking every involved firm, in id order.
- **`INTEGER` balances can overflow** (about $21.4M). Postgres raises `22003`, which would have been a 500; it is mapped to 422 `balance_overflow`, and the per-payment maximum keeps amounts and totals well inside the range. The overflow case also proves rollback: the payments `INSERT` has already run when the `UPDATE` fails.
- **The given schema has no id defaults**, yet `INSERT ... RETURNING id` relies on generated ids. Noticed late, while planning tests; resolved as an assumption (identity columns, item 14).
- **Go cannot import `package main`**, so the integration tests could not reach a handler composed in `main`. The composition moved to `internal/server`; `main` stays a thin entry point.
- **"Exactly at the limit" cases cannot be unit tests:** valid input passes the rules and reaches the database. They are integration tests.
- **A timing-based test stopped guarding the lock order.** At first, removing `ORDER BY id` made the cross payments test deadlock on 3 of 3 runs; later it passed 9 of 9 runs without it, because whether two requests lock in opposite orders depends on timing and row placement on disk. A dedicated test now makes it deterministic: it forces Postgres' unordered scan to return the higher id first, holds that row's lock, and checks that the lower id is already locked while the request waits.
- **`docker compose up --wait` exits with 1** because the one-shot migrate container exits; the commands above avoid `--wait`.

## Assumptions and open questions

Decisions made where the requirements are silent. Each item needs confirmation.

1. Idempotency is out of scope. `CreateBulk` owns its transaction, so an idempotency key can be added later without a redesign.
2. Maximum amount per payment is $1,000,000.00 (100,000,000 cents).
3. Maximum payments per request is 100; maximum request body size is 1 MiB.
4. A request with an empty `payments` array is rejected with 400.
5. A payment where the payee is the payer is rejected with 400.
6. `description` is required and must not be blank (whitespace only); its maximum length is undecided.
7. Amounts must match `^\d+(\.\d{1,2})?$`; `.5`, `1.`, signs and exponents are rejected.
8. Firm uuids are treated as opaque strings, without UUID format validation.
9. `balance_cents` stays INTEGER; a credit that would overflow it is rejected with 422 `balance_overflow`.
10. Our migration adds a primary key on `firms.id`, a unique index on `firms.uuid` and foreign keys from `payments.payer_firm_id` / `payments.payee_firm_id` to `firms.id`. It assumes `firms.id` has no primary key yet and that existing data holds no duplicate ids or uuids and no orphan payments.
11. The 201 response body is unspecified; we return the created payment ids, not guaranteed to be in request order.
12. An unknown payer returns 404, an unknown payee returns 422.
13. `created_at` and batch tracking on `payments` are out of scope: the database already exists.
14. `firms.id` and `payments.id` are assumed to be identity columns in the existing database; the local and test schemas declare them `GENERATED BY DEFAULT AS IDENTITY`.
15. Waiting for row locks is bounded by `lock_timeout = 2s`; on timeout nothing is committed and the request is rejected with 409 `busy`, safe to retry.
16. Unknown JSON fields are ignored.
17. An empty uuid is treated as an unknown firm, without a separate error code.
18. A body over 1 MiB is rejected with 400 `body_too_large`.
19. A 25-digit amount that matches the format but overflows int64 is rejected as `invalid_amount`, not `amount_too_large`.
20. Authentication and authorization are out of scope: the caller is trusted to act for `payer_firm_uuid`.
21. `balance_cents` is never NULL in existing data.

## Possible improvements

In rough priority order.

1. **Idempotency.** A commit can succeed after the client has timed out; its retry pays twice. An `Idempotency-Key` header stored with a unique constraint inside the same transaction closes this.
2. **Authorization.** Anyone who knows a firm's uuid can move its money. The payer must come from the authenticated caller, not from the request body.
3. **Deadlines and pool sizing.** The server sets only `ReadHeaderTimeout`, and the pool uses pgx's default size (`max(4, NumCPU)`). Lock waits of up to 2s pin connections, and other requests then wait for a connection without limit. Set `MaxConns` explicitly and give each request a deadline (`context.WithTimeout` or `http.TimeoutHandler`).
4. **Bad input and bad data return 500.** A NUL character in `description` or a uuid fails in Postgres with `22021`; a NULL `balance_cents` fails on scan. Reject NUL in the handler (or map `22021` to 400) and decide how NULL balances are treated.
5. **A migration safe on a live database.** The current one takes an ACCESS EXCLUSIVE lock on `firms` while building the primary key, blocks writes while building the unique index, and validates each foreign key with a full scan while holding locks on both tables. For production: `CREATE UNIQUE INDEX CONCURRENTLY`, `ADD PRIMARY KEY USING INDEX`, foreign keys added `NOT VALID` then `VALIDATE`d, in separate migrations without a transaction.
6. **`FOR NO KEY UPDATE` instead of `FOR UPDATE`.** No key changes, and the weaker lock still serializes bulk requests while no longer blocking foreign key checks from other writers inserting payments.
7. **Hot payees.** Every request paying the same firm queues on its row. Fine at this scale; beyond it, an append-only ledger with derived balances, or credits applied asynchronously.
8. **Smaller items:** map errors with `errors.Is` rather than map equality, so a wrapped error does not become a 500; reject trailing data after the JSON body; JSON errors for unknown routes and methods; 503 with `Retry-After` instead of 409 for `busy`; a guard that keeps the test suite from truncating a database not named `*_test`; `CHECK (balance_cents >= 0)` as a backstop; per-payment results in the 201 body in request order.
9. **Operations:** a health endpoint for the load balancer, structured request logs (`slog`), metrics on lock waits and outcomes.

## How I worked

The commit history follows the planned order: database setup, migration, amount parsing, `CreateBulk`, the server, the integration suite, docs, then a refactor and a deterministic lock-order test.

**AI tools:** Claude Code (Claude Opus 5.5) throughout.

- **Planning:** I brought my own approach (synchronous endpoint, one transaction, `SELECT ... FOR UPDATE`, balance check inside the transaction, validate-then-account) and worked through requirements, architecture and the test plan with Claude before any code. I made the decisions; Claude raised gaps and alternatives (lock ordering, the repeated payee, int overflow, `NOWAIT` vs `lock_timeout`, id generation) and I accepted, changed or rejected them.
- **Implementation:** Claude wrote the code and tests in the agreed order and made the commits; I reviewed them. I set the code style by hand (blank lines around blocks, flat control flow) and had Claude apply it across the codebase, which also replaced the `BeginFunc` closure with an explicit transaction.
- **Review:** a separate Claude Code session reviewed the result against the task, which produced the possible improvements above and the Docker setup for the server.

Transcripts are shared separately.

## Two quick questions

**How much time did you spend on this task?**

- [x] Less than 3h
- [ ] 3h to 6h
- [ ] More than 6h (how long?)

**How proud are you of your work?**

- [ ] Very proud
- [ ] Fairly proud
- [x] Good enough
- [ ] Somewhat disappointed
