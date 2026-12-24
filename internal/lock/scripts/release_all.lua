-- release_all.lua: delete the keys that still hold our token.
-- KEYS = lock keys, ARGV[1] = token.
-- Returns the number of keys released; fewer than #KEYS means the lease expired.
local n = 0
for i = 1, #KEYS do
  if redis.call("GET", KEYS[i]) == ARGV[1] then
    redis.call("DEL", KEYS[i])
    n = n + 1
  end
end
return n
