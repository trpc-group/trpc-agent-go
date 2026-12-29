//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package util

// SummaryCASLua defines the atomic prior summary comparison used by both
// layouts. It compares RFC3339Nano timestamps as instants without dropping
// nanosecond precision or depending on how old rows spell the UTC offset.
const SummaryCASLua = `
local days_before_month = {0, 31, 59, 90, 120, 151, 181, 212, 243, 273, 304, 334, 365}

local function summary_stamp(t)
    if type(t) ~= 'string' then return nil end
    local y, m, d, h, min, sec, suffix = string.match(t, '^(%d%d%d%d)%-(%d%d)%-(%d%d)T(%d%d):(%d%d):(%d%d)(.*)$')
    if not y then return nil end
    y, m, d, h, min, sec = tonumber(y), tonumber(m), tonumber(d), tonumber(h), tonumber(min), tonumber(sec)
    if m < 1 or m > 12 or h > 23 or min > 59 or sec > 59 then return nil end
    local leap = y % 4 == 0 and (y % 100 ~= 0 or y % 400 == 0)
    local month_days = days_before_month[m + 1] - days_before_month[m]
    if m == 2 and leap then month_days = month_days + 1 end
    if d < 1 or d > month_days then return nil end

    local frac, zone = string.match(suffix, '^%.(%d+)(.+)$')
    if not frac then frac, zone = '', suffix end
    local offset = 0
    if zone ~= 'Z' then
        local sign, zh, zm = string.match(zone, '^([+-])(%d%d):(%d%d)$')
        if not sign then return nil end
        zh, zm = tonumber(zh), tonumber(zm)
        if zh > 23 or zm > 59 then return nil end
        offset = zh * 3600 + zm * 60
        if sign == '-' then offset = -offset end
    end

    -- Gregorian days before this date. UTC whole seconds and fractional
    -- nanoseconds are compared separately to stay exact in Lua numbers.
    local prev_y = y - 1
    local days = 365 * prev_y + math.floor(prev_y / 4) - math.floor(prev_y / 100) + math.floor(prev_y / 400)
    days = days + days_before_month[m] + d - 1
    if leap and m > 2 then days = days + 1 end
    return days * 86400 + h * 3600 + min * 60 + sec - offset, string.sub(frac .. '000000000', 1, 9)
end

local function summary_same_stamp(a, b)
    if a == b then return true end
    local aa, an = summary_stamp(a)
    local bb, bn = summary_stamp(b)
    return aa ~= nil and aa == bb and an == bn
end

-- Treat explicit JSON null like an omitted Go field in older entries.
local function summary_field(value)
    if value ~= cjson.null then return value end
    return nil
end

local function summary_cutoff(entry)
    local at = summary_field(entry.boundary.cutoff_at)
    if not at or at == '0001-01-01T00:00:00Z' then return entry.updated_at end
    return at
end

-- Recovery protection is sticky for the stored summary, even if a later
-- ordinary writer advances it. Only recovery checks storage order before
-- submission and compares the exact predecessor before accepting a tie.
local function summary_accept_write(old, new, strict, recovery)
    local protected = old and old.pre_tailoring_protected == true
    if protected or recovery then new.pre_tailoring_protected = true end
    if not old then return true end
    if strict or protected then
        local a, an = summary_stamp(old.updated_at)
        local b, bn = summary_stamp(new.updated_at)
        if not a or not b then return false end
        if a ~= b or an ~= bn then return a < b or (a == b and an < bn) end
        local prev, next = old.boundary, new.boundary
        return recovery and type(prev) == 'table' and type(next) == 'table'
            and (summary_field(prev.last_event_id) or '') ~= '' and (summary_field(next.last_event_id) or '') ~= ''
            and prev.last_event_id ~= next.last_event_id
            and summary_same_stamp(summary_cutoff(old), old.updated_at)
            and summary_same_stamp(next.cutoff_at, new.updated_at)
    end
    return old.updated_at and new.updated_at and old.updated_at <= new.updated_at
end

local function summary_same_topics(a, b)
    a, b = summary_field(a) or {}, summary_field(b) or {}
    if #a ~= #b then return false end
    for i = 1, #a do
        if a[i] ~= b[i] then return false end
    end
    return true
end

-- Match the ordered selectors in the Go summary, including their kind.
local function summary_same_video_refs(a, b)
    a, b = summary_field(a) or {}, summary_field(b) or {}
    if type(a) ~= 'table' or type(b) ~= 'table' or #a ~= #b then return false end
    for i = 1, #a do
        local x, y = a[i], b[i]
        if type(x) ~= 'table' or type(y) ~= 'table'
            or (summary_field(x.asset_id) or '') ~= (summary_field(y.asset_id) or '')
            or (summary_field(x.file_id) or '') ~= (summary_field(y.file_id) or '') then
            return false
        end
    end
    return true
end

-- Match Summary.CutoffBoundary for legacy unversioned checkpoints.
local function summary_version(boundary)
    local version = summary_field(boundary.version) or 0
    return version == 0 and 1 or version
end

local function summary_matches_prior(old, expected)
    if not expected then return true end
    local prior = cjson.decode(expected)
    if prior == cjson.null then return old == nil end
    if not old or old.summary ~= prior.summary or not summary_same_stamp(old.updated_at, prior.updated_at)
        or not summary_same_topics(old.topics, prior.topics)
        or not summary_same_video_refs(old.video_refs, prior.video_refs) then
        return false
    end
    local a, b = summary_field(old.boundary), summary_field(prior.boundary)
    if not a or not b then return a == b end
    return summary_version(a) == summary_version(b)
        and (summary_field(a.filter_key) or '') == (summary_field(b.filter_key) or '')
        and (summary_field(a.last_event_id) or '') == (summary_field(b.last_event_id) or '')
        and summary_same_stamp(summary_cutoff(old), summary_cutoff(prior))
end
`
