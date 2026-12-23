# Hotel Reservation System: Implementation Plan

**Go · PostgreSQL · Redis · Docker**. Razorpay and the notification system sit behind interfaces so they can be plugged in later.

> **Schedule:** Month 9, Week 4. 1 week (see `9_Month_Implementation_Plan.docx`).
> **Goal:** A reservation system that never double-books. Demo: two simultaneous requests for the last room, and only one succeeds. Blog post on distributed locks in practice.

> **File-by-file plan:** [IMPLEMENTATION_PLAN.md](IMPLEMENTATION_PLAN.md) goes through every file, and lists the design changes to this document (A1–A15). Where the two disagree, IMPLEMENTATION_PLAN.md wins.

> **External dependencies**
> - **Notification system (Month 5):** now built as [notification-system-go](../../notification-system-go). The hotel delivers through its Go SDK (`pkg/client`) with a `notify/http.go` adapter; `LogNotifier` stays the default for tests. See §8 and IMPLEMENTATION_PLAN.md A12.
> - **Payment system (Month 9, after this chapter):** `payment.Provider` interface. The `fake` provider comes first, then Razorpay in test mode. The payment orchestrator replaces it later. See §6.

---

## Table of contents

0. [Core idea](#0-core-idea)
1. [Domain model](#1-domain-model)
2. [Project layout](#2-project-layout)
3. [Database schema](#3-database-schema)
4. [Redis distributed lock](#4-redis-distributed-lock-internallock)
5. [Booking path (critical section)](#5-booking-path-the-critical-section-internalbooking)
6. [Payments](#6-payments-internalpayment)
7. [Cancellation and refund policy hooks](#7-cancellation-and-refund-policy-hooks-internalrefund)
8. [Notifications and reminders (interface only for now)](#8-notifications-and-reminders-interface-only-for-now)
9. [Outbox dispatcher](#9-outbox-dispatcher-internaloutbox)
10. [Waitlist with automatic assignment](#10-waitlist-with-automatic-assignment-internalwaitlist)
11. [REST API](#11-rest-api)
12. [Config](#12-config-env-vars)
13. [Testing strategy](#13-testing-strategy)
14. [Docker and the demo](#14-docker-and-the-demo)
15. [Seven-day schedule](#15-seven-day-schedule)
16. [Blog post outline](#16-blog-post-outline)
17. [Edge cases checklist](#17-edge-cases-checklist)
18. [Deliverables](#18-deliverables)

---

## 0. Core idea

There are three layers of protection, and each one catches what the layer above it misses:

| Layer | Mechanism | What it protects against | Can it fail? |
|---|---|---|---|
| 1 | **Redis lock per slot** (`SET NX PX` + token) | Wasted work and contention: only one booker per slot touches the DB at a time | **Yes.** TTL can expire, GC can pause the process, Redis can fail over |
| 2 | **Optimistic version check + conditional update** in Postgres | A lock that "lied" (expired while a stale holder still wrote), and Redis being down | Only if the DB is wrong |
| 3 | **`CHECK (total_reserved <= total_inventory)`** constraint | Any bug in layers 1 and 2 | No. The DB refuses the write |

The lesson for the blog is that **the Redis lock improves efficiency, and the database version check is what makes it correct.** The "GC pause" chaos demo shows it: the lock expires mid-write and the version check rejects the stale writer.

---

## 1. Domain model

This follows the SDI Vol 2 Ch 7 model. A **slot** is one `(room_type, night)` row of inventory. A stay from Dec 24 to Dec 26 covers **2 slots** (the 24th and 25th nights). Supporting multi-night stays requires multi-key locking, which is the interesting part.

```
Hotel 1──* RoomType 1──* RoomInventory (slot: room_type_id + stay_date)
                   1──* Reservation (check_in, check_out, rooms) → spans N slots
                   1──* WaitlistEntry
Reservation 1──0..1 Refund
Reservation 1──*    ScheduledNotification
```

### Reservation state machine

```
                ┌──────── cancel ────────┐
                │                        ▼
 [create] → PENDING_PAYMENT ──pay──► CONFIRMED ──cancel──► CANCELLED (+refund via policy)
                │
                └── hold expires ──► EXPIRED ──late payment──► re-reserve OK → CONFIRMED
                                                         └──► sold out → full refund, stays EXPIRED
```

- **Holds inventory:** `PENDING_PAYMENT`, `CONFIRMED`
- **Releases inventory:** moving to `CANCELLED` or `EXPIRED`. This emits an `inventory.released` event, which drives waitlist promotion.
- **Every state change is a conditional UPDATE** (`WHERE status = 'X'`). That makes every transition idempotent and safe under races.

### Waitlist state machine

`WAITING → OFFERED (a hold is created for them) → FULFILLED (paid) | EXPIRED (offer lapsed) | CANCELLED`

---

## 2. Project layout

```
hotel-reservation-go/
├── cmd/
│   ├── api/main.go              # HTTP server
│   ├── worker/main.go           # outbox dispatcher, reaper, reminders, refunds, waitlist
│   └── racer/main.go            # THE DEMO: N concurrent bookings for the last room
├── internal/
│   ├── config/                  # env parsing, defaults, validation
│   ├── domain/                  # types, errors, state transitions (pure, no I/O)
│   ├── lock/
│   │   ├── lock.go              # Locker / Lease interfaces + errors
│   │   ├── redis.go             # SET NX PX + Lua scripts
│   │   ├── breaker.go           # tiny circuit breaker for fallback
│   │   └── memory.go            # in-process impl for unit tests
│   ├── store/postgres/
│   │   ├── db.go                # pgxpool setup, tx helper
│   │   ├── inventory.go
│   │   ├── reservations.go
│   │   ├── waitlist.go
│   │   ├── outbox.go
│   │   ├── notifications.go
│   │   └── refunds.go
│   ├── booking/
│   │   ├── service.go           # Hold, Confirm, Cancel, Expire
│   │   ├── strategy.go          # lock | optimistic | naive
│   │   └── idempotency.go
│   ├── inventory/service.go     # create/update slots, availability
│   ├── waitlist/service.go      # join, leave, promote
│   ├── refund/
│   │   ├── policy.go            # Policy interface + registry
│   │   ├── policies.go          # full, none, tiered, no_after_checkin, (webhook - stretch)
│   │   └── worker.go
│   ├── payment/
│   │   ├── provider.go          # Provider interface
│   │   ├── fake.go              # deterministic, for demo/tests (BUILD FIRST)
│   │   └── razorpay.go
│   ├── notify/
│   │   ├── notifier.go          # Notifier interface + Notification/Kind/Channel types
│   │   ├── log.go               # default: slog output
│   │   ├── recording.go         # in-memory, for tests
│   │   └── (http.go)            # LATER: adapter to the Month 5 notification system
│   ├── outbox/dispatcher.go
│   ├── scheduler/reminders.go
│   ├── httpapi/
│   │   ├── router.go            # Go 1.22+ ServeMux method patterns
│   │   ├── handlers_*.go
│   │   ├── middleware.go        # request id, logging, recovery, auth stub, timeout
│   │   └── errors.go            # domain error → HTTP mapping
│   └── platform/                # clock, uuidv7, slog, metrics
├── migrations/0001_init.up.sql / .down.sql   (embedded via embed.FS)
├── deploy/
│   ├── docker-compose.yml
│   ├── nginx.conf               # LB in front of 3 API replicas
│   └── prometheus.yml
├── scripts/demo.sh, invariant_check.sql
├── docs/PLAN.md, docs/blog/distributed-locks-in-practice.md
├── Dockerfile (multi-stage, distroless)
└── Makefile
```

**Dependencies (keep them few):**

- `github.com/jackc/pgx/v5` (pgxpool)
- `github.com/redis/go-redis/v9`
- `github.com/pressly/goose/v3` (migrations, embedded)
- `github.com/google/uuid` (v7 IDs)
- `github.com/prometheus/client_golang`
- `github.com/razorpay/razorpay-go` (added on Day 4, or deferred)
- `github.com/testcontainers/testcontainers-go` (tests only)

The standard library covers routing (`net/http` method patterns) and logging (`log/slog`). No framework.

---

## 3. Database schema

`migrations/0001_init.up.sql`:

```sql
CREATE TABLE hotels (
  id           BIGSERIAL PRIMARY KEY,
  name         TEXT NOT NULL,
  timezone     TEXT NOT NULL DEFAULT 'Asia/Kolkata',   -- stay_date + reminders computed in hotel tz
  checkin_time TIME NOT NULL DEFAULT '14:00',
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE room_types (
  id            BIGSERIAL PRIMARY KEY,
  hotel_id      BIGINT NOT NULL REFERENCES hotels(id),
  name          TEXT NOT NULL,
  price_paise   BIGINT NOT NULL CHECK (price_paise >= 0),       -- per night; money is int64 paise, never float
  refund_policy JSONB NOT NULL DEFAULT '{"name":"full"}',
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- THE SLOT TABLE
CREATE TABLE room_inventory (
  room_type_id    BIGINT NOT NULL REFERENCES room_types(id),
  stay_date       DATE   NOT NULL,
  total_inventory INT    NOT NULL CHECK (total_inventory >= 0),
  total_reserved  INT    NOT NULL DEFAULT 0,
  version         BIGINT NOT NULL DEFAULT 0,                     -- optimistic lock / fencing
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (room_type_id, stay_date),
  CONSTRAINT reserved_bounds CHECK (total_reserved >= 0 AND total_reserved <= total_inventory)  -- layer 3
);

CREATE TYPE reservation_status AS ENUM ('PENDING_PAYMENT','CONFIRMED','CANCELLED','EXPIRED');

CREATE TABLE reservations (
  id                UUID PRIMARY KEY,                -- uuidv7 generated in Go
  room_type_id      BIGINT NOT NULL REFERENCES room_types(id),
  check_in          DATE NOT NULL,
  check_out         DATE NOT NULL,
  rooms             INT  NOT NULL CHECK (rooms BETWEEN 1 AND 10),
  guest_id          TEXT NOT NULL,
  guest_name        TEXT NOT NULL,
  guest_email       TEXT,
  guest_phone       TEXT,
  status            reservation_status NOT NULL,
  amount_paise      BIGINT NOT NULL,
  currency          CHAR(3) NOT NULL DEFAULT 'INR',
  hold_expires_at   TIMESTAMPTZ,
  payment_provider  TEXT,
  payment_order_id  TEXT,
  payment_id        TEXT,
  idempotency_key   TEXT NOT NULL,
  request_hash      BYTEA NOT NULL,                  -- sha256 of canonical request body
  source            TEXT NOT NULL DEFAULT 'direct',  -- 'direct' | 'waitlist'
  waitlist_entry_id UUID,
  version           BIGINT NOT NULL DEFAULT 0,
  confirmed_at      TIMESTAMPTZ,
  cancelled_at      TIMESTAMPTZ,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (check_out > check_in),
  CHECK (check_out - check_in <= 30),
  UNIQUE (guest_id, idempotency_key)
);
CREATE INDEX reservations_expiring ON reservations (hold_expires_at) WHERE status = 'PENDING_PAYMENT';
CREATE UNIQUE INDEX reservations_order ON reservations (payment_order_id) WHERE payment_order_id IS NOT NULL;
CREATE INDEX reservations_guest ON reservations (guest_id, created_at DESC);

CREATE TYPE waitlist_status AS ENUM ('WAITING','OFFERED','FULFILLED','EXPIRED','CANCELLED');
CREATE TABLE waitlist_entries (
  id                     UUID PRIMARY KEY,
  room_type_id           BIGINT NOT NULL REFERENCES room_types(id),
  check_in               DATE NOT NULL,
  check_out              DATE NOT NULL,
  rooms                  INT NOT NULL,
  guest_id               TEXT NOT NULL,
  guest_name             TEXT NOT NULL,
  guest_email            TEXT,
  guest_phone            TEXT,
  status                 waitlist_status NOT NULL DEFAULT 'WAITING',
  offered_reservation_id UUID REFERENCES reservations(id),
  created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (guest_id, room_type_id, check_in, check_out)   -- no duplicate queue entries
);
CREATE INDEX waitlist_fifo ON waitlist_entries (room_type_id, created_at) WHERE status = 'WAITING';

CREATE TYPE refund_status AS ENUM ('PENDING','PROCESSING','SUCCEEDED','FAILED');
CREATE TABLE refunds (
  id              UUID PRIMARY KEY,
  reservation_id  UUID NOT NULL UNIQUE REFERENCES reservations(id),  -- one refund per reservation
  amount_paise    BIGINT NOT NULL CHECK (amount_paise >= 0),
  policy_name     TEXT NOT NULL,
  reason          TEXT NOT NULL,
  status          refund_status NOT NULL DEFAULT 'PENDING',
  psp_refund_id   TEXT,
  attempts        INT NOT NULL DEFAULT 0,
  next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_error      TEXT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Transactional outbox: events written in the SAME tx as the state change
CREATE TABLE outbox (
  id           BIGSERIAL PRIMARY KEY,
  event_type   TEXT NOT NULL,          -- reservation.held|confirmed|cancelled|expired, inventory.released, refund.*, waitlist.offered
  aggregate_id TEXT NOT NULL,
  payload      JSONB NOT NULL,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  published_at TIMESTAMPTZ,
  locked_until TIMESTAMPTZ,
  attempts     INT NOT NULL DEFAULT 0,
  last_error   TEXT
);
CREATE INDEX outbox_unpublished ON outbox (id) WHERE published_at IS NULL;

CREATE TYPE notif_status AS ENUM ('PENDING','SENDING','SENT','CANCELLED','FAILED');
CREATE TABLE scheduled_notifications (
  id                UUID PRIMARY KEY,
  reservation_id    UUID REFERENCES reservations(id),
  waitlist_entry_id UUID REFERENCES waitlist_entries(id),
  kind              TEXT NOT NULL,          -- see §8
  send_at           TIMESTAMPTZ NOT NULL,
  status            notif_status NOT NULL DEFAULT 'PENDING',
  locked_until      TIMESTAMPTZ,
  attempts          INT NOT NULL DEFAULT 0,
  last_error        TEXT,
  UNIQUE (reservation_id, kind)
);
CREATE INDEX notif_due ON scheduled_notifications (send_at) WHERE status IN ('PENDING','SENDING');

CREATE TABLE webhook_events (
  provider    TEXT NOT NULL,
  event_id    TEXT NOT NULL,             -- x-razorpay-event-id header
  received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (provider, event_id)
);
```

### The invariant check (`scripts/invariant_check.sql`)

Run this after every test and demo. It **must return 0 rows**:

```sql
WITH nights AS (
  SELECT r.room_type_id, r.check_in + i AS stay_date, r.rooms
  FROM reservations r
  CROSS JOIN LATERAL generate_series(0, (r.check_out - r.check_in) - 1) AS i
  WHERE r.status IN ('PENDING_PAYMENT','CONFIRMED')
)
SELECT ri.room_type_id, ri.stay_date, ri.total_inventory, ri.total_reserved,
       COALESCE(SUM(n.rooms), 0) AS actual_reserved
FROM room_inventory ri
LEFT JOIN nights n USING (room_type_id, stay_date)
GROUP BY ri.room_type_id, ri.stay_date, ri.total_inventory, ri.total_reserved
HAVING COALESCE(SUM(n.rooms), 0) <> ri.total_reserved
    OR COALESCE(SUM(n.rooms), 0) >  ri.total_inventory;
```

This query catches the "naive" double booking even when the CHECK constraint passes. After a lost update, `total_reserved = 1` while two reservations exist.

---

## 4. Redis distributed lock (`internal/lock`)

### Interface

```go
var (
    ErrNotAcquired = errors.New("lock: not acquired within wait time") // contention
    ErrUnavailable = errors.New("lock: backend unavailable")           // Redis down → fallback
    ErrLockLost    = errors.New("lock: lease no longer held")          // TTL expired under us
)

type AcquireOptions struct {
    TTL  time.Duration // lease length, default 5s
    Wait time.Duration // how long to keep retrying under contention, default 2s
}

type Locker interface {
    AcquireAll(ctx context.Context, keys []string, opt AcquireOptions) (Lease, error)
}

type Lease interface {
    Keys() []string
    Token() string
    Extend(ctx context.Context, ttl time.Duration) error // ErrLockLost if not owner
    Release(ctx context.Context) error                   // ErrLockLost if it already expired
}
```

### Key design

`lock:inv:{rt:42}:2026-12-24`. The `{rt:42}` **hash tag** puts every date of a room type in the same Redis Cluster slot, so multi-key Lua scripts work in cluster mode. Cover this in the blog.

### Lock granularity

There is one lock per `(room_type, night)`. Overlapping stays contend only on the nights they share. Bookings for other dates or room types never wait on each other.

### Token

128 bits from `crypto/rand`, hex-encoded. The token stops one holder from deleting another holder's lock.

### Lua scripts (all-or-nothing, so there are no partial holds and no deadlocks)

```lua
-- acquire_all.lua   KEYS = sorted lock keys, ARGV[1] = token, ARGV[2] = ttl_ms
for i = 1, #KEYS do
  if redis.call("EXISTS", KEYS[i]) == 1 then return 0 end
end
for i = 1, #KEYS do
  redis.call("SET", KEYS[i], ARGV[1], "PX", ARGV[2])
end
return 1
```

```lua
-- release_all.lua   returns number of keys actually released
local n = 0
for i = 1, #KEYS do
  if redis.call("GET", KEYS[i]) == ARGV[1] then
    redis.call("DEL", KEYS[i]); n = n + 1
  end
end
return n
```

```lua
-- extend_all.lua    ARGV[1] = token, ARGV[2] = ttl_ms ; returns 1 only if ALL still owned
for i = 1, #KEYS do
  if redis.call("GET", KEYS[i]) ~= ARGV[1] then return 0 end
end
for i = 1, #KEYS do redis.call("PEXPIRE", KEYS[i], ARGV[2]) end
return 1
```

For a single key, `AcquireAll` behaves the same as plain `SET key token NX PX ttl`. In the blog, show the single-key `SET NX PX` version first, then the multi-key generalization.

There is an alternative: acquire keys one at a time in sorted order and back off on failure. It works, but it holds partial locks, which costs latency. The Lua version is atomic.

### Acquire loop

```go
func (l *RedisLocker) AcquireAll(ctx context.Context, keys []string, opt AcquireOptions) (Lease, error) {
    if l.breaker.Open() { return nil, ErrUnavailable }
    keys = sortedCopy(keys)                // deterministic order
    token := randToken()
    deadline := l.clock.Now().Add(opt.Wait)
    backoff := 5 * time.Millisecond
    for {
        ok, err := l.acquireScript.Run(ctx, l.rdb, keys, token, opt.TTL.Milliseconds()).Int()
        if err != nil {
            l.breaker.Failure()
            return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
        }
        l.breaker.Success()
        if ok == 1 {
            metrics.LockAcquired.Inc()
            return &redisLease{keys: keys, token: token, acquiredAt: l.clock.Now(), ttl: opt.TTL, l: l}, nil
        }
        metrics.LockContention.Inc()
        if l.clock.Now().After(deadline) { return nil, ErrNotAcquired }
        sleep := jitter(backoff)           // full jitter: rand(0, backoff)
        select {
        case <-ctx.Done(): return nil, ctx.Err()
        case <-time.After(sleep):
        }
        backoff = min(backoff*2, 100*time.Millisecond)
    }
}
```

### Redis client settings

Use `DialTimeout: 200ms`, `ReadTimeout: 100ms`, `WriteTimeout: 100ms` and `PoolTimeout: 200ms`. With short timeouts, a dead Redis triggers the fallback within about 200ms instead of hanging requests.

### Circuit breaker (about 40 lines, hand-rolled)

After 3 consecutive Redis errors, the breaker opens for 10s. While it is open, `AcquireAll` returns `ErrUnavailable` immediately and the booking path uses optimistic locking. After 10s the breaker goes half-open and lets one probe request through.

### Release

Always call `lease.Release(context.WithoutCancel(ctx))` with a 500ms timeout, even if the request context was cancelled. If the release script frees fewer keys than the lease holds, the lease had expired: log a warning and increment `lock_lost_total`. Layer 2 still guarantees correctness.

### Watchdog (stretch)

A watchdog is a goroutine that calls `Extend` every TTL/3 until release. You probably don't need it, because the critical section takes about 5–20ms and the TTL is 5s. A better rule is to give the DB transaction a deadline of `TTL - 1s`, so the lock can't expire while DB work is still running. Discuss this trade-off in the blog.

---

## 5. Booking path: the critical section (`internal/booking`)

### Lock ordering rule (put it in a code comment and in the blog)

> **Global acquisition order: Redis slot locks (sorted by date) → reservation row → inventory rows (sorted by date).**
> Every code path (book, cancel, expire, waitlist promote, late-payment re-reserve) follows this order. Breaking it causes deadlocks between Redis and Postgres. Example: the reaper holds a reservation row while it waits on a Redis lock, and a canceller holds that Redis lock while it waits on the same reservation row.

### `Hold(ctx, req) (*Reservation, error)`, step by step

```
1.  Validate
    - check_in >= today in HOTEL timezone, check_out > check_in, nights <= 30, rooms 1..10
    - room_type exists → load price, hotel tz
2.  Idempotency pre-check
    - SELECT * FROM reservations WHERE guest_id=$1 AND idempotency_key=$2
    - found & request_hash equal → return it (HTTP 200, header Idempotent-Replayed: true)
    - found & hash differs        → ErrIdempotencyMismatch (422)
3.  dates := [check_in, check_out)   e.g. 24th, 25th
    keys  := lock:inv:{rt:42}:<date> for each
4.  lease, err := locker.AcquireAll(ctx, keys, {TTL: 5s, Wait: 2s})
      ErrUnavailable  → go to optimisticHold(ctx, req)  [metric booking_fallback_total++]
      ErrNotAcquired  → return ErrSlotBusy (409 + Retry-After: 1)
    defer lease.Release(...)
5.  txCtx := context.WithTimeout(ctx, TTL - 1s)        // DB work must finish before lease could expire
6.  BEGIN (READ COMMITTED)
    rows := SELECT stay_date, total_inventory, total_reserved, version
            FROM room_inventory
            WHERE room_type_id=$1 AND stay_date >= $2 AND stay_date < $3
            ORDER BY stay_date
    len(rows) != nights                           → ErrNotBookable (404: slot(s) not created)
    any(total_inventory - total_reserved < rooms) → ErrSoldOut (409, waitlist_eligible: true)
7.  Conditional bulk UPDATE (layer 2):
      UPDATE room_inventory ri
      SET total_reserved = ri.total_reserved + $3,
          version        = ri.version + 1,
          updated_at     = now()
      FROM unnest($2::date[], $4::bigint[]) AS u(stay_date, expected_version)
      WHERE ri.room_type_id = $1
        AND ri.stay_date    = u.stay_date
        AND ri.version      = u.expected_version
        AND ri.total_reserved + $3 <= ri.total_inventory;
    RowsAffected != nights → ROLLBACK, ErrVersionConflict
      (inside the lock path this means the lock was LOST; increment lock_lost_total
       and retry ONCE via the optimistic path)
8.  INSERT INTO reservations (... status='PENDING_PAYMENT', hold_expires_at=now()+HOLD_TTL,
                              amount_paise = price * nights * rooms ...)
      unique violation on (guest_id, idempotency_key) → ROLLBACK (this also undoes step 7),
      fetch the existing reservation, go to step 2's logic
9.  INSERT INTO outbox ('reservation.held', ...)
    INSERT INTO scheduled_notifications (kind='hold_expiring', send_at=hold_expires_at - 2m)
10. COMMIT
11. lease.Release()   ← release BEFORE calling the PSP. Never hold a lock across a third-party network call.
12. order, err := payment.CreateOrder(ctx, amount, receipt=reservation.id)
      ok  → UPDATE reservations SET payment_order_id=$1, payment_provider=$2 WHERE id=$3
      err → still return 201; client calls POST /v1/reservations/{id}/payment to retry order creation.
            The reaper frees the hold if payment never happens.
13. return reservation + payment info
```

### `optimisticHold`: the fallback when Redis is down

Steps 6–10 without the lock, wrapped in a retry loop:

```go
for attempt := 0; attempt < cfg.OptimisticMaxRetries; attempt++ {   // default 5
    res, err := s.holdTx(ctx, req)        // steps 6-10
    if !errors.Is(err, ErrVersionConflict) { return res, err }
    metrics.VersionConflicts.Inc()
    sleepJitter(ctx, 10*time.Millisecond << attempt)  // 10, 20, 40, 80, 160ms (full jitter)
}
return nil, ErrSlotBusy
```

Race on the last room: A and B both read `version=7, reserved=0, inventory=1`. A's UPDATE matches 1 row and commits. B's UPDATE matches 0 rows, so B retries, reads `version=8, reserved=1`, and gets **SOLD_OUT**.

### `naiveHold` (`BOOKING_STRATEGY=naive`, **demo only, never the default**)

Read `total_reserved`, then `time.Sleep(cfg.NaiveDelay)` (for example 50ms, to widen the race window), then `UPDATE ... SET total_reserved = $readValue + rooms` with no version check. This reproduces the lost update: two reservations, `total_reserved=1`, and the invariant query flags it. The CHECK constraint doesn't catch it, because each write on its own is valid. This is the opening section of the blog.

### Strategy selection (`BOOKING_STRATEGY`)

| Value | Behavior |
|---|---|
| `lock` (default) | Redis lock → conditional update; optimistic fallback if Redis is unavailable |
| `optimistic` | Version-counter retries only (benchmark baseline) |
| `naive` | Broken on purpose (demo) |

### Why the Redis lock at all, if the conditional UPDATE is already correct?

Be honest about this in the blog. Postgres row locks on the UPDATE already serialize writers. The Redis lock earns its place by:

- Shedding contention **before** it reaches the DB, so a flash sale doesn't pile up blocked transactions holding pool connections
- Avoiding wasted retries in the optimistic path under heavy contention
- Covering critical sections that span more than one store

Benchmark it (§13) and report what you actually measure.

---

## 6. Payments (`internal/payment`)

> **Order of work:** build `fake.go` first, because the whole system and the demo run on it. Razorpay in test mode comes second. When the Payments chapter ships, swap in a client for the payment orchestrator. Nothing in `booking/` changes.

```go
type Provider interface {
    Name() string
    CreateOrder(ctx context.Context, in CreateOrderInput) (Order, error)       // amount paise, currency, receipt=reservation id, notes
    VerifyPaymentSignature(orderID, paymentID, signature string) bool          // client-side checkout callback
    VerifyWebhook(rawBody []byte, signature string) bool
    ParseWebhook(rawBody []byte) (WebhookEvent, error)                         // normalized: PaymentCaptured, PaymentFailed, RefundProcessed, RefundFailed
    Refund(ctx context.Context, in RefundInput) (RefundResult, error)          // in.IdempotencyKey = our refund id
}
```

### `fake.go`

- Every call succeeds by default. A test flag can make calls fail.
- It signs its own webhooks with a dev secret.
- It has a dev-only endpoint, `POST /v1/dev/fake-pay/{order_id}`, that simulates a payment and fires the `payment.captured` webhook through the real webhook handler.

With this, the demo and CI need no Razorpay keys.

### Razorpay details

- **Order:** `client.Order.Create(map[string]any{"amount": paise, "currency": "INR", "receipt": resID, "notes": {...}}, nil)`. The receipt limit is 40 characters and a UUID is 36, so it fits. Enable auto-capture in the dashboard so `payment.captured` fires without a separate capture call.
- **Checkout signature:** `HMAC_SHA256(order_id + "|" + payment_id, key_secret)`, hex-encoded. Compare with `hmac.Equal` (constant time).
- **Webhook signature:** `HMAC_SHA256(raw_body, webhook_secret)` against the `X-Razorpay-Signature` header. You **must** verify the raw bytes, so read the body before any JSON decoding. Dedupe on the `X-Razorpay-Event-Id` header using the `webhook_events` table.
- **Events to handle:** `payment.captured` (or `order.paid`), `payment.failed`, `refund.processed`, `refund.failed`.
- **Refund:** `client.Payment.Refund(paymentID, amount, map{"receipt": refundID, "notes": ...}, nil)`.

### `Confirm(ctx, orderID, paymentID)`, reached from both the webhook and the client verify endpoint

```sql
UPDATE reservations
SET status='CONFIRMED', payment_id=$2, confirmed_at=now(), version=version+1, updated_at=now()
WHERE payment_order_id=$1 AND status='PENDING_PAYMENT'
RETURNING *;
```

In the same transaction:

- Write outbox `reservation.confirmed`.
- Cancel the `hold_expiring` notification.
- If `source='waitlist'`, mark the waitlist entry `FULFILLED`.

If the UPDATE matches 0 rows:

- **Status is already CONFIRMED:** no-op (duplicate webhook). Return 200.
- **Status is EXPIRED** (late payment): **re-reserve** through the normal locked path (lock → conditional update → `status='CONFIRMED'`).
  - Re-reserve succeeds → confirmed.
  - Sold out → create a full refund, bypassing the policy because the failure is ours. Write outbox `reservation.late_payment_refunded`, and notify the guest.

### Hold reaper (worker, every 15s)

```
ids := SELECT id FROM reservations
       WHERE status='PENDING_PAYMENT' AND hold_expires_at < now() - GRACE(60s)
       ORDER BY hold_expires_at LIMIT 100            -- no row lock here (lock-order rule!)
for each id:
   load reservation → keys → lease := AcquireAll (fallback: proceed without lock; the version check still applies)
   BEGIN
     UPDATE reservations SET status='EXPIRED', version=version+1
       WHERE id=$1 AND status='PENDING_PAYMENT' AND hold_expires_at < now() - GRACE
       RETURNING ...          → 0 rows = someone paid/cancelled meanwhile → skip
     UPDATE room_inventory SET total_reserved = total_reserved - $rooms, version = version+1
       WHERE room_type_id=$1 AND stay_date >= $2 AND stay_date < $3     → RowsAffected must == nights
     if waitlist_entry_id → UPDATE waitlist_entries SET status='EXPIRED' WHERE id=$1 AND status='OFFERED'
     outbox: reservation.expired, inventory.released{room_type_id, dates, rooms}
     cancel pending notifications
   COMMIT
```

The 60s grace period absorbs a payment that is in flight at the moment the hold expires.

---

## 7. Cancellation and refund policy hooks (`internal/refund`)

### Interface

```go
type RefundInput struct {
    Reservation domain.Reservation
    PaidPaise   int64
    CancelledAt time.Time
    CheckInAt   time.Time      // check_in date + hotel.checkin_time in hotel tz
    Params      json.RawMessage
}

type RefundDecision struct {
    AmountPaise int64
    Percent     int
    Reason      string          // shown to user + stored
}

var ErrCancellationNotAllowed = errors.New("cancellation not allowed by policy")

type Policy interface {
    Name() string
    Evaluate(ctx context.Context, in RefundInput) (RefundDecision, error) // may return ErrCancellationNotAllowed (veto hook)
}

type Registry struct{ m map[string]Factory }   // name → constructor(params) Policy
```

### Built-in policies

| Name | Behavior | Params |
|---|---|---|
| `full` | Always 100% | none |
| `none` | 0% (non-refundable rate) | none |
| `tiered` | Percentage depends on hours before check-in | `{"tiers":[{"min_hours":168,"percent":100},{"min_hours":48,"percent":50},{"min_hours":0,"percent":0}]}` |
| `no_after_checkin` | Wrapper: vetoes with `ErrCancellationNotAllowed` if `now >= CheckInAt`, otherwise delegates to the inner policy | `{"inner":{...}}` |
| `webhook` (stretch) | POSTs the input to an external URL with a timeout and uses the decision it returns. If the call fails, fall back to `none` or `full`; pick one and document it | `{"url":...}` |

Each room type sets its policy in `room_types.refund_policy` (JSONB), for example `{"name":"tiered","params":{...}}`.

Compute the amount with integer math: `amount * percent / 100`, floored. Table-test the boundaries: exactly 48h, 47h59m, and timezone edges.

### `Cancel(ctx, resID, guestID, reason)`

```
1. Load reservation (no lock) → 404 if missing, 403 if guest mismatch,
   409 INVALID_STATE unless status ∈ {PENDING_PAYMENT, CONFIRMED}
2. If CONFIRMED: decision := policy.Evaluate(...)   → ErrCancellationNotAllowed → 409 CANCELLATION_NOT_ALLOWED
   (evaluate BEFORE taking locks; it may make a network call in the webhook policy)
3. lease := AcquireAll(slot keys)  (fallback as usual)
4. BEGIN
   UPDATE reservations SET status='CANCELLED', cancelled_at=now(), version=version+1
     WHERE id=$1 AND status=$prevStatus AND version=$prevVersion RETURNING ...
     → 0 rows: state changed under us (paid/expired) → ROLLBACK, re-run from step 1 (max 2x)
   UPDATE room_inventory ... total_reserved - rooms ... (RowsAffected == nights)
   if CONFIRMED && decision.AmountPaise > 0: INSERT refunds (PENDING, amount, policy_name, reason)
   UPDATE scheduled_notifications SET status='CANCELLED' WHERE reservation_id=$1 AND status='PENDING'
   outbox: reservation.cancelled{refund_paise}, inventory.released{...}
   COMMIT
5. Return 200 {status: CANCELLED, refund: {amount_paise, percent, reason, status: PENDING}}
```

### Refund worker

1. Claim rows where `status IN ('PENDING','FAILED') AND attempts < 8 AND next_attempt_at <= now()`, using `FOR UPDATE SKIP LOCKED`.
2. Call `provider.Refund`, passing the refund id as the idempotency key and receipt.
3. On success, set the status to `PROCESSING` and store `psp_refund_id`. The `refund.processed` webhook later sets `SUCCEEDED` and enqueues the `refund_processed` notification.
4. On error, back off exponentially: `next_attempt_at = now() + 2^attempts min`.

---

## 8. Notifications and reminders (interface only for now)

> **Status update:** this section was written before the Month 5 notification system existed. It now exists ([notification-system-go](../../notification-system-go)), so the chapter also builds `notify/http.go` on its `pkg/client` SDK and sets `NOTIFIER=http` in compose. The interface, the scheduling pipeline and the worker below are unchanged. What does change (SMS instead of WhatsApp, a payload frozen at enqueue time, hotel-local timestamps, the data each template requires) is in [IMPLEMENTATION_PLAN.md](IMPLEMENTATION_PLAN.md), A10–A12.

### Types and interface (`internal/notify/notifier.go`)

```go
// The contract your future notification system must satisfy.
type Channel string
const (
    ChannelEmail    Channel = "email"
    ChannelWhatsApp Channel = "whatsapp"
    ChannelPush     Channel = "push"
)

type Kind string
const (
    KindBookingHeld         Kind = "booking_held"
    KindHoldExpiring        Kind = "hold_expiring"
    KindHoldExpired         Kind = "hold_expired"
    KindBookingConfirmed    Kind = "booking_confirmed"
    KindCheckinReminder     Kind = "checkin_reminder"
    KindBookingCancelled    Kind = "booking_cancelled"
    KindRefundProcessed     Kind = "refund_processed"
    KindWaitlistJoined      Kind = "waitlist_joined"
    KindWaitlistOffer       Kind = "waitlist_offer"
    KindLatePaymentRefunded Kind = "late_payment_refunded"
)

type Recipient struct {
    UserID string
    Name   string
    Email  string
    Phone  string // E.164
}

type Notification struct {
    IdempotencyKey string         // = scheduled_notifications.id
    Kind           Kind
    Channels       []Channel
    To             Recipient
    Data           map[string]any // reservation_id, dates, amount_paise, pay_link, deadline...
}

type Notifier interface {
    Send(ctx context.Context, n Notification) error
}

// ErrPermanent: the worker marks the row FAILED and stops retrying (e.g. invalid phone number).
// Any other error is retried with backoff.
var ErrPermanent = errors.New("notify: permanent failure")
```

### Implementations

| File | Status | Purpose |
|---|---|---|
| `notify/log.go` | **Build now** (default) | Logs the notification as structured slog JSON (`kind`, `to`, `channels`, `data`, `idempotency_key`). This is how the demo shows that reminders fired. |
| `notify/recording.go` | **Build now** | Keeps sent notifications in memory under a mutex. Tests use it to assert, for example, "the waitlist offer was sent to guest B exactly once." |
| `notify/http.go` | **Later** | Adapter to your notification system. Don't write it yet. |

### Notification kinds

| Kind | Trigger | `send_at` | Channels |
|---|---|---|---|
| `booking_held` | outbox `reservation.held` | now | email, WhatsApp (with pay link) |
| `hold_expiring` | scheduled when the hold is created | `hold_expires_at - 2m` | WhatsApp, push |
| `hold_expired` | outbox `reservation.expired` | now | email |
| `booking_confirmed` | outbox `reservation.confirmed` | now | email, WhatsApp |
| `checkin_reminder` | scheduled on confirm | `CheckInAt - 24h` (hotel tz); skipped if that time has passed | WhatsApp, push |
| `booking_cancelled` | outbox `reservation.cancelled` | now | email (includes refund amount) |
| `refund_processed` | webhook `refund.processed` | now | email |
| `waitlist_joined` | join API | now | email |
| `waitlist_offer` | waitlist promotion | now | WhatsApp, email, push (urgent, includes deadline) |
| `late_payment_refunded` | late-payment sold-out path | now | email |

### Reminder worker (every 5s)

The claim pattern is safe across multiple worker replicas:

```sql
UPDATE scheduled_notifications
SET status='SENDING', locked_until=now()+interval '30 seconds', attempts=attempts+1
WHERE id IN (
  SELECT id FROM scheduled_notifications
  WHERE (status='PENDING' AND send_at <= now())
     OR (status='SENDING' AND locked_until < now())        -- crashed worker recovery
  ORDER BY send_at LIMIT 50
  FOR UPDATE SKIP LOCKED)
RETURNING *;
```

1. Before sending, check that the reservation is still in the expected state. Don't send a check-in reminder for a cancelled booking.
2. Call `notifier.Send`.
3. Set the row to `SENT`. On a retryable error, put it back to `PENDING` with backoff. On `ErrPermanent`, or after 5 attempts, set it to `FAILED`.

Delivery is at-least-once. The idempotency key lets the future notification system dedupe.

### Visibility without a real notification system

Add `GET /v1/reservations/{id}/notifications` (admin key). It returns the `scheduled_notifications` rows for one reservation: kind, `send_at`, status and attempts. The waitlist and reminder demos show "offer sent to guest B at 12:04" here, not on a phone.

### These types are the spec for your notification system

When you build the Month 5 chapter, its API must support:

- Idempotency keys, because this service retries.
- Multiple channels per message.
- Templates selected by `Kind`.
- A distinction between permanent and retryable errors.

---

## 9. Outbox dispatcher (`internal/outbox`)

The dispatcher uses the same claim pattern as §8, over the `outbox` table ordered by `id`. Each event type maps to a list of handlers, and **every handler must be idempotent**:

| Event | Handlers |
|---|---|
| `reservation.held` | enqueue `booking_held` |
| `reservation.confirmed` | enqueue `booking_confirmed`; schedule `checkin_reminder` (the unique `(reservation_id, kind)` makes this idempotent) |
| `reservation.cancelled` | enqueue `booking_cancelled` |
| `reservation.expired` | enqueue `hold_expired` |
| `inventory.released` | **waitlist promoter** |
| `waitlist.offered` | enqueue `waitlist_offer` |

"Enqueue" means insert a `scheduled_notifications` row with `send_at = now()`. The reminder worker delivers it through the configured `Notifier`.

Set `published_at` only after all handlers succeed. On failure, back off: `locked_until = now() + 2^attempts s`.

Optional, later: also publish events to your Month 6 message queue.

---

## 10. Waitlist with automatic assignment (`internal/waitlist`)

### Join

`POST /v1/waitlist` is allowed only if the requested range is currently unavailable. Otherwise it returns 409 `AVAILABLE_BOOK_DIRECTLY`. The unique constraint blocks duplicate entries.

### Promotion on `inventory.released{room_type_id, dates[], rooms}`

```
entries := SELECT * FROM waitlist_entries
           WHERE room_type_id=$1 AND status='WAITING'
             AND check_in < $maxReleasedDate + 1 AND check_out > $minReleasedDate   -- overlaps freed nights
           ORDER BY created_at
           LIMIT 20
for e in entries:
    res, err := booking.Hold(ctx, HoldRequest{
        from e, IdempotencyKey: "waitlist:" + e.ID,      // redelivered event → same hold, never two
        HoldTTL: cfg.WaitlistOfferTTL (30m), Source: "waitlist", WaitlistEntryID: e.ID })
    switch {
    case errors.Is(err, ErrSoldOut): continue           // their full range isn't free; try next (first-fit)
    case err != nil: return err                         // retry whole event later
    }
    UPDATE waitlist_entries SET status='OFFERED', offered_reservation_id=res.ID
      WHERE id=e.ID AND status='WAITING'
    outbox: waitlist.offered
    if no inventory left on released dates: break
```

### Fairness decision (document it)

Strict FIFO causes **head-of-line blocking**: entry #1 wants 3 nights, only 1 night freed up, so nobody gets anything. Use **FIFO first-fit** instead: walk the queue in order and give the room to the first entry whose *entire* range is now free. Write this up as an explicit trade-off.

### The chain

1. The offered guest doesn't pay, so the hold expires.
2. The reaper emits `inventory.released` and marks the entry `EXPIRED`.
3. The next entry gets an offer.

The hold mechanics drive the whole chain, so there is nothing extra to build.

### Safety net

- A periodic sweep every 5 minutes runs promotion for any room type that has `WAITING` entries and free inventory. It catches admin inventory increases and missed events.
- An admin `PATCH` that raises inventory also emits `inventory.released`.

### Optional

`WAITLIST_MODE=auto_confirm` (for pay-at-hotel or zero-price bookings) creates the reservation directly as `CONFIRMED`.

---

## 11. REST API

Conventions:

- JSON request and response bodies.
- `X-User-ID` header as a stub for guest auth; `X-Admin-Key` for admin routes.
- `Idempotency-Key` is **required** on `POST /v1/reservations`.
- `X-Request-ID` is propagated into logs.
- 10s server-side timeout per request.

### Admin

| Method | Path | Body / notes |
|---|---|---|
| POST | `/v1/hotels` | `{name, timezone, checkin_time}` |
| POST | `/v1/hotels/{hotelID}/room-types` | `{name, price_paise, refund_policy}` |
| **POST** | **`/v1/room-types/{id}/slots`** | **Create slot.** See below. |
| PATCH | `/v1/room-types/{id}/slots/{date}` | `{total_inventory}`. 409 if below reserved. Emits `inventory.released` if increased. |
| GET | `/v1/reservations/{id}/notifications` | Notification rows for a reservation (debug and demo) |

**Create slot** takes `{from:"2026-12-01", to:"2026-12-31", total_inventory: 5}` and bulk-upserts:

```sql
INSERT ... ON CONFLICT (room_type_id, stay_date)
DO UPDATE SET total_inventory = EXCLUDED.total_inventory
WHERE room_inventory.total_reserved <= EXCLUDED.total_inventory
```

The response reports any dates skipped because reserved was greater than the new total. The endpoint takes the slot locks.

### Guest

| Method | Path | Notes |
|---|---|---|
| **GET** | **`/v1/hotels/{id}/availability?check_in=&check_out=&rooms=1`** | Per room type: `available` is the minimum over all nights of `(inventory - reserved)`, plus a per-night breakdown and the total price. Read directly from Postgres. |
| **POST** | **`/v1/reservations`** | **Book slot.** Returns 201 with the hold and payment info. |
| GET | `/v1/reservations/{id}` | |
| GET | `/v1/reservations` | Lists reservations for the `X-User-ID` |
| POST | `/v1/reservations/{id}/payment` | Creates (or re-creates) the PSP order if step 12 failed |
| POST | `/v1/reservations/{id}/payment/verify` | `{razorpay_payment_id, razorpay_order_id, razorpay_signature}` → Confirm |
| **POST** | **`/v1/reservations/{id}/cancel`** | **Cancel booking.** `{reason}`; returns the refund decision. |
| POST | `/v1/waitlist` | Join |
| GET | `/v1/waitlist/{id}` | |
| DELETE | `/v1/waitlist/{id}` | Leave |
| POST | `/v1/webhooks/razorpay` | Raw body, signature check, dedupe. Persists the event, then returns 200 quickly. |
| POST | `/v1/dev/fake-pay/{order_id}` | Dev only (fake provider). Simulates a payment and fires the webhook. |
| GET | `/healthz`, `/readyz`, `/metrics` | `/readyz` checks PG and Redis. Redis down means degraded, not unready. |

### Book example

```http
POST /v1/reservations
Idempotency-Key: 01J9Z8...
X-User-ID: u_123

{"room_type_id":42,"check_in":"2026-12-24","check_out":"2026-12-26","rooms":1,
 "guest":{"name":"Test Guest","email":"guest@example.com","phone":"+919999999999"}}
```

```http
201 Created
{"id":"0193...","status":"PENDING_PAYMENT","hold_expires_at":"2026-11-16T12:10:00Z",
 "amount_paise":1200000,"currency":"INR",
 "payment":{"provider":"fake","order_id":"order_Nx..."}}
```

```http
409 Conflict
{"error":{"code":"SOLD_OUT","message":"No availability for 2026-12-24","waitlist_eligible":true}}
```

### Availability example

```json
GET /v1/hotels/7/availability?check_in=2026-12-24&check_out=2026-12-26

{"room_types":[{"id":42,"name":"Deluxe","available":0,"total_price_paise":1200000,
  "nights":[{"date":"2026-12-24","available":0},{"date":"2026-12-25","available":2}]}]}
```

### Error codes

| Code | HTTP |
|---|---|
| `VALIDATION_FAILED`, `IDEMPOTENCY_KEY_REQUIRED`, `INVALID_SIGNATURE` | 400 |
| `FORBIDDEN` | 403 |
| `NOT_FOUND`, `NOT_BOOKABLE` | 404 |
| `SOLD_OUT`, `INVALID_STATE`, `CANCELLATION_NOT_ALLOWED`, `AVAILABLE_BOOK_DIRECTLY` | 409 |
| `SLOT_BUSY` | 409 + `Retry-After: 1` |
| `IDEMPOTENCY_MISMATCH` | 422 |
| `INTERNAL` | 500 |

Map all errors in one place (`httpapi/errors.go`) using `errors.Is`.

---

## 12. Config (env vars)

```
HTTP_ADDR=:8080                   ROLE=api|worker|all
DATABASE_URL=postgres://...       DB_MAX_CONNS=20
REDIS_ADDR=redis:6379
BOOKING_STRATEGY=lock             # lock|optimistic|naive
LOCK_TTL=5s  LOCK_WAIT=2s
OPTIMISTIC_MAX_RETRIES=5
NAIVE_DELAY=50ms
HOLD_TTL=10m  HOLD_GRACE=60s
WAITLIST_OFFER_TTL=30m  WAITLIST_MODE=hold
PAYMENT_PROVIDER=fake             # fake|razorpay
RAZORPAY_KEY_ID= RAZORPAY_KEY_SECRET= RAZORPAY_WEBHOOK_SECRET=
FAKE_WEBHOOK_SECRET=dev-secret
NOTIFIER=log                      # only "log" for now; "http" added with the notification system
ADMIN_API_KEY=
ENABLE_DEV_ENDPOINTS=true
CHAOS_PAUSE_AFTER_LOCK=0s         # test hook: sleep after acquiring lock (simulated GC pause)
```

Deferred until the notification system exists: `NOTIFY_BASE_URL`, `NOTIFY_API_KEY`.

---

## 13. Testing strategy

Use testcontainers for real Postgres 17 and Redis 7. Run everything with `go test -race ./...`.

### Unit tests

- Night expansion, hotel-timezone "today", `CheckInAt` computation
- Refund policies (table tests at the boundaries)
- State transition validation
- HMAC verification against known vectors
- Error mapping
- Circuit breaker state transitions

### Lock tests (real Redis)

1. **Mutual exclusion:** 100 goroutines each acquire, increment a plain shared `int` with a `runtime.Gosched()` in the middle, then release. The final value must be 100, and the race detector must flag nothing.
2. **Only the owner can release:** A acquires. B's release with a different token releases 0 keys.
3. **TTL expiry:** acquire with a 100ms TTL and sleep 150ms. B acquires, and A's release returns `ErrLockLost`.
4. **Multi-key is all-or-nothing:** while `{d2}` is held, acquiring `{d1,d2,d3}` fails and leaves `d1` and `d3` unset.
5. **Extend:** works for the owner and fails after expiry.
6. **Redis down:** stop the container and assert `ErrUnavailable` within 300ms. Then check the breaker opens, goes half-open, and recovers.

### Concurrency integration tests (the important ones)

Run each against three setups: `lock`, `optimistic`, and `lock` with Redis killed.

| Test | Setup | Assert |
|---|---|---|
| Last room | inventory=1, 200 goroutines released together by one barrier (`close(start)`) | exactly 1 success, 199 `SOLD_OUT`/`SLOT_BUSY`, invariant query returns 0 rows |
| N rooms | inventory=10, 500 goroutines | exactly 10 successes |
| Overlapping stays | inventory=2 over 7 nights, 300 goroutines with random sub-ranges and 1–2 rooms each | invariant holds; no night over capacity |
| Idempotent retry | same key, same body, 50 concurrent | 1 reservation, 50 identical responses |
| Idempotency mismatch | same key, different body | 422 |
| Book vs cancel vs expire storm | mixed operations for 10s | invariant holds |
| **Naive is broken** | `naive` + 50 concurrent + inventory=1 | **the invariant query returns more than 0 rows**. This proves the other tests can actually fail. |
| **Stale lock holder** | `CHAOS_PAUSE_AFTER_LOCK=6s` (longer than the TTL) on request A; B books normally | B succeeds. A's conditional update hits `ErrVersionConflict`, the optimistic retry follows, and A gets `SOLD_OUT`. `lock_lost_total == 1` |

### Flow tests (with `RecordingNotifier` + `fake` payment provider)

- Hold → webhook confirm → `checkin_reminder` scheduled; `booking_held` and `booking_confirmed` recorded.
- Hold → expire → waitlist offer → pay → `FULFILLED`. `waitlist_offer` is recorded **exactly once**, for the right guest.
- Late payment after expiry: if the room is free, the booking is confirmed; if it's taken, a full refund is created and `late_payment_refunded` is recorded.
- A duplicate webhook is a no-op.
- Cancel → refund row → worker → `refund.processed` → `SUCCEEDED`, and `refund_processed` is recorded.
- Cancel after check-in returns 409.
- A cancelled reservation has no `checkin_reminder` sent.
- Claiming the same notification row twice delivers it once (row claiming plus idempotency key). This pins down the at-least-once behaviour the real notification system must handle.

### Benchmark (`cmd/racer --bench`): numbers for the blog

Matrix:

- **Strategy:** lock, optimistic, pure conditional UPDATE
- **Contention:** 1 hot slot, 10 slots, 1000 slots
- **Concurrency:** 50, 200, 1000

Record p50/p99 latency, throughput, DB transactions per success, and retries per success, then plot them. Report what you measure; don't assume the lock wins.

---

## 14. Docker and the demo

### `deploy/docker-compose.yml`

- `postgres:17` with a healthcheck
- `redis:7`
- `migrate`: a one-shot container that runs `api migrate up`
- `api` × **3 replicas** (`deploy.replicas: 3`). With 3 replicas the lock is genuinely *distributed*; a single process could just use a mutex.
- `worker` × 2, to prove the `SKIP LOCKED` claims are safe
- `nginx` doing round-robin to the API replicas on port 8080
- `prometheus` (optional), plus Grafana with one dashboard (stretch)

There is no notification service in compose yet. Notifications go to the logs.

**Dockerfile:** multi-stage, `golang:1.25` → `gcr.io/distroless/static`, `CGO_ENABLED=0`, `-trimpath -ldflags="-s -w"`.

### `cmd/racer`: the demo

```
$ make demo
→ seeds hotel "Demo Inn", room type "Deluxe", 1 room on 2026-12-24
→ fires 2 (or --n 500) requests simultaneously through nginx → 3 replicas
   (all goroutines block on a shared channel, then close(start))

  REQUEST  REPLICA   STATUS  RESULT        LATENCY
  #1       api-2     201     HELD          14ms
  #2       api-1     409     SOLD_OUT      19ms
  ─────────────────────────────────────────────────
  successes: 1   sold_out: 1   errors: 0
  invariant check: ✅ 0 violations
```

The replica name comes from an `X-Served-By` response header.

### Make targets

| Target | What it shows |
|---|---|
| `make demo` | Two simultaneous requests; exactly one wins |
| `make demo-storm` | 500 requests for 10 rooms; exactly 10 win |
| `make demo-naive` | `BOOKING_STRATEGY=naive`: you **see double bookings**, and the invariant check fails in red |
| `make demo-redis-down` | `docker compose stop redis` mid-storm: `booking_fallback_total` rises and there are still 0 violations |
| `make demo-gc-pause` | The lock expires under a paused holder and the version check rejects the stale write. **This is the blog's main moment.** |
| `make demo-waitlist` | Book the last room, waitlist guest B, cancel A, and B's offer appears in the logs and on the notifications endpoint |

Record a GIF or asciinema of `demo-naive` next to `demo` for the README and the blog.

### Metrics (Prometheus)

- `booking_attempts_total{strategy,result}`
- `lock_acquire_seconds` (histogram)
- `lock_contention_total`
- `lock_lost_total`
- `booking_fallback_total`
- `version_conflicts_total`
- `holds_expired_total`
- `waitlist_promotions_total`
- `outbox_lag_seconds`
- `notifications_dispatched_total{kind,result}`
- `refunds_total{status}`
- `http_request_duration_seconds{route,code}`

### Logging

slog JSON with `request_id`, `reservation_id`, `strategy`, `lock_token` (first 8 characters) and `replica`.

### Shutdown

1. `signal.NotifyContext` catches the signal.
2. `srv.Shutdown(15s)` drains HTTP requests.
3. Workers stop claiming new rows and finish in-flight work.
4. Close the pools.

---

## 15. Seven-day schedule

| Day | Build | Done when |
|---|---|---|
| **1** | Scaffold, config, slog, compose (pg, redis), migrations, hotels/room-types/**create slots**/**availability** APIs, error mapping | `curl` creates slots and reads availability in compose |
| **2** | `internal/lock` (Lua acquire/release/extend, breaker) and its tests; booking `Hold` on the lock path with the conditional UPDATE; idempotency | Lock tests pass with `-race`; a single booking works |
| **3** | Optimistic fallback, naive strategy, invariant SQL, **all concurrency tests**, `cmd/racer`, 3 replicas behind nginx | **`make demo` and `make demo-naive` work. The core deliverable is done; everything after this is features.** |
| **4** | `payment.Provider` + **fake provider** + dev fake-pay endpoint; webhook handler (signature, dedupe); Confirm; hold reaper; late-payment path. Razorpay test mode if there's time. | Hold → fake pay → confirmed; an unpaid hold expires and its inventory comes back |
| **5** | Outbox dispatcher, **cancel**, refund policy registry and policies, refund worker, refund webhooks | Cancelling 3 days out on a tiered policy creates a 50% refund row that reaches `SUCCEEDED` |
| **6** | `notify` types, `LogNotifier`, `RecordingNotifier`, reminder scheduler and worker, all notification kinds, notifications debug endpoint; **waitlist** join/leave/promote and sweep | A cancellation triggers an automatic offer to the next waitlisted guest, a `waitlist_offer` line appears in the logs, and the notifications endpoint shows it as `SENT` |
| **7** | Chaos demos (redis-down, gc-pause), benchmark matrix, metrics, README (architecture diagram, how to run, demo GIF), **blog post** | Repo public, blog drafted |

Day 6 is lighter than it would be with a real notification integration. Spend the spare time on Day 7's chaos demos and the benchmark.

### Cut list if you fall behind (cut from the top)

1. Webhook refund policy
2. Lease watchdog
3. Grafana
4. Real Razorpay: ship with `fake` and add real keys in the Payments chapter
5. Waitlist `auto_confirm` mode
6. Benchmark matrix: shrink it to 1 hot slot × 3 strategies

**Never cut:** the concurrency tests, the invariant check, `demo-naive`, `demo-gc-pause`.

### Later (once those systems exist)

- [ ] `notify/http.go`: adapter to the Month 5 notification system, then set `NOTIFIER=http`
- [ ] Replace the direct Razorpay provider with a client for the payment orchestrator (Payments chapter)
- [ ] Optional: publish outbox events to the Month 6 message queue

---

## 16. Blog post outline

**"Distributed Locks in Practice: What Actually Stops a Double Booking"**

1. **The demo:** a GIF of two requests and one winner, then the naive version double-booking.
2. **The lost update:** read-modify-write, and why the CHECK constraint doesn't catch it.
3. **`SET key token NX PX ttl`:** why each part matters. NX gives exclusivity, PX protects against a crashed holder, the token stops you deleting someone else's lock, and Lua makes check-then-delete atomic.
4. **Multi-night bookings:** locking several keys, all-or-nothing Lua, hash tags for Redis Cluster, deadlocks and lock ordering.
5. **The lock lies:** GC pauses, TTL expiry, and Redis failover losing a lock through async replication. Kleppmann's "How to do distributed locking" vs. antirez's Redlock reply, and why this project doesn't use Redlock.
6. **Fencing tokens and version counters:** the database as the arbiter. Show the `demo-gc-pause` output.
7. **When Redis dies:** the circuit breaker, the optimistic fallback, and the numbers.
8. **Benchmarks:** lock vs. optimistic vs. a bare conditional UPDATE under contention, with honest results.
9. **Everything around the lock:** holds with a TTL, the reaper, late payments, waitlist chains, the outbox.
10. **Takeaways:** use the lock for efficiency and the DB for correctness; lock ordering rules.

---

## 17. Edge cases checklist

- [ ] `check_in` is today in IST but already tomorrow in UTC: use hotel timezone everywhere and store `DATE`
- [ ] Client times out after commit, then retries with the same Idempotency-Key: it gets the same reservation
- [ ] Two identical retries run at the same moment: unique violation, rollback (inventory change undone), return the existing reservation
- [ ] Request context is cancelled: the lock is still released (`context.WithoutCancel`)
- [ ] Lock expires before commit: version conflict, `lock_lost_total` increments, booking stays correct
- [ ] Redis is slow but not down: short timeouts plus the breaker
- [ ] PSP order creation fails after the hold: return 201 anyway; there's a retry endpoint, and the reaper is the backstop
- [ ] Payment arrives in the grace window, after it, or twice
- [ ] Webhook arrives before or after the client verify call: both go through the same idempotent Confirm
- [ ] Cancel races with expiry or payment: conditional UPDATE on `status + version`, retry from the top
- [ ] Admin lowers inventory below reserved: 409
- [ ] Admin raises inventory: waitlist promotion runs
- [ ] Waitlisted guest already holds a reservation for overlapping dates: skip them (optional rule)
- [ ] Check-in reminder time has already passed at booking (last-minute booking): don't schedule it
- [ ] Notification for a reservation whose state changed since it was scheduled: recheck before sending
- [ ] Stay of 31 nights, or 0 rooms: 400
- [ ] Money: int64 paise only; refunds round down (floor); never refund more than was paid

---

## 18. Deliverables

- [ ] Public repo with a README: architecture diagram, `make demo` quickstart, demo GIF
- [ ] All APIs in §11, including create slot, book, cancel and availability
- [ ] Redis `SET NX PX` locks with Lua release and extend, plus multi-key acquisition
- [ ] Optimistic version fallback, used automatically when Redis is down
- [ ] Atomic conditional inventory update plus the DB CHECK constraint
- [ ] Holds with an expiry reaper
- [ ] `payment.Provider` with a fake provider (and Razorpay in test mode if there's time)
- [ ] Refund policy registry with at least 4 policies
- [ ] Waitlist with automatic offers and chained expiry
- [ ] Reminders scheduled and dispatched through a pluggable `Notifier` (log for now; real delivery once the notification system ships)
- [ ] Concurrency, chaos and flow tests passing under `-race`; invariant check in CI
- [ ] Benchmark numbers
- [ ] Blog post
