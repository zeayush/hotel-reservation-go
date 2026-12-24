-- put.lua: write one slot's counts, only if its version is newer than the
-- cached one (IMPLEMENTATION_PLAN.md §8). A stale or replayed CDC event, or a
-- fill that read Postgres before the latest change, can't go backwards.
--
-- KEYS[1]  inv:{<hotel_id>}_<room_type_id>_<date>
-- ARGV     total_inventory, total_reserved, overbooking_pct, version, ttl_ms
-- Returns  1 written, 0 ignored (not newer)
local cached = redis.call('HGET', KEYS[1], 'version')
if cached and tonumber(cached) >= tonumber(ARGV[4]) then
  return 0
end
redis.call('HSET', KEYS[1], 'inv', ARGV[1], 'reserved', ARGV[2], 'pct', ARGV[3], 'version', ARGV[4])
redis.call('PEXPIRE', KEYS[1], ARGV[5])
return 1
