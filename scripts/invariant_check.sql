-- The invariant check (PLAN.md §3). Run it after every test and demo: it must
-- find 0 violations.
--
-- For every (room type, night), total_reserved must equal the rooms held by
-- live reservations, and those rooms must fit the inventory. This catches the
-- naive strategy's lost update even though the CHECK constraint passes: after
-- it, total_reserved = 1 while two reservations hold the room.
--
--   psql:  psql -v ON_ERROR_STOP=1 "$DATABASE_URL" -f scripts/invariant_check.sql
--          prints the violations and exits non-zero if there are any.
--   Go:    internal/invariant runs only the view below (up to the @psql-only
--          marker) and reads it, on one connection.

CREATE OR REPLACE TEMP VIEW invariant_violations AS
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

-- @psql-only: everything below runs under psql only.

SELECT * FROM invariant_violations ORDER BY room_type_id, stay_date;

-- TODO(scripts/invariant_check.sql, Days 4-5): the money checks
-- (IMPLEMENTATION_PLAN.md, invariant_check.sql entry).

DO $$
DECLARE n bigint;
BEGIN
  SELECT count(*) INTO n FROM invariant_violations;
  IF n > 0 THEN
    RAISE EXCEPTION 'invariant violated on % room-night(s)', n;
  END IF;
END $$;
