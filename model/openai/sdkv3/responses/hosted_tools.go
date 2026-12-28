//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package responses

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/responses"
)

// HostedTool declares a tool executed by the Responses provider.
// Use WebSearch for web access and WithHostedToolSearch separately
// to discover deferred local tools.
type HostedTool interface {
	hostedTool() (responses.ToolUnionParam, error)
}

type hostedTools struct {
	params []responses.ToolUnionParam
	err    error
}

// WithHostedTools snapshots the provider tools to offer alongside local tools.
// The last WithHostedTools option wins. Passing no tools clears the list.
// GenerateContent rejects nil tools, reserved keys in tool ExtraFields, and
// JSON encoding errors before sending a request. The provider validates
// parameter values such as WebSearch.SearchContextSize.
func WithHostedTools(tools ...HostedTool) Option {
	var config hostedTools
	for i, t := range tools {
		if isNilToolValue(t) {
			config.err = fmt.Errorf("openai/responses: hosted tool %d is nil", i)
			break
		}
		decl, err := t.hostedTool()
		if err != nil {
			config.err = fmt.Errorf("openai/responses: hosted tool %d: %w", i, err)
			break
		}
		config.params = append(config.params, decl)
	}
	return func(o *options) {
		o.hostedTools = config
	}
}

// WebSearch enables provider-executed web search. The zero value uses the
// provider defaults. The model decides whether to search unless tool_choice
// requires it. Search calls and citations are retained in Message.ProviderData.
type WebSearch struct {
	// Filters restricts the domains that may appear in results.
	Filters *WebSearchFilters
	// SearchContextSize controls search context, e.g. "low", "medium", or "high".
	SearchContextSize string
	// ExternalWebAccess permits live requests when true and restricts searches
	// to cached results when false. Nil uses the provider default.
	ExternalWebAccess *bool
	// UserLocation localizes search results when supplied.
	UserLocation *WebSearchUserLocation
	// ExtraFields adds literal JSON fields to this tool. The tool type and
	// fields with dedicated options are reserved.
	ExtraFields map[string]any
}

// WebSearchFilters selects domains, including their subdomains.
// Specify domain names without a URL scheme.
type WebSearchFilters struct {
	// AllowedDomains limits results to the listed domains when set.
	AllowedDomains []string
	// BlockedDomains excludes the listed domains.
	BlockedDomains []string
}

// WebSearchUserLocation gives the provider an approximate user location.
// An empty location sends only the "approximate" type.
type WebSearchUserLocation struct {
	// Country is a two-letter ISO country code.
	Country string
	// Region is the state or region name.
	Region string
	// City is the city name.
	City string
	// Timezone is an IANA time zone name.
	Timezone string
}

func (w WebSearch) hostedTool() (responses.ToolUnionParam, error) {
	tool := responses.ToolParamOfWebSearch(responses.WebSearchToolTypeWebSearch)
	web := tool.OfWebSearch
	web.SearchContextSize = responses.WebSearchToolSearchContextSize(w.SearchContextSize)
	if w.ExternalWebAccess != nil {
		web.ExternalWebAccess = openai.Bool(*w.ExternalWebAccess)
	}
	if f := w.Filters; f != nil {
		web.Filters.AllowedDomains = slices.Clone(f.AllowedDomains)
		if f.BlockedDomains != nil {
			// The pinned SDK only has a typed field for allowed_domains.
			web.Filters.SetExtraFields(map[string]any{"blocked_domains": slices.Clone(f.BlockedDomains)})
		}
	}
	if loc := w.UserLocation; loc != nil {
		web.UserLocation.Type = "approximate"
		if loc.Country != "" {
			web.UserLocation.Country = openai.String(loc.Country)
		}
		if loc.Region != "" {
			web.UserLocation.Region = openai.String(loc.Region)
		}
		if loc.City != "" {
			web.UserLocation.City = openai.String(loc.City)
		}
		if loc.Timezone != "" {
			web.UserLocation.Timezone = openai.String(loc.Timezone)
		}
	}
	if len(w.ExtraFields) > 0 {
		extras := make(map[string]any, len(w.ExtraFields))
		for key, value := range w.ExtraFields {
			switch key {
			case "type", "filters", "search_context_size", "external_web_access", "user_location":
				return responses.ToolUnionParam{}, fmt.Errorf("reserved web_search field %q", key)
			}
			// Snapshot nested maps and slices without rounding large numbers.
			raw, err := json.Marshal(value)
			if err != nil {
				return responses.ToolUnionParam{}, fmt.Errorf("encode web_search field %q: %w", key, err)
			}
			extras[key] = json.RawMessage(raw)
		}
		web.SetExtraFields(extras)
	}
	return tool, nil
}
