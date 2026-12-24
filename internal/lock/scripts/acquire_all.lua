-- acquire_all.lua: take every key or none.
-- KEYS = sorted lock keys (one hash tag), ARGV[1] = token, ARGV[2] = ttl in ms.
-- Returns 1 if acquired, 0 if any key is held.
for i = 1, #KEYS do
  if redis.call("EXISTS", KEYS[i]) == 1 then return 0 end
end
for i = 1, #KEYS do
  redis.call("SET", KEYS[i], ARGV[1], "PX", ARGV[2])
end
return 1
