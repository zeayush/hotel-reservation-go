# Hotel Reservation System: implementation plan

**Go · PostgreSQL · Redis · Docker.** This is the only plan document. It replaces the old PLAN.md (Dec 10) and the old A1–A15 amendments; both are in git history (`0abee85`, `5859300`).

## Contents

1. [Sources and goal](#1-sources-and-goal)
2. [Scope: what is built, and where each feature comes from](#2-scope)
3. [Architecture](#3-architecture)
4. [Data model](#4-data-model)
5. [Concurrency: why a room is never double-booked](#5-concurrency)
6. [Flows](#6-flows)
7. [Background jobs](#7-background-jobs)
8. [Inventory cache and CDC](#8-inventory-cache-and-cdc)
9. [Sharding by hotel](#9-sharding-by-hotel)
10. [REST API](#10-rest-api)
11. [Configuration](#11-configuration)
12. [Testing](#12-testing)
13. [Demo](#13-demo)
14. [Build order](#14-build-order)
15. [Repository tree](#15-repository-tree)
16. [Conventions](#16-conventions)
17. [Edge cases](#17-edge-cases)
18. [Blog post outline](#18-blog-post-outline)
19. [Later](#19-later)

---

## 1. Sources and goal

Two sources decide what gets built:

- **[Book]** *System Design Interview* Vol 2 (Alex Xu), ch. 7, "Hotel Reservation System".
- **[Curriculum]** `9_Month_Implementation_Plan.docx`, Month 9 · Week 4.

**Goal (curriculum):** a reservation system that never double-books. The demo: two simultaneous requests for the last room, and only one succeeds. Blog post on distributed locks in practice.

**Deliverables (curriculum):** a GitHub repo, a concurrent-booking stress test that shows zero duplicates, and an architecture blog post.

Anything in neither source is left out. The one exception is tagged **[Needed]**: something a Book or Curriculum feature can't work correctly without. Each one says why.

---

## 2. Scope

### 2.1 Built

| # | Feature | Source | Notes |
|---|---|---|---|
| F1 | Reserve by **room type**, not a specific room; room numbers are assigned at check-in | Book | |
| F2 | Inventory: one row per (room type, night), with `total_inventory` and `total_reserved` | Book | The curriculum's "slot". |
| F3 | Inventory window pre-filled 2 years ahead by a daily job | Book | New dates take the room type's count of available rooms. |
| F4 | Create slot: set inventory for a date range | Curriculum | Also how admins take rooms out for maintenance (book: "minus rooms under maintenance"). |
| F5 | Availability for a hotel and a stay | Curriculum | Per room type, with a per-night breakdown and the total price. |
| F6 | **Overbooking**, 10% by default | Book | `reserved ≤ floor(inventory × 110%)`, enforced by the CHECK constraint. |
| F7 | **Per-date rates** | Book | The book's `room_type_rate`. A date with no rate costs the room type's base price. |
| F8 | Admin: create, read, update and delete hotels, room types and **rooms** | Book | Soft delete. Rooms are the book's `room` table: number, floor, available. |
| F9 | Book a room: `POST /v1/reservations` with an **idempotency key** | Book + Curriculum | A retry gets the original reservation back, never a second one. |
| F10 | Reservation statuses **PENDING → PAID / REJECTED / CANCELED; PAID → REFUNDED** | Book | |
| F11 | **Distributed lock per slot**: Redis `SET NX` with a TTL | Curriculum | All of a stay's nights at once, or none. |
| F12 | **Optimistic locking** with a version counter, used as the fallback when Redis is down | Book + Curriculum | The book recommends it; the curriculum makes it the fallback. |
| F13 | Atomic inventory update: a conditional `UPDATE` plus the `CHECK` constraint | Book + Curriculum | The curriculum's "atomic decrement". |
| F14 | Payments behind a `payment.Provider` interface, with a **fake provider** only | Book | The book's Payment service. No real payment gateway: the curriculum's Payments chapter (Month 9, final days) plugs its orchestrator into the same interface later. |
| F15 | Payment marks a reservation PAID, or REJECTED when it fails | Book | The client reports a payment id; the server asks the provider for that payment's status. No webhooks. |
| F16 | Cancel: `DELETE /v1/reservations/{id}` | Book + Curriculum | |
| F17 | **Refund policy hooks**: a policy per room type, with a veto | Curriculum | Policies: `full`, `none`, `tiered`, `no_after_checkin`. |
| F18 | Hotel staff cancel and refund in full | Book | Admin route. |
| F19 | **Waitlist with automatic assignment** when a room frees up | Curriculum | FIFO first-fit; the offer is a hold the guest must pay for. |
| F20 | **Automated reminders** through notification-system-go | Curriculum | Pay-now reminder and check-in reminder, plus confirmation, cancellation and waitlist messages. |
| F21 | **Redis inventory cache** for availability reads, kept in sync by **CDC (Debezium)** | Book | The booking path always checks Postgres. |
| F22 | **Sharding by `hotel_id`** | Book | `hotel_id % N`. Development runs N = 2. |
| F23 | Archive old reservations | Book | Mentioned in the book; a nightly move to an archive table. |
| F24 | One database for reservations and inventory; no 2PC and no Saga | Book | The book's "pragmatic" choice: one transaction does both. |
| F25 | Racer demo: N simultaneous requests, then the invariant check | Curriculum | The headline demo. |
| F26 | Concurrency stress tests and the invariant check | Curriculum | The "zero duplicates" deliverable. |
| F27 | README with an architecture diagram, and the blog post | Curriculum | |

### 2.2 Needed by the features above

| # | What | Why it can't be left out |
|---|---|---|
| N1 | An unpaid PENDING reservation is canceled after `HOLD_TTL` (10 min, plus 60s grace) | The book holds inventory while a reservation is PENDING. Without expiry, a guest who never pays holds the room forever. A waitlist offer (F19) also has to lapse. |
| N2 | A retry that races its original waits for it and gets the same reservation (the old A1) | Without it, the idempotency key (F9) answers `SOLD_OUT` to the guest for the room their first request just took. |
| N3 | Fixed lock order: Redis slot locks → reservation row → inventory rows → waitlist row | Breaking the order deadlocks Redis against Postgres. |
| N4 | A payment captured after the reservation stopped being PENDING is refunded in full | Otherwise the guest is charged and has no booking (F14, F15). |
| N5 | A refund that the provider failed is retried by the background job | Otherwise a canceled guest can be owed money forever (F17). |
| N6 | The waitlist offer and its hold commit in one transaction (the old A9) | A crash between the two leaves an entry WAITING while its hold exists. |
| N7 | The hotel keeps its own reminder table and re-checks the reservation before sending | notification-system-go can schedule a send but can't cancel a single one. Without this, a canceled booking still gets its check-in reminder (F20). |
| N8 | The notification body is stored when it's queued (the old A10) | notification-system-go rejects a retry whose body differs from the first send under the same idempotency key. |
| N9 | Dates in the hotel's timezone | "Today" in an IST hotel is not "today" in UTC. |
| N10 | HTTP server timeouts and request IDs (the old A15) | Basic hygiene for any server. Already built. |

### 2.3 Removed

Neither the book nor the curriculum asks for these, so they're out. "PLAN.md" means your Dec 10 plan; "A-n" means my Dec 23 amendments.

| Removed | From |
|---|---|
| Circuit breaker on Redis | PLAN.md §4 |
| `BOOKING_STRATEGY` switch, and the naive strategy with `demo-naive` | PLAN.md §5 |
| GC-pause chaos demo, `X-Chaos-Pause`, and the transaction deadline guard `LOCK_TX_GUARD` | PLAN.md §4, §5, §14; A2 |
| nginx in front of 3 API replicas; 2 worker replicas; `X-Served-By` | PLAN.md §14 |
| Separate `cmd/worker` binary and `ROLE` | PLAN.md §2, §12 (the jobs run inside the API, §7) |
| Transactional outbox and its dispatcher | PLAN.md §9; A13 |
| Razorpay (orders, checkout signature, webhooks) and the `webhook_events` dedupe table | PLAN.md §6; A4; dropped at your request |
| Late payment re-reserving the room | PLAN.md §6; A7 (replaced by N4: refund in full) |
| Refund worker with a lease, PROCESSING/SUCCEEDED states, and the refunds table | PLAN.md §7; A5, A8 (replaced by N5) |
| `payment_orders` table | A6 (a reservation has one order) |
| Lost-lease metric and `Lease.Held`; lease `Extend` and the watchdog | A3; PLAN.md §4 |
| Prometheus metrics, `/metrics`, Grafana | PLAN.md §14 |
| Benchmark matrix (`racer --bench`) | PLAN.md §13 |
| `demo-redis-down`, `demo-gc-pause` and `demo-waitlist` scripts | PLAN.md §14 |
| Webhook refund policy; waitlist `auto_confirm` mode | PLAN.md §7, §10 (stretch goals) |
| Notifications debug endpoint | PLAN.md §8 |
| A second message per waitlist offer (the old A11) | A11 (no longer applies: one notification kind per offer) |
| GitHub Actions CI | IMPLEMENTATION_PLAN Day 7 |

The book also has a **CDN** and **gRPC between services**. This build has no web front end and runs as one process, so neither applies. The book's services become packages (§3).

---

## 3. Architecture

The book splits the system into services: Hotel, Rate, Reservation, Payment and Hotel Management, behind an API gateway. It keeps reservations and inventory in one relational database (F24). This build is **one Go process** with one package per book service:

| Book service | Package |
|---|---|
| Hotel service, Hotel management | `internal/catalog` (hotels, room types, rooms) and `internal/inventory` (slots, availability, window job) |
| Rate service | `internal/rates` |
| Reservation service | `internal/booking` (hold, pay, cancel, expire) |
| Payment service | `internal/payment` (provider) |
| (curriculum) | `internal/refund` (policies), `internal/waitlist`, `internal/notify` + `internal/reminders` |
| (book: cache) | `internal/cache` (Redis availability cache, CDC consumer) |
| (book: sharding) | `internal/store/shard` (router over N shards), `internal/sharded` (routes the handlers' calls to per-shard services) |

```
             ┌────────────── API process (cmd/api) ──────────────┐
 client ───► │ httpapi ─► catalog / inventory / rates / booking  │
             │              waitlist / refund / payment          │
             │ jobs: expiry · refunds · reminders · waitlist ·   │
             │       inventory window · archive · CDC consumer   │
             └──────┬───────────────┬───────────────┬────────────┘
                    │               │               │
             Postgres shards    Redis           notification-system-go
             (hotel_id % N)     · slot locks    (pkg/client)
                │               · avail cache   (payment: fake, in-process)
                └─ Debezium ──► Redis stream ─► CDC consumer
```

Development runs one API process. The lock is still distributed: it lives in Redis, and the concurrency tests run many goroutines against it.

---

## 4. Data model

One goose migration, `migrations/00001_init.sql`. It hasn't been deployed anywhere, so it's edited in place until the first release. It runs on every shard (§9).

```sql
CREATE TABLE hotels (
  id              BIGSERIAL PRIMARY KEY,          -- per-shard sequence, id % N = shard (§9)
  name            TEXT NOT NULL CHECK (name <> ''),
  timezone        TEXT NOT NULL DEFAULT 'Asia/Kolkata',
  checkin_time    TIME NOT NULL DEFAULT '14:00',
  overbooking_pct SMALLINT NOT NULL DEFAULT 10 CHECK (overbooking_pct BETWEEN 0 AND 100),  -- F6
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at      TIMESTAMPTZ                     -- F8 soft delete
);

CREATE TABLE room_types (
  id            BIGSERIAL PRIMARY KEY,
  hotel_id      BIGINT NOT NULL REFERENCES hotels(id),
  name          TEXT NOT NULL CHECK (name <> ''),
  price_paise   BIGINT NOT NULL CHECK (price_paise >= 0),  -- base rate (F7)
  refund_policy JSONB NOT NULL DEFAULT '{"name":"full"}',  -- F17
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at    TIMESTAMPTZ
);

-- The book's room table (F8). Reservations never point at a room.
CREATE TABLE rooms (
  id           BIGSERIAL PRIMARY KEY,
  hotel_id     BIGINT NOT NULL REFERENCES hotels(id),
  room_type_id BIGINT NOT NULL REFERENCES room_types(id),
  number       TEXT NOT NULL,
  floor        INT,
  is_available BOOLEAN NOT NULL DEFAULT true,     -- false = maintenance
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at   TIMESTAMPTZ
);
CREATE UNIQUE INDEX rooms_number ON rooms (hotel_id, number) WHERE deleted_at IS NULL;

-- The book's room_type_rate (F7).
CREATE TABLE room_type_rates (
  hotel_id     BIGINT NOT NULL,
  room_type_id BIGINT NOT NULL REFERENCES room_types(id),
  stay_date    DATE   NOT NULL,
  price_paise  BIGINT NOT NULL CHECK (price_paise >= 0),
  PRIMARY KEY (room_type_id, stay_date)
);

-- The book's room_type_inventory (F2). hotel_id is the book's column, the
-- shard key, and part of the cache key.
CREATE TABLE room_inventory (
  hotel_id        BIGINT   NOT NULL,
  room_type_id    BIGINT   NOT NULL REFERENCES room_types(id),
  stay_date       DATE     NOT NULL,
  total_inventory INT      NOT NULL CHECK (total_inventory >= 0),
  total_reserved  INT      NOT NULL DEFAULT 0,
  overbooking_pct SMALLINT NOT NULL DEFAULT 0 CHECK (overbooking_pct BETWEEN 0 AND 100),  -- copied from the hotel
  version         BIGINT   NOT NULL DEFAULT 0,   -- F12
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (room_type_id, stay_date),
  -- F13: the last line of defence. Integer arithmetic, so no rounding.
  CONSTRAINT reserved_bounds CHECK (
    total_reserved >= 0 AND total_reserved * 100 <= total_inventory * (100 + overbooking_pct))
);

-- F10, the book's statuses.
CREATE TYPE reservation_status AS ENUM ('PENDING','PAID','REJECTED','CANCELED','REFUNDED');

CREATE TABLE reservations (
  id                UUID PRIMARY KEY,               -- UUIDv7; its last byte is the shard (§9)
  hotel_id          BIGINT NOT NULL,
  room_type_id      BIGINT NOT NULL REFERENCES room_types(id),
  check_in          DATE NOT NULL,
  check_out         DATE NOT NULL,
  rooms             INT  NOT NULL CHECK (rooms BETWEEN 1 AND 10),
  guest_id          TEXT NOT NULL,
  guest_name        TEXT NOT NULL,
  guest_email       TEXT,
  guest_phone       TEXT,
  status            reservation_status NOT NULL,
  amount_paise      BIGINT NOT NULL CHECK (amount_paise >= 0),   -- sum of the nightly rates × rooms
  currency          CHAR(3) NOT NULL DEFAULT 'INR' CHECK (currency = 'INR'),
  hold_expires_at   TIMESTAMPTZ,                    -- N1
  payment_provider  TEXT,
  payment_order_id  TEXT,
  payment_id        TEXT,
  paid_at           TIMESTAMPTZ,
  canceled_at       TIMESTAMPTZ,
  cancel_reason     TEXT CHECK (cancel_reason IN ('guest','staff','payment_timeout','payment_failed')),
  refund_paise      BIGINT CHECK (refund_paise BETWEEN 0 AND amount_paise),
  refund_id         TEXT,                           -- the provider's id, once it accepted the refund
  refunded_at       TIMESTAMPTZ,
  refund_attempts   INT NOT NULL DEFAULT 0,         -- N5: the refunds job's tries so far
  refund_next_at    TIMESTAMPTZ,                    -- N5: when the job may try again
  idempotency_key   TEXT  NOT NULL,                 -- F9
  request_hash      BYTEA NOT NULL,
  source            TEXT NOT NULL DEFAULT 'direct' CHECK (source IN ('direct','waitlist')),
  waitlist_entry_id UUID,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (check_out > check_in),
  CHECK (check_out - check_in <= 30),
  CHECK (status <> 'PENDING'  OR hold_expires_at IS NOT NULL),
  CHECK (status <> 'PAID'     OR payment_id IS NOT NULL),
  CHECK (status <> 'REFUNDED' OR refund_id IS NOT NULL),
  CHECK ((source = 'waitlist') = (waitlist_entry_id IS NOT NULL)),
  UNIQUE (guest_id, idempotency_key)
);
CREATE INDEX reservations_expiring   ON reservations (hold_expires_at) WHERE status = 'PENDING';
CREATE INDEX reservations_refund_due ON reservations (refund_next_at)
  WHERE refund_paise > 0 AND refund_id IS NULL;                                    -- N5
CREATE INDEX reservations_guest      ON reservations (guest_id, created_at DESC);
CREATE INDEX reservations_room_dates ON reservations (room_type_id, check_in, check_out)
  WHERE status IN ('PENDING','PAID');
CREATE INDEX reservations_finished   ON reservations (check_out)
  WHERE status IN ('REJECTED','CANCELED','REFUNDED');                              -- F23

CREATE TYPE waitlist_status AS ENUM ('WAITING','OFFERED','FULFILLED','EXPIRED','CANCELED');
CREATE TABLE waitlist_entries (                     -- F19
  id                     UUID PRIMARY KEY,
  hotel_id               BIGINT NOT NULL,
  room_type_id           BIGINT NOT NULL REFERENCES room_types(id),
  check_in               DATE NOT NULL,
  check_out              DATE NOT NULL,
  rooms                  INT  NOT NULL CHECK (rooms BETWEEN 1 AND 10),
  guest_id               TEXT NOT NULL,
  guest_name             TEXT NOT NULL,
  guest_email            TEXT,
  guest_phone            TEXT,
  status                 waitlist_status NOT NULL DEFAULT 'WAITING',
  offered_reservation_id UUID REFERENCES reservations(id),
  created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (check_out > check_in),
  CHECK (status <> 'OFFERED' OR offered_reservation_id IS NOT NULL)
);
-- One live entry per guest and stay; a guest whose entry lapsed can join again.
CREATE UNIQUE INDEX waitlist_active ON waitlist_entries (guest_id, room_type_id, check_in, check_out)
  WHERE status IN ('WAITING','OFFERED');
CREATE INDEX waitlist_fifo ON waitlist_entries (room_type_id, created_at) WHERE status = 'WAITING';
CREATE INDEX waitlist_offered ON waitlist_entries (offered_reservation_id)
  WHERE offered_reservation_id IS NOT NULL;                                        -- F23, the foreign key's check
ALTER TABLE reservations ADD FOREIGN KEY (waitlist_entry_id) REFERENCES waitlist_entries(id);

-- F20, N7, N8: queued and scheduled notifications.
CREATE TYPE notification_status AS ENUM ('PENDING','SENT','SKIPPED','FAILED');
CREATE TABLE notifications (
  id                UUID PRIMARY KEY,               -- also notification-system-go's idempotency key
  reservation_id    UUID REFERENCES reservations(id),
  waitlist_entry_id UUID REFERENCES waitlist_entries(id),
  kind              TEXT NOT NULL,
  send_at           TIMESTAMPTZ NOT NULL,
  payload           JSONB NOT NULL,                 -- N8: frozen at enqueue
  status            notification_status NOT NULL DEFAULT 'PENDING',
  attempts          INT NOT NULL DEFAULT 0,
  next_attempt_at   TIMESTAMPTZ NOT NULL,           -- send_at when queued; pushed out by each claim
  external_id       TEXT,
  last_error        TEXT,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (reservation_id IS NOT NULL OR waitlist_entry_id IS NOT NULL),
  UNIQUE NULLS NOT DISTINCT (reservation_id, waitlist_entry_id, kind)
);
CREATE INDEX notifications_due ON notifications (next_attempt_at) WHERE status = 'PENDING';

-- F23: same columns as reservations, no foreign keys.
CREATE TABLE reservations_archive (LIKE reservations INCLUDING DEFAULTS);
```

**Overbooking (F6).** The hotel sets `overbooking_pct` (default 10, the book's figure). Creating slots copies it into each row, because a CHECK constraint can only read its own row. Changing the hotel's value updates its future slots in one statement. If a night already holds more reservations than the new value allows, the update fails with `BELOW_RESERVED`, 409. Capacity is `total_inventory × (100 + pct) / 100` rounded down, so 1 room at 10% is still 1, and 10 rooms at 10% is 11.

**Price (F7).** The price of a stay is Σ over nights of `COALESCE(rate, base price)` × rooms. It's quoted when the hold is placed and stored in `amount_paise`. A later rate change doesn't touch an existing reservation.

**The invariant (F26).** `scripts/invariant_check.sql` must return 0 rows on every shard after every test and demo:

```sql
WITH nights AS (
  SELECT r.room_type_id, r.check_in + i AS stay_date, r.rooms
  FROM reservations r
  CROSS JOIN LATERAL generate_series(0, (r.check_out - r.check_in) - 1) AS i
  WHERE r.status IN ('PENDING','PAID'))
SELECT ri.room_type_id, ri.stay_date, ri.total_inventory, ri.overbooking_pct,
       ri.total_reserved, COALESCE(SUM(n.rooms), 0) AS actual_reserved
FROM room_inventory ri LEFT JOIN nights n USING (room_type_id, stay_date)
GROUP BY 1, 2, 3, 4, 5
HAVING COALESCE(SUM(n.rooms), 0) <> ri.total_reserved                                   -- a lost update
    OR COALESCE(SUM(n.rooms), 0) * 100 > ri.total_inventory * (100 + ri.overbooking_pct); -- over capacity
```

It catches what the CHECK constraint can't see: two reservations on a night whose `total_reserved` says 1.

---

## 5. Concurrency

### 5.1 The three guards

| Guard | Source | What it does | Can it fail? |
|---|---|---|---|
| Redis lock per slot (F11) | Curriculum | One booker per (room type, night) at a time. Contention is turned away before it reaches Postgres. | Yes: the TTL can expire under a slow holder, and Redis can be down. |
| Version check (F12) | Book + Curriculum | `UPDATE … WHERE version = $read`: a write based on a stale read matches 0 rows. | Only if the database is wrong. |
| `CHECK` constraint (F13) | Book | Postgres refuses any write that puts a night over capacity. | No. |

The lock makes contention cheap; the database makes the result correct. The book recommends optimistic locking or the CHECK constraint at its traffic (about 3 bookings a second) and rejects pessimistic locking (`SELECT … FOR UPDATE`) for deadlocks and poor scalability. The blog explains this, and that the Redis lock is the curriculum's addition.

### 5.2 The lock (F11), `internal/lock`

- Key `lock:inv:{rt:<room_type_id>}:<date>`. The hash tag keeps every night of a room type in one Redis Cluster slot.
- `AcquireAll(keys, {TTL 5s, Wait 2s})`. One Lua script checks that every key is free, then runs `SET key token PX ttl` on each. All or none, so a multi-night stay never holds some of its nights.
- The token is 128 random bits. `release_all.lua` deletes only the keys that still hold our token.
- Under contention it retries with full jitter (5ms doubling to 100ms) until Wait, then returns `ErrNotAcquired` → `SLOT_BUSY` (409, `Retry-After: 1`).
- If Redis errors, it returns `ErrUnavailable` → the optimistic path (F12). There's no breaker, so each request pays one short timeout (200ms dial, 100ms read).
- Release always runs, with `context.WithoutCancel` and a 500ms limit, so a request that timed out still frees its slots.
- `lock.Memory` has the same behaviour, for unit tests.

### 5.3 Lock order (N3)

**Redis slot locks (sorted by date) → reservation row → inventory rows (sorted by date) → waitlist entry row.** Every path follows it. Releasing inventory (cancel, reject, expire) takes no Redis lock. It's a single atomic decrement with a version bump. A booker holding the lock on that night then sees a version conflict and finishes on the optimistic path. Both answers are correct.

### 5.4 Idempotency (F9, N2)

- `Idempotency-Key` header, unique per guest: `UNIQUE (guest_id, idempotency_key)`. The book uses the reservation ID as the key, and says any unique key works.
- `request_hash` is sha256 of the canonical request body. The same key with a different body is `IDEMPOTENCY_MISMATCH` (422).
- **The reservation INSERT is the first write of the hold transaction** (`ON CONFLICT DO NOTHING`). A retry racing its original blocks on that row until the original commits, then gets the original back: 200 with `Idempotent-Replayed: true`. It never runs the inventory check against the room its original just took.

---

## 6. Flows

### 6.1 Hold: `POST /v1/reservations` → PENDING (F9–F13)

```
1. Validate: dates in the hotel's timezone (N9), nights 1..30, rooms 1..10, guest fields, key.
   Load the room type and hotel (404 if missing or deleted).
2. Price: rates for the stay (F7) → amount_paise.
3. Cheap replay check: the key already used → replay, or 422 on a different body.
4. lease := AcquireAll(slot keys)
     ErrUnavailable → step 5 in a retry loop (optimistic, 5 tries, jitter 10ms << attempt)
     ErrNotAcquired → replay check again (the original may have committed), else SLOT_BUSY
5. One READ COMMITTED transaction:
     INSERT reservation (PENDING, hold_expires_at = now + HOLD_TTL) ON CONFLICT DO NOTHING
       nothing inserted → rollback, replay
     SELECT the stay's slots (total_inventory, total_reserved, overbooking_pct, version)
       fewer rows than nights → NOT_BOOKABLE (404)
       any night with capacity − reserved < rooms → SOLD_OUT (409, waitlist_eligible: true)
     UPDATE room_inventory SET total_reserved += rooms, version += 1
       WHERE (room_type_id, stay_date, version) match what was read
       rows affected ≠ nights → rollback; under the lease → release it and go optimistic
     INSERT notifications: hold_expiring at hold_expires_at − 2m (F20)
   COMMIT
6. Release the lease. Never hold a lock across a third-party call.
7. CreateOrder at the payment provider (receipt = reservation id) → store payment_order_id.
   A failure still returns 201; the client calls POST …/payment-order to retry.
8. 201 with the reservation and the payment details (provider, order id).
```

### 6.2 Pay: `POST /v1/reservations/{id}/payment` → PAID or REJECTED (F14, F15, N4)

```
1. Fetch the payment from the provider: status, amount, order id. The provider is the source of
   truth, so a client can't claim a payment that didn't happen.
   Unknown payment, or one for another order or amount → 400 VALIDATION_FAILED; the reservation
   doesn't change.
2. captured:
     UPDATE reservations SET status='PAID', payment_id, paid_at WHERE id AND status='PENDING'
     1 row  → queue booking_confirmed now and checkin_reminder at check-in − 24h (skipped if past);
              a waitlist entry becomes FULFILLED. 200.
     0 rows → the reservation is no longer PENDING (expired or canceled): refund the payment
              in full (N4), queue late_payment_refunded. 409 INVALID_STATE with the refund.
              The payment is recorded first (payment_id, refund_paise = amount_paise) on the
              CANCELED or REJECTED row, so a failed refund is retried by the job like any
              other; once it succeeds the row is REFUNDED.
   failed:
     PENDING → REJECTED (cancel_reason 'payment_failed') and release its inventory (6.4).
     The waitlist promoter runs. 200 with the reservation.
   anything else (authorized, pending): 202. The client asks again.
```

The same payment sent twice is a no-op: the second call finds PAID with the same `payment_id` and returns 200. An order takes one captured payment, as at a real gateway, so a reservation never has two payments to refund.

`POST /v1/reservations/{id}/payment-order` creates the provider order if step 7 of 6.1 failed. It returns the existing order if there is one.

**Fake provider** (`internal/payment/fake.go`), the only provider. It keeps orders, payments and refunds in memory: development and tests only, and they're lost on restart. Orders are `order_fake_<n>`. `POST /v1/dev/fake-checkout/{order_id}` with `{"outcome":"captured"|"failed"}` records a payment and returns its `payment_id`, standing in for a gateway's checkout page. It's mounted only with `ENABLE_DEV_ENDPOINTS=true`. Tests can also make `CreateOrder`, `Payment` or `Refund` fail, to drive the retry paths.

```go
type Provider interface {
    Name() string
    CreateOrder(ctx context.Context, reservationID uuid.UUID, amountPaise int64) (orderID string, err error)
    Payment(ctx context.Context, paymentID string) (Payment, error) // status, amount, order id
    Refund(ctx context.Context, paymentID string, amountPaise int64, idempotencyKey string) (refundID string, err error)
}
```

### 6.3 Cancel: `DELETE /v1/reservations/{id}` (F16, F17, N5)

```
PENDING → CANCELED (reason 'guest'); release inventory. No payment, nothing to refund.
PAID    → decision := policy(room_type.refund_policy).Evaluate(reservation, now, check-in time)
            veto → 409 CANCELLATION_NOT_ALLOWED
          tx: UPDATE … SET status='CANCELED', refund_paise=decision.amount
                WHERE id AND status='PAID'                    (0 rows → re-read, decide again)
              release inventory (same transaction)
              queue booking_cancelled (with the refund amount)
          after commit, if refund_paise > 0:
              provider.Refund(payment_id, amount, idempotency key = reservation id)
                ok  → REFUNDED, refund_id; queue refund_processed
                err → stays CANCELED with the refund owed; the job retries it (N5); 202
CANCELED / REFUNDED / REJECTED → 200 with the current state. A DELETE on CANCELED with a
          refund still owed retries the refund.
```

After the commit, the waitlist promoter runs for the freed nights (6.6).

**Staff cancel (F18):** `DELETE /v1/admin/reservations/{id}` does the same with reason `staff`. It skips the policy and refunds in full.

**Policies (F17), `internal/refund`.** `type Policy interface { Name() string; Evaluate(in Input) (Decision, error) }`, with a registry built in `main` from the room type's JSONB `{"name": …, "params": …}`.

| Name | Behaviour |
|---|---|
| `full` | 100% |
| `none` | 0% |
| `tiered` | A percentage by hours before check-in, e.g. `{"tiers":[{"min_hours":168,"percent":100},{"min_hours":48,"percent":50},{"min_hours":0,"percent":0}]}` |
| `no_after_checkin` | Vetoes once check-in time has passed; otherwise uses the inner policy, `{"inner":{"name":…,"params":…}}` (default `full`) |

Params sit under `params`, e.g. `{"name":"tiered","params":{"tiers":[…]}}`. The catalog builds the policy when a room type is saved, so an unknown name or bad params is a 400 then, not a 500 at cancel time.

Money is integer paise, and percentages round down.

### 6.4 Releasing inventory (cancel, reject, expire)

In the transaction that moves the reservation out of PENDING or PAID:

```sql
UPDATE room_inventory SET total_reserved = total_reserved - $rooms, version = version + 1
WHERE room_type_id = $1 AND stay_date >= $2 AND stay_date < $3   -- rows affected must equal the nights
```

### 6.5 Expire (N1)

The job (§7) finds `PENDING` rows past `hold_expires_at + HOLD_GRACE` (`FOR UPDATE SKIP LOCKED`). For each one it runs `UPDATE … SET status='CANCELED', cancel_reason='payment_timeout' WHERE id AND status='PENDING'` and releases the inventory. An OFFERED waitlist entry becomes EXPIRED. It queues `hold_expired`, then the promoter runs.

### 6.6 Waitlist (F19, N6)

- `POST /v1/waitlist` is accepted only when the stay is sold out. Otherwise it's 409 `AVAILABLE_BOOK_DIRECTLY`. It queues `waitlist_joined`. Joining again for the same stay while an entry is live returns that entry (200).
- `GET /v1/waitlist/{id}`. `DELETE /v1/waitlist/{id}` leaves the queue: WAITING → CANCELED. An OFFERED entry's hold is also canceled.
- **An offer's hold moves its entry**, in the same transaction as the hold's own change (the entry row is last in the lock order, §5.3): PAID → FULFILLED, expired → EXPIRED, canceled or rejected → CANCELED.
- **Promotion** runs after a release (cancel, reject, expire, or an admin raising inventory), and in the job every minute as a safety net. It walks WAITING entries for that room type whose stays overlap the freed nights, oldest first. Each entry gets the hold flow (6.1) with `source='waitlist'`, key `waitlist:<entry id>`, and `HOLD_TTL = WAITLIST_OFFER_TTL` (30m). Its hold transaction also sets the entry OFFERED (N6). SOLD_OUT skips to the next entry: first-fit, so a 3-night request doesn't block a 1-night one behind it. An entry whose check-in has passed becomes EXPIRED. The hold transaction queues `waitlist_offer` with the pay link, in place of `booking_held`. The promoter runs after the commit that freed the rooms, in the same request or job; its errors are logged, never returned to the guest who freed them.
- The chain: the offered guest doesn't pay, the hold expires (6.5), the entry is EXPIRED, and the next guest gets the offer.

### 6.7 Admin changes that touch inventory

- **Create slots** (F4) `{from, to, total_inventory}` upserts each night. It copies the hotel's `overbooking_pct`. A night whose reserved count exceeds the new capacity is skipped and listed.
- **Patch a slot** `{total_inventory}`: 409 if it's below what's reserved. An increase runs the promoter.
- **Rooms** (F8): adding, removing or marking rooms unavailable doesn't touch existing slots. New dates from the window job (§7) take the count of available rooms. Maintenance on specific dates uses create-slot or a slot patch.
- **Delete a hotel or room type**: a soft delete. It disappears from listings and availability, and new holds get 404. Existing reservations are unchanged.

---

## 7. Background jobs

The jobs run inside the API process, each a `run.Every` loop owned by the server's errgroup. They claim rows with `FOR UPDATE SKIP LOCKED`, so a second API process would be safe.

| Job | Every | Does |
|---|---|---|
| expiry | 15s | 6.5 (N1) |
| refunds | 1m | Retries owed refunds (N5): claims rows with `refund_next_at` due, bumps `refund_attempts` and pushes `refund_next_at` out (1m doubling, capped at 1h), then calls the provider with the same idempotency key |
| reminders | 5s | Sends due `notifications` rows (F20) |
| waitlist | 1m | Promotion pass for room types with WAITING entries and free capacity |
| inventory window | 1h | Fills slots up to `today + INVENTORY_WINDOW_DAYS` (730, the book's 2 years) for each room type with available rooms; `ON CONFLICT DO NOTHING` (F3) |
| archive | 24h | Moves reservations that finished more than `ARCHIVE_AFTER` (365 days) ago and are not PENDING or PAID to `reservations_archive` (F23). It skips one with a refund still owed (N5) or a message still queued (N7). Sent messages are deleted with their reservation. PAID stays are kept: the invariant check counts them |
| CDC consumer | continuous | §8 |

**Reminders (F20, N7, N8), `internal/reminders` + `internal/notify`.**

- **Queueing.** A row is queued in the same transaction as the state change, with the payload frozen.
- **Links.** `pay_link` and `offer_link` are `PUBLIC_URL/v1/reservations/{id}`, where the guest pays.
- **Sending.** The job claims due rows (claiming bumps `attempts` and pushes `next_attempt_at` out: 5s doubling, capped at 10m), then re-checks the reservation. `checkin_reminder` and `hold_expiring` are SKIPPED unless the reservation is still in the expected state. It then calls `Notifier.Send` with idempotency key = the row's id.
- **Results.**
  - Success → SENT.
  - A retryable error → back off.
  - A permanent error, or the 5th failure → FAILED.

**Notifiers.**
- `notify.HTTP` uses notification-system-go's `pkg/client`.
- `notify.Log` writes to the log (the default).
- `notify.Recording` is for tests.

**Kinds** match the templates already in notification-system-go:

| Kind | When |
|---|---|
| `booking_held` | Hold placed, with the pay link |
| `hold_expiring` | Payment reminder |
| `hold_expired` | Unpaid hold canceled |
| `booking_confirmed` | Payment accepted |
| `checkin_reminder` | 24h before check-in |
| `booking_cancelled` | Canceled; includes any refund |
| `refund_processed` | Refund accepted |
| `waitlist_joined` | Joined the waitlist |
| `waitlist_offer` | Offered a room |
| `late_payment_refunded` | A payment arrived after the hold had lapsed |

There's no template for REJECTED yet ([Later](#19-later)).

**Before Day 6:** tag the SDK in notification-system-go (`git tag pkg/client/v0.1.0`). If the repo is private, set `GOPRIVATE=github.com/zeayush/*`. Use an uncommitted `go.work` to change both modules together, and never commit a `replace` that points outside the repo.

---

## 8. Inventory cache and CDC

This is the book's design (F21).

- **Key.** `inv:{<hotel_id>}_<room_type_id>_<date>` (the book's `hotelID_roomTypeID_{date}`). The value is a hash `{inv, reserved, pct, version}`: the slot's `total_inventory`, `total_reserved`, `overbooking_pct` and `version`. The book stores `avail`; here `avail` = capacity − reserved is computed on read, because availability also shows each night's capacity. TTL 24h (`CACHE_TTL`), refreshed on every write.
- **Reads.** `GET /v1/hotels/{id}/availability` reads the stay's nights for every room type of the hotel with one `HMGET` pipeline. If any night is missing, or Redis is down, it reads Postgres and fills the cache. A night with no slot isn't cached, so a stay that includes one always reads Postgres. Room types and prices always come from Postgres; only the counts are cached.
- **One write path, one guard.** Every cache write, from CDC or from a fill, goes through a Lua script that writes only if the new `version` is higher than the cached one. A stale or replayed event, or a fill that read Postgres before the latest change, can't go backwards.
- **Writes come from CDC.**
  - Postgres runs with `wal_level=logical`. Debezium creates the publication on `room_inventory` (`publication.autocreate.mode=filtered`) and its replication slot (`hotel_shard0`; slot names are per Postgres cluster, so each shard gets its own).
  - **Debezium Server** (`quay.io/debezium/server`, config in `deploy/debezium/`: each shard's `application.properties` mounted into `/debezium/config`, one instance per shard database) reads the change stream and writes events to the Redis stream `hotel.public.room_inventory` (`debezium.sink.type=redis`, `message.format=extended`: each entry has `key` and `value` fields). Its offsets live in Redis, under one key per shard. It takes no initial snapshot (`snapshot.mode=no_data`): fills cover rows that haven't changed since.
  - The **CDC consumer** in the API reads the stream with the consumer group `hotel-api`, created from the start of the stream. On start it re-reads its own unacknowledged entries, then new ones. Every 30s it claims entries another consumer left unacknowledged for over a minute (`XAUTOCLAIM`).
  - Events: create, update and snapshot rows are written through the guard; a delete removes the key. A `DATE` arrives as days since 1970-01-01. An event it can't parse is logged and acknowledged, so it can't block the stream.
  - It acknowledges and deletes each entry after the write (`XACK` + `XDEL`), which keeps the stream short.
- **`CACHE_ENABLED=false`** reads Postgres only and runs no consumer. Run it that way without Debezium: otherwise filled entries never change until `CACHE_TTL`.
- **The booking path never trusts the cache.** It reads and updates Postgres (§5). The book accepts that the cache may lag, as long as the database makes the final check. A guest can see "1 left" and get SOLD_OUT.
- **Tests.**
  - The guard (real Redis): an older version, or the same version, doesn't change the cache.
  - The consumer (real Redis, events written to the stream by the test, as Debezium would): an update lands, a replayed old event doesn't win, a delete removes the key, a bad event is acknowledged and skipped.
  - Availability: a hit doesn't read slots from Postgres; a miss reads them and fills; Redis down still answers from Postgres.
  - End to end (`make test-cdc`, against `make up-deps` with Debezium running): a slot change appears in the cache within 2s.

---

## 9. Sharding by hotel

This is the book's design (F22).

- **Routing.** N Postgres databases (`SHARD_URLS`, in shard order; development runs 2 databases, `hotel` and `hotel_shard1`, in one Postgres container). A hotel's shard is `hotel_id % N`, and everything about a hotel lives on its shard: room types, rooms, rates, inventory, reservations, waitlist entries and notifications.
- **IDs carry the shard.**
  - `hotels`, `room_types` and `rooms` sequences on shard k step by N and yield only ids with `id % N` = k (shard 0 starts at N, since ids start at 1). `api shards init` sets this on every shard after migrating; it starts past the highest existing id and refuses a shard holding an id of another shard. The API refuses to start with N > 1 on a shard whose sequences don't step by N.
  - A new hotel goes to the shard with the fewest hotels (ties: the lowest index).
  - Reservation and waitlist UUIDs (v7) carry the shard index in their last byte (`b[15] % N` = k; the byte is random in v7, so nothing else changes). With N = 1 the IDs are untouched.
  - Changing N on a database with data isn't supported: start from empty databases.
- **One full set of services per shard.** Each shard has its own store and its own catalog, rates, inventory, booking, waitlist and reminders, wired exactly as with one database; the services don't know about shards. A shard's releases promote its own waitlist.
- **Router** `internal/store/shard`: a generic `Router[T]` over the shards. `ByHotel(id)`, `ByRoomType(id)` and `ByRoom(id)` are `id % N`; `ByUUID(id)` reads the last byte. `All()` is for cross-shard work. `internal/sharded` puts it in front of the per-shard services and implements the handlers' ports:
  - one-shard calls route by the ID they carry (a hold by its room type, a reservation or waitlist entry by its UUID);
  - `GET /v1/hotels` and `GET /v1/reservations` (a guest's list) ask every shard in parallel and merge (hotels by id; reservations by `created_at`, newest first, cut to the usual limit).
- **Shared by every shard:** the Redis lock (keys carry globally unique room type ids), the fake payment provider, the refund policies, the inventory cache and its CDC consumer (every shard's Debezium writes to the one stream; keys carry the hotel id).
- **What stays per shard.**
  - The idempotency key's uniqueness. A key reused across two hotels isn't caught; that's documented.
  - The invariant check, which runs on each shard (`cmd/racer` checks every URL in `SHARD_URLS`).
  - The jobs, which loop over shards.
  - Debezium: one instance per shard database (`deploy/debezium/shard<k>/`), each with its own replication slot and offset key.
  - `api migrate` and `api shards init` run on every shard.
- **N = 1 behaves exactly like a single database.** Most tests run with N = 1. A sharding test runs N = 2 and checks routing, the ID scheme, the scatter-gather lists and per-shard invariants.

---

## 10. REST API

The conventions: JSON bodies, `X-User-ID` as the guest auth stub, `X-Admin-Key` on admin routes, `X-Request-ID` in logs, 10s per request, and one error envelope `{"error":{"code","message","field"?, "waitlist_eligible"?, "request_id"}}`.

### Admin (`X-Admin-Key`)

| Method | Path | Source |
|---|---|---|
| POST, GET | `/v1/hotels` | Book |
| GET, PUT, DELETE | `/v1/hotels/{hotelID}` | Book |
| POST, GET | `/v1/hotels/{hotelID}/room-types` | Book |
| GET, PUT, DELETE | `/v1/room-types/{roomTypeID}` | Book |
| POST, GET | `/v1/hotels/{hotelID}/rooms` | Book |
| GET, PUT, DELETE | `/v1/rooms/{roomID}` | Book |
| PUT, GET | `/v1/room-types/{roomTypeID}/rates` (`{from, to, price_paise}`; `?from&to`) | Book |
| POST | `/v1/room-types/{roomTypeID}/slots` (create slot) | Curriculum |
| PATCH | `/v1/room-types/{roomTypeID}/slots/{date}` | Curriculum |
| DELETE | `/v1/admin/reservations/{id}` (staff cancel, full refund) | Book |

### Guest (`X-User-ID`)

| Method | Path | Source |
|---|---|---|
| GET | `/v1/hotels/{hotelID}/availability?check_in&check_out&rooms` | Curriculum |
| POST | `/v1/reservations` (`Idempotency-Key` required) | Book + Curriculum |
| GET | `/v1/reservations`, `/v1/reservations/{id}` | Book |
| DELETE | `/v1/reservations/{id}` | Book + Curriculum |
| POST | `/v1/reservations/{id}/payment-order` | Needed (order retry) |
| POST | `/v1/reservations/{id}/payment` (`{payment_id}`) | Book |
| POST | `/v1/waitlist`; GET, DELETE `/v1/waitlist/{id}` | Curriculum |

### Other

| Method | Path | Notes |
|---|---|---|
| POST | `/v1/dev/fake-checkout/{order_id}` | Fake provider only, `ENABLE_DEV_ENDPOINTS=true` |
| GET | `/healthz`, `/readyz` | `/readyz` pings Postgres (every shard). Redis down still counts as ready, because bookings fall back. |

### Error codes

| Code | HTTP |
|---|---|
| `VALIDATION_FAILED`, `IDEMPOTENCY_KEY_REQUIRED` | 400 |
| `UNAUTHORIZED` | 401 |
| `NOT_FOUND`, `NOT_BOOKABLE` | 404 |
| `SOLD_OUT`, `INVALID_STATE`, `CANCELLATION_NOT_ALLOWED`, `AVAILABLE_BOOK_DIRECTLY`, `BELOW_RESERVED` | 409 |
| `SLOT_BUSY` | 409 + `Retry-After: 1` |
| `IDEMPOTENCY_MISMATCH` | 422 |
| `UNAVAILABLE` | 503 |
| `INTERNAL` | 500 |

---

## 11. Configuration

Read once in `main`. Every error is reported at once, and every knob has a default that works with `make up-deps` except the secrets.

```
HTTP_ADDR=:8081               # 8080 is notification-system-go's
LOG_LEVEL=info  LOG_FORMAT=text|json  REQUEST_TIMEOUT=10s  SHUTDOWN_DRAIN=5s
ADMIN_API_KEY=                ENABLE_DEV_ENDPOINTS=false
DATABASE_URL=                 # shard 0
SHARD_URLS=                   # comma-separated, in shard order; default = DATABASE_URL (N = 1)
DB_MAX_CONNS=20  DB_STATEMENT_TIMEOUT=5s
REDIS_URL=redis://localhost:6380/0
LOCK_TTL=5s  LOCK_WAIT=2s  OPTIMISTIC_MAX_RETRIES=5
HOLD_TTL=10m  HOLD_GRACE=60s  WAITLIST_OFFER_TTL=30m
INVENTORY_WINDOW_DAYS=730     ARCHIVE_AFTER=8760h
NOTIFIER=log|http  NOTIFY_BASE_URL=  NOTIFY_API_KEY=
PUBLIC_URL=http://localhost:8081   # base of the pay and offer links in notifications
CHECKIN_REMINDER_LEAD=24h  HOLD_REMINDER_LEAD=2m   # 0 = don't send that reminder
CACHE_ENABLED=true  CACHE_TTL=24h  CDC_STREAM=hotel.public.room_inventory  CDC_GROUP=hotel-api
```

Removed: `BOOKING_STRATEGY`, `NAIVE_DELAY`, `LOCK_TX_GUARD`, `ROLE`, `PAYMENT_PROVIDER` and the Razorpay keys (the fake is the only provider).

---

## 12. Testing

Postgres 17 and Redis 7.4 run in testcontainers: one container per package, and a fresh database per test cloned from a migrated template. Run with `go test -race -shuffle=on ./...`.

**Unit tests:**
- dates in the hotel's timezone
- request validation and hashing
- refund policies at their boundaries (exactly 48h, 47h59m)
- capacity with overbooking (1 room at 10% = 1; 10 rooms = 11)
- stay price with mixed rates
- error mapping
- router `id % N`
- the cache's version guard

**Lock (real Redis and Memory):**
- mutual exclusion over 100 goroutines
- only the owner releases
- TTL expiry: a late release returns `ErrLockLost` and doesn't free the next holder's key
- all-or-nothing across nights
- idempotent release
- release with a cancelled context
- Redis down → `ErrUnavailable`

**Concurrency: the stress test (F26).** Each test runs twice, with the lock on real Redis and with Redis down (the optimistic fallback). Goroutines are released by one barrier, and the invariant check runs after every test.

| Test | Setup | Assert |
|---|---|---|
| Last room | inventory 1, overbooking 0, 200 goroutines | exactly 1 held |
| N rooms | inventory 10, overbooking 0, 500 goroutines | exactly 10 held |
| Overbooking | inventory 10, overbooking 10%, 500 goroutines | exactly 11 held |
| Overlapping stays | inventory 2 over 7 nights, 300 goroutines, random stays of 1–2 rooms | no night over capacity |
| Idempotent retry | 50 requests, one key, one body | one reservation |
| Lease lost mid-transaction | the lease expires between the read and the update (a test hook, not an endpoint) | the version check rejects the stale writer; still one room |
| Book / cancel / expire mix | 10s of mixed operations | invariant holds |

**Flow tests** (fake provider, `notify.Recording`):
- hold → pay → PAID, `booking_confirmed` and `checkin_reminder` queued
- failed payment → REJECTED, room freed
- unpaid hold expires → CANCELED, room freed
- a payment after expiry → refunded in full
- cancel 3 days before check-in with `tiered` → 50% refund → REFUNDED
- refund provider down → CANCELED with the refund owed → job retries → REFUNDED
- cancel after check-in with `no_after_checkin` → 409
- the waitlist chain: A books the last room, B waits, A cancels, B is offered, B doesn't pay, C is offered; `waitlist_offer` sent exactly once each
- a canceled booking gets no `checkin_reminder` (SKIPPED)
- rates and overbooking show in availability
- admin soft delete hides a hotel

**Cache and sharding:** see §8 and §9.

---

## 13. Demo

`make up-deps` starts Postgres (with `wal_level=logical`) and Redis. `make up-cdc` starts Debezium once the schema exists (`make migrate`, which also runs `api shards init`); it is a separate compose profile because Debezium fails on a missing `room_inventory`. `make run-api` runs the API on `:8081`.

`cmd/racer` (F25):
1. Seeds hotel "Demo Inn" through the admin API. Overbooking defaults to 0, so the room count is the answer.
2. Creates room type "Deluxe" and N rooms' worth of slots.
3. Opens one keep-alive connection per request.
4. Fires the requests at once from a barrier.
5. Prints a table: request, status, result, latency.
6. Runs the invariant check on every shard.

It exits 1 on any violation, or when the number held isn't `min(n, capacity)`.

```
$ make demo
→ seeded hotel "Demo Inn", room type "Deluxe": 1 room on 2027-01-23
→ firing 2 requests simultaneously at http://localhost:8081

  REQUEST  STATUS  RESULT     LATENCY
  #1       201     HELD       14ms
  #2       409     SOLD_OUT   19ms
  ──────────────────────────────────
  held: 1   sold_out: 1   slot_busy: 0   other: 0   (capacity: 1)
  invariant check: ✅ 0 violations
```

| Target | Shows |
|---|---|
| `make demo` | 2 requests, 1 room: exactly one wins |
| `make demo-storm` | 500 requests, 10 rooms: exactly 10 win (`--overbooking 10`: 11) |

---

## 14. Build order

Days 1–3 are built and pushed. Their code still has the removed features and the old model, so Day 4 starts by bringing it in line with this plan. ✍ marks a day whose code is written and committed but not yet compiled or tested (it was written on a machine without Go); it becomes ✅ once its "done when" passes.

| Day | Build | Done when |
|---|---|---|
| 1 ✅ | Scaffold, config, logging, compose (Postgres, Redis), migrations, create hotel / room type / slots, availability | Built (`a0600e9`) |
| 2 ✅ | Lock, hold with idempotency, reservation reads | Built (`a0600e9`) |
| 3 ✅ | Invariant check, concurrency tests, racer | Built (`5859300`) |
| 4 ✍ (`767befc`) | **Remove and rework:** delete the breaker, metrics, the strategy switch and naive path, the chaos pause and tx guard, nginx, the replicas and `X-Served-By`; simplify the lock (no Held/Extend). **Book model:** the statuses, overbooking, `hotel_id` on inventory, rates, rooms, CRUD for hotels, room types and rooms with soft delete, the inventory window job. Update the tests and the racer. | Every Day 1–3 test passes on the new model; availability shows per-date prices and overbooking capacity; `make demo` and `make demo-storm` pass |
| 5 ✍ (`b10eab4`) | `payment` (provider interface, fake provider, dev fake-checkout endpoint), the pay flow, REJECTED, expiry (N1), late payment refund (N4), cancel, refund policies, refund retry (N5), staff cancel | All the payment, cancel and refund flow tests in §12 pass |
| 6 ✍ (`e24ca86`) | `notify` (HTTP via `pkg/client`, Log, Recording), the notifications table and reminder job, `waitlist` (join, leave, promote, offer in the hold transaction) | The waitlist chain test passes; with `NOTIFIER=http`, the offer email arrives in notification-system-go's Mailpit |
| 7 ✍ (`17d4bd3`) | Redis inventory cache, Debezium Server in compose, the CDC consumer | A booking shows in cached availability within 2s; availability works with Redis down |
| 8 ✍ | Sharding: router, ID scheme, `api shards init`, scatter-gather guest list, per-shard jobs, invariant check and Debezium; compose with 2 shard databases | The sharding test passes; `make demo-storm` against 2 shards passes |
| **9** | Archive job, README with the architecture diagram, the blog post, a final stress-test run | Repo ready to make public; blog drafted |

The curriculum gives this chapter one week. The book's additions (rates, rooms, CRUD, the cache, sharding) make it nine days. **If time runs short, cut from the bottom:** archive, then sharding, then the cache. Never cut the concurrency tests, the invariant check or `make demo`.

---

## 15. Repository tree

```
hotel-reservation-go/
├── cmd/
│   ├── api/main.go           HTTP API + background jobs; `migrate up`, `shards init`, `healthcheck`
│   └── racer/main.go         the demo
├── internal/
│   ├── domain/               types, statuses, money, dates, errors (pure)
│   ├── config/
│   ├── platform/             clock, ids (UUIDv7 with shard byte), logging, run
│   ├── store/postgres/       one file per table group; all SQL lives here
│   ├── store/shard/          router (Day 8)
│   ├── sharded/              per-shard services behind the handlers' ports (Day 8)
│   ├── lock/                 lock, redis, memory, scripts/{acquire_all,release_all}.lua
│   ├── catalog/              hotels, room types, rooms (Day 4)
│   ├── rates/                (Day 4)
│   ├── inventory/            slots, availability, window job
│   ├── booking/              hold, pay, cancel, expire, release
│   ├── payment/              provider, fake
│   ├── refund/               policy, policies
│   ├── waitlist/
│   ├── notify/               notifier, kinds, payload, http, log, recording
│   ├── reminders/            the sending job
│   ├── cache/                availability cache, CDC consumer (Day 7)
│   ├── invariant/
│   ├── httpapi/
│   └── testutil/             pgtest, redistest
├── migrations/00001_init.sql
├── deploy/docker-compose.yml   postgres (2 databases from Day 8), redis, debezium (Day 7)
├── deploy/debezium/            application.properties per shard
├── scripts/invariant_check.sql
├── docs/IMPLEMENTATION_PLAN.md, docs/blog/
└── Dockerfile, Makefile, .golangci.yml, .env.example
```

---

## 16. Conventions

1. **Go 1.26**, golangci-lint v2, gofumpt. No `//nolint` without a reason.
2. **Layers:** `cmd` → `httpapi` and jobs → services (`catalog`, `rates`, `inventory`, `booking`, `waitlist`, `refund`) → infrastructure (`store`, `lock`, `payment`, `notify`, `cache`) → `domain`. An import that points upward is a bug.
3. **Interfaces are declared by the consumer** (`ports.go`). The exceptions are `lock.Locker`, `payment.Provider`, `notify.Notifier` and `refund.Policy`, because their implementation is chosen at run time. `cmd/api` adapts the store's `WithTx` to `booking.Tx`.
4. **No package-level mutable state.** The logger, clock and ID generator are injected.
5. **Errors:** wrap once, in lower case. Sentinels live in `domain`. Driver errors are translated in `store/postgres/errors.go`, and HTTP statuses are decided only in `httpapi/errors.go`.
6. **Context** comes first, and every goroutine has an owner. **Never hold a lock across a third-party call** (payment provider, notification-system-go).
7. **Every state change is a conditional `UPDATE`** (`WHERE status = $expected`), and its rows affected are checked.
8. **All SQL lives in `store/postgres`**, as a constant next to the method that runs it.
9. **Money** is int64 paise. **Dates** are in the hotel's timezone.
10. **PII:** guest email and phone are masked in logs; secrets use `config.Secret`; lock tokens are logged as 8 characters.
11. **Tests:** real Postgres and Redis; assert on stored state; test names describe behaviour.
12. **Commits:** one file or a small group per commit, under your name only.

---

## 17. Edge cases

- [ ] `check_in` is today in IST but tomorrow in UTC
- [ ] A client times out after commit and retries with the same key: it gets the same reservation
- [ ] Two identical requests at the same instant: one reservation (N2)
- [ ] A request is cancelled mid-hold: the lock is still released
- [ ] The lease expires before the update: the version check catches it
- [ ] Redis down: bookings continue on the optimistic path; availability reads Postgres
- [ ] Provider order creation fails after the hold: 201 anyway, then retry the order
- [ ] A payment arrives inside the grace period, after it, or twice
- [ ] A cancel races an expiry or a payment: conditional updates; one wins, the other re-reads
- [ ] A refund call times out: CANCELED with the refund owed, retried with the same idempotency key
- [ ] Inventory or overbooking lowered below what's reserved: 409
- [ ] Inventory raised: the waitlist promoter runs
- [ ] A last-minute booking whose check-in reminder time has passed: not queued
- [ ] Reminder for a reservation that changed since queueing: SKIPPED
- [ ] A rate changes after a hold: the reservation keeps its quoted amount
- [ ] A hotel is deleted with future reservations: they stay valid
- [ ] A stale CDC event: the cache ignores a lower version
- [ ] 31 nights, 0 rooms, 11 rooms: 400

---

## 18. Blog post outline

**"Distributed Locks in Practice: What Actually Stops a Double Booking"** (curriculum)

1. The demo: two requests, one winner.
2. The lost update, and the three answers the book gives: pessimistic locking, optimistic locking and constraints.
3. `SET key token NX PX ttl`: what each part is for.
4. Multi-night stays: all-or-nothing Lua, hash tags, lock order.
5. The lock can lie: TTL expiry under a slow holder, Redis failover. The version check is what makes it correct.
6. When Redis is down: the optimistic fallback.
7. Overbooking: the constraint does integer arithmetic.
8. Scaling as the book does it: the cache with CDC, and sharding by hotel.
9. Takeaways: the lock for efficiency, the database for correctness.

---

## 19. Later

- A `booking_rejected` template in notification-system-go, then notify on REJECTED.
- Plug the payment orchestrator (curriculum: Payments chapter, Month 9 final days) in behind `payment.Provider`, replacing the fake.
