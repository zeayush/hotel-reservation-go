# hotel-reservation-go

![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go) ![License](https://img.shields.io/badge/license-MITNC--1.0-blue)

Hotel booking backend in Go that never double-books a room. When 500 guests go for the last 10 rooms at the same instant, exactly 10 get one, with or without Redis. It covers holds, payments, refunds, a waitlist, overbooking, a CDC-synced availability cache and sharding by hotel.

Part of a distributed systems portfolio implementing every system from Alex Xu's *System Design Interview* (Vol. 1 & 2). This covers **Volume 2, Chapter 7 — Hotel Reservation System**.

---

## Features

| Feature | Detail |
|---|---|
| **No double booking** | A Redis lock per night, a version check on every write, and a Postgres `CHECK` constraint |
| **Idempotent booking** | A retry with the same `Idempotency-Key` gets the original reservation back, even if it races the first request |
| **Holds** | A booking holds the room for 10 minutes. Unpaid holds expire and free it |
| **Overbooking** | Per hotel, 10% by default, enforced by the database |
| **Per-date rates** | A stay is priced night by night. The quoted price never changes afterwards |
| **Refund policies** | Per room type: `full`, `none`, `tiered` or `no_after_checkin` |
| **Waitlist** | When a room frees up, the oldest request that fits is offered it automatically |
| **Notifications** | Confirmations, reminders and offers through [notification-system-go](https://github.com/zeayush/notification-system-go) |
| **Availability cache** | Redis, kept in sync from Postgres by Debezium. Bookings never trust it |
| **Sharding** | By `hotel_id`. Every ID carries its shard, so no lookup table is needed |

Payments use an in-memory fake provider behind an interface. There is no real gateway yet.

---

## Architecture

```
             ┌─────────────── API process (cmd/api) ───────────────┐
 client ───► │ httpapi ─► catalog · rates · inventory · booking    │
             │            waitlist · refund · payment (fake)       │
             │ jobs: expiry · refunds · reminders · waitlist       │
             │       inventory window · archive · CDC consumer     │
             └──────┬────────────────┬─────────────────┬───────────┘
                    │                │                 │
             Postgres shards       Redis        notification-system-go
             (hotel_id % N)        · slot locks
                    │              · availability cache
                    └─ Debezium ─► · change stream ─► CDC consumer
```

**Booking path.** The API locks every night of the stay in Redis, all or none. Then one Postgres transaction inserts the reservation, reads each night's count and version, and updates the counts only if the versions haven't moved. If Redis is down, it skips the lock and retries on version conflicts instead.

**Payment path.** The client reports a payment ID, and the server asks the provider what happened to it. A payment that arrives after its hold expired is refunded in full.

**Read path.** Availability reads room counts from Redis and fills any gap from Postgres. Each cached count carries its row version, so a late or replayed change event can't overwrite a newer one.

### Reservation states

```
PENDING ──┬─► PAID ──► CANCELED ──► REFUNDED
          ├─► REJECTED                payment failed
          └─► CANCELED                cancelled, or not paid in time
```

A cancelled booking becomes `REFUNDED` once the provider accepts the refund. If the policy refunds nothing, it stays `CANCELED`.

---

## Guarantees

| Guarantee | How | Limits |
|---|---|---|
| A night is never sold past its capacity | Version check plus `CHECK (total_reserved * 100 <= total_inventory * (100 + overbooking_pct))` | None: Postgres refuses the write |
| A client retry doesn't book twice | Unique `(guest_id, idempotency_key)`, inserted first in the transaction | Per shard: a key reused across hotels on different shards isn't caught |
| Bookings survive a Redis outage | Fallback to optimistic locking | — |
| An owed refund is paid once | A background job retries it with the same idempotency key | Relies on the provider honouring that key |
| A cancelled booking gets no check-in reminder | The reservation is checked again just before sending | — |
| Cached availability catches up after a change | CDC through Debezium | It can lag, so a guest may see "1 left" and then get `SOLD_OUT` |

[`scripts/invariant_check.sql`](scripts/invariant_check.sql) recounts every night from its reservations. It must find 0 violations after every stress test and demo.

---

## Tech Stack

| Layer | Choice |
|---|---|
| Language | Go 1.26 (stdlib `net/http` routing) |
| Database | PostgreSQL 17 via [pgx](https://github.com/jackc/pgx), migrations with [goose](https://github.com/pressly/goose) |
| Locks, cache | Redis 7.4 with Lua, via [go-redis](https://github.com/redis/go-redis) |
| Change data capture | [Debezium Server](https://debezium.io/documentation/reference/stable/operations/debezium-server.html) 3.0, into a Redis stream |
| Tests | [testcontainers-go](https://github.com/testcontainers/testcontainers-go) against real Postgres and Redis |

---

## Quick Start

You need Docker, Go and, for the examples below, `curl` and `jq`.

```bash
git clone https://github.com/zeayush/hotel-reservation-go
cd hotel-reservation-go
cp .env.example .env
make up-deps    # Postgres and Redis
make migrate
make up-cdc     # Debezium, for the availability cache
make run-api    # http://localhost:8081
```

In a second terminal:

```bash
make demo         # 2 guests, 1 room
make demo-storm   # 500 guests, 10 rooms
```

```
→ firing 2 requests simultaneously at http://localhost:8081

  REQUEST  STATUS  RESULT         LATENCY
  #1       409     SOLD_OUT       24ms
  #2       201     HELD           21ms
  ──────────────────────────────────────────────────────────
  held: 1   sold_out: 1   slot_busy: 0   other: 0   (capacity: 1)
  invariant check: ✅ 0 violations
```

Both exit 0 only if exactly the right number of guests got a room. To see the fallback, run `docker stop hotel-redis-1` and try them again.

To run without Debezium, use `make run-api CACHE_ENABLED=false`. Otherwise cached counts go stale.

On Colima, clone somewhere under your home folder: by default Docker can't see files elsewhere, and Debezium won't find its config.

### Try the API

```bash
API=http://localhost:8081/v1
ADMIN='X-Admin-Key: dev-admin-key-change-me'

# A hotel with one Deluxe room on two nights
HOTEL=$(curl -s $API/hotels -H "$ADMIN" -d '{"name":"Seaview","timezone":"Asia/Kolkata"}' | jq .id)
ROOM=$(curl -s $API/hotels/$HOTEL/room-types -H "$ADMIN" -d '{"name":"Deluxe","price_paise":600000}' | jq .id)
curl -s $API/room-types/$ROOM/slots -H "$ADMIN" -d '{"from":"2027-06-01","to":"2027-06-02","total_inventory":1}'

curl -s "$API/hotels/$HOTEL/availability?check_in=2027-06-01&check_out=2027-06-03" | jq

# Hold it for 10 minutes. Run this twice: the second call returns the same reservation
RES=$(curl -s $API/reservations -H 'X-User-ID: asha' -H 'Idempotency-Key: trip-1' \
  -d "{\"room_type_id\":$ROOM,\"check_in\":\"2027-06-01\",\"check_out\":\"2027-06-03\",\"guest\":{\"name\":\"Asha\",\"email\":\"asha@example.com\"}}")

# Pay at the fake checkout, then report the payment
PAY=$(curl -s $API/dev/fake-checkout/$(jq -r .payment.order_id <<<"$RES") -d '{"outcome":"captured"}' | jq -r .payment_id)
curl -s $API/reservations/$(jq -r .id <<<"$RES")/payment -H 'X-User-ID: asha' -d "{\"payment_id\":\"$PAY\"}" | jq .status
# "PAID"

# Cancel for a refund
curl -s -X DELETE $API/reservations/$(jq -r .id <<<"$RES") -H 'X-User-ID: asha' | jq '.status, .refund_paise'
# "REFUNDED"
# 1200000
```

Amounts are in paise (₹1 = 100 paise).

### Two shards

Sharding needs empty databases. Stop the API, delete the data with `docker compose -f deploy/docker-compose.yml --profile cdc down -v`, uncomment `SHARD_URLS` in `.env`, and start again from `make up-deps`.

---

## API

Guest routes take `X-User-ID`, a stand-in for real authentication. Admin routes take `X-Admin-Key`.

| Method | Path | |
|---|---|---|
| `GET` | `/v1/hotels/{id}/availability` | `?check_in&check_out&rooms`. No header needed |
| `POST` | `/v1/reservations` | Hold a room. Needs `Idempotency-Key` |
| `GET` | `/v1/reservations`, `/v1/reservations/{id}` | The guest's own only |
| `DELETE` | `/v1/reservations/{id}` | Cancel, with a refund by policy |
| `POST` | `/v1/reservations/{id}/payment` | Report a payment: `{"payment_id"}` |
| `POST` | `/v1/reservations/{id}/payment-order` | Retry creating the payment order |
| `POST` | `/v1/waitlist` | Join, only if the stay is sold out |
| `GET` `DELETE` | `/v1/waitlist/{id}` | Check or leave |
| | **Admin** | |
| `POST` `GET` | `/v1/hotels`, `/v1/hotels/{id}/room-types`, `/v1/hotels/{id}/rooms` | |
| `GET` `PUT` `DELETE` | `/v1/hotels/{id}`, `/v1/room-types/{id}`, `/v1/rooms/{id}` | Deletes are soft |
| `PUT` `GET` | `/v1/room-types/{id}/rates` | Per-date prices |
| `POST` | `/v1/room-types/{id}/slots` | Set the room count for a date range |
| `PATCH` | `/v1/room-types/{id}/slots/{date}` | Change one night |
| `DELETE` | `/v1/admin/reservations/{id}` | Staff cancel, full refund |
| | **Other** | |
| `POST` | `/v1/dev/fake-checkout/{order_id}` | `captured` or `failed`. Needs `ENABLE_DEV_ENDPOINTS=true` |
| `GET` | `/healthz`, `/readyz` | |

### Errors

```json
{"error": {"code": "SOLD_OUT", "message": "...", "waitlist_eligible": true, "request_id": "..."}}
```

| Code | Status | Meaning |
|---|---|---|
| `SOLD_OUT` | 409 | No room left on some night. The guest can join the waitlist |
| `SLOT_BUSY` | 409 | Too many guests are booking these nights. Retry after 1 s |
| `NOT_BOOKABLE` | 404 | Some night isn't on sale |
| `INVALID_STATE` | 409 | For example, paying for an expired hold |
| `CANCELLATION_NOT_ALLOWED` | 409 | The refund policy refused |
| `IDEMPOTENCY_MISMATCH` | 422 | The key was already used with a different body |

---

## Configuration

All settings come from environment variables. [.env.example](.env.example) documents every one; these matter most:

| Variable | Default | Description |
|---|---|---|
| `DATABASE_URL` | — | **Required.** Postgres, shard 0 |
| `ADMIN_API_KEY` | — | **Required.** At least 16 characters |
| `SHARD_URLS` | `DATABASE_URL` | Every shard, comma-separated, in order |
| `REDIS_URL` | `redis://localhost:6380/0` | |
| `LOCK_TTL` / `LOCK_WAIT` | `5s` / `2s` | How long a lock lasts, and how long a guest queues for one |
| `HOLD_TTL` / `HOLD_GRACE` | `10m` / `60s` | Time to pay, and the grace before the room is freed |
| `WAITLIST_OFFER_TTL` | `30m` | Time to pay for a waitlist offer |
| `CACHE_ENABLED` | `true` | Set `false` when Debezium isn't running |
| `NOTIFIER` | `log` | `http` sends through notification-system-go (`NOTIFY_BASE_URL`, `NOTIFY_API_KEY`) |
| `ARCHIVE_AFTER` | `8760h` | When finished reservations leave the main table |

---

## Numbers

Measured on an Apple M1 laptop that also ran Postgres, Redis and the client. Each figure is the median of 5 runs of `make demo-storm`: 500 simultaneous requests for 10 rooms on one night, with the availability cache off.

| | Rooms sold | p50 | p99 | Told `SLOT_BUSY` |
|---|---|---|---|---|
| Redis lock | exactly 10, every run | 1.44 s | 2.21 s | 0–164 of 500 |
| Redis stopped (optimistic only) | exactly 10, every run | 245 ms | 306 ms | 0 |

**The lock is slower here.** Every guest has to queue for it, even the 490 who will only learn that the room is gone. Without it, those 490 find out from a single read. This is the worst case, with everyone after the same night. [The blog post](docs/blog/distributed-locks-in-practice.md) goes into why.

With Debezium running, a changed room count reached the cache in 0.4–0.9 s.

---

## Testing

```bash
make test-unit   # no Docker
make test        # adds integration and stress tests on real Postgres and Redis
make test-cdc    # end to end through Debezium (needs make up-deps, make migrate and make up-cdc)
make lint
```

Each stress test runs twice, with the lock and with Redis down, and ends with the invariant check:

| Test | Must hold |
|---|---|
| 200 guests, 1 room | exactly 1 booked |
| 500 guests, 10 rooms | exactly 10 booked, or 11 with 10% overbooking |
| 300 overlapping stays over 7 nights | no night over capacity |
| 50 copies of one request | one reservation |
| 10 s of booking, paying, cancelling and expiring at once | every count matches, every late payment refunded |

Another test lets a lock expire in the middle of a booking, and checks that the stale write is refused.

---

## Key Design Decisions

**The database decides, the lock only queues.** A Redis lock can expire while its holder is still working. Correctness comes from the version check and the constraint, so losing the lock is safe.

**Insert the reservation first.** A retry that races its original blocks on the unique key, then gets the original back. If the inventory check ran first, the retry could be told `SOLD_OUT` because of the guest's own booking.

**Lock all nights or none.** One Lua script takes every night of a stay together, so two overlapping stays can't each hold half and wait for the other.

**Reservations and inventory share a database.** One transaction updates both, so there is no saga and no two-phase commit.

**Never call the payment provider while holding a lock.** A slow provider would otherwise block everyone else who wants that night.

**The shard is in the ID.** `id % N` finds a hotel's shard, and a reservation UUID's last byte does the same. The cost is that changing the number of shards means starting from empty databases.

**`PAID` stays are never archived.** The invariant check counts them against each night's total.

---

## Project Structure

```
hotel-reservation-go/
├── cmd/
│   ├── api/                 # HTTP API, background jobs, migrations, shard setup
│   └── racer/               # The demo: N simultaneous bookings, then the invariant check
├── internal/
│   ├── domain/              # Types, statuses, dates, money, errors
│   ├── booking/             # Hold, pay, cancel, expire, archive
│   ├── lock/                # The Redis lock and its Lua scripts
│   ├── inventory/           # Slots, availability, the two-year window
│   ├── cache/               # Availability cache and CDC consumer
│   ├── catalog/, rates/     # Hotels, room types, rooms; per-date prices
│   ├── payment/, refund/    # Provider interface and fake; refund policies
│   ├── waitlist/            # Queue and offers
│   ├── notify/, reminders/  # Messages and the job that sends them
│   ├── sharded/             # Routes each request to its shard
│   ├── httpapi/             # Routes, auth, errors
│   ├── invariant/           # Runs the invariant check
│   └── store/               # postgres: all SQL; shard: the router
├── migrations/              # SQL migrations
├── deploy/                  # Compose file, Debezium config
├── scripts/                 # invariant_check.sql
└── docs/                    # Implementation plan, blog post
```

---

## References

- *System Design Interview* Vol. 2, Ch. 7 — Hotel Reservation System (Alex Xu, Sahn Lam)
- [Distributed Locks with Redis](https://redis.io/docs/latest/develop/use/patterns/distributed-locks/)
- [How to do distributed locking — Martin Kleppmann](https://martin.kleppmann.com/2016/02/08/how-to-do-distributed-locking.html)
- [Debezium connector for PostgreSQL](https://debezium.io/documentation/reference/stable/connectors/postgresql.html)

---

## License

[MIT + NO CLAUDE (MITNC-1.0)](LICENSE)
