//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package util

// SummaryCASLua defines the atomic prior summary comparison used by both
// layouts. Timestamp normalization accepts standard UTC representations. For
// legacy non-UTC representations only exact string equality is accepted.
const SummaryCASLua = `
local function summary_stamp(t)
    if type(t) ~= 'string' then return nil end
    local sec, frac = string.match(t, '^(%d%d%d%d%-%d%d%-%d%dT%d%d:%d%d:%d%d)%.?(%d*)Z$')
    if not sec then return nil end
    return sec .. string.sub(frac .. '000000000', 1, 9)
end

local function summary_same_stamp(a, b)
    if a == b then return true end
    local aa, bb = summary_stamp(a), summary_stamp(b)
    return aa ~= nil and aa == bb
end

local function summary_matches_prior(old, expected)
    if not expected then return true end
    local prior = cjson.decode(expected)
    if prior == cjson.null then return old == nil end
    if not old or old.summary ~= prior.summary or not summary_same_stamp(old.updated_at, prior.updated_at) then
        return false
    end
    local a, b = old.boundary, prior.boundary
    if not a or not b then return a == b end
    return (a.last_event_id or '') == (b.last_event_id or '') and summary_same_stamp(a.cutoff_at, b.cutoff_at)
end
`
