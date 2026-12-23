# Implementation plan: file by file

[PLAN.md](PLAN.md) says **what** the system does and **why**. This document goes through the repository **file by file**: what each file contains, its exported API, the non-obvious implementation details (SQL, Lua, concurrency), what breaks if you get it wrong, the tests it needs, and what it teaches.

The files are grouped the way they sit in the repository (directory by directory), so you can open this next to the code and find the entry for any file. Each entry is tagged with the **day** it's built on (from PLAN.md §15), and the [build order](#build-order) table lists the files in the order to write them.

Notifications are delivered by the sibling project, [notification-system-go](../../notification-system-go), through its Go SDK `pkg/client`. PLAN.md was written before that service existed; [A12](#a12-deliver-through-notification-system-go) says what changes.

## Contents

1. [How to use this document](#how-to-use-this-document)
2. [Before Day 1](#before-day-1)
3. [Build order](#build-order)
4. [Repository tree](#repository-tree)
5. [Design changes to PLAN.md](#design-changes-to-planmd)
6. [Conventions](#conventions)
7. [Files](#files), directory by directory
8. [Runbook: demos and chaos](#runbook-demos-and-chaos-day-7)

## How to use this document

1. Read [Design changes to PLAN.md](#design-changes-to-planmd) first. It lists 15 places where PLAN.md has a correctness bug or a gap, and the fix. Every file entry already uses the corrected design, and marks where it differs with a tag like **(A4)**.
2. Read [Conventions](#conventions) once. It holds the rules that apply to every file, so the entries don't repeat them.
3. Build in the order of the [build order](#build-order) table. Each file is written after everything it imports, and each day ends with something you can demo.
4. Commit one file (or a small group that only makes sense together) at a time, with the path in the message (`booking: claim idempotency key first (hold.go)`), and one PR per day. Then `git log` doubles as your learning journal.

**Format of an entry.** Each file entry uses the headings it needs from this list:

| Heading | Meaning |
|---|---|
| **Built** | The day it's written, and any day it's extended |
| **Purpose** | Why the file exists, in one sentence |
| **API** | The exported surface, as Go signatures |
| **Implementation** | The non-obvious parts, numbered; SQL, Lua and concurrency spelled out |
| **Gotchas** | What breaks if you get it wrong |
| **Tests** | The test file and the cases it must cover |
| **Learn** | The concept the file teaches, and what to read |

The code sketches are **designs, not finished code**: signatures, SQL and control flow. Writing the bodies is where the learning happens. The heavy files (the lock, the hold path, confirm, the reaper, cancel, the refund worker, the waitlist promoter, the reminder worker and the notification adapter) get the fullest sketches, because their correctness is the point of the project.

## Before Day 1

The hotel imports `github.com/zeayush/notification-system-go/pkg/client`. That module has no tag yet.

1. In `notification-system-go`, tag and push the SDK: `git tag pkg/client/v0.1.0 && git push origin pkg/client/v0.1.0`. Nested modules are tagged with their directory prefix (its IMPLEMENTATION_PLAN.md, `ci.yml` entry).
2. If that GitHub repo is private, set `GOPRIVATE=github.com/zeayush/*` locally, and give the Docker build a token through a build secret (see the [`Dockerfile`](#dockerfile--dockerignore) entry).
3. To change the SDK and the hotel together, use an **uncommitted** `go.work` (`go work init . ../notification-system-go/pkg/client`). Never commit a `replace` that points outside the repository: the Docker build can't see `../`.
4. In `notification-system-go/.env`, set `ADMIN_BOOTSTRAP_KEY` (`make key` there prints one). The hotel uses that key as `NOTIFY_API_KEY` in development. A send-only key is in [Later](#later-once-those-systems-change).

## Build order

| Day | Files, in the order to write them | Done when |
|---|---|---|
| 1 | `go.mod` · `Makefile` · `.golangci.yml` · `.env.example` · `Dockerfile` · `.dockerignore` · `deploy/docker-compose.yml` (pg, redis) · `internal/domain/*.go` · `internal/platform/clock/` · `internal/platform/ids/` · `internal/platform/logging/` · `internal/platform/run/every.go` · `internal/config/config.go` · `migrations/embed.go` · `migrations/00001_init.sql` · `internal/testutil/pgtest/` · `internal/testutil/redistest/` · `internal/store/postgres/store.go` · `internal/store/postgres/errors.go` · `internal/store/postgres/hotels.go` · `internal/store/postgres/inventory.go` · `internal/inventory/service.go` · `internal/httpapi/server.go` · `internal/httpapi/middleware.go` · `internal/httpapi/json.go` · `internal/httpapi/errors.go` · `internal/httpapi/health.go` · `internal/httpapi/admin.go` · `internal/httpapi/availability.go` · `cmd/api/main.go` | `docker compose up`; `curl` creates a hotel, a room type and slots, and reads availability |
| 2 | `internal/lock/lock.go` · `internal/lock/scripts/*.lua` · `internal/lock/redis.go` · `internal/lock/breaker.go` · `internal/lock/memory.go` · `internal/booking/ports.go` · `internal/booking/request.go` · `internal/store/postgres/reservations.go` · `internal/booking/service.go` · `internal/booking/hold.go` · `internal/httpapi/reservations.go` | Lock tests pass under `-race`; one booking works; **two concurrent requests with the same key and inventory 1 both get the same reservation (A1)** |
| 3 | `internal/booking/strategy.go` · `internal/booking/chaos.go` · `scripts/invariant_check.sql` · `internal/booking/concurrency_test.go` · `cmd/racer/main.go` · `deploy/nginx.conf` · `deploy/docker-compose.yml` (3 API replicas) | **`make demo` passes and `make demo-naive` fails red. The core deliverable is done; everything after this is features.** |
| 4 | `internal/payment/provider.go` · `internal/payment/fake.go` · `internal/store/postgres/payments.go` · `internal/booking/confirm.go` · `internal/booking/reaper.go` · `internal/httpapi/payments.go` · `cmd/worker/main.go` · `internal/payment/razorpay.go` (if time) | Hold → fake pay → `CONFIRMED`; an unpaid hold expires and its inventory comes back; late payment both ways; payment on a cancelled hold → refund row (A5) |
| 5 | `internal/store/postgres/outbox.go` · `internal/outbox/dispatcher.go` · `internal/refund/policy.go` · `internal/refund/policies.go` · `internal/booking/cancel.go` · `internal/store/postgres/refunds.go` · `internal/refund/worker.go` · `internal/httpapi/payments.go` (refund webhooks) | Cancelling 3 days out on a tiered policy creates a 50% refund that reaches `SUCCEEDED`; a refund webhook that beats the worker still lands (A8) |
| 6 | `internal/notify/notifier.go` · `internal/notify/kinds.go` · `internal/notify/payload.go` · `internal/notify/log.go` · `internal/notify/recording.go` · `internal/notify/http.go` · `internal/store/postgres/notifications.go` · `internal/scheduler/reminders.go` · `internal/outbox/handlers.go` · `internal/store/postgres/waitlist.go` · `internal/waitlist/service.go` · `internal/httpapi/waitlist.go` · `internal/httpapi/notifications.go` · `deploy/notify.override.yml` · `internal/notify/contract_test.go` | A cancellation offers the room to the next waitlisted guest; with `NOTIFIER=http` the offer email is in Mailpit and the notification timeline says `SENT` |
| 7 | `scripts/lib.sh` · `scripts/demo-*.sh` · `cmd/racer` (`--bench`) · `<package>/metrics.go` · `deploy/prometheus.yml` · `.github/workflows/ci.yml` · `README.md` · `docs/blog/` | Every `make demo-*` passes unattended; CI green; blog drafted |

**Day 3 is the riskiest day.** Don't move past it until `make demo-naive` shows a double booking and `make demo` doesn't. **Day 6 is the heaviest**: it now includes the real notification adapter. If it slips, take the time from the Day 7 benchmark matrix (cut list, PLAN.md §15).

## Repository tree

```
hotel-reservation-go/
├── go.mod · go.sum · Makefile · .golangci.yml · .env.example
├── Dockerfile · .dockerignore · README.md
├── .github/workflows/ci.yml
├── cmd/
│   ├── api/main.go                  HTTP API; `api migrate up` subcommand; `api healthcheck`
│   ├── worker/main.go               outbox, reaper, reminders, refunds, waitlist sweep (roles)
│   └── racer/main.go                THE DEMO + the benchmark (--bench)
├── internal/
│   ├── domain/                      reservation, waitlist, refund, money, dates, errors (pure)
│   ├── config/                      config.go
│   ├── platform/                    clock/, ids/, logging/, run/
│   ├── store/postgres/              store, errors, hotels, inventory, reservations, payments,
│   │                                outbox, refunds, notifications, waitlist
│   ├── lock/                        lock, redis, breaker, memory, scripts/*.lua
│   ├── inventory/                   service.go
│   ├── booking/                     ports, request, service, hold, strategy, chaos, confirm,
│   │                                cancel, reaper
│   ├── payment/                     provider, fake, razorpay
│   ├── refund/                      policy, policies, worker
│   ├── outbox/                      dispatcher, handlers
│   ├── notify/                      notifier, kinds, payload, log, recording, http (A12)
│   ├── scheduler/                   reminders.go
│   ├── waitlist/                    service.go
│   ├── httpapi/                     server, middleware, json, errors, health, admin, availability,
│   │                                reservations, payments, waitlist, notifications
│   └── testutil/                    pgtest/, redistest/
├── migrations/                      embed.go, 00001_init.sql
├── deploy/                          docker-compose.yml, notify.override.yml, nginx.conf,
│                                    prometheus.yml
├── scripts/                         lib.sh, demo-*.sh, invariant_check.sql
└── docs/                            PLAN.md, IMPLEMENTATION_PLAN.md, blog/
```

Every package also gets a `metrics.go` where it records metrics (see [Metrics files](#metrics-files-one-per-package)), and `*_test.go` files next to the code.

Differences from PLAN.md §2: `booking/service.go` is split into one file per operation (`hold`, `confirm`, `cancel`, `reaper`) because each is a long, separately tested transaction; `notify/kinds.go` and `notify/payload.go` are new (A10, A12); `store/postgres/payments.go` holds the PSP order map and webhook dedupe (A4, A6); `migrations/` uses goose's single-file format (A14); `deploy/notify.override.yml` connects the two compose projects (A12).

## Design changes to PLAN.md

A review of PLAN.md before writing any code. Each change states the problem, a concrete failure scenario, the fix, and the files it lands in. PLAN.md itself is unchanged except for its notification status notes; where the two disagree, this section wins.

Rows marked **Correctness** are bugs: as written, PLAN.md would double-book, lose a payment, refund twice, or fail its own headline demo. **Money** marks the ones where a guest is charged with nothing to show for it, or refunded wrongly. The rest are gaps and hygiene.

| ID | Severity | One line |
|---|---|---|
| [A1](#a1-claim-the-idempotency-key-before-checking-inventory) | Correctness | A client retry racing its own original gets `SOLD_OUT` for the room it holds |
| [A2](#a2-put-the-gc-pause-where-it-proves-the-fencing) | Correctness (demo) | `demo-gc-pause` never reaches the version check it's meant to show |
| [A3](#a3-a-version-conflict-is-not-proof-of-a-lost-lock) | Correctness (metric) | `lock_lost_total` counts writers that never broke the lock |
| [A4](#a4-dedupe-a-webhook-in-the-transaction-that-processes-it) | Correctness / money | A webhook is marked seen before it's processed, so a failed confirm is never retried |
| [A5](#a5-every-captured-payment-either-confirms-a-stay-or-is-refunded) | Correctness / money | A payment on a cancelled hold, or a second payment, is kept with no booking |
| [A6](#a6-every-psp-order-maps-back-to-its-reservation) | Correctness / money | A payment on a superseded PSP order matches no reservation |
| [A7](#a7-late-payment-re-reserve-is-conditional-on-the-reservation-row) | Correctness | Webhook and client verify both re-reserve one late payment: inventory counted twice |
| [A8](#a8-refunds-lease-fencing-and-an-ambiguous-timeout-check) | Correctness / money | Refund worker: no lease, double refunds after timeouts, webhook lost if it beats the worker |
| [A9](#a9-a-waitlist-offer-commits-with-its-hold) | Correctness | A crash between the hold and `OFFERED` strands the entry, then offers a dead hold |
| [A10](#a10-freeze-the-notification-body-when-it-is-enqueued) | Correctness | A rebuilt notification body on retry is `422 idempotency_key_reused` |
| [A11](#a11-one-message-per-event-for-waitlist-guests) | Gap | A waitlist guest gets two messages for one offer; `waitlist_joined` isn't deduped |
| [A12](#a12-deliver-through-notification-system-go) | Design | Notifications go to notification-system-go through `pkg/client` |
| [A13](#a13-outbox-handlers-run-outside-transactions-in-any-order) | Design | The outbox dispatcher's contract with its handlers is unstated |
| [A14](#a14-schema-and-migration-fixes) | Hygiene | Goose file format, money and uniqueness constraints, new columns |
| [A15](#a15-http-server-hardening) | Security / ops | No header timeout; a timeout handler that buffers responses |

---

### A1. Claim the idempotency key before checking inventory

**Problem.** PLAN.md §5 checks the idempotency key in step 2, **before** taking the lock, and only meets it again at the `INSERT` in step 8, **after** the inventory check. A retry that arrives while its original is still in flight passes step 2 (nothing committed yet), waits for the lock, and then runs the inventory check against a slot its own original just filled.

**Failure scenario.**
1. Inventory is 1. The client sends `POST /v1/reservations` with key `K`. The response is lost; the client retries with `K` 50 ms later.
2. The retry's pre-check finds nothing: the original hasn't committed.
3. The retry waits on the slot lock. The original commits and releases.
4. The retry reads `reserved = 1`, and returns `409 SOLD_OUT, waitlist_eligible: true`. The guest is told the room is gone while they hold it, and the client may put them on the waitlist for their own room.

PLAN.md's own test ("same key, same body, 50 concurrent → 1 reservation") passes only because it doesn't say the inventory is tight.

**Fix.** Make the reservation row the **first** write of the hold transaction, so the unique index does the waiting:

```sql
INSERT INTO reservations (...) VALUES (...)
ON CONFLICT (guest_id, idempotency_key) DO NOTHING
RETURNING id;
```

- If another transaction holds an uncommitted row with the same key, Postgres blocks this `INSERT` until that transaction ends. If it committed, `DO NOTHING` returns no row: roll back, load the existing reservation, compare `request_hash`, and replay (`200`, `Idempotent-Replayed: true`) or return `422 IDEMPOTENCY_MISMATCH`. If it rolled back, the insert goes ahead.
- Only then read and update the inventory. If that fails, the rollback removes the reservation row, so it was never visible.
- On the lock path the duplicate usually waits on the Redis lock instead, and by the time it runs the original has committed. The `INSERT` then conflicts at once. Either way the inventory check never runs for a duplicate.
- Order inside the transaction is reservation row → inventory rows, which is PLAN.md's global lock order already.

**Replay contract.** A replay returns the reservation's **current** state with the original status code replaced by `200`. It is not byte-identical: the payment block is attached after commit (PLAN.md §5 step 12), so a replay that lands between commit and order creation has no `payment.order_id`. Tests assert the same reservation ID, not the same bytes.

**Lands in:** `booking/hold.go`, `store/postgres/reservations.go`, `booking/concurrency_test.go`.
**Read:** Brandur Leach, *Implementing Stripe-like Idempotency Keys in Postgres* (2017).

---

### A2. Put the GC pause where it proves the fencing

**Problem.** PLAN.md's `CHAOS_PAUSE_AFTER_LOCK=6s` sleeps right after the lock is acquired, before the transaction reads anything. Walk through `demo-gc-pause`:

1. A acquires the lock (TTL 5 s) and sleeps 6 s.
2. At 5 s the lock expires. B acquires it, books the last room, commits.
3. At 6 s A wakes, **starts** its transaction, reads `reserved = 1`, and returns `SOLD_OUT` from the ordinary availability check.

A never reaches the conditional `UPDATE`, so there is no `ErrVersionConflict`, and the demo shows an ordinary sold-out, not "the version check rejects the stale writer". Moving the sleep between the read (step 6) and the update (step 7) doesn't work either: the transaction runs under `context.WithTimeout(ctx, TTL - 1s)` (step 5), so after a 6 s pause the next statement fails with `context deadline exceeded`.

There's a second timing problem: B's `AcquireAll` gives up after `LOCK_WAIT = 2s`, long before A's lease expires at 5 s, so a B that starts together with A gets `SLOT_BUSY`.

**Fix.**
- The chaos hook sits **between the inventory read and the conditional update**, inside the transaction, and is a plain `time.Sleep` that ignores the context (that's what a GC pause is: the process isn't running, so nothing checks a context).
- It's per request: header `X-Chaos-Pause: 6s`, honoured only when `ENABLE_DEV_ENDPOINTS=true`, so a demo can pause A and not B.
- A new setting, `LOCK_TX_GUARD` (default `true`), controls the `TTL - 1s` deadline. The demo runs **twice**:
  1. Guard **on**: A's next statement fails on the deadline and the transaction rolls back. `lock_tx_deadline_total` goes to 1. The guard caught the stale holder before it wrote.
  2. Guard **off**: A's `UPDATE` runs with the version it read before the pause, matches 0 rows, and gets `ErrVersionConflict`. `lock_lost_total` goes to 1 (A3), the optimistic retry reads the new state, and A gets `SOLD_OUT`. The database caught it.
- `scripts/demo-gc-pause.sh` sends A, waits 5.5 s (past A's lease), then sends B.

Two layers stopping the same failure in two different ways is a better blog section than one.

**Lands in:** `booking/chaos.go`, `booking/hold.go`, `config`, `scripts/demo-gc-pause.sh`, `concurrency_test.go`.

---

### A3. A version conflict is not proof of a lost lock

**Problem.** PLAN.md §5 step 7 says a version conflict on the lock path "means the lock was LOST" and increments `lock_lost_total`. Other writers bump `version` without holding the lock: the reaper and cancel when Redis is down (they "proceed without lock"), the admin `PATCH` of a slot, and any replica whose breaker is open and is booking optimistically. Under any of those, `lock_lost_total` rises while every lock was held correctly, and the GC-pause demo's `lock_lost_total == 1` assertion becomes flaky.

**Fix.**
- `Lease` gains `Held(ctx) (bool, error)`, backed by `owned_all.lua` (returns 1 only if every key still holds the token).
- On a version conflict in the lock path, call `Held`. If the lease is gone: `lock_lost_total++`. If it's still held: `version_conflicts_total{path="lock"}++` (another writer that didn't need the lock). Either way, retry once through the optimistic path, as PLAN.md says.
- `Release` that frees fewer keys than it holds also counts as lost, but **once per lease**: the lease remembers whether it already counted.

**Lands in:** `lock/lock.go`, `lock/redis.go`, `lock/scripts/owned_all.lua`, `booking/hold.go`.

---

### A4. Dedupe a webhook in the transaction that processes it

**Problem.** PLAN.md §11 says the Razorpay webhook handler "persists the event, then returns 200 quickly", and dedupes on `X-Razorpay-Event-Id` through `webhook_events`. If the event row is committed first and the processing (Confirm) fails or never runs (DB failover, a deadline, a crash, a bug), Razorpay's redelivery hits the dedupe row and is dropped.

**Failure scenario.**
1. `payment.captured` arrives. The handler inserts the `webhook_events` row and commits.
2. Confirm fails (Postgres restarts). The handler returns 500.
3. Razorpay retries. The event ID is already in `webhook_events`, so the handler returns 200 and does nothing.
4. The reservation stays `PENDING_PAYMENT`. The reaper expires it. The guest has paid and has no room and no refund.

PLAN.md also has no worker that processes persisted-but-unprocessed events, so "persist, then 200" has nothing behind it.

**Fix.**
- Process **synchronously**. The `INSERT INTO webhook_events … ON CONFLICT DO NOTHING` is the **first statement of the transaction that applies the event**. No row returned → already applied → `200`. Processing fails → the whole transaction, dedupe row included, rolls back → return `500` → Razorpay redelivers → it's processed again.
- Return `200` only after commit.
- The late-payment branch (A7) needs the Redis lock, which must be taken **before** any row lock. The first transaction sees `EXPIRED`, rolls back (dedupe row too), acquires the lock, and a second transaction inserts the dedupe row and re-reserves.
- The client verify endpoint runs the same Confirm without an event row; Confirm is idempotent by state (A5), so the webhook and the verify call can arrive in either order.

**Lands in:** `httpapi/payments.go`, `booking/confirm.go`, `store/postgres/payments.go`.

---

### A5. Every captured payment either confirms a stay or is refunded

**Problem.** PLAN.md §6 handles a Confirm whose `UPDATE … WHERE status = 'PENDING_PAYMENT'` matches nothing in two ways: already `CONFIRMED` → no-op; `EXPIRED` → re-reserve or refund. Two real cases fall through:

- **`CANCELLED`.** The guest cancels a `PENDING_PAYMENT` hold while the checkout tab is still open, then pays. The capture confirms nothing and nothing refunds it.
- **`CONFIRMED` with a different `payment_id`.** A second capture for the same reservation: two checkout tabs, or a payment on another order for the same reservation (A6). PLAN.md treats it as a duplicate webhook and keeps the money.

The refund for the late-payment branch has a second gap: the reservation is `EXPIRED`, so `payment_id` was never stored on it, and the refund worker has no payment to refund. `refunds.reservation_id` is also `UNIQUE`, so a reservation can never have two refunds, which these cases need.

**Fix.** Confirm is a decision table over the reservation's current state and the incoming `payment_id`:

| State | `payment_id` | Action |
|---|---|---|
| `PENDING_PAYMENT` | any | Confirm (PLAN.md §6) |
| `CONFIRMED` | same | Duplicate: no-op, `200` |
| `CONFIRMED` | different | **System refund** of this payment in full; alert (`payments_unexpected_total{reason="double"}`) |
| `CANCELLED` | any | **System refund** in full (`reason="cancelled"`) |
| `EXPIRED` | any | Late payment (A7): re-reserve, or system refund if sold out |

- Refunds are keyed by **payment**, not reservation: `refunds.payment_id TEXT NOT NULL UNIQUE`, `reservation_id` no longer unique. Inserting a system refund is `ON CONFLICT (payment_id) DO NOTHING`, so a redelivered webhook can't create a second one.
- `refunds.paid_paise` stores the captured amount, with `CHECK (amount_paise <= paid_paise)`: "never refund more than was paid" becomes a constraint.
- `refunds.kind` is `policy` (from cancellation, through the policy registry) or `system` (our decision; bypasses the policy).
- A captured amount different from `reservations.amount_paise` is never confirmed: system refund and alert.

**Lands in:** `booking/confirm.go`, `store/postgres/refunds.go`, `migrations/00001_init.sql`.

---

### A6. Every PSP order maps back to its reservation

**Problem.** PLAN.md stores one `payment_order_id` per reservation and finds the reservation from a webhook by that column. Orders can be superseded:

- `POST /v1/reservations/{id}/payment` (re)creates an order when step 12 failed. If step 12 **timed out** after Razorpay created the order, the retry creates a second one, and the guest's checkout may still be on the first.
- Two concurrent calls to that endpoint create two orders; the last `UPDATE` wins.

A payment on the order that lost then arrives with an `order_id` no reservation has. Confirm finds nothing, and the money is kept.

**Fix.**
- New table `payment_orders (order_id PK, reservation_id, amount_paise, created_at)`. Every order the hotel creates is inserted. `reservations.payment_order_id` stays as "the order to show the client", nothing more.
- Confirm resolves the reservation through `payment_orders`. If the order is unknown (we never got its ID back because the create call timed out), fetch it from the PSP (`Provider.FetchOrder`) and read its `receipt`, which is always the reservation ID (PLAN.md §6), then record it in `payment_orders`.
- An order that still resolves to nothing is stored in `webhook_events` with `outcome = 'unmatched'`, counted (`payments_unexpected_total{reason="unmatched"}`) and logged at `Error`. That needs a human.
- `POST /payment` returns the existing order if `payment_order_id` is set and the order is still payable, instead of always creating one.

**Lands in:** `store/postgres/payments.go`, `payment/provider.go`, `booking/confirm.go`, `httpapi/payments.go`.

---

### A7. Late-payment re-reserve is conditional on the reservation row

**Problem.** PLAN.md §6 re-reserves a late payment "through the normal locked path (lock → conditional update → `status='CONFIRMED'`)" without saying the reservation update is conditional. The webhook and the client verify call are different entry points (A4's dedupe covers only the webhook), so both can find the reservation `EXPIRED` at the same time.

**Failure scenario.** Both take the lock in turn. Each runs the inventory conditional update (each succeeds, because there is room for two), then `UPDATE reservations SET status = 'CONFIRMED' WHERE id = $1`. One reservation now holds two rooms' worth of inventory. The invariant check flags it; the guest doesn't notice; the hotel turns away a guest it had room for.

**Fix.** The re-reserve transaction's **first** statement is the state transition, conditional on `EXPIRED`:

```sql
UPDATE reservations
   SET status = 'CONFIRMED', payment_id = $2, confirmed_at = now(), version = version + 1
 WHERE id = $1 AND status = 'EXPIRED'
RETURNING room_type_id, check_in, check_out, rooms;
```

0 rows → someone else already handled it → roll back and return the current state. Then the inventory conditional update. Not enough room → roll back, and in a **new** transaction record the payment and the system refund:

```sql
UPDATE reservations SET payment_id = $2 WHERE id = $1 AND status = 'EXPIRED' AND payment_id IS NULL;
INSERT INTO refunds (..., kind = 'system', reason = 'late_payment_sold_out') ON CONFLICT (payment_id) DO NOTHING;
-- outbox: reservation.late_payment_refunded
```

**Lands in:** `booking/confirm.go`.

---

### A8. Refunds: lease, fencing, and an ambiguous-timeout check

**Problem.** PLAN.md §7's refund worker claims rows `FOR UPDATE SKIP LOCKED` and then calls the PSP. Either it holds that transaction open across a network call (Conventions §6 forbids it, and a slow PSP pins pool connections), or the row lock ends at commit and a second worker can claim the same refund. Three more holes:

1. **Ambiguous timeout.** The `Refund` call times out after Razorpay accepted it. The worker backs off and calls again. Unless the PSP dedupes the call, that's two refunds. Don't assume it does; check the PSP's documentation, and design so it doesn't matter.
2. **Fast webhook.** `refund.processed` can arrive before the worker has written `PROCESSING` and `psp_refund_id`. If the webhook looks the refund up by `psp_refund_id`, it finds nothing and the refund never reaches `SUCCEEDED`.
3. **`FAILED` means two things.** PLAN.md retries rows in `FAILED` and also leaves them `FAILED` after 8 attempts, so nothing can tell "will retry" from "gave up".

**Fix.**
- States: `PENDING` (due at `next_attempt_at`) → `SUBMITTING` (leased, call in flight) → `PROCESSING` (PSP accepted, waiting for the webhook) → `SUCCEEDED`; and `FAILED`, which is **terminal only**. A retryable error puts the row back to `PENDING` with backoff.
- Claim with a lease and bump `attempts`, the same pattern as the reminder worker (PLAN.md §8). The outcome write is fenced: `WHERE id = $1 AND status = 'SUBMITTING' AND attempts = $2`.
- On any attempt after the first, **look before you send**: `Provider.FindRefund(paymentID, refundID)` lists the payment's refunds at the PSP and looks for our refund ID in `notes`. Found → adopt it (`PROCESSING`, store `psp_refund_id`) without calling `Refund` again.
- Every refund is created with `notes: {refund_id: <our id>}`. The webhook finds the row by **our** ID from the notes, and may advance it from `PENDING`, `SUBMITTING` or `PROCESSING` to `SUCCEEDED`. The worker's fenced write then matches nothing, which is correct.
- `refund.failed` from the PSP → `FAILED` + alert; it's not retried automatically (the PSP already decided).

**Lands in:** `refund/worker.go`, `store/postgres/refunds.go`, `payment/provider.go`, `httpapi/payments.go`, `00001_init.sql` (enum, `locked_until`).

---

### A9. A waitlist offer commits with its hold

**Problem.** PLAN.md §10 calls `booking.Hold` for a waitlist entry and then, in a separate statement, sets the entry `OFFERED`. A crash between the two leaves a live hold for the guest and an entry still `WAITING`.

**Failure scenario.**
1. The promoter's `Hold` commits a reservation with key `waitlist:<entry>`. The worker crashes.
2. Nobody tells the guest. The hold expires 30 minutes later. The reaper marks only `OFFERED` entries `EXPIRED`, so this entry stays `WAITING`.
3. The next `inventory.released` promotes the same entry. `Hold` finds key `waitlist:<entry>` and **replays** the old reservation, which is `EXPIRED`.
4. The promoter marks the entry `OFFERED` pointing at an expired hold, and sends the guest an offer they can't pay. The entry is stuck `OFFERED` for ever.

**Fix.**
- When `HoldRequest.WaitlistEntryID` is set, the hold transaction itself runs `UPDATE waitlist_entries SET status = 'OFFERED', offered_reservation_id = $res WHERE id = $entry AND status = 'WAITING'` and writes the `waitlist.offered` outbox event. 0 rows → roll back with `ErrWaitlistEntryNotWaiting` (the guest left the queue, or another promoter got there first).
- A replay of key `waitlist:<entry>` therefore only happens for an entry that is already `OFFERED`; the promoter skips it.
- The global lock order grows by one: Redis slot locks → reservation row → inventory rows (by date) → **waitlist entry row**. The reaper already touches them in that order; leaving the waitlist touches only the entry.
- Client keys starting with `waitlist:` are rejected with `400`, so a guest can't collide with the promoter's namespace.

**Lands in:** `booking/hold.go`, `waitlist/service.go`, `store/postgres/waitlist.go`.

---

### A10. Freeze the notification body when it is enqueued

**Problem.** PLAN.md stores a scheduled notification as `(reservation_id, kind, send_at)` and builds `Notification.Data` when the reminder worker sends it, from the reservation's current state. notification-system-go makes the idempotency key (here `scheduled_notifications.id`) cover the **whole request body**: the same key with a different body is `422 idempotency_key_reused`, a permanent error.

**Failure scenario.**
1. The worker sends `booking_cancelled` with `refund_amount_paise: 0` (the refund decision isn't final yet). The call times out after the service accepted it.
2. The retry rebuilds `Data`; the amount is now 420000. Different body, same key → `422`.
3. The worker treats `422` as permanent and marks the row `FAILED`, although the first send was accepted and went out with the wrong amount. Any field that can change between attempts (guest phone, hotel name, a pay link that used the PSP order ID) does the same.

**Fix.**
- `scheduled_notifications.payload JSONB NOT NULL`: the full request (kind, channels, recipient, data, priority, expires_at) is built **when the row is inserted**, in the transaction that inserts it. Every attempt sends exactly those bytes.
- The worker's state check before sending (PLAN.md §8) decides **send or cancel**, never **what** to send.
- Anything a template prints must be known at enqueue time. The pay link is built from the reservation ID (`{PUBLIC_URL}/pay/{reservation_id}`), not the PSP order ID; the cancel notification is enqueued with the refund decision that the cancel transaction computed.
- If `422 idempotency_key_reused` happens anyway, it's a bug in the hotel: mark the row `FAILED`, log at `Error`, and count `notifications_dispatched_total{result="key_reused"}` so it's visible.

**Lands in:** `notify/payload.go`, `store/postgres/notifications.go`, `scheduler/reminders.go`, `outbox/handlers.go`, `00001_init.sql`.

---

### A11. One message per event for waitlist guests

**Problem.** A promoted waitlist entry gets its hold through `booking.Hold`, which emits `reservation.held` (→ `booking_held`, "your room is on hold, pay now") and schedules `hold_expiring`. The promoter also emits `waitlist.offered` (→ `waitlist_offer`). The guest gets two messages for one offer, with two different links.

Separately, `scheduled_notifications` is `UNIQUE (reservation_id, kind)`. `waitlist_joined` has no reservation, and `NULL`s are distinct in a unique constraint, so a redelivered `waitlist.joined` sends the message twice.

**Fix.**
- The `reservation.held` outbox payload carries `source`. Its handler skips `booking_held` when `source = 'waitlist'`; `waitlist_offer` replaces it. `hold_expiring` is still scheduled (at `hold_expires_at - 5m` for a 30-minute offer).
- Uniqueness becomes `UNIQUE NULLS NOT DISTINCT (reservation_id, waitlist_entry_id, kind)` (Postgres 15+), so every kind dedupes, with or without a reservation. Enqueue is `ON CONFLICT DO NOTHING`.

**Lands in:** `outbox/handlers.go`, `00001_init.sql`.

---

### A12. Deliver through notification-system-go

**Status change.** PLAN.md §8 was written while the notification system didn't exist and ships only `LogNotifier` and `RecordingNotifier`. It now exists, with a stdlib-only Go SDK (`github.com/zeayush/notification-system-go/pkg/client`) and templates already seeded for the hotel's ten kinds (its `internal/template/seed/hotel/`). The hotel builds the adapter now.

**What stays.** The `notify.Notifier` interface, the `scheduled_notifications` table, the reminder worker and the outbox handlers stay exactly as PLAN.md §8–9 describe. The hotel keeps **its own** scheduling and does not pass `send_at` to the service, because:

- The notification service can cancel a broadcast, not a single scheduled notification, and the hotel must cancel a check-in reminder when a booking is cancelled.
- The hotel must re-check the reservation's state just before sending (PLAN.md §8).
- The SDK's own guidance is that the caller keeps the send in its outbox and retries with the same key; the SDK never retries by itself.

**What changes.**

| Topic | Decision |
|---|---|
| Adapter | `internal/notify/http.go` wraps `client.Client.Send`. `NOTIFIER=http` selects it; `log` stays the default for tests and standalone runs |
| Channels | The service supports `push`, `email`, `sms`, and records `whatsapp` as `SKIPPED unsupported_channel`. The hotel's kinds table replaces WhatsApp with **SMS**. Push is dropped until the hotel has an app that registers devices (otherwise every push is `SKIPPED no_device`) |
| Data | Exactly the variables the seeded templates require (the [contract table](#internalnotifykindsgo)). A missing required variable is `422 template_data_invalid`, which is permanent |
| Times | Dates as `YYYY-MM-DD`; timestamps as RFC 3339 **in the hotel's timezone** (`+05:30`). The templates format timestamps in `.user.timezone`, which inline recipients never set, and the `date` function then keeps the value's own offset |
| User IDs | `hotel:` + `guest_id`. The service has one global user namespace (its A13 limitation); the prefix keeps hotel guests from colliding with other clients' users |
| Extras | `priority: high` for `hold_expiring` and `waitlist_offer`; `expires_at` = the hold's or offer's deadline for those two, and check-in time for `checkin_reminder`, so a late send is dropped as `EXPIRED` instead of delivered stale |
| Errors | `errors.Is(err, client.ErrPermanent)` → `notify.ErrPermanent` (row `FAILED`). `APIError.RetryAfter` sets the next attempt. Transport errors, 429 and 5xx retry with the **same** key |
| Deferred | `SendResponse.Deferred` (the service's Redis was down) is success: the service stored it and sends it later |
| Tracing | The service's notification ID is stored in `scheduled_notifications.external_id`; the debug endpoint shows it next to each row |
| Compose | Two compose projects joined by an external network, `notify-shared` (`deploy/notify.override.yml` attaches the service's load balancer to it); the hotel's host ports move off the service's (`deploy/docker-compose.yml`) |
| Contract | The hotel's real payloads are golden files that are also the notification repo's `test/e2e/testdata/hotel/*.json` |

**Lands in:** `notify/*`, `config`, `cmd/worker`, `deploy/docker-compose.yml`, `deploy/notify.override.yml`, `00001_init.sql`.

---

### A13. Outbox handlers run outside transactions, in any order

PLAN.md §9 says handlers must be idempotent but not where they run. Three rules, stated once so every handler follows them:

1. **No transaction is open while a handler runs.** The dispatcher's claim (`UPDATE … SET locked_until … RETURNING`) commits before the handlers start. The waitlist promoter calls `booking.Hold`, which takes Redis locks; taking them inside a transaction would break the lock order (Redis first, then rows).
2. **Events for the same reservation can run concurrently and out of order.** Two worker replicas claim different rows; `reservation.confirmed` and `reservation.cancelled` for one reservation can run at the same time. Handlers never assume the reservation is still in the state the event describes. The state check at send time (PLAN.md §8) is what stops a check-in reminder for a cancelled booking.
3. **A handler failure retries the whole event.** `published_at` is set only after every handler succeeded, so every handler must tolerate running again after a sibling failed. Enqueueing a notification is `ON CONFLICT DO NOTHING` (A11); promotion uses idempotency keys (A9).

**Lands in:** `outbox/dispatcher.go`, `outbox/handlers.go`.

---

### A14. Schema and migration fixes

- **Goose file format.** PLAN.md names the file `0001_init.up.sql / .down.sql`, which is golang-migrate's convention. Goose uses one file per version, `00001_init.sql`, with `-- +goose Up` / `-- +goose Down` sections.
- `reservations`: `CHECK (status <> 'CONFIRMED' OR payment_id IS NOT NULL)` and `CHECK (status <> 'PENDING_PAYMENT' OR hold_expires_at IS NOT NULL)`. Both turn a code bug into a failed write instead of a bad row.
- `reservations`: `amount_paise >= 0`, `currency = 'INR'` (only currency supported; the check documents it).
- `waitlist_entries.rooms`: `CHECK (rooms BETWEEN 1 AND 10)`, like reservations; `CHECK (check_out > check_in)`.
- `refunds`: `payment_id TEXT NOT NULL UNIQUE`, `paid_paise`, `kind`, `CHECK (amount_paise <= paid_paise)`, `locked_until`, `reservation_id` **not** unique (A5); enum gains `SUBMITTING` (A8).
- New `payment_orders` (A6). `webhook_events` gains `event_type` and `outcome` (`applied`, `duplicate`, `unmatched`) for the debug trail (A4, A6).
- `scheduled_notifications`: `payload JSONB NOT NULL` (A10), `external_id TEXT` (A12), `next_attempt_at`, `UNIQUE NULLS NOT DISTINCT (reservation_id, waitlist_entry_id, kind)` (A11), `CHECK (reservation_id IS NOT NULL OR waitlist_entry_id IS NOT NULL)`.
- `outbox` claim index: `(locked_until, id) WHERE published_at IS NULL`, so backed-off rows don't scan.

**Lands in:** `migrations/00001_init.sql`.

---

### A15. HTTP server hardening

- `http.Server{ReadHeaderTimeout: 5s, ReadTimeout: 10s, WriteTimeout: 15s, IdleTimeout: 60s, MaxHeaderBytes: 16 KB}`. Without `ReadHeaderTimeout`, a client that sends headers byte by byte holds a connection for ever (Slowloris). `gosec` G112 flags it.
- PLAN.md's 10 s per-request timeout is `context.WithTimeout` on the request context, **not** `http.TimeoutHandler`, which buffers the whole response and hides the handler's own errors.
- Graceful shutdown: on `SIGTERM`, flip `/readyz` to `503`, wait `SHUTDOWN_DRAIN` (5 s) so nginx stops routing, then `srv.Shutdown` with a 15 s deadline.
- The webhook body is read with `http.MaxBytesReader` (1 MB) **before** signature verification.

**Lands in:** `httpapi/server.go`, `httpapi/middleware.go`, `cmd/api`.

## Conventions

These rules apply to every file. The per-file entries don't repeat them, so review every PR against this page as well as against the entry. When a rule and convenience disagree, the rule wins; when a rule is wrong, change this page in its own PR.

### 1. Toolchain

- **Go 1.25** (`go 1.25` in `go.mod`, plus a `toolchain` line), the same as notification-system-go. It provides `testing/synctest`, `sync.WaitGroup.Go`, `t.Context()`, `omitzero` JSON tags, `http.Request.Pattern` and `context.WithoutCancel`.
- **golangci-lint v2** with the config in the `.golangci.yml` entry. CI fails on any finding. No `//nolint` without a reason after it.
- `gofumpt` + `goimports` formatting.
- Postgres 17 and Redis 7.4, pinned to the same image tags in compose and in testcontainers.

### 2. Package design

1. **Layering:** `cmd` → drivers (`httpapi`, `outbox`, `scheduler`, `refund/worker.go`, `cmd/racer`) → services (`booking`, `inventory`, `waitlist`, `refund` policies) → infra (`store/postgres`, `lock`, `payment`, `notify`) → `domain`. `platform/*` can be imported from anywhere above `domain`. An import that points upwards is a design bug.
2. **Interfaces are declared by the consumer**, in `ports.go`, and contain only the methods that package calls. One concrete `*postgres.Store` satisfies many small interfaces. Exceptions, because several implementations are chosen at run time: `lock.Locker`, `payment.Provider`, `notify.Notifier`, `refund.Policy`.
3. **Accept interfaces, return concrete types.** Constructors are `New(...) *T`.
4. **No package-level mutable state.** No `init()` that registers anything; no global logger, metrics, clock or random source. The refund policy registry is a value built in `main`.
5. **Only `cmd/*` knows concrete implementations.** `cmd/worker` chooses `notify.NewHTTP` or `notify.NewLog`; nothing in `internal/` imports `pkg/client` except `notify/http.go`.
6. **Domain types carry no tags.** JSON tags exist only on DTOs in `httpapi` and on `notify`'s payload types.
7. **Unexported by default.** Every exported identifier has a doc comment that says what it guarantees.

### 3. Errors

- Wrap with what you were doing, lower case, no "failed to": `fmt.Errorf("reserve %d nights of room type %d: %w", n, rt, err)`.
- Handle an error once: return it (wrapped) or log it, never both.
- Sentinel errors in `domain` for conditions callers branch on (`ErrSoldOut`, `ErrSlotBusy`); typed errors when callers need data (`*domain.ValidationError`). Check with `errors.Is` / `errors.As`.
- The store translates driver errors into domain errors in **one** function (`store/postgres/errors.go`). No `pgconn` import outside the store.
- HTTP status codes are decided in **one** place, `httpapi/errors.go` (PLAN.md §11).

### 4. Context and concurrency

- `ctx context.Context` is the first parameter of anything that does I/O or can block, and is never stored in a struct.
- **Every goroutine has an owner** that waits for it (`errgroup.Group` or `sync.WaitGroup`).
- Every blocking `select` has `case <-ctx.Done()`.
- **Never hold a lock (Redis or row) across a call to a third party.** The PSP and the notification service are called after commit (PLAN.md §5 step 11).
- Lock releases use `context.WithoutCancel(ctx)` with their own 500 ms timeout, so a cancelled request still releases (PLAN.md §4).
- Run every test with `-race`.

### 5. Logging, metrics, PII

- `log/slog`, JSON in compose, text for `make run`. The logger is injected.
- **Attribute keys are constants** in `platform/logging` (`KeyReservationID = "reservation_id"`, `KeyLockToken`, `KeyStrategy`, `KeyReplica`).
- **Guest email and phone are never logged raw.** `logging.Email(s)` and `logging.Phone(s)` mask them. Secrets (`RAZORPAY_KEY_SECRET`, `NOTIFY_API_KEY`) use `config.Secret`, whose `String()` and `LogValue()` return `[redacted]`. Lock tokens are logged as their first 8 characters.
- Metrics are defined in the package that records them (`booking/metrics.go`), constructed from a `prometheus.Registerer`, and recorded through methods. Label values are bounded sets.

### 6. SQL and Redis

- All SQL is in `internal/store/postgres`, as a `const` next to the single method that runs it, with a comment naming the index it uses.
- Hand-written SQL with pgx; no ORM, no sqlc.
- Every state change is a conditional `UPDATE` (`WHERE status = $expected`), and its `RowsAffected` is checked. PLAN.md §1 says it; this is the review hook.
- **Global lock order** (PLAN.md §5, extended by A9): Redis slot locks (sorted by date) → reservation row → inventory rows (sorted by date) → waitlist entry row → refund row. Every transaction that touches more than one of these touches them in this order.
- Timestamps compared in SQL use `now()`. Go computes only future times (`hold_expires_at`, reminder `send_at`) through the injected `clock.Clock`.
- Redis holds only lock keys, `lock:inv:{rt:<id>}:<date>`. Lua for anything that reads then writes.

### 7. Tests

| Layer | How | Speed |
|---|---|---|
| Pure logic (`domain`, refund policies, `booking/request.go`, `notify/payload.go`) | Table tests, `t.Parallel()`, no I/O | ms |
| Store, lock | **Real Postgres and Redis** via testcontainers, one container per package (`TestMain`), one fresh database per test cloned from a migrated template | ~50 ms per test |
| Concurrency | Real Postgres and Redis; goroutines released by one barrier (`close(start)`); the invariant query after every test | seconds |
| Time-dependent loops (breaker, reaper, reminder cadence) | `testing/synctest`, or the injected `clock.Manual` | ms |
| PSP and notification service | `httptest.Server` scripted with recorded responses | ms |
| Notification contract | Build tag `notify`, against a running notification-system-go | seconds |

- Test names describe behaviour: `TestHold_DuplicateKeyWaitsForOriginal`.
- Assert on **observable state**: rows, the invariant query, `RecordingNotifier`'s list. Not on which method was called.
- CI runs `go test -race -shuffle=on -count=1 ./...`.

### 8. HTTP

- Go 1.22+ `ServeMux` patterns; no router library.
- Decode with `DisallowUnknownFields` and a size limit.
- One error envelope: `{"error": {"code": "...", "message": "...", ...}}` (PLAN.md §11), produced only by `writeError`.
- A handler is under 30 lines; if it's longer, logic is leaking into the driver.

### 9. Configuration

- Read once in `main` into a typed `config.Config`, validated with every error reported at once (`errors.Join`), then split into sub-configs. No package reads `os.Getenv`.
- Every knob has a default that works with `docker compose up`, except secrets.

### 10. Review checklist (paste into every PR description)

```
- [ ] Imports point down the layer diagram (Conventions §2.1)
- [ ] Locks taken in the global order; no lock held across a PSP or notification call
- [ ] Every state change is a conditional UPDATE with RowsAffected checked
- [ ] Every goroutine has an owner; every buffer is bounded
- [ ] Errors wrapped once; no log-and-return
- [ ] No guest email, phone or secret in logs
- [ ] The invariant query runs after every concurrency test
- [ ] Amendment tags (A1…A15) honoured where the entry lists them
```

### 11. Definition of done for an entry

1. It compiles, and `golangci-lint run` is clean.
2. The tests listed in the entry exist and pass with `-race -shuffle=on`.
3. Exported identifiers have doc comments.
4. The entry's **Gotchas** are either handled in code or covered by a test.

---

# Files

## Repository root

### `go.mod`

**Built:** Day 1

```
module github.com/zeayush/hotel-reservation-go

go 1.25
toolchain go1.25.x   // pin whatever is current when you start

require (
    github.com/jackc/pgx/v5
    github.com/redis/go-redis/v9
    github.com/pressly/goose/v3
    github.com/google/uuid
    github.com/prometheus/client_golang
    golang.org/x/sync                                       // errgroup
    github.com/testcontainers/testcontainers-go             // + modules/postgres, modules/redis
)
```

Added on the day that first needs them: `github.com/razorpay/razorpay-go` (Day 4, if Razorpay is built), `github.com/zeayush/notification-system-go/pkg/client v0.1.0` (Day 6).

**Gotchas:**
- No `replace` for `pkg/client` in the committed file ([Before Day 1](#before-day-1)).
- Run `go mod tidy` in CI and fail if it changes anything.
- `pkg/client` is its own, stdlib-only module, so requiring it adds **one** line to `go.sum`'s direct graph and no pgx or testcontainers from the notification service. That's why it was split out (its A15).

### `Makefile`

**Built:** Day 1, extended every day

| Target | Does |
|---|---|
| `up` / `down` / `logs` | `docker compose -f deploy/docker-compose.yml …` |
| `migrate` | `go run ./cmd/api migrate up` |
| `run-api` / `run-worker` | `go run ./cmd/<x>` with `.env` loaded |
| `test` | `go test -race -shuffle=on -count=1 ./...` |
| `test-unit` | Same with `-short` |
| `lint` | `golangci-lint run` |
| `notify-up` / `notify-down` | Start or stop notification-system-go with `deploy/notify.override.yml` (A12); `NOTIFY_REPO ?= ../notification-system-go` |
| `up-notify` | `notify-up`, then `up` with `NOTIFIER=http` |
| `test-notify` | `go test -tags notify ./internal/notify/...` against the running service |
| `demo`, `demo-storm`, `demo-naive`, `demo-redis-down`, `demo-gc-pause`, `demo-waitlist` | `scripts/demo-*.sh` (PLAN.md §14) |
| `bench` | `go run ./cmd/racer --bench` |

**Gotchas:** declare every target `.PHONY`; the default target is `help`.

### `.golangci.yml`

**Built:** Day 1

golangci-lint v2. Enable on top of the defaults: `errorlint`, `contextcheck`, `noctx`, `bodyclose`, `sqlclosecheck`, `rowserrcheck`, `gosec`, `revive`, `nilerr`, `exhaustive` (switches over reservation, waitlist and refund statuses, and `notify.Kind`), `gocritic`, `depguard`.

`depguard` encodes the layering:
- `internal/domain` imports only the standard library and `github.com/google/uuid`.
- Only `internal/store/postgres` imports `github.com/jackc/pgx/v5/pgconn`.
- Only `internal/notify` and `cmd/worker` (which builds the client) import `github.com/zeayush/notification-system-go/pkg/client`.
- Only `internal/payment` imports `github.com/razorpay/razorpay-go`.

### `.env.example`

**Built:** Day 1, extended Days 4 and 6

Every variable from PLAN.md §12 plus the ones the amendments add, grouped by component:

```
# booking
LOCK_TX_GUARD=true                 # A2
# notifications (A12)
NOTIFIER=log                       # log | http
NOTIFY_BASE_URL=http://notify:8080 # the service's lb, through notify-shared
NOTIFY_API_KEY=                    # required when NOTIFIER=http; = notification-system-go ADMIN_BOOTSTRAP_KEY in dev
NOTIFY_TIMEOUT=5s
PUBLIC_URL=http://localhost:8081   # base for pay and offer links in notifications
```

### `Dockerfile` + `.dockerignore`

**Built:** Day 1

```dockerfile
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=secret,id=gh_token,required=false \
    if [ -f /run/secrets/gh_token ]; then \
      git config --global url."https://$(cat /run/secrets/gh_token)@github.com/".insteadOf "https://github.com/"; \
    fi && GOPRIVATE=github.com/zeayush/* go mod download
COPY . .
ARG CMD
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app ./cmd/${CMD}

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
USER nonroot:nonroot
ENTRYPOINT ["/app"]
```

The `gh_token` secret is needed only if notification-system-go is private.

`.dockerignore`: `.git`, `docs`, `**/*_test.go`, `**/testdata`, `.env`, `go.work*`.

**Gotchas:** distroless has no shell or `curl`; compose healthchecks call `/app healthcheck` (a subcommand of `cmd/api`). `go.work` must not reach the build context, or the build tries to read `../notification-system-go`.

### `.github/workflows/ci.yml`

**Built:** Day 7

| Job | Steps |
|---|---|
| `lint` | `setup-go` from `go.mod`; `golangci-lint-action`; `go mod tidy && git diff --exit-code` |
| `test` | `go test -race -shuffle=on -count=1 ./...` (testcontainers works on GitHub's Ubuntu runners) |
| `demo` | `make up && make demo && make demo-naive-expect-fail`; upload compose logs on failure |
| `vuln` | `govulncheck ./...` |

The notification contract test (`-tags notify`) isn't in CI: it needs the other repo's stack. The golden payloads it uses are checked by the `test` job (see `notify/payload.go`).

### `README.md`

**Built:** Day 7

1. **One paragraph and the demo GIF** (`demo-naive` next to `demo`).
2. **Architecture:** the three layers (PLAN.md §0) and one sentence: "Redis makes it fast; Postgres makes it correct."
3. **Guarantees, with evidence:**

| Guarantee | Evidence |
|---|---|
| Never double-books | Concurrency tests × 3 strategies; `invariant_check.sql` after each; `demo-storm` |
| The lock is not trusted for correctness | `demo-gc-pause`, both runs (A2); `TestStaleHolder_VersionCheckRejects` |
| Redis outage doesn't stop bookings | `demo-redis-down`; `booking_fallback_total` |
| A retried request never books twice, and never loses its own room | `TestHold_DuplicateKeyWaitsForOriginal` (A1) |
| Every captured payment confirms a stay or is refunded | `confirm_test.go` decision table (A5, A6, A7) |
| A refund is paid at most once | `refund/worker_test.go` ambiguous-timeout case (A8); `CHECK (amount_paise <= paid_paise)` |
| Waitlist offers are fair and never dead | FIFO first-fit test; `TestPromote_CrashAfterHold` (A9) |
| Guests are notified, once | `RecordingNotifier` flow tests; notification-system-go idempotency key = `scheduled_notifications.id` |

4. **Numbers:** the benchmark matrix (PLAN.md §13), with the hardware it ran on.
5. **Run it:** `make up && make demo`; with real notifications, `make up-notify`.
6. **Design notes:** links to PLAN.md and this document's [Design changes](#design-changes-to-planmd).
7. **Limitations:** single currency; guest auth is a header stub; push not used until a guest app exists; one global user namespace in the notification service (mitigated by the `hotel:` prefix).

## `cmd/`: binaries

### `cmd/api/main.go`

**Built:** Day 1, extended Days 4 and 6

**Purpose:** wire config, Postgres, Redis, the locker, the stores and services, and serve HTTP. Subcommands: `migrate up|down|status` (goose, embedded migrations) and `healthcheck` (GETs `/healthz` on localhost, exits 0/1).

**Implementation:**
1. `config.Load()`; on error print every problem and exit 2.
2. `pgxpool` (`DB_MAX_CONNS`), go-redis with the short timeouts from PLAN.md §4.
3. Build `lock.NewRedis` wrapped by the breaker; `payment` provider by `PAYMENT_PROVIDER`; `booking.New(...)`.
4. `httpapi.New(...)`, `srv.ListenAndServe`, shutdown per A15.
5. `X-Served-By` response header = `REPLICA` env (compose sets it per replica) for the racer's table.

The API doesn't send notifications; it only writes outbox events and `scheduled_notifications` rows. Only `cmd/worker` builds a `Notifier`.

### `cmd/worker/main.go`

**Built:** Day 4, extended Days 5 and 6

**Purpose:** run the background loops selected by `WORKER_ROLES` (default `all`): `outbox`, `reaper`, `reminders`, `refunds`, `waitlist-sweep`.

```go
g, ctx := errgroup.WithContext(ctx)
if roles.Has("reaper")    { g.Go(func() error { return run.Every(ctx, 15*time.Second, "reaper", booking.ExpireDue) }) }
if roles.Has("outbox")    { g.Go(func() error { return dispatcher.Run(ctx) }) }
if roles.Has("reminders") { g.Go(func() error { return reminders.Run(ctx) }) }
if roles.Has("refunds")   { g.Go(func() error { return refundWorker.Run(ctx) }) }
if roles.Has("waitlist-sweep") { g.Go(func() error { return run.Every(ctx, 5*time.Minute, "waitlist-sweep", waitlist.Sweep) }) }
```

**Notifier selection (A12):**

```go
var n notify.Notifier
switch cfg.Notifier {
case "log":
    n = notify.NewLog(logger)
case "http":
    c, err := client.New(cfg.Notify.BaseURL, cfg.Notify.APIKey.Reveal(),
        client.WithTimeout(cfg.Notify.Timeout), client.WithUserAgent("hotel-reservation-go/"+version))
    if err != nil { return err }
    n = notify.NewHTTP(c)
}
```

**Gotchas:** `NOTIFY_TIMEOUT` (5 s) must be well under the reminder worker's lease (30 s), or a slow call outlives its lease and a second worker sends the same row (harmless thanks to the idempotency key, but it shows up as a replay).

### `cmd/racer/main.go`

**Built:** Day 3, extended Day 7 (`--bench`)

**Purpose:** THE DEMO (PLAN.md §14): seed one room, fire N requests through nginx at the same instant, print the table, run the invariant check.

**Implementation:**
1. Seed through the admin API (hotel "Demo Inn", room type "Deluxe", slots), not through SQL, so the demo exercises the API.
2. Start N goroutines that each build their request and then block on `<-start`; `close(start)`; collect results with their `X-Served-By`.
3. Each request uses a **distinct** `Idempotency-Key` and `X-User-ID` (otherwise A1 makes them one reservation, which is correct but not the demo).
4. Run `scripts/invariant_check.sql` through `pgx`; print `✅ 0 violations` or a red table, and exit non-zero on violations, so `demo-naive` can assert failure.
5. `--bench`: the matrix from PLAN.md §13, CSV out.

**Gotchas:** an HTTP client with `MaxConnsPerHost` ≥ N and keep-alives on, or connection setup spreads the requests out and there's no race to demo.

## `internal/domain/`: pure types

### `internal/domain/reservation.go`

**Built:** Day 1

**Purpose:** reservation state, transitions and the stay's nights.

```go
type ReservationStatus string
const (
    StatusPendingPayment ReservationStatus = "PENDING_PAYMENT"
    StatusConfirmed      ReservationStatus = "CONFIRMED"
    StatusCancelled      ReservationStatus = "CANCELLED"
    StatusExpired        ReservationStatus = "EXPIRED"
)

// HoldsInventory reports whether a reservation in s counts against inventory.
func (s ReservationStatus) HoldsInventory() bool

type Reservation struct {
    ID                 uuid.UUID
    RoomTypeID         int64
    CheckIn, CheckOut  Date
    Rooms              int
    GuestID            string
    Guest              Guest
    Status             ReservationStatus
    AmountPaise        int64
    HoldExpiresAt      time.Time
    PaymentOrderID     string
    PaymentID          string
    Source             string // "direct" | "waitlist"
    WaitlistEntryID    uuid.UUID
    Version            int64
}

// Nights returns the stay's nights: [CheckIn, CheckOut).
func (r Reservation) Nights() []Date
```

**Tests:** `HoldsInventory` for every status (with `exhaustive` on); `Nights` for 1 night, 30 nights, month and year boundaries.

### `internal/domain/date.go` + `internal/domain/money.go`

**Built:** Day 1

`Date` is a calendar date with no time zone (`struct{ y int; m time.Month; d int }`), with `ParseDate`, `String() // YYYY-MM-DD`, `AddDays`, `Before`, and `Today(loc *time.Location) Date`. Using `time.Time` for a stay date is how "today in IST is tomorrow in UTC" bugs happen (PLAN.md §17).

`CheckInAt(d Date, checkin time.Duration, loc *time.Location) time.Time`: the instant check-in opens, used by refund policies and the check-in reminder.

Money is `int64` paise. `Percent(amount int64, pct int) int64` floors. No `float64` anywhere near money; `forbidigo` can ban `float64` in `domain` and `refund`.

**Tests:** `Today` around midnight IST vs UTC; `CheckInAt` across the DST-free IST and a DST zone (Europe/London) to prove it's zone-correct; `Percent` floors (`Percent(999, 50) == 499`).

### `internal/domain/waitlist.go` + `internal/domain/refund.go`

**Built:** Day 1

Status types for waitlist entries (`WAITING, OFFERED, FULFILLED, EXPIRED, CANCELLED`) and refunds (`PENDING, SUBMITTING, PROCESSING, SUCCEEDED, FAILED`, A8), each with `Active()`. `RefundKind`: `policy | system` (A5).

### `internal/domain/errors.go`

**Built:** Day 1, extended as services arrive

```go
var (
    ErrNotFound                = errors.New("not found")
    ErrForbidden               = errors.New("forbidden")
    ErrNotBookable             = errors.New("slot not created")
    ErrSoldOut                 = errors.New("sold out")
    ErrSlotBusy                = errors.New("slot busy")
    ErrInvalidState            = errors.New("invalid state")
    ErrIdempotencyMismatch     = errors.New("idempotency key reused with a different request")
    ErrAvailableBookDirectly   = errors.New("available: book directly")
    ErrCancellationNotAllowed  = errors.New("cancellation not allowed by policy")
    ErrWaitlistEntryNotWaiting = errors.New("waitlist entry not waiting") // A9
)

type ValidationError struct{ Field, Msg string }
```

`ErrVersionConflict` is **not** here: it never leaves `booking`.

## `internal/config/`

### `internal/config/config.go`

**Built:** Day 1, extended Days 4 and 6

**Purpose:** every variable from PLAN.md §12 and `.env.example`, parsed and validated once.

Validation rules worth writing down:
- `LOCK_TX_GUARD` true requires `LOCK_TTL > 1s`.
- `BOOKING_STRATEGY=naive` is refused unless `ENABLE_DEV_ENDPOINTS=true`. Naive must never be one typo away in production.
- `NOTIFIER=http` requires `NOTIFY_BASE_URL` (http or https) and `NOTIFY_API_KEY`.
- `PAYMENT_PROVIDER=razorpay` requires the three Razorpay secrets; `fake` requires `ENABLE_DEV_ENDPOINTS=true`.

**Tests:** table test: each invalid combination yields its own error, and two invalid settings yield two errors (`errors.Join`).

## `internal/platform/`

### `internal/platform/clock/`

**Built:** Day 1

`Clock` interface (`Now()`), `System`, and `Manual` (`Advance(d)`) for tests of the reaper, reminders and refund backoff.

### `internal/platform/ids/ids.go`

**Built:** Day 1

`NewV7() uuid.UUID`. Reservation, refund and notification IDs are UUIDv7: time-ordered, so `ORDER BY id` is roughly creation order, and inserts append to the B-tree.

### `internal/platform/logging/`

**Built:** Day 1

`New(format, level) *slog.Logger`; key constants; `Email(s)`, `Phone(s)` masked attrs; `Token(s)` first 8 characters.

### `internal/platform/run/every.go`

**Built:** Day 1

```go
// Every runs fn every interval until ctx ends. A panic or error is logged and
// counted (loop_errors_total{loop}), never fatal.
func Every(ctx context.Context, interval time.Duration, name string, fn func(context.Context) error) error
```

**Gotchas:** use a `time.Ticker` and skip a tick if the previous run is still going; never start overlapping runs.

## `internal/store/postgres/`: every SQL statement

### `internal/store/postgres/store.go`

**Built:** Day 1

```go
type Store struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Store

// WithTx runs fn in a READ COMMITTED transaction. fn's error rolls back.
func (s *Store) WithTx(ctx context.Context, fn func(tx *Tx) error) error

type Tx struct{ tx pgx.Tx }
```

`Tx` carries the in-transaction methods (`InsertReservation`, `ReadSlots`, `ReserveSlots`, …); `Store` carries the ones that run alone. Both satisfy the consumers' `ports.go` interfaces.

### `internal/store/postgres/errors.go`

**Built:** Day 1

`translate(err error) error`: `pgx.ErrNoRows` → `domain.ErrNotFound`; `23505` unique violation → a store-private `errDuplicate` with the constraint name; `23514` check violation → wrapped with the constraint name (a check violation is always a bug: the invariant layer caught something); context errors pass through.

### `internal/store/postgres/hotels.go`

**Built:** Day 1

`CreateHotel`, `CreateRoomType` (validates `refund_policy` JSON by asking the registry to build it, so a bad policy is a `400` at creation, not a `500` at cancel time), `RoomType(ctx, id) (RoomType, Hotel, error)` (one join: price, policy, hotel timezone and check-in time, everything the hold and cancel paths need).

### `internal/store/postgres/inventory.go`

**Built:** Day 1, extended Days 2–3

**Purpose:** create slots, availability, and the hold path's read and conditional update.

```sql
-- UpsertSlots: one statement for a date range. Skips dates where reserved > new total.
INSERT INTO room_inventory (room_type_id, stay_date, total_inventory)
SELECT $1, d::date, $4 FROM generate_series($2::date, $3::date, '1 day') AS d
ON CONFLICT (room_type_id, stay_date) DO UPDATE
   SET total_inventory = EXCLUDED.total_inventory, version = room_inventory.version + 1, updated_at = now()
 WHERE room_inventory.total_reserved <= EXCLUDED.total_inventory
RETURNING stay_date;   -- dates not returned were skipped; report them
```

```sql
-- ReadSlots (PK range scan)
SELECT stay_date, total_inventory, total_reserved, version
  FROM room_inventory
 WHERE room_type_id = $1 AND stay_date >= $2 AND stay_date < $3
 ORDER BY stay_date;
```

```sql
-- ReserveSlots: layer 2 (PLAN.md §5 step 7). RowsAffected must equal nights.
UPDATE room_inventory ri
   SET total_reserved = ri.total_reserved + $3, version = ri.version + 1, updated_at = now()
  FROM unnest($2::date[], $4::bigint[]) AS u(stay_date, expected_version)
 WHERE ri.room_type_id = $1 AND ri.stay_date = u.stay_date
   AND ri.version = u.expected_version
   AND ri.total_reserved + $3 <= ri.total_inventory;
```

```sql
-- ReleaseSlots: used by cancel, reaper. Relative, so no version check; RowsAffected must equal nights.
UPDATE room_inventory SET total_reserved = total_reserved - $4, version = version + 1, updated_at = now()
 WHERE room_type_id = $1 AND stay_date >= $2 AND stay_date < $3;
```

`NaiveReserve` (demo only): `UPDATE room_inventory SET total_reserved = $3 WHERE room_type_id = $1 AND stay_date = ANY($2)`, with the value read earlier. No version, no bound.

Availability for a hotel and a range:

```sql
SELECT rt.id, rt.name, rt.price_paise,
       count(ri.stay_date)                                    AS nights_present,
       coalesce(min(ri.total_inventory - ri.total_reserved), 0) AS available,
       json_agg(json_build_object('date', ri.stay_date, 'available', ri.total_inventory - ri.total_reserved)
                ORDER BY ri.stay_date)                         AS nights
  FROM room_types rt
  LEFT JOIN room_inventory ri
         ON ri.room_type_id = rt.id AND ri.stay_date >= $2 AND ri.stay_date < $3
 WHERE rt.hotel_id = $1
 GROUP BY rt.id;
```

**Gotchas:**
- A missing night makes the room type unavailable: `available = 0` unless `nights_present == nights`. Otherwise availability says "2 left" for a stay that `Hold` rejects as `NOT_BOOKABLE`.
- The conditional update's `READ COMMITTED` re-check is the whole of layer 2: two transactions that read `version = 7` both reach the `UPDATE`; the second blocks on the first's row lock, then re-evaluates its `WHERE` against the committed row (`version = 8`) and matches nothing.
- `unnest` with two arrays pairs them element by element. Build both from the same sorted slice.

**Tests:** `inventory_test.go`: upsert skips a date with reserved > new total and reports it; `ReserveSlots` with a stale version for one of three nights updates **none** (check it in a transaction that then rolls back, and also that the caller sees `RowsAffected = 2` and rolls back); the `CHECK` rejects `reserved > inventory` from a raw update; availability with a missing night is 0.

**Learn:** PostgreSQL docs, *Transaction Isolation*, the `READ COMMITTED` section on how `UPDATE` re-evaluates its `WHERE` against the newest row version.

### `internal/store/postgres/reservations.go`

**Built:** Day 2, extended Days 4–5

**Purpose:** the reservation rows and every conditional transition.

```sql
-- InsertReservation (A1): the first write of the hold transaction.
INSERT INTO reservations (id, room_type_id, check_in, check_out, rooms, guest_id, guest_name, guest_email,
                          guest_phone, status, amount_paise, hold_expires_at, idempotency_key,
                          request_hash, source, waitlist_entry_id)
VALUES ($1, …, 'PENDING_PAYMENT', $11, now() + $12::interval, $13, $14, $15, $16)
ON CONFLICT (guest_id, idempotency_key) DO NOTHING
RETURNING hold_expires_at;
```

`ReservationByKey(guestID, key)`, `Reservation(id)`, `ReservationsForGuest(guestID)`, and the transitions:

| Method | `WHERE` | Used by |
|---|---|---|
| `Confirm(id, paymentID)` | `status = 'PENDING_PAYMENT'` | confirm |
| `ConfirmLate(id, paymentID)` | `status = 'EXPIRED'` (A7) | confirm |
| `Cancel(id, prevStatus, prevVersion)` | `status = $2 AND version = $3` | cancel |
| `Expire(id, grace)` | `status = 'PENDING_PAYMENT' AND hold_expires_at < now() - $2` | reaper |
| `ExpiringIDs(grace, limit)` | none (plain `SELECT`, no row lock: lock order) | reaper |
| `SetOrder(id, orderID, provider)` | `status = 'PENDING_PAYMENT'`; the order to show the client, not the lookup (A6) | hold step 9, `/payment` |

Each returns `(Reservation, bool, error)`: `false` means 0 rows, which is a normal outcome the caller branches on, not an error.

**Gotchas:** `hold_expires_at` is computed with SQL `now()`, so the reaper's `now()` comparison uses the same clock (Conventions §6).

**Tests:** each transition's 0-row case; `InsertReservation` concurrent with the same key from two transactions: the second blocks until the first commits and then returns no row (use two connections and a channel to order them).

### `internal/store/postgres/payments.go`

**Built:** Day 4

**Purpose:** the PSP order map and webhook dedupe. **(A4, A6)**

```sql
-- RecordOrder
INSERT INTO payment_orders (order_id, reservation_id, amount_paise) VALUES ($1, $2, $3)
ON CONFLICT (order_id) DO NOTHING;

-- ReservationForOrder
SELECT reservation_id FROM payment_orders WHERE order_id = $1;

-- ClaimWebhookEvent (first statement of the processing transaction)
INSERT INTO webhook_events (provider, event_id, event_type, outcome) VALUES ($1, $2, $3, $4)
ON CONFLICT (provider, event_id) DO NOTHING
RETURNING event_id;
```

**Tests:** `ClaimWebhookEvent` inside a transaction that rolls back leaves no row, so the redelivery is processed (the A4 regression test, at the store level).

### `internal/store/postgres/outbox.go`

**Built:** Day 5

```sql
-- Claim (any number of dispatcher replicas)
UPDATE outbox SET locked_until = now() + interval '30 seconds', attempts = attempts + 1
 WHERE id IN (SELECT id FROM outbox
               WHERE published_at IS NULL AND (locked_until IS NULL OR locked_until < now())
               ORDER BY id LIMIT 100
               FOR UPDATE SKIP LOCKED)
RETURNING id, event_type, aggregate_id, payload, attempts;

-- Done
UPDATE outbox SET published_at = now(), locked_until = NULL WHERE id = $1;
-- Failed: back off
UPDATE outbox SET locked_until = now() + make_interval(secs => least(power(2, attempts), 300)),
                  last_error = $2 WHERE id = $1;
```

`Tx.InsertOutbox(eventType, aggregateID, payload)`: used inside every state-change transaction.

**Gotchas:** the claim commits immediately; handlers run after it (A13). Uses the index from A14.

### `internal/store/postgres/refunds.go`

**Built:** Day 5 · **Amendments:** A5, A8

```sql
-- Tx.InsertRefund (cancel, confirm)
INSERT INTO refunds (id, reservation_id, payment_id, paid_paise, amount_paise, kind, policy_name, reason)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (payment_id) DO NOTHING
RETURNING id;

-- ClaimRefunds
UPDATE refunds SET status = 'SUBMITTING', locked_until = now() + interval '60 seconds',
                   attempts = attempts + 1, updated_at = now()
 WHERE id IN (SELECT id FROM refunds
               WHERE (status = 'PENDING' AND next_attempt_at <= now())
                  OR (status = 'SUBMITTING' AND locked_until < now())
               ORDER BY next_attempt_at LIMIT 20
               FOR UPDATE SKIP LOCKED)
RETURNING id, payment_id, amount_paise, attempts;

-- RefundOutcome (fenced)
UPDATE refunds SET status = $3, psp_refund_id = coalesce($4, psp_refund_id), last_error = $5,
                   next_attempt_at = coalesce($6, next_attempt_at), locked_until = NULL, updated_at = now()
 WHERE id = $1 AND status = 'SUBMITTING' AND attempts = $2;

-- RefundWebhook: may advance from any non-final state
UPDATE refunds SET status = $2, psp_refund_id = coalesce(psp_refund_id, $3), updated_at = now()
 WHERE id = $1 AND status IN ('PENDING', 'SUBMITTING', 'PROCESSING')
RETURNING reservation_id, amount_paise;
```

**Tests:** the A8 regression tests: webhook `SUCCEEDED` while `SUBMITTING`, then the worker's outcome → not applied; `amount_paise > paid_paise` → check violation; a second system refund for the same payment → no row.

### `internal/store/postgres/notifications.go`

**Built:** Day 6 · **Amendments:** A10, A11, A12

```sql
-- Tx.EnqueueNotification
INSERT INTO scheduled_notifications (id, reservation_id, waitlist_entry_id, kind, send_at, payload)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (reservation_id, waitlist_entry_id, kind) DO NOTHING;

-- CancelPending (cancel, confirm for hold_expiring)
UPDATE scheduled_notifications SET status = 'CANCELLED'
 WHERE reservation_id = $1 AND status = 'PENDING' AND ($2::text IS NULL OR kind = $2);

-- ClaimDue (PLAN.md §8, plus next_attempt_at for backoff)
UPDATE scheduled_notifications
   SET status = 'SENDING', locked_until = now() + interval '30 seconds', attempts = attempts + 1
 WHERE id IN (SELECT id FROM scheduled_notifications
               WHERE (status = 'PENDING' AND send_at <= now() AND next_attempt_at <= now())
                  OR (status = 'SENDING' AND locked_until < now())
               ORDER BY send_at LIMIT 50
               FOR UPDATE SKIP LOCKED)
RETURNING id, reservation_id, waitlist_entry_id, kind, payload, attempts;

-- Outcome (fenced by attempts, like refunds)
UPDATE scheduled_notifications
   SET status = $3, external_id = coalesce($4, external_id), last_error = $5,
       next_attempt_at = coalesce($6, next_attempt_at), locked_until = NULL
 WHERE id = $1 AND status = 'SENDING' AND attempts = $2;
```

`ForReservation(id)`: the debug endpoint's rows, including `external_id`.

### `internal/store/postgres/waitlist.go`

**Built:** Day 6

`Join` (insert, unique violation → `ErrConflict` → `409`), `Leave` (`WHERE status IN ('WAITING','OFFERED')`; leaving while `OFFERED` doesn't cancel the hold, which expires normally), `Tx.MarkOffered(entryID, resID)` (A9), `Tx.MarkFulfilled`, `Tx.ExpireOffer`, and the promotion query from PLAN.md §10 (index `waitlist_fifo`).

## `internal/lock/`

### `internal/lock/lock.go`

**Built:** Day 2 · **Amendments:** A3

PLAN.md §4's interface, plus:

```go
type Lease interface {
    Keys() []string
    Token() string
    Extend(ctx context.Context, ttl time.Duration) error
    Release(ctx context.Context) error
    // Held reports whether every key still holds this lease's token. (A3)
    Held(ctx context.Context) (bool, error)
    // Deadline is acquiredAt + TTL, measured on the local clock after the
    // acquire script returned: a slight over-estimate of Redis's own expiry.
    Deadline() time.Time
}

// Keys returns the sorted slot keys for a stay: lock:inv:{rt:<id>}:<date>.
func Keys(roomTypeID int64, nights []domain.Date) []string
```

**Gotchas:** `Deadline()` is an over-estimate because Redis started the TTL before the reply crossed the network. That's why the transaction guard subtracts a full second, not a few milliseconds.

### `internal/lock/scripts/*.lua`

**Built:** Day 2

`acquire_all.lua`, `release_all.lua`, `extend_all.lua` from PLAN.md §4, and `owned_all.lua` (A3):

```lua
for i = 1, #KEYS do
  if redis.call("GET", KEYS[i]) ~= ARGV[1] then return 0 end
end
return 1
```

Embedded with `//go:embed scripts/*.lua` and loaded as `redis.NewScript`, which uses `EVALSHA` and falls back to `EVAL` on `NOSCRIPT` (after a Redis restart).

### `internal/lock/redis.go`

**Built:** Day 2

**Purpose:** the Redis locker (PLAN.md §4, acquire loop as written there).

**Implementation:**
1. `AcquireAll`: breaker check → sort keys → 128-bit token from `crypto/rand` → loop with full-jitter backoff (5 ms doubling to 100 ms) until `Wait`.
2. `Release`: run `release_all.lua` with `context.WithoutCancel` + 500 ms. Fewer keys released than held → `ErrLockLost`, and `lock_lost_total++` **once per lease** (A3).
3. Every Redis error goes through the breaker; `redis.Nil` is not an error.

**Gotchas:**
- Distinguish "not acquired" (script returned 0) from "Redis error". Only the second feeds the breaker; feeding contention into the breaker would open it under a flash sale and switch everyone to the optimistic path exactly when the lock is most useful.
- The keys of one call must share a hash tag (`{rt:42}`), or the script fails in cluster mode with `CROSSSLOT`. Assert it in `Keys`.

**Tests:** `redis_test.go`: PLAN.md §13's six lock tests, plus `Held` true while held, false after expiry, false after another owner took the key.

**Learn:** Martin Kleppmann, *How to do distributed locking* (2016), and Salvatore Sanfilippo's reply, *Is Redlock safe?* (2016). Read both before writing the blog's section 5.

### `internal/lock/breaker.go`

**Built:** Day 2

About 40 lines (PLAN.md §4): `closed` → 3 consecutive failures → `open` for 10 s → `half-open` admits one probe → success closes, failure re-opens. Mutex-guarded; time from `clock.Clock`. Exposes `State()` for `lock_breaker_state` and `/readyz`'s degraded flag.

**Tests:** `synctest` or `clock.Manual`: each transition; concurrent callers in half-open let exactly one probe through.

### `internal/lock/memory.go`

**Built:** Day 2

An in-process `Locker` (map + mutex + expiry from the clock) for `booking` unit tests that don't need Redis. Same semantics, including TTL expiry and `Held`. The concurrency tests use real Redis.

## `internal/inventory/`

### `internal/inventory/service.go`

**Built:** Day 1, extended Day 6

`CreateSlots(roomTypeID, from, to, total)`: takes the slot locks for the range (in chunks of 31 days, so one call doesn't lock a year), then `UpsertSlots`. `PatchSlot(roomTypeID, date, total)`: conditional update; `409` if below reserved; emits `inventory.released` if it increased (PLAN.md §10). `Availability(hotelID, checkIn, checkOut, rooms)`.

## `internal/booking/`: the critical section

### `internal/booking/ports.go`

**Built:** Day 2

```go
type Store interface {
    WithTx(ctx context.Context, fn func(Tx) error) error
    RoomType(ctx context.Context, id int64) (domain.RoomType, domain.Hotel, error)
    ReservationByKey(ctx context.Context, guestID, key string) (domain.Reservation, error)
    Reservation(ctx context.Context, id uuid.UUID) (domain.Reservation, error)
    ExpiringIDs(ctx context.Context, grace time.Duration, limit int) ([]uuid.UUID, error)
    // …
}

type Tx interface {
    InsertReservation(ctx context.Context, r domain.Reservation, holdTTL time.Duration) (inserted bool, err error)
    ReadSlots(ctx context.Context, rt int64, from, to domain.Date) ([]Slot, error)
    ReserveSlots(ctx context.Context, rt int64, nights []domain.Date, versions []int64, rooms int) (int64, error)
    ReleaseSlots(ctx context.Context, rt int64, from, to domain.Date, rooms int) (int64, error)
    MarkOffered(ctx context.Context, entryID, resID uuid.UUID) (bool, error)
    InsertOutbox(ctx context.Context, eventType, aggregateID string, payload any) error
    // n is notify.Build's output: the frozen payload (A10).
    EnqueueNotification(ctx context.Context, resID, entryID uuid.UUID, sendAt time.Time, n notify.Notification) error
    // …
}

type Payments interface { // subset of payment.Provider
    CreateOrder(ctx context.Context, in payment.CreateOrderInput) (payment.Order, error)
    FetchOrder(ctx context.Context, orderID string) (payment.Order, error)
}
```

### `internal/booking/request.go`

**Built:** Day 2

**Purpose:** validation and the canonical request hash, pure.

```go
type HoldRequest struct {
    RoomTypeID      int64
    CheckIn         domain.Date
    CheckOut        domain.Date
    Rooms           int
    GuestID         string
    Guest           domain.Guest
    IdempotencyKey  string
    HoldTTL         time.Duration // 0 = config default
    Source          string        // "direct" | "waitlist"
    WaitlistEntryID uuid.UUID     // A9
}

func (r HoldRequest) Validate(today domain.Date) error
// Hash is sha256 over the canonical JSON of the guest-supplied fields.
func (r HoldRequest) Hash() []byte
```

**Gotchas:**
- The hash covers only fields the client sent, in a fixed order (marshal a struct, not a map). Including server-side defaults would make a replay mismatch after a config change.
- Reject keys longer than 128 bytes and keys starting with `waitlist:` (A9).

**Tests:** `today` in hotel timezone; 0 and 31 nights; same body with reordered JSON fields hashes equal.

### `internal/booking/service.go`

**Built:** Day 2

`Service` holds the store, locker, payments, clock, config and metrics. `New(...)`. Shared helpers: `withSlotLease(ctx, keys, fn)` (acquire, run, release with the A3 accounting) and `txDeadline(lease) context.Context` (the A2 guard).

### `internal/booking/hold.go`

**Built:** Day 2, extended Days 3 and 6 · **Amendments:** A1, A2, A3, A9

**Purpose:** `Hold`, PLAN.md §5 with the corrected order.

```
Hold(ctx, req):
 1. req.Validate(today in hotel tz); load room type (price, tz)
 2. fast path: ReservationByKey → found: same hash → replay; different → ErrIdempotencyMismatch
 3. keys := lock.Keys(rt, nights)
 4. lease, err := locker.AcquireAll(ctx, keys, {TTL, Wait})
      ErrUnavailable → return s.optimisticHold(ctx, req)       booking_fallback_total++
      ErrNotAcquired → before returning ErrSlotBusy, re-check the key (step 2): a duplicate
                       of a slow original should replay, not 409
    defer release (A3 accounting)
 5. txCtx := ctx; if cfg.LockTxGuard { txCtx = context.WithDeadline(ctx, lease.Deadline() - 1s) }
 6. err = store.WithTx(txCtx, func(tx) error {
      inserted := tx.InsertReservation(...)            ← A1: FIRST write
      if !inserted { return errReplay }                 → after rollback: load, compare hash, replay
      slots := tx.ReadSlots(...)
      len(slots) != nights → ErrNotBookable; any short → ErrSoldOut
      chaos.PauseAfterRead(ctx)                         ← A2 hook (no-op unless dev + header)
      n := tx.ReserveSlots(..., versions from slots)
      n != nights → errVersionConflict
      if req.WaitlistEntryID != uuid.Nil { ok := tx.MarkOffered(...); !ok → ErrWaitlistEntryNotWaiting; outbox waitlist.offered }  ← A9
      outbox reservation.held {source}
      enqueue hold_expiring at hold_expires_at - lead (payload frozen, A10)
    })
 7. errVersionConflict: held, _ := lease.Held(); count lock_lost or version_conflicts{path=lock} (A3);
    release; retry once through s.optimisticHold(ctx, req) (PLAN.md §5)
 8. release the lease  ← BEFORE the PSP call
 9. order := payments.CreateOrder(receipt = reservation id); record in payment_orders (A6); SetOrder
    error → still return 201 without payment info
10. return reservation (201)
```

`optimisticHold` is steps 6–7 without the lock, in PLAN.md's retry loop (5 attempts, 10 ms × 2ⁿ full jitter). Its transaction runs under the request context; there's no lease to guard.

**Gotchas:**
- The replay branch is a **rollback**, not an error to the client. Don't let `WithTx` log it as a failure.
- `ReserveSlots`'s `RowsAffected` is the only signal of a conflict. A conditional update that matches 0 rows returns no error.
- The inventory read is a plain `SELECT`, not `FOR UPDATE`. That's deliberate: `FOR UPDATE` would make layer 2 a pessimistic lock and the version column pointless, and it would hide the A2 demo.
- Every early return in steps 4–9 must release the lease. Use `defer`, and make `Release` idempotent.

**Tests:** `hold_test.go` (memory locker, real Postgres):
- **`TestHold_DuplicateKeyWaitsForOriginal` (A1):** inventory 1; two requests with the same key start together; both return the same reservation ID; one `201`, one `200` replay; `reserved = 1`.
- Same key, different body → `422`, also when concurrent.
- Missing night → `NOT_BOOKABLE`; partial availability on one of three nights → `SOLD_OUT`, nothing reserved.
- Version conflict on the lock path with the lease still held → `version_conflicts_total{path="lock"} == 1`, `lock_lost_total == 0` (A3).
- Waitlist hold with the entry no longer `WAITING` → `ErrWaitlistEntryNotWaiting` and no reservation row (A9).
- `CreateOrder` fails → `201`, no payment block; `POST /payment` later creates it.

### `internal/booking/strategy.go`

**Built:** Day 3

`BOOKING_STRATEGY`: `lock` (default) → `Hold` as above; `optimistic` → `optimisticHold` directly; `naive` → `naiveHold`: read `total_reserved`, `time.Sleep(NAIVE_DELAY)`, `NaiveReserve` with the stale value + rooms, no version, then insert the reservation. Config refuses `naive` outside dev.

### `internal/booking/chaos.go`

**Built:** Day 3 · **Amendments:** A2

```go
// PauseAfterRead sleeps for the duration in the request's X-Chaos-Pause header,
// ignoring ctx, to simulate a stop-the-world pause between read and write.
// It is a no-op unless dev endpoints are enabled.
func (s *Service) pauseAfterRead(ctx context.Context)
```

The header value is put into the context by `httpapi` middleware (dev only), so `booking` doesn't import `net/http`. Count `chaos_pauses_total`.

### `internal/booking/concurrency_test.go`

**Built:** Day 3 · **Amendments:** A1, A2

PLAN.md §13's table, each against `lock`, `optimistic`, and `lock` with the Redis container paused. Every test ends with `scripts/invariant_check.sql` returning 0 rows, read from disk (`os.ReadFile("../../scripts/invariant_check.sql")`), so the test and the demo use one query.

Additions:
- **Last room, same key** (A1): inventory 1, 50 goroutines, one key → 1 reservation, 50 responses with its ID.
- **Stale holder, guard on** (A2): lock TTL 2 s, A pauses 2.5 s, B starts at 2.1 s → A fails on its deadline (TTL − 1 s), B succeeds, `lock_tx_deadline_total == 1`.
- **Stale holder, guard off** (A2): same timings with `LockTxGuard: false` → A gets `SOLD_OUT` through the version check, `lock_lost_total == 1`.
- **Naive is broken:** must produce violations, or the suite proves nothing.

**Gotchas:** release all goroutines with one `close(start)`; never `time.Sleep` to "line them up".

### `internal/booking/confirm.go`

**Built:** Day 4 · **Amendments:** A4, A5, A6, A7

**Purpose:** apply a captured payment, from the webhook or the client verify call.

```go
type Capture struct {
    Provider, OrderID, PaymentID string
    AmountPaise                  int64
    EventID                      string // empty for the client verify path
}

func (s *Service) Confirm(ctx context.Context, c Capture) (domain.Reservation, error)
```

```
Confirm(c):
 1. resID := ReservationForOrder(c.OrderID)
      unknown → order := payments.FetchOrder(c.OrderID); resID = order.Receipt; RecordOrder   (A6)
      still unknown → record webhook_events(outcome='unmatched'), alert, return nil   (A6)
 2. tx {
      if c.EventID != "" { claimed := ClaimWebhookEvent(...); !claimed → return duplicate }    (A4)
      r := Reservation(resID)
      c.AmountPaise != r.AmountPaise → system refund (reason 'amount_mismatch'); return
      switch r.Status {                                                                         (A5)
      case PENDING_PAYMENT: Confirm(id, paymentID); outbox reservation.confirmed;
                            CancelPending(id, 'hold_expiring'); if waitlist → MarkFulfilled
      case CONFIRMED:       same payment → no-op; different → system refund ('double_payment')
      case CANCELLED:       system refund ('cancelled')
      case EXPIRED:         return errNeedsLock   → rollback (event row too)
      }
    }
 3. errNeedsLock (A7):
      lease := AcquireAll(keys)   (unavailable → proceed; the conditional UPDATEs still hold)
      tx {
        ClaimWebhookEvent (if webhook)
        ok := ConfirmLate(id, paymentID)        ← FIRST statement; 0 rows → already handled
        n := ReserveSlots with fresh versions;  n != nights → errSoldOut
        outbox reservation.confirmed
      }
      errSoldOut → tx { ClaimWebhookEvent; record payment_id; system refund ('late_payment_sold_out');
                        outbox reservation.late_payment_refunded }
```

**Gotchas:**
- `Confirm` does not take the Redis lock on the normal path. It changes no inventory, and taking it would serialise every payment behind every booking of the same night.
- A webhook handler must return `200` for "duplicate", "already confirmed" and "unmatched"; only a failed transaction is `5xx` (A4). Otherwise Razorpay retries an event you've deliberately decided about.
- The client verify call checks the checkout signature (PLAN.md §6) **before** calling `Confirm`.

**Tests:** `confirm_test.go`, one case per row of A5's decision table, plus:
- **A4 regression:** the processing transaction fails after `ClaimWebhookEvent` → no event row → redelivery confirms.
- **A6:** a capture on an order not in `payment_orders` with the fake provider's `FetchOrder` returning the receipt → confirmed.
- **A7:** webhook and verify for the same late payment in parallel → one `CONFIRMED`, inventory incremented once.

### `internal/booking/reaper.go`

**Built:** Day 4

`ExpireDue(ctx)`: PLAN.md §6's reaper loop, one reservation per transaction.

**Gotchas:**
- `ExpiringIDs` takes no row lock (lock order: the Redis lock comes first, and it's taken per reservation after the read).
- `ErrNotAcquired` → skip this reservation until the next tick; a booker is on that slot right now. `ErrUnavailable` → proceed without the lock.
- `ReleaseSlots` must affect exactly `nights` rows; anything else is a bug: roll back and log at `Error`.
- If `waitlist_entry_id` is set, `ExpireOffer` in the same transaction (it's how the chain in PLAN.md §10 continues).

**Tests:** `reaper_test.go` with `clock.Manual`: expired beyond grace → `EXPIRED`, inventory back, `inventory.released` written; inside grace → untouched; paid between the read and the update → untouched.

### `internal/booking/cancel.go`

**Built:** Day 5

PLAN.md §7's `Cancel`, with the refund written per payment (A5): `InsertRefund(kind='policy', paid_paise = r.AmountPaise, payment_id = r.PaymentID)`. The `booking_cancelled` notification is enqueued **in this transaction** with the decided refund amount in its frozen payload (A10).

**Gotchas:** evaluate the policy before taking any lock (a webhook policy makes a network call). The conditional `UPDATE … WHERE status = $prev AND version = $prevVersion` catches a payment or expiry that raced the evaluation; re-run from the top at most twice.

**Tests:** tiered boundaries through the full path; cancel after check-in → `409 CANCELLATION_NOT_ALLOWED`; cancel racing confirm (both orders); cancel `PENDING_PAYMENT` → no refund row, and a payment arriving afterwards is refunded by Confirm (A5).

## `internal/payment/`

### `internal/payment/provider.go`

**Built:** Day 4 · **Amendments:** A6, A8

PLAN.md §6's interface, plus:

```go
// FetchOrder returns an order with its receipt (our reservation ID). (A6)
FetchOrder(ctx context.Context, orderID string) (Order, error)

// FindRefund looks for a refund of paymentID whose notes carry refundID.
// found == false means the PSP has no such refund. (A8)
FindRefund(ctx context.Context, paymentID, refundID string) (r RefundResult, found bool, err error)
```

`ParseWebhook` normalises to `PaymentCaptured`, `PaymentFailed`, `RefundProcessed`, `RefundFailed`; refund events carry `notes.refund_id`.

### `internal/payment/fake.go`

**Built:** Day 4

Deterministic, in memory: orders, payments and refunds in maps under a mutex. Signs webhooks with `FAKE_WEBHOOK_SECRET`. Knobs for tests: `FailNext(op, err)`, `TimeoutAfterSuccess(op)` (does the work, then returns a timeout: the ambiguous case A8 is about), `RefundWebhookDelay`.

`POST /v1/dev/fake-pay/{order_id}` creates a captured payment and delivers `payment.captured` **through the real webhook handler** over HTTP, signature included, so the demo covers the real path.

### `internal/payment/razorpay.go`

**Built:** Day 4 if time; otherwise in the Payments chapter

PLAN.md §6's Razorpay details. `FetchOrder` uses the orders API; `FindRefund` uses the "fetch refunds for a payment" API (`GET /v1/payments/{id}/refunds`) and matches `notes.refund_id`. Verify signatures with `hmac.Equal`.

**Tests:** `httptest` server with recorded responses; signature vectors from Razorpay's docs.

## `internal/refund/`

### `internal/refund/policy.go` + `internal/refund/policies.go`

**Built:** Day 5

PLAN.md §7 unchanged: `Policy`, `Registry`, and `full`, `none`, `tiered`, `no_after_checkin` (`webhook` is a stretch). System refunds (A5) don't go through the registry.

**Tests:** table tests at 168 h, 48 h, 47 h 59 m, after check-in, and across the hotel timezone.

### `internal/refund/worker.go`

**Built:** Day 5 · **Amendments:** A8

```
loop every 5s:
  rows := ClaimRefunds(20)
  for r in rows:
    if r.attempts > 1:
        found, res := provider.FindRefund(r.payment_id, r.id)        ← look before you send
        if found: RefundOutcome(PROCESSING, res.ID); continue
    res, err := provider.Refund(ctx, {payment: r.payment_id, amount, notes: {refund_id: r.id}, idempotency_key: r.id})
    switch:
      ok                → RefundOutcome(PROCESSING, res.ID)
      permanent         → RefundOutcome(FAILED); alert
      retryable / timeout → RefundOutcome(PENDING, next_attempt_at = now + 2^attempts min); after 8 → FAILED
```

The PSP call runs with `context.WithoutCancel` + 20 s, so `SIGTERM` doesn't turn a sent refund into an ambiguous one.

**Tests:** fake provider `TimeoutAfterSuccess(Refund)` → second attempt finds it, the PSP has exactly one refund; webhook before outcome; permanent error → `FAILED`, no retry.

## `internal/outbox/`

### `internal/outbox/dispatcher.go`

**Built:** Day 5 · **Amendments:** A13

`Run(ctx)`: claim → for each event, run its handlers in order → `Done` or `Failed`. Handlers are registered in `main` as `map[string][]Handler`. A13's three rules go in the package doc.

### `internal/outbox/handlers.go`

**Built:** Day 5, extended Day 6 · **Amendments:** A10, A11

PLAN.md §9's table. Each notification handler loads what the payload needs and calls `EnqueueNotification` with a payload built by `notify.Build` (frozen, A10). `reservation.held` skips `booking_held` when `source = 'waitlist'` (A11). `reservation.confirmed` also schedules `checkin_reminder` at `CheckInAt - 24h`, skipped if that's in the past. `inventory.released` calls `waitlist.Promote`.

## `internal/notify/`: the notification contract and its adapters

### `internal/notify/notifier.go`

**Built:** Day 6

PLAN.md §8's types, with A12's channel change:

```go
type Channel string
const (
    ChannelEmail Channel = "email"
    ChannelSMS   Channel = "sms"   // replaces WhatsApp (A12)
    ChannelPush  Channel = "push"  // unused until a guest app registers devices
)

type Notification struct {
    IdempotencyKey string         // scheduled_notifications.id
    Kind           Kind
    Channels       []Channel
    To             Recipient
    Data           map[string]any
    Priority       string         // "" | "high"
    ExpiresAt      time.Time      // zero = none
}

type Notifier interface {
    // Send hands n to the delivery system. Result.ExternalID identifies it there.
    Send(ctx context.Context, n Notification) (Result, error)
}

type Result struct{ ExternalID string; Replayed, Deferred bool }

var ErrPermanent = errors.New("notify: permanent failure")

// RetryAfterError asks the caller to wait before the next attempt.
type RetryAfterError struct{ After time.Duration; Err error }
```

`Send` returns a `Result` now (PLAN.md's returned only `error`), so the worker can store `external_id`.

### `internal/notify/kinds.go`

**Built:** Day 6 · **Amendments:** A12

**Purpose:** the hotel's half of the contract with notification-system-go: each kind's channels, priority, and the template variables the service requires. Copied from that repo's `internal/template/seed/hotel/*.json`; don't invent them.

| Kind | Channels | Priority | Required data | Optional data |
|---|---|---|---|---|
| `booking_held` | email, sms | | `reservation_id`, `check_in`, `check_out`, `amount_paise`, `pay_link`, `hold_expires_at` | `hotel_name` |
| `hold_expiring` | sms | high | `reservation_id`, `hold_expires_at`, `pay_link` | |
| `hold_expired` | email | | `reservation_id`, `check_in`, `check_out` | |
| `booking_confirmed` | email, sms | | `reservation_id`, `check_in`, `amount_paise` | `check_out`, `hotel_name`, `room_type` |
| `checkin_reminder` | sms | | `reservation_id`, `check_in` | `checkin_time`, `hotel_name` |
| `booking_cancelled` | email | | `reservation_id` | `refund_amount_paise` |
| `refund_processed` | email | | `reservation_id`, `refund_amount_paise` | |
| `waitlist_joined` | email | | `check_in`, `check_out` | `hotel_name` |
| `waitlist_offer` | sms, email | high | `check_in`, `check_out`, `offer_link`, `offer_expires_at` | `hotel_name` |
| `late_payment_refunded` | email | | `reservation_id`, `refund_amount_paise` | |

```go
type Spec struct {
    Channels []Channel
    Priority string
    Required []string
    Optional []string
}

var Specs = map[Kind]Spec{ /* the table */ }
```

**Gotchas:**
- Every channel listed is among the template's sources in the service; requesting a channel with no source gets a skipped delivery, not an error, so a typo here fails silently. The contract test catches it.
- `exhaustive` plus a test that `Specs` has an entry for every `Kind` constant.

### `internal/notify/payload.go`

**Built:** Day 6 · **Amendments:** A10, A12

**Purpose:** build the frozen request for a kind, from domain values, at enqueue time.

```go
type Input struct {
    Kind        Kind
    Reservation *domain.Reservation   // nil for waitlist_joined
    Entry       *domain.WaitlistEntry
    Hotel       domain.Hotel
    RoomType    domain.RoomType
    RefundPaise int64
    PublicURL   string
}

// Build returns the notification for in, minus its idempotency key. It fails
// if a required variable for in.Kind would be missing.
func Build(in Input) (Notification, error)
```

**Implementation:**
1. `To = {UserID: "hotel:" + guestID, Name, Email, Phone}` from the reservation or entry snapshot.
2. Dates via `Date.String()`; timestamps via `t.In(hotelLoc).Format(time.RFC3339)` (A12, Times).
3. `pay_link = PublicURL + "/pay/" + reservationID`; `offer_link = PublicURL + "/offers/" + entryID` (A10: nothing that's created later).
4. `ExpiresAt`: hold deadline for `hold_expiring`, offer deadline for `waitlist_offer`, `CheckInAt` for `checkin_reminder`.
5. Check `Specs[kind].Required` against the built map; error if any is missing or empty.

**Tests:** `payload_test.go`:
- One golden file per kind, `testdata/payloads/<kind>.json`, shaped `{"kind", "channels", "data"}`, regenerated with `-update`. These are the files notification-system-go's `test/e2e/testdata/hotel/` asks for: copy them there when they change, so a contract change shows up as a diff in both repos.
- Every kind builds with no missing required var, and every key in `Data` is in `Required ∪ Optional`. Keeping the set closed means any drift from the seed templates shows up in review.
- A timestamp near midnight UTC renders with `+05:30` and the hotel-local date.

### `internal/notify/log.go` + `internal/notify/recording.go`

**Built:** Day 6

As PLAN.md §8. `LogNotifier` logs kind, masked recipient, channels, data keys (not values: they include names and amounts) and the key, and returns `Result{ExternalID: "log:" + key}`. `RecordingNotifier` stores every call under a mutex and has `Sent(kind) []Notification` and `Fail(kind, err)` for tests.

### `internal/notify/http.go`

**Built:** Day 6 · **Amendments:** A12

**Purpose:** the adapter to notification-system-go.

```go
type HTTP struct{ c *client.Client }

func NewHTTP(c *client.Client) *HTTP

func (h *HTTP) Send(ctx context.Context, n Notification) (Result, error) {
    res, err := h.c.Send(ctx, client.Notification{
        IdempotencyKey: n.IdempotencyKey,
        Kind:           string(n.Kind),
        Channels:       channels(n.Channels),
        To:             client.Recipient{UserID: n.To.UserID, Name: n.To.Name, Email: n.To.Email, Phone: n.To.Phone},
        Data:           n.Data,
        Priority:       n.Priority,
        ExpiresAt:      n.ExpiresAt,
    })
    if err != nil {
        return Result{}, classify(err)
    }
    return Result{ExternalID: res.ID, Replayed: res.Replayed, Deferred: res.Deferred}, nil
}

func classify(err error) error {
    var ae *client.APIError
    switch {
    case errors.Is(err, client.ErrPermanent):
        return fmt.Errorf("%w: %v", ErrPermanent, err)
    case errors.As(err, &ae) && ae.RetryAfter > 0:
        return &RetryAfterError{After: ae.RetryAfter, Err: err}
    default:
        return err // transport, 429 without Retry-After, 5xx: retry with the same key
    }
}
```

**Gotchas:**
- `n.Data` came out of JSONB. Decode it with `json.Decoder.UseNumber()`, so `amount_paise` re-encodes exactly as written instead of passing through `float64`. Map keys are encoded sorted, so the bytes are the same on every attempt.
- The body must be **identical** on every attempt (A10). Don't add anything computed at send time: no "sent at" field, no request ID in `Data`.
- `422 idempotency_key_reused` is permanent, and it's a hotel bug (A10); `422 template_data_invalid` means `kinds.go` drifted from the seed templates. Log both at `Error` with the API's `request_id`.
- `Deferred` is success. The service has the row and its sweeper sends it once Redis is back.
- Never log the API key; `config.Secret` handles it.

**Tests:** `http_test.go` against an `httptest.Server`: `202` → `Result` with the ID; replay header → `Replayed`; `422` → `errors.Is(err, ErrPermanent)`; `429` with `Retry-After: 3` → `*RetryAfterError{After: 3s}`; `503` → retryable; request body for a golden payload matches the golden file byte for byte.

### `internal/notify/contract_test.go`

**Built:** Day 6 · build tag `notify`

**Purpose:** prove the hotel's real payloads are accepted and rendered by the real service.

For each golden payload: build the notification with a fresh key, `Send` through `NewHTTP`, then poll `client.Notification(id)` until every delivery has settled. Assert: no `FAILED`, no delivery `SKIPPED` with a template reason. Reads `NOTIFY_BASE_URL` and `NOTIFY_API_KEY` from the environment; skips if they're unset. Run with `make notify-up test-notify`.

## `internal/scheduler/`

### `internal/scheduler/reminders.go`

**Built:** Day 6 · **Amendments:** A10, A12

**Purpose:** deliver due `scheduled_notifications` through the configured `Notifier` (PLAN.md §8).

```
loop every 5s:
  rows := ClaimDue(50)
  for r in rows (bounded concurrency, e.g. 8):
    ok := stillWanted(r)                  // reservation/entry still in the state the kind expects
    if !ok: Outcome(CANCELLED); continue
    n := decode(r.payload) with IdempotencyKey = r.id         // A10: verbatim
    res, err := notifier.Send(ctx, n)
    switch:
      nil                      → Outcome(SENT, external_id = res.ExternalID)
      ErrPermanent             → Outcome(FAILED); notifications_dispatched_total{result="permanent"}
      *RetryAfterError         → Outcome(PENDING, next_attempt_at = now + After)
      other                    → Outcome(PENDING, next_attempt_at = now + 2^attempts s);
                                 attempts ≥ 5 → FAILED
```

`stillWanted` by kind: `checkin_reminder` and `booking_confirmed` need `CONFIRMED`; `hold_expiring` and `booking_held` need `PENDING_PAYMENT`; `waitlist_offer` needs the entry `OFFERED` and its hold unexpired; the rest are sent regardless (they report something that already happened).

**Gotchas:**
- The send runs with `context.WithoutCancel` + `NOTIFY_TIMEOUT`, so shutdown doesn't make a sent request ambiguous.
- At-least-once on the hotel side is exactly-once acceptance on the service side, because the key is stable. A replayed response (`Result.Replayed`) is success.
- `SENT` here means "accepted by the notification service". Delivery status lives there; the debug endpoint links to it through `external_id`.

**Tests:** `reminders_test.go` with `RecordingNotifier` and `clock.Manual`: due row sent once; cancelled reservation → `CANCELLED`, nothing sent; permanent → `FAILED`; retry-after respected; two workers claiming concurrently → each row sent once; payload sent byte-identical across a retry (A10).

## `internal/waitlist/`

### `internal/waitlist/service.go`

**Built:** Day 6 · **Amendments:** A9

`Join` (`409 AVAILABLE_BOOK_DIRECTLY` if the range is bookable now; enqueues `waitlist_joined`), `Leave`, `Promote(ctx, released)` and `Sweep(ctx)`.

```
Promote(released):
  entries := FIFO overlapping entries, LIMIT 20                 (PLAN.md §10)
  for e in entries:
    res, err := booking.Hold(ctx, HoldRequest{from e, IdempotencyKey: "waitlist:" + e.ID,
                                              HoldTTL: WAITLIST_OFFER_TTL, Source: "waitlist",
                                              WaitlistEntryID: e.ID})      // MarkOffered inside (A9)
    switch:
      ErrSoldOut                 → continue        (first-fit)
      ErrWaitlistEntryNotWaiting → continue
      replay (res.Status != PENDING_PAYMENT) → continue
      err != nil                 → return err      (the outbox retries the event)
    if no inventory left on the released dates: break
```

**Tests:** FIFO first-fit (entry 1 wants 3 nights, 1 freed, entry 2 wants that 1 → entry 2 offered); chained expiry offers the next entry; **`TestPromote_CrashAfterHold`**: inject a failure after `Hold`'s commit point → no stranded state, because there's no step after it (A9); redelivered event → no second offer.

## `internal/httpapi/`: the HTTP layer

### `internal/httpapi/server.go` + `middleware.go` + `json.go` + `errors.go` + `health.go`

**Built:** Day 1

- `server.go`: routes (PLAN.md §11) and A15's server settings.
- `middleware.go`: request ID, slog access log with `r.Pattern`, recovery, `X-User-ID` / `X-Admin-Key` stubs, the 10 s context timeout, and (dev only) `X-Chaos-Pause` into the context (A2).
- `json.go`: decode with `DisallowUnknownFields` and 64 KB limit; `writeJSON`.
- `errors.go`: PLAN.md §11's table, one `switch` with `errors.Is`. Unknown errors → `500 INTERNAL`, logged with the request ID.
- `health.go`: `/healthz` (process up), `/readyz` (Postgres ping must pass; Redis down or breaker open → `200` with `{"degraded": ["redis"]}`), `/metrics`.

### `internal/httpapi/admin.go` + `availability.go`

**Built:** Day 1

Admin routes from PLAN.md §11, and `GET /v1/hotels/{id}/availability`.

### `internal/httpapi/reservations.go`

**Built:** Day 2, extended Day 5

`POST /v1/reservations` (requires `Idempotency-Key`; replay → `200` + `Idempotent-Replayed: true`), `GET` one and list, `POST /{id}/cancel`.

### `internal/httpapi/payments.go`

**Built:** Day 4, extended Day 5 · **Amendments:** A4, A6, A8, A15

`POST /v1/reservations/{id}/payment` (returns the existing payable order, A6), `POST /{id}/payment/verify`, `POST /v1/webhooks/razorpay`, `POST /v1/dev/fake-pay/{order_id}`.

Webhook handler:
1. Read the raw body (`MaxBytesReader`, A15); verify the signature over the raw bytes; `400` if invalid.
2. Parse; dispatch `PaymentCaptured` → `booking.Confirm` with the event ID; `RefundProcessed` / `RefundFailed` → `refund.ApplyWebhook`; anything else → record and `200`.
3. `200` only after the processing transaction committed; `500` if it failed (A4).

### `internal/httpapi/waitlist.go` + `notifications.go`

**Built:** Day 6

Waitlist join, get, leave. `GET /v1/reservations/{id}/notifications` (admin): the rows with kind, `send_at`, status, attempts and `external_id`; when `NOTIFIER=http`, also `timeline_url` = `NOTIFY_BASE_URL/v1/notifications/{external_id}` for the demo.

## `internal/testutil/`

### `internal/testutil/pgtest/` + `internal/testutil/redistest/`

**Built:** Day 1

`pgtest.New(t)`: one Postgres 17 container per package (`TestMain`), migrations applied once to a template database, then `CREATE DATABASE test_<n> TEMPLATE …` per test (~50 ms). Builders: `pgtest.Hotel(t, db)`, `pgtest.Slots(t, db, rt, from, to, n)`, `pgtest.Reservation(t, db, pgtest.Res{Status: "EXPIRED"})`.

`redistest.New(t)`: Redis 7.4 container, `FLUSHDB` per test, and `Pause()`/`Unpause()` (Docker pause) for the "Redis down" tests: a paused container makes clients time out, which is closer to a real outage than a refused connection.

## Metrics files (one per package)

### `<package>/metrics.go`

**Built:** Day 7 (define them as you go; wire Prometheus on Day 7)

PLAN.md §14's list, by package, plus the amendments' additions:

| Package | Metrics |
|---|---|
| `booking` | `booking_attempts_total{strategy,result}`, `booking_fallback_total`, `version_conflicts_total{path}` (A3), `holds_expired_total`, `lock_tx_deadline_total` (A2), `payments_unexpected_total{reason}` (A5, A6) |
| `lock` | `lock_acquire_seconds`, `lock_contention_total`, `lock_lost_total`, `lock_breaker_state` |
| `waitlist` | `waitlist_promotions_total{result}` |
| `outbox` | `outbox_lag_seconds` (age of the oldest unpublished row) |
| `scheduler` | `notifications_dispatched_total{kind,result}` (`sent`, `replayed`, `deferred`, `permanent`, `key_reused`, `retry`) |
| `refund` | `refunds_total{status}`, `refund_adopted_total` (A8: found at the PSP instead of re-sent) |
| `httpapi` | `http_request_duration_seconds{route,code}` |

## `migrations/`

### `migrations/embed.go` + `migrations/00001_init.sql`

**Built:** Day 1 · **Amendments:** A5, A6, A8, A10, A11, A14

`//go:embed *.sql` → `goose.SetBaseFS`. One goose file with `-- +goose Up` and `-- +goose Down`.

PLAN.md §3's schema, with these changes:

```sql
-- reservations: add
  CHECK (status <> 'CONFIRMED' OR payment_id IS NOT NULL),
  CHECK (status <> 'PENDING_PAYMENT' OR hold_expires_at IS NOT NULL),
  CHECK (amount_paise >= 0),
  CHECK (currency = 'INR')

-- waitlist_entries: add
  CHECK (rooms BETWEEN 1 AND 10),
  CHECK (check_out > check_in)

-- A6
CREATE TABLE payment_orders (
  order_id       TEXT PRIMARY KEY,
  reservation_id UUID NOT NULL REFERENCES reservations(id),
  amount_paise   BIGINT NOT NULL,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX payment_orders_reservation ON payment_orders (reservation_id);

-- A4, A6
ALTER TABLE webhook_events
  ADD COLUMN event_type TEXT NOT NULL,
  ADD COLUMN outcome    TEXT NOT NULL CHECK (outcome IN ('applied','duplicate','unmatched'));

-- A5, A8
CREATE TYPE refund_status AS ENUM ('PENDING','SUBMITTING','PROCESSING','SUCCEEDED','FAILED');
CREATE TABLE refunds (
  id              UUID PRIMARY KEY,
  reservation_id  UUID NOT NULL REFERENCES reservations(id),         -- no longer UNIQUE
  payment_id      TEXT NOT NULL UNIQUE,                               -- one refund per payment
  paid_paise      BIGINT NOT NULL CHECK (paid_paise > 0),
  amount_paise    BIGINT NOT NULL CHECK (amount_paise >= 0),
  kind            TEXT NOT NULL CHECK (kind IN ('policy','system')),
  policy_name     TEXT,
  reason          TEXT NOT NULL,
  status          refund_status NOT NULL DEFAULT 'PENDING',
  psp_refund_id   TEXT,
  attempts        INT NOT NULL DEFAULT 0,
  next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  locked_until    TIMESTAMPTZ,
  last_error      TEXT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (amount_paise <= paid_paise)
);
CREATE INDEX refunds_due ON refunds (next_attempt_at) WHERE status IN ('PENDING','SUBMITTING');

-- A10, A11, A12
CREATE TABLE scheduled_notifications (
  id                UUID PRIMARY KEY,
  reservation_id    UUID REFERENCES reservations(id),
  waitlist_entry_id UUID REFERENCES waitlist_entries(id),
  kind              TEXT NOT NULL,
  send_at           TIMESTAMPTZ NOT NULL,
  payload           JSONB NOT NULL,                    -- frozen request (A10)
  status            notif_status NOT NULL DEFAULT 'PENDING',
  next_attempt_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  locked_until      TIMESTAMPTZ,
  attempts          INT NOT NULL DEFAULT 0,
  external_id       TEXT,                              -- notification-system-go's id (A12)
  last_error        TEXT,
  CHECK (reservation_id IS NOT NULL OR waitlist_entry_id IS NOT NULL),
  UNIQUE NULLS NOT DISTINCT (reservation_id, waitlist_entry_id, kind)
);

-- A14
CREATE INDEX outbox_claim ON outbox (locked_until, id) WHERE published_at IS NULL;
```

**Gotchas:** write the `Down` section too, and run `goose down` then `up` in a test once, so it isn't dead code.

## `deploy/`

### `deploy/docker-compose.yml`

**Built:** Day 1, extended Days 3 and 6

PLAN.md §14, with host ports moved off notification-system-go's (A12), which binds `5432`, `6379`, `8080`, `1025`, `8025`, `8090`, `9090`–`9092` and `3000`:

| Service | Host port |
|---|---|
| `nginx` (API) | `127.0.0.1:8081` |
| `postgres` | `127.0.0.1:5433` |
| `redis` | `127.0.0.1:6380` |
| `prometheus` | `127.0.0.1:9095` |

`worker` gets `NOTIFIER=${NOTIFIER:-log}`, `NOTIFY_BASE_URL=${NOTIFY_BASE_URL:-http://notify:8080}` and `NOTIFY_API_KEY` from `.env`, and is always attached to the `notify-shared` network as well as the default one. `make up` runs `docker network create notify-shared` first (ignoring "already exists"), so the hotel starts whether or not the notification stack is running; with `NOTIFIER=log` the network is simply unused.

```yaml
services:
  worker:
    networks: [default, notify-shared]
networks:
  notify-shared:
    external: true
    name: notify-shared
```

### `deploy/notify.override.yml`

**Built:** Day 6 · **Amendments:** A12

**Purpose:** attach notification-system-go's load balancer to the shared network under the name `notify`, without editing that repo.

```yaml
# docker compose -f $NOTIFY_REPO/deploy/docker-compose.yml -f deploy/notify.override.yml up -d
services:
  lb:
    networks:
      default: {}
      notify-shared:
        aliases: [notify]
networks:
  notify-shared:
    external: true
    name: notify-shared
```

`make notify-up` runs `docker network create notify-shared` (ignoring "already exists") first.

**Gotchas:**
- Listing `networks` for a service replaces its default network, so `default` must be listed, or the lb loses its route to the notification API replicas.
- Relative paths in an override file resolve against the **first** file's directory, so keep this override free of paths.
- `host.docker.internal` would also work on Docker Desktop, but not on Linux against ports bound to `127.0.0.1`; the shared network works on both.

### `deploy/nginx.conf` + `deploy/prometheus.yml`

**Built:** Day 3 / Day 7

nginx: `upstream api { server api-1:8080; server api-2:8080; server api-3:8080; }`, round robin, `proxy_set_header X-Request-ID $request_id`. Prometheus scrapes the three API replicas and two workers.

## `scripts/`

### `scripts/invariant_check.sql`

**Built:** Day 3

PLAN.md §3's query, unchanged, plus three money checks once Days 4–5 exist:

| Check | Violation |
|---|---|
| Captured, not accounted for | `webhook_events` with `outcome = 'unmatched'` |
| Confirmed without payment | Prevented by the `CHECK`; listed for the report |
| Refund exceeds payment | Prevented by the `CHECK`; listed for the report |
| Double refund | Prevented by `UNIQUE (payment_id)` |

Ends with a `DO` block that raises if the inventory query returned rows, so `psql -v ON_ERROR_STOP=1` exits non-zero.

### `scripts/lib.sh` + `scripts/demo-*.sh`

**Built:** Day 7

`lib.sh`: `set -euo pipefail`; `api()` (curl with `--fail-with-body`); `wait_until <timeout> <cmd>`; `step "…"`; `assert_eq`; `psql_q`.

| Script | Flow | Pass condition |
|---|---|---|
| `demo.sh` | `cmd/racer --n 2` | 1 success, 1 `SOLD_OUT`, 0 violations |
| `demo-storm.sh` | `cmd/racer --n 500 --inventory 10` | 10 successes, 0 violations |
| `demo-naive.sh` | `BOOKING_STRATEGY=naive`, `--n 50` | **violations > 0** (the script asserts failure) |
| `demo-redis-down.sh` | Storm; `docker compose stop redis` midway | `booking_fallback_total > 0`, 0 violations |
| `demo-gc-pause.sh` | A with `X-Chaos-Pause: 6s`; wait 5.5 s; B. Twice: guard on, guard off (A2) | On: A deadline, `lock_tx_deadline_total = 1`. Off: A `SOLD_OUT`, `lock_lost_total = 1`. Both: B `201`, 0 violations |
| `demo-waitlist.sh` | Book the last room (A), waitlist B, cancel A | B's entry `OFFERED`; notifications endpoint shows `waitlist_offer` `SENT`; with `NOTIFIER=http`, the email is in Mailpit (`localhost:8025`) and the SMS in the sink ledger |

## `docs/blog/`

### `docs/blog/distributed-locks-in-practice.md`

**Built:** Day 7

PLAN.md §16's outline. Two additions from this review make strong sections:
- **"The GC pause, twice"** (A2): the transaction deadline catches the stale holder first; turn it off and the version check catches it. Two independent layers, each shown failing safe.
- **"The bugs around the lock"**: A1 (the retry that lost its own room) and A7 (two confirmations, one room counted twice). Both are concurrency bugs that a correct lock doesn't prevent, which is the blog's thesis.

## Runbook: demos and chaos (Day 7)

Not a file: the procedure for the chaos matrix. Record each outcome in the README's guarantees table.

| Scenario | How | Expected |
|---|---|---|
| Redis down mid-storm | `demo-redis-down.sh` | Fallback; 0 violations |
| Redis slow | `docker compose pause redis` for 3 s during a storm | Short timeouts + breaker; no request hangs past ~300 ms waiting for Redis; 0 violations |
| Lock expires under a holder | `demo-gc-pause.sh` | A2's two outcomes |
| API replica `kill -9` mid-storm | `docker kill -s KILL api-2` | In-flight requests fail; their leases expire; 0 violations; no hold leaked (reaper) |
| Worker `kill -9` mid-reminders | `docker kill -s KILL worker-1` | Leases expire; the other worker sends; the notification service shows each key once |
| Postgres restart | `docker compose restart postgres` | `503` during the outage; `/readyz` unavailable; recovery without manual steps |
| Notification service down | `make notify-down` during `demo-waitlist.sh`, then `make notify-up` | Rows go back to `PENDING` with backoff; all `SENT` after it returns; one notification per key in its timeline |
| Duplicate webhook | Replay a captured webhook with the same event ID | `200`, nothing changes |
| Payment after cancel | Hold, cancel, then fake-pay the order | System refund row, `SUCCEEDED` (A5) |

### Later (once those systems change)

- [ ] A send-only API key for the hotel in notification-system-go (its `cmd/migrate` bootstraps only `admin` and `demo` clients today). Then `NOTIFY_API_KEY` stops being an admin key.
- [ ] Push notifications once a guest app registers devices (`client.RegisterDevice`); add `push` back to the kinds that had it in PLAN.md §8.
- [ ] Replace the direct Razorpay provider with a client for the payment orchestrator (Payments chapter).
- [ ] Optional: publish outbox events to the Month 6 message queue.
