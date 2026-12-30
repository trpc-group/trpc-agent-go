//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package hashidx

import (
	"github.com/redis/go-redis/v9"
	"trpc.group/trpc-go/trpc-agent-go/session/redis/internal/util"
)

// luaCreateSession atomically creates a session meta key (via SET NX) and registers
// the session ID in the session index Hash.
// KEYS[1] = sessionMeta key, KEYS[2] = session index Hash key
// ARGV[1] = metaJSON, ARGV[2] = sessionID, ARGV[3] = TTL (seconds, 0 = no TTL)
// ARGV[4] = index entry JSON (structured value for the index Hash field)
// Returns: 1 on success, 0 if session already exists
var luaCreateSession = redis.NewScript(`
local metaKey = KEYS[1]
local indexKey = KEYS[2]
local metaJSON = ARGV[1]
local sessionID = ARGV[2]
local ttl = tonumber(ARGV[3])
local indexEntry = ARGV[4]

-- SET NX: only create if not exists
local ok = redis.call('SET', metaKey, metaJSON, 'NX')
if not ok then
    return 0
end

-- Register session ID in the index Hash with structured metadata
redis.call('HSET', indexKey, sessionID, indexEntry)

if ttl > 0 then
    redis.call('EXPIRE', metaKey, ttl)
end

return 1
`)

// luaUpdateSessionState atomically merges a session state patch into session meta.
// KEYS[1] = sessionMeta key
// ARGV[1] = statePatchJSON, ARGV[2] = nilKeysJSON, ARGV[3] = updatedAt RFC3339 string, ARGV[4] = TTL (seconds)
// Returns: 1 on success, 0 if session not found
var luaUpdateSessionState = redis.NewScript(`
local sessionMetaKey = KEYS[1]
local statePatchJSON = ARGV[1]
local nilKeysJSON = ARGV[2]
local updatedAt = ARGV[3]
local ttl = tonumber(ARGV[4])
-- Use a simple placeholder string, then replace its quoted JSON form with null after encoding.
local nilSentinel = "__TRPC_AGENT_GO_NULL__"

local function setPreserveTTL(key, value)
    local ttlMs = redis.call('PTTL', key)
    redis.call('SET', key, value)
    if ttlMs > 0 then
        redis.call('PEXPIRE', key, ttlMs)
    end
end

local metaJSON = redis.call('GET', sessionMetaKey)
if not metaJSON then
    return 0
end

local meta = cjson.decode(metaJSON)
if not meta or type(meta) ~= 'table' then
    return redis.error_reply('unmarshal session meta')
end
if not meta.state or type(meta.state) ~= 'table' then
    meta.state = {}
end
local statePatch = cjson.decode(statePatchJSON)
if statePatch and type(statePatch) == 'table' then
    for k, v in pairs(statePatch) do
        meta.state[k] = v
    end
end
local nilKeys = cjson.decode(nilKeysJSON)
if nilKeys and type(nilKeys) == 'table' then
    for _, k in ipairs(nilKeys) do
        meta.state[k] = nilSentinel
    end
end
meta.updatedAt = updatedAt

local encodedMeta = cjson.encode(meta)
encodedMeta = string.gsub(encodedMeta, '"' .. nilSentinel .. '"', 'null')

if ttl > 0 then
    redis.call('SET', sessionMetaKey, encodedMeta, 'EX', ttl)
else
    setPreserveTTL(sessionMetaKey, encodedMeta)
end

return 1
`)

// luaAppendEvent appends an event atomically and applies StateDelta to session state.
// KEYS[1] = sessionMeta key, KEYS[2] = evtdata key, KEYS[3] = evtidx:time key
// ARGV[1] = eventID, ARGV[2] = eventJSON, ARGV[3] = timestamp, ARGV[4] = TTL (seconds), ARGV[5] = shouldStoreEvent (1 or 0)
// Returns: 1 on success, 0 if session not found
var luaAppendEvent = redis.NewScript(`
local sessionMetaKey = KEYS[1]
local evtDataKey = KEYS[2]
local evtTimeKey = KEYS[3]

local eventID = ARGV[1]
local eventJSON = ARGV[2]
local timestamp = tonumber(ARGV[3])
local ttl = tonumber(ARGV[4])
local shouldStoreEvent = tonumber(ARGV[5]) == 1

local function setPreserveTTL(key, value)
    local ttlMs = redis.call('PTTL', key)
    redis.call('SET', key, value)
    if ttlMs > 0 then
        redis.call('PEXPIRE', key, ttlMs)
    end
end

-- 1. Check session meta exists first to avoid orphan events
local metaJSON = redis.call('GET', sessionMetaKey)
if not metaJSON then
    return 0
end

-- 2. Store event data only if shouldStoreEvent is true
if shouldStoreEvent then
    redis.call('HSET', evtDataKey, eventID, eventJSON)
    redis.call('ZADD', evtTimeKey, timestamp, eventID)
end

-- 3. Apply StateDelta to session meta's state (always, regardless of shouldStoreEvent)
local evt = cjson.decode(eventJSON)
local stateDelta = evt.stateDelta
if stateDelta and next(stateDelta) ~= nil then
    local meta = cjson.decode(metaJSON)
    if not meta.state or type(meta.state) ~= 'table' then
        meta.state = {}
    end
    for k, v in pairs(stateDelta) do
        meta.state[k] = v
    end
    if ttl > 0 then
        redis.call('SET', sessionMetaKey, cjson.encode(meta))
    else
        setPreserveTTL(sessionMetaKey, cjson.encode(meta))
    end
end

-- 4. Refresh TTL on event data keys
if ttl > 0 then
    redis.call('EXPIRE', sessionMetaKey, ttl)
    redis.call('EXPIRE', evtDataKey, ttl)
    redis.call('EXPIRE', evtTimeKey, ttl)
end

return 1
`)

// luaLoadEvents loads one bounded batch of events in reverse chronological order.
// KEYS[1] = evtdata key, KEYS[2] = evtidx:time key
// ARGV[1] = minScore, ARGV[2] = offset, ARGV[3] = batch size
// The first returned element is the number of indexed IDs scanned. The remaining
// elements are event JSON payloads; missing Hash fields are skipped.
var luaLoadEvents = redis.NewScript(`
local evtDataKey = KEYS[1]
local evtTimeKey = KEYS[2]
local minScore = ARGV[1]
local offset = tonumber(ARGV[2])
local batchSize = math.min(tonumber(ARGV[3]), 512)

local eventIDs = redis.call(
    'ZREVRANGEBYSCORE', evtTimeKey, '+inf', minScore,
    'LIMIT', offset, batchSize
)
local result = {tostring(#eventIDs)}
if #eventIDs > 0 then
    local dataList = redis.call('HMGET', evtDataKey, unpack(eventIDs))
    for _, data in ipairs(dataList) do
        if data then table.insert(result, data) end
    end
end

return result
`)

var luaLoadStateInitializationValue = redis.NewScript(`
local sessionMetaKey = KEYS[1]
local generationCandidate = ARGV[1]

local metaJSON = redis.call('GET', sessionMetaKey)
if not metaJSON then
    return false
end

local decoded, meta = pcall(cjson.decode, metaJSON)
if not decoded or not meta or type(meta) ~= 'table' then
    return redis.error_reply('unmarshal session meta')
end
if meta.generation ~= nil and type(meta.generation) ~= 'string' then
    return redis.error_reply('invalid session generation')
end
if not meta.generation or meta.generation == '' then
    -- Legacy records have no generation. Assign one atomically while preserving
    -- the existing TTL; the temporary marker keeps state encoded as an object.
    local existingTTL = redis.call('PTTL', sessionMetaKey)
    -- generationCandidate is a UUID generated by the Go caller. Removing its
    -- hyphens keeps the marker free of Lua pattern characters used by gsub.
    local stateMarker = "__TRPC_AGENT_GO_STATE_GENERATION_" ..
        string.gsub(generationCandidate, "-", "") .. "__"
    if not meta.state or type(meta.state) ~= 'table' then
        meta.state = {}
    end
    meta.state[stateMarker] = stateMarker
    meta.generation = generationCandidate
    metaJSON = cjson.encode(meta)
    local markerPair = '"' .. stateMarker .. '":"' .. stateMarker .. '"'
    metaJSON = string.gsub(metaJSON, markerPair .. ',', '')
    metaJSON = string.gsub(metaJSON, ',' .. markerPair, '')
    metaJSON = string.gsub(metaJSON, markerPair, '')
    if existingTTL >= 0 then
        if existingTTL == 0 then
            existingTTL = 1
        end
        redis.call('SET', sessionMetaKey, metaJSON, 'PX', existingTTL)
    else
        redis.call('SET', sessionMetaKey, metaJSON)
    end
end
return metaJSON
`)

var luaCommitStateInitialization = redis.NewScript(`
local leaseKey = KEYS[1]
local sessionMetaKey = KEYS[2]
local ownerToken = ARGV[1]
local encodedState = ARGV[2]
-- nilSentinel is derived from a UUID by the Go caller and contains no Lua
-- pattern characters, so it is safe to use as a gsub pattern below.
local nilSentinel = ARGV[3]
local expectedGeneration = ARGV[4]
local updatedAt = ARGV[5]
local ttlMs = tonumber(ARGV[6])

if redis.call('GET', leaseKey) ~= ownerToken then
    return 0
end

local stateDecoded, state = pcall(cjson.decode, encodedState)
if not stateDecoded or not state or type(state) ~= 'table' then
    redis.call('DEL', leaseKey)
    return redis.error_reply('unmarshal initialized state')
end

local metaJSON = redis.call('GET', sessionMetaKey)
if not metaJSON then
    redis.call('DEL', leaseKey)
    return -1
end

local decoded, meta = pcall(cjson.decode, metaJSON)
if not decoded or not meta or type(meta) ~= 'table' then
    redis.call('DEL', leaseKey)
    return redis.error_reply('unmarshal session meta')
end
if expectedGeneration == '' or meta.generation ~= expectedGeneration then
    redis.call('DEL', leaseKey)
    return -2
end
if not meta.state or type(meta.state) ~= 'table' then
    meta.state = {}
end
for stateKey, encodedValue in pairs(state) do
    meta.state[stateKey] = encodedValue
end
meta.updatedAt = updatedAt

local encodedMeta = cjson.encode(meta)
encodedMeta = string.gsub(encodedMeta, '"' .. nilSentinel .. '"', 'null')
if ttlMs > 0 then
    redis.call('SET', sessionMetaKey, encodedMeta, 'PX', ttlMs)
else
    local existingTTL = redis.call('PTTL', sessionMetaKey)
    if existingTTL >= 0 then
        if existingTTL == 0 then
            existingTTL = 1
        end
        redis.call('SET', sessionMetaKey, encodedMeta, 'PX', existingTTL)
    else
        redis.call('SET', sessionMetaKey, encodedMeta)
    end
end
redis.call('DEL', leaseKey)
return 1
`)

// luaSummarySetIfNewer atomically merges one filterKey summary into the stored
// JSON map (String key) only if the incoming UpdatedAt is newer-or-equal.
//
// KEYS[1] = summaryKey (String containing JSON map of all filterKey summaries)
// ARGV[1] = filterKey
// ARGV[2] = newSummaryJSON (single Summary, e.g. {"summary":"...","updated_at":"..."})
// ARGV[3] = TTL (seconds, 0 = no TTL)
//
// Returns 1 if updated, 0 if skipped (existing is newer).
var luaSummarySetIfNewer = redis.NewScript(util.SummaryCASLua + `
local sumKey = KEYS[1]
local fk = ARGV[1]
local newSum = cjson.decode(ARGV[2])
local ttl = tonumber(ARGV[3])
if ARGV[4] then
    local data = redis.call('GET', KEYS[2])
    if not data or cjson.decode(data).createdAt ~= ARGV[4] then return 0 end
end

local function setPreserveTTL(key, value)
    local ttlMs = redis.call('PTTL', key)
    redis.call('SET', key, value)
    if ttlMs > 0 then
        redis.call('PEXPIRE', key, ttlMs)
    end
end

local cur = redis.call('GET', sumKey)
if not cur or cur == '' then
    if not summary_matches_prior(nil, ARGV[5]) then return 0 end
    if ARGV[5] then newSum.pre_tailoring_protected = true end
    local m = {}
    m[fk] = newSum
    if ttl > 0 then
        redis.call('SET', sumKey, cjson.encode(m), 'EX', ttl)
    else
        redis.call('SET', sumKey, cjson.encode(m))
    end
    return 1
end

local map = cjson.decode(cur)
local old = map[fk]
if not summary_matches_prior(old, ARGV[5]) then return 0 end

if summary_accept_write(old, newSum, ARGV[4], ARGV[5]) then
    map[fk] = newSum
    setPreserveTTL(sumKey, cjson.encode(map))
    return 1
end
return 0
`)

// luaLoadSessionData loads user state and summary in a single Lua call.
// Events are loaded separately in bounded batches, and tracks use their own loader.
//
// KEYS layout (all {userID}-scoped, same Redis Cluster slot):
//
//	KEYS[1] = summaryKey (STRING, JSON map of filterKey -> Summary)
//	KEYS[2] = userStateKey (HASH)
//
// Returns: cjson-encoded table:
//
//	{
//	  "summary": "..." or nil,                          -- raw summary JSON string (entire map)
//	  "userState": {"key": "value", ...} or nil,        -- user state map
//	}
var luaLoadSessionData = redis.NewScript(`
local summaryKey = KEYS[1]
local userStateKey = KEYS[2]

local result = {loaded = true}

-- 1. Load summary (String key containing entire JSON map)
local sumData = redis.call('GET', summaryKey)
if sumData then
    result['summary'] = sumData
end

-- 2. Load user state
local userState = redis.call('HGETALL', userStateKey)
if #userState > 0 then
    local us = {}
    for i = 1, #userState, 2 do
        us[userState[i]] = userState[i + 1]
    end
    result['userState'] = us
end

return cjson.encode(result)
`)

// luaDeleteEvent deletes an event and its indexes.
// KEYS[1] = evtdata key, KEYS[2] = evtidx:time key
// ARGV[1] = eventID
var luaDeleteEvent = redis.NewScript(`
local evtDataKey = KEYS[1]
local evtTimeKey = KEYS[2]
local eventID = ARGV[1]

redis.call('HDEL', evtDataKey, eventID)
redis.call('ZREM', evtTimeKey, eventID)

return 1
`)

// luaTrimConversations trims the most recent N conversations (by RequestID).
// KEYS[1] = evtdata key, KEYS[2] = evtidx:time key
// ARGV[1] = count
var luaTrimConversations = redis.NewScript(`
local evtDataKey = KEYS[1]
local evtTimeKey = KEYS[2]
local count = tonumber(ARGV[1])

local targetReqIDs = {}
local targetReqCount = 0
local toDelete = {}
local offset = 0
local batchSize = 100

while targetReqCount < count do
    local eventIDs = redis.call('ZREVRANGE', evtTimeKey, offset, offset + batchSize - 1)
    if #eventIDs == 0 then break end

    for _, eid in ipairs(eventIDs) do
        local data = redis.call('HGET', evtDataKey, eid)
        if data then
            local evt = cjson.decode(data)
            local rid = evt.requestID or ''
            if rid ~= '' then
                if not targetReqIDs[rid] then
                    if targetReqCount >= count then break end
                    targetReqIDs[rid] = true
                    targetReqCount = targetReqCount + 1
                end
                if targetReqIDs[rid] then table.insert(toDelete, eid) end
            end
        end
    end
    if targetReqCount >= count then break end
    offset = offset + batchSize
end

local result = {}
for _, eid in ipairs(toDelete) do
    local data = redis.call('HGET', evtDataKey, eid)
    table.insert(result, data)
    redis.call('HDEL', evtDataKey, eid)
    redis.call('ZREM', evtTimeKey, eid)
end

local reversed = {}
for i = #result, 1, -1 do table.insert(reversed, result[i]) end
return reversed
`)

// luaDeleteSessionLegacy deletes all session data keys without index awareness.
// KEYS[1..N] = all keys to delete (meta, evtdata, evtidx:time, summary, track keys...)
var luaDeleteSessionLegacy = redis.NewScript(`
if #KEYS > 0 then
    redis.call('DEL', unpack(KEYS))
end
return 1
`)

// luaDeleteSession deletes all session data including any track keys,
// and removes the session from the session index Hash.
// KEYS[1..N-1] = keys to delete (meta, evtdata, evtidx:time, summary, track keys...)
// KEYS[N] = session index Hash key
// ARGV[1] = sessionID (field to remove from index Hash)
var luaDeleteSession = redis.NewScript(`
local indexKey = KEYS[#KEYS]
local sessionID = ARGV[1]

-- Delete all data keys (everything except the last key which is the index)
if #KEYS > 1 then
    local dataKeys = {}
    for i = 1, #KEYS - 1 do
        table.insert(dataKeys, KEYS[i])
    end
    redis.call('DEL', unpack(dataKeys))
end

-- Remove session from the index Hash
if sessionID and sessionID ~= '' then
    redis.call('HDEL', indexKey, sessionID)
end

return 1
`)

// luaAppendTrackEvent atomically generates an ID, stores a track event, updates the time index,
// and registers the track name in session meta's state.tracks.
// The sequence counter is stored as a reserved field "_seq" inside the data Hash,
// eliminating the need for a separate key.
// KEYS[1] = trkdata key (Hash, field=eventID value=TrackEvent JSON, field="_seq" = counter)
// KEYS[2] = trkidx:time key (ZSet, member=eventID, score=timestamp)
// KEYS[3] = sessionMeta key (String, for existence check and track registration)
// KEYS[4] = trkidx:names key (Set, member=trackName)
// ARGV[1] = TrackEvent JSON
// ARGV[2] = timestamp (UnixNano)
// ARGV[3] = TTL (seconds, 0 = no TTL)
// ARGV[4] = track TTL override set (1 or 0)
// ARGV[5] = updated tracks value (base64-encoded JSON array, to set as state.tracks)
// ARGV[6] = track name
// ARGV[7] = epoch assigned when the track Hash is first written
// Returns: generated eventID (integer) on success, 0 if session not found.
var luaAppendTrackEvent = redis.NewScript(`
local dataKey = KEYS[1]
local idxKey = KEYS[2]
local metaKey = KEYS[3]
local trackNamesKey = KEYS[4]

local payload = ARGV[1]
local ts = tonumber(ARGV[2])
local ttl = tonumber(ARGV[3])
local trackTTLSet = tonumber(ARGV[4]) == 1
local tracksVal = ARGV[5]
local trackName = ARGV[6]

local function setPreserveTTL(key, value)
    local ttlMs = redis.call('PTTL', key)
    redis.call('SET', key, value)
    if ttlMs > 0 then
        redis.call('PEXPIRE', key, ttlMs)
    end
end

-- Check session exists and read meta
local metaJSON = redis.call('GET', metaKey)
if not metaJSON then
    return 0
end

-- Generate auto-increment ID via reserved "_seq" field in the data Hash
redis.call('HSETNX', dataKey, '_epoch', ARGV[7])
redis.call('HINCRBY', dataKey, '_seq', 1)
local id = redis.call('HGET', dataKey, '_seq')

-- Store event data and time index
redis.call('HSET', dataKey, id, payload)
redis.call('ZADD', idxKey, ts, id)
redis.call('SADD', trackNamesKey, trackName)

-- Update session meta's state.tracks with the Go-provided value
local meta = cjson.decode(metaJSON)
if not meta.state or type(meta.state) ~= 'table' then
    meta.state = {}
end
meta.state['tracks'] = tracksVal
setPreserveTTL(metaKey, cjson.encode(meta))

-- Refresh TTL for track data keys
if ttl > 0 then
    redis.call('EXPIRE', dataKey, ttl)
    redis.call('EXPIRE', idxKey, ttl)
    redis.call('EXPIRE', trackNamesKey, ttl)
elseif trackTTLSet then
    redis.call('PERSIST', dataKey)
    redis.call('PERSIST', idxKey)
    redis.call('PERSIST', trackNamesKey)
end

return id
`)

// luaLoadTrackEvents loads track events by time range from Hash+ZSet structure.
// KEYS[1] = trkdata key (Hash)
// KEYS[2] = trkidx:time key (ZSet)
// ARGV[1] = minScore (afterTime UnixNano, use "-inf" for no lower bound)
// ARGV[2] = maxScore (use "+inf" for no upper bound)
// ARGV[3] = limit (0 = no limit)
// Returns: list of TrackEvent JSON strings in chronological order.
var luaLoadTrackEvents = redis.NewScript(`
local dataKey = KEYS[1]
local idxKey = KEYS[2]

local minScore = ARGV[1]
local maxScore = ARGV[2]
local limit = tonumber(ARGV[3])

-- Read the complete boundary score group in bounded batches. Keep only the
-- latest limit entries in a min-heap, including numeric ID ordering for ties.
local lower = minScore
if limit > 0 then
    local tail = redis.call('ZREVRANGEBYSCORE', idxKey, maxScore, minScore,
        'WITHSCORES', 'LIMIT', limit - 1, 1)
    if #tail > 0 then lower = tail[2] end
end
local function less(a, b)
    if a.score ~= b.score then return a.score < b.score end
    if #a.id ~= #b.id then return #a.id < #b.id end
    return a.id < b.id
end
local ordered = {}
local function retain(entry)
    if limit <= 0 then table.insert(ordered, entry); return end
    if #ordered < limit then
        table.insert(ordered, entry)
        local i = #ordered
        while i > 1 do
            local parent = math.floor(i / 2)
            if not less(ordered[i], ordered[parent]) then break end
            ordered[i], ordered[parent] = ordered[parent], ordered[i]
            i = parent
        end
    elseif less(ordered[1], entry) then
        ordered[1] = entry
        local i = 1
        while i * 2 <= #ordered do
            local child = i * 2
            if child < #ordered and less(ordered[child + 1], ordered[child]) then child = child + 1 end
            if not less(ordered[child], ordered[i]) then break end
            ordered[i], ordered[child] = ordered[child], ordered[i]
            i = child
        end
    end
end
local offset = 0
while true do
    local entries = redis.call('ZRANGEBYSCORE', idxKey, lower, maxScore, 'WITHSCORES', 'LIMIT', offset, 512)
    for i = 1, #entries, 2 do retain({id = entries[i], score = tonumber(entries[i + 1])}) end
    if #entries < 1024 then break end
    offset = offset + 512
end
table.sort(ordered, less)
local eventIDs = {}
local first = 1
if limit > 0 then first = math.max(1, #ordered - limit + 1) end
for i = first, #ordered do
    table.insert(eventIDs, ordered[i].id)
end

local result = {}
if #eventIDs > 0 then
    local batchSize = 512
    for startIdx = 1, #eventIDs, batchSize do
        local batchIDs = {}
        local endIdx = math.min(startIdx + batchSize - 1, #eventIDs)
        for i = startIdx, endIdx do
            table.insert(batchIDs, eventIDs[i])
        end
        local dataList = redis.call('HMGET', dataKey, unpack(batchIDs))
        for _, data in ipairs(dataList) do
            if data then
                table.insert(result, data)
            end
        end
    end
end

if KEYS[3] then
    local raw = redis.call('GET', KEYS[3])
    if not raw then return redis.error_reply('track cursor session expired') end
    local meta = cjson.decode(raw)
    -- An empty track also needs an epoch; otherwise expiry before the first
    -- continuation could silently discard unread events. Existing TTLs stay unchanged.
    local dataExists = redis.call('EXISTS', dataKey) == 1
    redis.call('HSETNX', dataKey, '_epoch', ARGV[4])
    if not dataExists then
        local ttl = tonumber(ARGV[5])
        local namesTTL = redis.call('PTTL', KEYS[4])
        redis.call('SADD', KEYS[4], ARGV[6])
        if ttl > 0 then
            redis.call('PEXPIRE', dataKey, math.max(1, ttl))
            if namesTTL == -2 or (namesTTL >= 0 and namesTTL < ttl) then
                redis.call('PEXPIRE', KEYS[4], math.max(1, ttl))
            end
        else
            redis.call('PERSIST', KEYS[4])
        end
    end
    local generation = meta.generation
    if not generation or generation == '' then generation = meta.createdAt end
    table.insert(result, 1, cjson.encode({
        Generation = generation,
        Epoch = redis.call('HGET', dataKey, '_epoch') or '',
        Position = redis.call('HGET', dataKey, '_seq') or '0'
    }))
end
return result
`)
