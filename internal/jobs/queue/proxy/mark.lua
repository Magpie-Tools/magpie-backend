-- Marks a claimed payload so that a later settle.lua acts on exactly these
-- bytes. The mark is trailing JSON whitespace: no reader sees it, and nothing is
-- decoded, so IDs and credentials stay as they are. Any later publication
-- replaces the payload without the mark, even with otherwise identical bytes.
local queue, payload_key = KEYS[1], KEYS[2]
local member, expected, claimed, mark = ARGV[1], tonumber(ARGV[2]), ARGV[3], ARGV[4]

local score = redis.call('ZSCORE', queue, member)
if not score or tonumber(score) ~= expected + 0.5 then return 0 end
if redis.call('GET', payload_key) ~= claimed then return 0 end

-- Drop an earlier claim's mark, so marks never add up.
local n = #claimed
while n > 0 do
  local b = claimed:byte(n)
  if b ~= 32 and b ~= 9 and b ~= 10 and b ~= 13 then break end
  n = n - 1
end
redis.call('SET', payload_key, claimed:sub(1, n) .. mark)
return 1
