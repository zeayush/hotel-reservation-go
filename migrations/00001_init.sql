-- The whole schema (IMPLEMENTATION_PLAN.md §4). The data model follows System
-- Design Interview Vol 2, ch. 7: inventory per (room type, date), per-date
-- rates, rooms, the book's reservation statuses, and overbooking. Waitlist
-- entries and notifications come from the curriculum. Money is BIGINT paise;
-- stay dates are DATE.

-- +goose Up

CREATE TABLE hotels (
  id              BIGSERIAL PRIMARY KEY,
  name            TEXT NOT NULL CHECK (name <> ''),
  timezone        TEXT NOT NULL DEFAULT 'Asia/Kolkata',  -- "today" and check-in are computed in it
  checkin_time    TIME NOT NULL DEFAULT '14:00',
  -- The book's "10% overbooking". Copied onto every slot (room_inventory),
  -- because a CHECK constraint can only read its own row.
  overbooking_pct SMALLINT NOT NULL DEFAULT 10 CHECK (overbooking_pct BETWEEN 0 AND 100),
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at      TIMESTAMPTZ                            -- soft delete; rows stay for history
);

CREATE TABLE room_types (
  id            BIGSERIAL PRIMARY KEY,
  hotel_id      BIGINT NOT NULL REFERENCES hotels(id),
  name          TEXT NOT NULL CHECK (name <> ''),
  price_paise   BIGINT NOT NULL CHECK (price_paise >= 0),   -- base rate per night
  refund_policy JSONB NOT NULL DEFAULT '{"name":"full"}',
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at    TIMESTAMPTZ
);
CREATE INDEX room_types_hotel ON room_types (hotel_id) WHERE deleted_at IS NULL;

-- The book's room table. Reservations never point at a room: rooms are
-- assigned at check-in.
CREATE TABLE rooms (
  id           BIGSERIAL PRIMARY KEY,
  hotel_id     BIGINT NOT NULL REFERENCES hotels(id),
  room_type_id BIGINT NOT NULL REFERENCES room_types(id),
  number       TEXT NOT NULL CHECK (number <> ''),
  floor        INT,
  is_available BOOLEAN NOT NULL DEFAULT true,            -- false = under maintenance
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at   TIMESTAMPTZ
);
CREATE UNIQUE INDEX rooms_number ON rooms (hotel_id, number) WHERE deleted_at IS NULL;
CREATE INDEX rooms_room_type ON rooms (room_type_id) WHERE deleted_at IS NULL;

-- The book's room_type_rate. A night with no row costs room_types.price_paise.
CREATE TABLE room_type_rates (
  hotel_id     BIGINT NOT NULL,
  room_type_id BIGINT NOT NULL REFERENCES room_types(id),
  stay_date    DATE   NOT NULL,
  price_paise  BIGINT NOT NULL CHECK (price_paise >= 0),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (room_type_id, stay_date)
);

-- The book's room_type_inventory: one row per (room type, night).
CREATE TABLE room_inventory (
  hotel_id        BIGINT   NOT NULL,
  room_type_id    BIGINT   NOT NULL REFERENCES room_types(id),
  stay_date       DATE     NOT NULL,
  total_inventory INT      NOT NULL CHECK (total_inventory >= 0),
  total_reserved  INT      NOT NULL DEFAULT 0,
  overbooking_pct SMALLINT NOT NULL DEFAULT 0 CHECK (overbooking_pct BETWEEN 0 AND 100),
  version         BIGINT   NOT NULL DEFAULT 0,             -- optimistic locking
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (room_type_id, stay_date),
  -- The last line of defence: total_reserved <= floor(total_inventory *
  -- (100 + overbooking_pct) / 100), in integers so there is no rounding.
  CONSTRAINT reserved_bounds CHECK (
    total_reserved >= 0 AND total_reserved * 100 <= total_inventory * (100 + overbooking_pct))
);
CREATE INDEX room_inventory_hotel ON room_inventory (hotel_id, stay_date);

-- The book's statuses: PENDING → PAID | REJECTED | CANCELED; PAID → REFUNDED
-- (or CANCELED when the refund policy returns nothing).
CREATE TYPE reservation_status AS ENUM ('PENDING','PAID','REJECTED','CANCELED','REFUNDED');

CREATE TABLE reservations (
  id                UUID PRIMARY KEY,                 -- UUIDv7, generated in Go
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
  hold_expires_at   TIMESTAMPTZ,                      -- an unpaid PENDING reservation is canceled after this
  payment_provider  TEXT,
  payment_order_id  TEXT,
  payment_id        TEXT,
  paid_at           TIMESTAMPTZ,
  canceled_at       TIMESTAMPTZ,
  cancel_reason     TEXT CHECK (cancel_reason IN ('guest','staff','payment_timeout','payment_failed')),
  refund_paise      BIGINT CHECK (refund_paise BETWEEN 0 AND amount_paise),
  refund_id         TEXT,                             -- the provider's id, once it accepted the refund
  refunded_at       TIMESTAMPTZ,
  refund_attempts   INT NOT NULL DEFAULT 0,           -- N5: the refunds job's tries so far
  refund_next_at    TIMESTAMPTZ,                      -- N5: when the job may try again
  idempotency_key   TEXT  NOT NULL,
  request_hash      BYTEA NOT NULL,                   -- sha256 of the canonical request
  source            TEXT NOT NULL DEFAULT 'direct' CHECK (source IN ('direct','waitlist')),
  waitlist_entry_id UUID,                             -- FK added below, after waitlist_entries
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (check_out > check_in),
  CHECK (check_out - check_in <= 30),
  CHECK (status <> 'PENDING'  OR hold_expires_at IS NOT NULL),
  CHECK (status <> 'PAID'     OR payment_id IS NOT NULL),
  CHECK (status <> 'REFUNDED' OR refund_id IS NOT NULL),
  CHECK ((source = 'waitlist') = (waitlist_entry_id IS NOT NULL)),
  UNIQUE (guest_id, idempotency_key)                -- the book's idempotency key
);
CREATE INDEX reservations_expiring   ON reservations (hold_expires_at) WHERE status = 'PENDING';
CREATE INDEX reservations_refund_due ON reservations (refund_next_at)
  WHERE refund_paise > 0 AND refund_id IS NULL;     -- CANCELED, or a late payment (N4, N5)
CREATE INDEX reservations_guest      ON reservations (guest_id, created_at DESC);
CREATE INDEX reservations_room_dates ON reservations (room_type_id, check_in, check_out)
  WHERE status IN ('PENDING','PAID');                -- invariant check
CREATE INDEX reservations_finished   ON reservations (check_out)
  WHERE status IN ('REJECTED','CANCELED','REFUNDED');  -- the archive job

CREATE TYPE waitlist_status AS ENUM ('WAITING','OFFERED','FULFILLED','EXPIRED','CANCELED');

CREATE TABLE waitlist_entries (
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
  CHECK (check_out - check_in <= 30),
  CHECK (status <> 'OFFERED' OR offered_reservation_id IS NOT NULL)
);
-- One live entry per guest and stay; a guest whose entry lapsed can join again.
CREATE UNIQUE INDEX waitlist_active ON waitlist_entries (guest_id, room_type_id, check_in, check_out)
  WHERE status IN ('WAITING','OFFERED');
CREATE INDEX waitlist_fifo ON waitlist_entries (room_type_id, created_at) WHERE status = 'WAITING';
-- The foreign key's check when the archive job deletes a reservation.
CREATE INDEX waitlist_offered ON waitlist_entries (offered_reservation_id)
  WHERE offered_reservation_id IS NOT NULL;

ALTER TABLE reservations
  ADD CONSTRAINT reservations_waitlist_entry_fk
  FOREIGN KEY (waitlist_entry_id) REFERENCES waitlist_entries(id);

-- Queued and scheduled notifications (reminders), sent by the reminders job.
CREATE TYPE notification_status AS ENUM ('PENDING','SENT','SKIPPED','FAILED');

CREATE TABLE notifications (
  id                UUID PRIMARY KEY,                 -- also notification-system-go's idempotency key
  reservation_id    UUID REFERENCES reservations(id),
  waitlist_entry_id UUID REFERENCES waitlist_entries(id),
  kind              TEXT NOT NULL,
  send_at           TIMESTAMPTZ NOT NULL,
  payload           JSONB NOT NULL,                   -- frozen when queued
  status            notification_status NOT NULL DEFAULT 'PENDING',
  attempts          INT NOT NULL DEFAULT 0,
  next_attempt_at   TIMESTAMPTZ NOT NULL,             -- send_at when queued; pushed out by each claim
  external_id       TEXT,
  last_error        TEXT,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (reservation_id IS NOT NULL OR waitlist_entry_id IS NOT NULL),
  CONSTRAINT notifications_once UNIQUE NULLS NOT DISTINCT (reservation_id, waitlist_entry_id, kind)
);
CREATE INDEX notifications_due ON notifications (next_attempt_at) WHERE status = 'PENDING';

-- Finished reservations moved out of the hot table (the archive job). Same
-- columns as reservations, no constraints or foreign keys.
CREATE TABLE reservations_archive (LIKE reservations INCLUDING DEFAULTS);

-- +goose Down

DROP TABLE reservations_archive;
DROP TABLE notifications;
DROP TYPE notification_status;
ALTER TABLE reservations DROP CONSTRAINT reservations_waitlist_entry_fk;
DROP TABLE waitlist_entries;
DROP TYPE waitlist_status;
DROP TABLE reservations;
DROP TYPE reservation_status;
DROP TABLE room_inventory;
DROP TABLE room_type_rates;
DROP TABLE rooms;
DROP TABLE room_types;
DROP TABLE hotels;
