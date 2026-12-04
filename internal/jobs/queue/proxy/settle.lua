-- Settles a claim that mark.lua marked: removes the route, or replaces its
-- payload and leaves the lease alone. Both need the claim's lease score and its
-- marked bytes. A publication after the mark changed the bytes and wins.
local payload_key, queue, legacy = KEYS[1], KEYS[2], KEYS[3]
local member, expected, marked, replacement = ARGV[1], tonumber(ARGV[2]), ARGV[3], ARGV[4]

local score = redis.call('ZSCORE', queue, member)
if not score or tonumber(score) ~= expected + 0.5 then return 0 end
if redis.call('GET', payload_key) ~= marked then return 0 end

if replacement ~= '' then
  redis.call('SET', payload_key, replacement)
  return 1
end
redis.call('DEL', payload_key)
redis.call('ZREM', queue, member)
if legacy ~= queue then redis.call('ZREM', legacy, member) end
return 1
