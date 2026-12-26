# Distributed Locks in Practice: What Actually Stops a Double Booking

One room is left. Two guests press "Book" at the same moment. Exactly one of them should get it.

```
  REQUEST  STATUS  RESULT         LATENCY
  #1       409     SOLD_OUT       24ms
  #2       201     HELD           21ms

  invariant check: ✅ 0 violations
```

I built a hotel booking backend to get this right, with a Redis lock in front of Postgres. Then I turned Redis off. It still sold exactly the right number of rooms, and under heavy contention it was about six times faster.

This post is about why, and what the lock is really for.

## The bug

The naive version reads the count, checks it, then writes:

```
guest A: read reserved = 0 of 1      guest B: read reserved = 0 of 1
guest A: there's room                guest B: there's room
guest A: write reserved = 1          guest B: write reserved = 1
```

Both guests get a confirmation, and the counter says 1. This is a lost update. The worst part is that the counter looks fine, so my tests don't trust it. After every run they recount each night from the reservations themselves.

*System Design Interview* Vol. 2 discusses three fixes:

- **Pessimistic locking** (`SELECT ... FOR UPDATE`): the second guest waits for the first. It's simple, but it invites deadlocks and scales poorly.
- **Optimistic locking:** each row has a version. You write only if the version is still the one you read.
- **A database constraint:** Postgres refuses any write that goes over capacity.

I used the last two, and added a Redis lock on top.

## What each part of the lock is for

The usual recipe is one command:

```
SET lock:<room type>:<night> <token> NX PX 5000
```

- **`NX`** sets the key only if nobody holds it. That's the lock.
- **`PX 5000`** makes it expire. Otherwise, a server that crashes while holding it blocks that night forever.
- **The token** is random and proves ownership. Release has to check it, or a slow server could delete a lock that someone else now holds.

## Three nights need three locks

A three-night stay needs all three nights. Taking them one at a time is a trap: one guest can hold Friday and wait for Saturday, while another holds Saturday and waits for Friday.

So a Lua script takes all of them or none:

```lua
for i = 1, #KEYS do
  if redis.call("EXISTS", KEYS[i]) == 1 then return 0 end
end
for i = 1, #KEYS do
  redis.call("SET", KEYS[i], ARGV[1], "PX", ARGV[2])
end
return 1
```

Redis runs a script without interleaving other commands, so nobody ever sees half a stay locked. The keys share a hash tag, `{rt:<room type>}`, which puts them in the same slot on Redis Cluster. A script can't span slots.

## The lock can lie

Here is the case that matters:

1. Guest A takes the lock and reads "1 room left".
2. A's server stalls for longer than 5 seconds. A frozen VM is enough.
3. The lock expires. Guest B takes it, books the room and leaves.
4. A's server wakes up, still believing it holds the lock, and writes.

A longer expiry only makes this rarer. A Redis failover can cause the same thing, because the new primary may never have heard of the lock.

What stops A is the write itself. Simplified to one night and one room:

```sql
UPDATE room_inventory
   SET total_reserved = total_reserved + 1, version = version + 1
 WHERE room_type_id = $1 AND stay_date = $2
   AND version = $3   -- the version A read
```

B's booking changed the version, so A's update matches zero rows. A tries again, sees the room is gone and gets `SOLD_OUT`. One of my tests does exactly this: it expires the lock between A's read and A's write, lets B in, and checks that only one reservation exists.

Behind that sits a constraint, in case the application code is ever wrong:

```sql
CHECK (total_reserved * 100 <= total_inventory * (100 + overbooking_pct))
```

Hotels overbook on purpose, so capacity includes a percentage. Writing it with integers avoids rounding: 10 rooms at 10% allows 11, and 1 room at 10% still allows only 1.

## When Redis is down

If the database is what makes bookings correct, losing Redis shouldn't stop them. When the lock is unreachable, the booking runs the same transaction without it. On a version conflict it waits a short random time and retries, up to five times.

That sounds like the slow path, so I measured it. I sent 500 simultaneous requests for 10 rooms, five times each way:

| Median of 5 runs | Rooms sold | p50 | p99 | Told "busy, try again" |
|---|---|---|---|---|
| With the Redis lock | 10, every run | 1.44 s | 2.21 s | 0–164 guests |
| Redis stopped | 10, every run | 245 ms | 306 ms | none |

Everything ran on one Apple M1 laptop, so the ratio matters more than the absolute numbers.

The lock makes everyone queue. Ten guests will get a room and 490 won't, but those 490 still wait their turn just to hear that the room is gone. Some wait the full 2 seconds and are told to try again. Without the lock, they find out from one read, all at the same time.

This is the lock's worst case: everyone wants the same night, and almost everyone loses. But that's also exactly when you'd reach for a lock. The obvious improvement is to check availability before queueing, so only guests who might win wait in line. I haven't built or measured that yet.

## A retry isn't a second guest

One more way to get this wrong has nothing to do with locks. A guest's phone loses signal, and the app sends the booking again while the first request is still running.

If the retry checks inventory first, it finds the last room taken and answers `SOLD_OUT`. The guest who took it is the same guest.

So every request carries an idempotency key, and the reservation row is the *first* thing the transaction writes. The key is unique, so a retry blocks on that row until the original commits. Then it returns the original reservation.

## Scaling the rest

Two more ideas from the book fit this design, because neither takes the final decision away from Postgres.

- **Cache availability, not bookings.** Most traffic is people looking at dates. Those reads come from Redis, and Debezium streams each change from Postgres into it, in about half a second when I measured it. A guest may briefly see a room that's gone, and finds out when they book.
- **Shard by hotel.** A booking only ever touches one hotel, so its transaction stays on one database.

## What I'd take from this

- **Use a lock for efficiency and the database for correctness.** If losing the lock can corrupt your data, the lock isn't your problem.
- **Test the lock failing.** Expire it mid-transaction, and switch Redis off.
- **Measure whether you need it.** At one hotel's booking rate, version checks and a constraint are enough. My lock made the worst case slower.
- **Check the result independently.** Count the reservations, not the counter.

The code, the stress tests and the demo are in [hotel-reservation-go](https://github.com/zeayush/hotel-reservation-go).

## Further reading

- *System Design Interview* Vol. 2, Ch. 7, by Alex Xu and Sahn Lam
- [How to do distributed locking](https://martin.kleppmann.com/2016/02/08/how-to-do-distributed-locking.html), by Martin Kleppmann
