-- extend_all.lua: reset the TTL, only if every key still holds our token.
-- KEYS = lock keys, ARGV[1] = token, ARGV[2] = ttl in ms.
-- Returns 1 if extended, 0 if any key is no longer ours (nothing changed).
for i = 1, #KEYS do
  if redis.call("GET", KEYS[i]) ~= ARGV[1] then return 0 end
end
for i = 1, #KEYS do
  redis.call("PEXPIRE", KEYS[i], ARGV[2])
end
return 1
