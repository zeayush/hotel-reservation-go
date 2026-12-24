-- owned_all.lua (A3): is every key still ours?
-- KEYS = lock keys, ARGV[1] = token.
-- Returns 1 only if every key holds the token.
for i = 1, #KEYS do
  if redis.call("GET", KEYS[i]) ~= ARGV[1] then return 0 end
end
return 1
