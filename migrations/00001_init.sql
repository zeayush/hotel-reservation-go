-- The whole schema: PLAN.md §3 with IMPLEMENTATION_PLAN.md A5, A6, A8, A10,
-- A11 and A14 applied. Money is BIGINT paise; stay dates are DATE.

-- +goose Up

CREATE TABLE hotels (
  id           BIGSERIAL PRIMARY KEY,
  name         TEXT NOT NULL CHECK (name <> ''),
  timezone     TEXT NOT NULL DEFAULT 'Asia/Kolkata',  -- "today" and check-in are computed in it
  checkin_time TIME NOT NULL DEFAULT '14:00',
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE room_types (
  id            BIGSERIAL PRIMARY KEY,
  hotel_id      BIGINT NOT NULL REFERENCES hotels(id),
  name          TEXT NOT NULL CHECK (name <> ''),
  price_paise   BIGINT NOT NULL CHECK (price_paise >= 0),   -- per night
  refund_policy JSONB NOT NULL DEFAULT '{"name":"full"}',
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX room_types_hotel ON room_types (hotel_id);

-- The slot table: one row per (room type, night).
CREATE TABLE room_inventory (
  room_type_id    BIGINT NOT NULL REFERENCES room_types(id),
  stay_date       DATE   NOT NULL,
  total_inventory INT    NOT NULL CHECK (total_inventory >= 0),
  total_reserved  INT    NOT NULL DEFAULT 0,
  version         BIGINT NOT NULL DEFAULT 0,                 -- layer 2: optimistic check / fencing
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (room_type_id, stay_date),
  CONSTRAINT reserved_bounds CHECK (total_reserved >= 0 AND total_reserved <= total_inventory)  -- layer 3
);

CREATE TYPE reservation_status AS ENUM ('PENDING_PAYMENT','CONFIRMED','CANCELLED','EXPIRED');

CREATE TABLE reservations (
  id                UUID PRIMARY KEY,                 -- UUIDv7, generated in Go
  room_type_id      BIGINT NOT NULL REFERENCES room_types(id),
  check_in          DATE NOT NULL,
  check_out         DATE NOT NULL,
  rooms             INT  NOT NULL CHECK (rooms BETWEEN 1 AND 10),
  guest_id          TEXT NOT NULL,
  guest_name        TEXT NOT NULL,
  guest_email       TEXT,
  guest_phone       TEXT,
  status            reservation_status NOT NULL,
  amount_paise      BIGINT NOT NULL CHECK (amount_paise >= 0),
  currency          CHAR(3) NOT NULL DEFAULT 'INR' CHECK (currency = 'INR'),
  hold_expires_at   TIMESTAMPTZ,
  payment_provider  TEXT,
  payment_order_id  TEXT,                             -- the order to show the client (A6)
  payment_id        TEXT,
  idempotency_key   TEXT NOT NULL,
  request_hash      BYTEA NOT NULL,                   -- sha256 of the canonical request
  source            TEXT NOT NULL DEFAULT 'direct' CHECK (source IN ('direct','waitlist')),
  waitlist_entry_id UUID,                             -- FK added below, after waitlist_entries
  version           BIGINT NOT NULL DEFAULT 0,
  confirmed_at      TIMESTAMPTZ,
  cancelled_at      TIMESTAMPTZ,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (check_out > check_in),
  CHECK (check_out - check_in <= 30),
  CHECK (status <> 'CONFIRMED' OR payment_id IS NOT NULL),            -- A14
  CHECK (status <> 'PENDING_PAYMENT' OR hold_expires_at IS NOT NULL), -- A14
  CHECK ((source = 'waitlist') = (waitlist_entry_id IS NOT NULL)),
  UNIQUE (guest_id, idempotency_key)
);
CREATE INDEX reservations_expiring ON reservations (hold_expires_at) WHERE status = 'PENDING_PAYMENT';
CREATE INDEX reservations_guest ON reservations (guest_id, created_at DESC);
CREATE INDEX reservations_room_dates ON reservations (room_type_id, check_in, check_out)
  WHERE status IN ('PENDING_PAYMENT','CONFIRMED');   -- invariant check, availability debugging

-- Every PSP order the hotel created, so any payment maps back (A6).
CREATE TABLE payment_orders (
  order_id       TEXT PRIMARY KEY,
  reservation_id UUID NOT NULL REFERENCES reservations(id),
  provider       TEXT NOT NULL,
  amount_paise   BIGINT NOT NULL CHECK (amount_paise >= 0),
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX payment_orders_reservation ON payment_orders (reservation_id);

CREATE TYPE waitlist_status AS ENUM ('WAITING','OFFERED','FULFILLED','EXPIRED','CANCELLED');

CREATE TABLE waitlist_entries (
  id                     UUID PRIMARY KEY,
  room_type_id           BIGINT NOT NULL REFERENCES room_types(id),
  check_in               DATE NOT NULL,
  check_out              DATE NOT NULL,
  rooms                  INT  NOT NULL CHECK (rooms BETWEEN 1 AND 10),   -- A14
  guest_id               TEXT NOT NULL,
  guest_name             TEXT NOT NULL,
  guest_email            TEXT,
  guest_phone            TEXT,
  status                 waitlist_status NOT NULL DEFAULT 'WAITING',
  offered_reservation_id UUID REFERENCES reservations(id),
  created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (check_out > check_in),                                           -- A14
  CHECK (check_out - check_in <= 30),
  CHECK (status <> 'OFFERED' OR offered_reservation_id IS NOT NULL),
  UNIQUE (guest_id, room_type_id, check_in, check_out)                    -- no duplicate queue entries
);
CREATE INDEX waitlist_fifo ON waitlist_entries (room_type_id, created_at) WHERE status = 'WAITING';

ALTER TABLE reservations
  ADD CONSTRAINT reservations_waitlist_entry_fk
  FOREIGN KEY (waitlist_entry_id) REFERENCES waitlist_entries(id);

-- Refunds are per payment, not per reservation (A5); leased and fenced (A8).
CREATE TYPE refund_status AS ENUM ('PENDING','SUBMITTING','PROCESSING','SUCCEEDED','FAILED');

CREATE TABLE refunds (
  id              UUID PRIMARY KEY,
  reservation_id  UUID NOT NULL REFERENCES reservations(id),
  payment_id      TEXT NOT NULL UNIQUE,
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
  CHECK (amount_paise <= paid_paise),                                     -- never refund more than was paid
  CHECK ((kind = 'policy') = (policy_name IS NOT NULL))
);
CREATE INDEX refunds_due ON refunds (next_attempt_at) WHERE status IN ('PENDING','SUBMITTING');
CREATE INDEX refunds_reservation ON refunds (reservation_id);

-- Transactional outbox: events written in the same transaction as the change.
CREATE TABLE outbox (
  id           BIGSERIAL PRIMARY KEY,
  event_type   TEXT NOT NULL,
  aggregate_id TEXT NOT NULL,
  payload      JSONB NOT NULL,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  published_at TIMESTAMPTZ,
  locked_until TIMESTAMPTZ,
  attempts     INT NOT NULL DEFAULT 0,
  last_error   TEXT
);
CREATE INDEX outbox_claim ON outbox (locked_until, id) WHERE published_at IS NULL;   -- A14

CREATE TYPE notif_status AS ENUM ('PENDING','SENDING','SENT','CANCELLED','FAILED');

CREATE TABLE scheduled_notifications (
  id                UUID PRIMARY KEY,                  -- also the notification service's idempotency key
  reservation_id    UUID REFERENCES reservations(id),
  waitlist_entry_id UUID REFERENCES waitlist_entries(id),
  kind              TEXT NOT NULL,
  send_at           TIMESTAMPTZ NOT NULL,
  payload           JSONB NOT NULL,                    -- frozen request, sent verbatim (A10)
  status            notif_status NOT NULL DEFAULT 'PENDING',
  next_attempt_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  locked_until      TIMESTAMPTZ,
  attempts          INT NOT NULL DEFAULT 0,
  external_id       TEXT,                              -- notification-system-go's id (A12)
  last_error        TEXT,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (reservation_id IS NOT NULL OR waitlist_entry_id IS NOT NULL),
  CONSTRAINT scheduled_notifications_once
    UNIQUE NULLS NOT DISTINCT (reservation_id, waitlist_entry_id, kind)  -- A11
);
CREATE INDEX notif_due ON scheduled_notifications (send_at) WHERE status IN ('PENDING','SENDING');
CREATE INDEX notif_reservation ON scheduled_notifications (reservation_id);

-- Webhook dedupe, written in the transaction that applies the event (A4).
CREATE TABLE webhook_events (
  provider    TEXT NOT NULL,
  event_id    TEXT NOT NULL,                           -- X-Razorpay-Event-Id
  event_type  TEXT NOT NULL,
  outcome     TEXT NOT NULL CHECK (outcome IN ('applied','duplicate','unmatched')),
  received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (provider, event_id)
);

-- +goose Down

DROP TABLE webhook_events;
DROP TABLE scheduled_notifications;
DROP TYPE notif_status;
DROP TABLE outbox;
DROP TABLE refunds;
DROP TYPE refund_status;
ALTER TABLE reservations DROP CONSTRAINT reservations_waitlist_entry_fk;
DROP TABLE waitlist_entries;
DROP TYPE waitlist_status;
DROP TABLE payment_orders;
DROP TABLE reservations;
DROP TYPE reservation_status;
DROP TABLE room_inventory;
DROP TABLE room_types;
DROP TABLE hotels;
