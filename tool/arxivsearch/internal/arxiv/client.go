//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package arxiv provides a client for the arxiv search API.
package arxiv

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	baseURL        = "https://export.arxiv.org/api/query"
	defaultTimeout = 30 * time.Second
)

// Client arXiv API client
type Client struct {
	BaseURL     string
	config      ClientConfig
	httpClient  *http.Client
	mu          sync.Mutex
	rateGate    chan struct{}
	lastRequest *time.Time
	nextRequest time.Time
}

// NewClient create a new arXiv API client
func NewClient(config ClientConfig) *Client {
	if config.PageSize <= 0 {
		config.PageSize = 100
	}
	if config.DelaySeconds <= 0 {
		config.DelaySeconds = 3 * time.Second
	}
	if config.NumRetries <= 0 {
		config.NumRetries = 3
	}
	base := config.BaseURL
	if base == "" {
		base = baseURL
	}

	return &Client{
		BaseURL:    base,
		config:     config,
		httpClient: resolveHTTPClient(config),
	}
}

// HTTPClient returns the underlying *http.Client used for arXiv API requests.
// Intended for tests/diagnostics; callers must not mutate the returned client.
func (c *Client) HTTPClient() *http.Client {
	return c.httpClient
}

// resolveHTTPClient builds the final *http.Client from config, applying
// nil fallback and timeout override via shallow copy - the caller's
// original client is never mutated.
func resolveHTTPClient(cfg ClientConfig) *http.Client {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	if cfg.Timeout != nil {
		cloned := *httpClient
		cloned.Timeout = *cfg.Timeout
		httpClient = &cloned
	}
	return httpClient
}

// Search arXiv for papers matching the given search criteria.
func (c *Client) Search(ctx context.Context, search Search) ([]Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	var results []Result
	var pageSize int
	if search.MaxResults != nil {
		pageSize = *search.MaxResults
	} else {
		pageSize = c.config.PageSize
	}

	queryURL, err := c.buildQueryURL(search, 0, pageSize)
	if err != nil {
		return nil, fmt.Errorf("failed to build query URL: %w", err)
	}

	feed, err := c.fetchPage(ctx, queryURL, true)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch page: %w", err)
	}

	results = appendParsedEntries(results, feed.Entries, 0)

	if search.MaxResults != nil && len(results) < *search.MaxResults {
		totalResults, _ := strconv.Atoi(feed.TotalResults)
		for start := len(feed.Entries); start < totalResults && len(results) < *search.MaxResults; {
			remaining := *search.MaxResults - len(results)
			pageURL, err := c.buildQueryURL(search, start, remaining)
			if err != nil {
				break
			}

			pageFeed, err := c.fetchPage(ctx, pageURL, false)
			if err != nil {
				if ctxErr := contextCauseError(ctx, err); ctxErr != nil {
					return nil, fmt.Errorf("failed to fetch page: %w", ctxErr)
				}
				break
			}
			if len(pageFeed.Entries) == 0 {
				break
			}
			// A short page only consumes the entries actually returned.
			start += len(pageFeed.Entries)
			results = appendParsedEntries(results, pageFeed.Entries, *search.MaxResults)
		}
	}

	return results, nil
}

func appendParsedEntries(results []Result, entries []AtomEntry, limit int) []Result {
	for _, entry := range entries {
		if limit > 0 && len(results) >= limit {
			break
		}
		result, err := parseEntry(entry)
		if err != nil {
			continue
		}
		results = append(results, result)
	}
	return results
}

// buildQueryURL builds the query URL for the search
func (c *Client) buildQueryURL(search Search, start, maxResults int) (string, error) {
	params := url.Values{}
	query, err := buildSearchQuery(search)
	if err != nil {
		return "", err
	}
	if query != "" {
		params.Add("search_query", query)
	}
	if len(search.IDList) > 0 {
		params.Add("id_list", strings.Join(search.IDList, ","))
	}
	if len(search.SortOrder) > 0 {
		params.Add("sortOrder", string(search.SortOrder))
	}
	if len(search.SortBy) > 0 {
		params.Add("sortBy", string(search.SortBy))
	}
	if start >= 0 {
		params.Add("start", strconv.Itoa(start))
	}
	if maxResults > 0 {
		params.Add("max_results", strconv.Itoa(maxResults))
	}

	return c.BaseURL + "?" + params.Encode(), nil
}

func buildSearchQuery(search Search) (string, error) {
	query := strings.TrimSpace(search.Query)
	dateClause, err := submittedDateClause(
		search.SubmittedDateFrom,
		search.SubmittedDateTo,
	)
	if err != nil {
		return "", err
	}
	if dateClause == "" {
		return query, nil
	}
	if containsSubmittedDateClause(query) {
		return "", fmt.Errorf(
			"query already contains submittedDate; use either the " +
				"query clause or submitted_date_from/to",
		)
	}
	if query == "" {
		return dateClause, nil
	}
	return "(" + query + ") AND " + dateClause, nil
}

func containsSubmittedDateClause(query string) bool {
	return strings.Contains(
		strings.ToLower(query),
		"submitteddate:",
	)
}

func submittedDateClause(from string, to string) (string, error) {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if from == "" && to == "" {
		return "", nil
	}
	if from == "" {
		from = "199001010000"
	}
	if to == "" {
		to = "999912312359"
	}
	fromDate, err := normalizeArxivDateBound(from, false)
	if err != nil {
		return "", fmt.Errorf("invalid submitted_date_from: %w", err)
	}
	toDate, err := normalizeArxivDateBound(to, true)
	if err != nil {
		return "", fmt.Errorf("invalid submitted_date_to: %w", err)
	}
	if fromDate > toDate {
		return "", fmt.Errorf(
			"submitted_date_from must be before or equal to " +
				"submitted_date_to",
		)
	}
	return fmt.Sprintf(
		"submittedDate:[%s TO %s]",
		fromDate,
		toDate,
	), nil
}

func normalizeArxivDateBound(raw string, upper bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("empty date")
	}
	formats := []struct {
		layout   string
		dateOnly bool
	}{
		{layout: "2006-01-02", dateOnly: true},
		{layout: "20060102", dateOnly: true},
		{layout: "200601021504"},
		{layout: "2006-01-02 15:04"},
	}
	for _, format := range formats {
		parsed, err := time.Parse(format.layout, raw)
		if err != nil {
			continue
		}
		if format.dateOnly && upper {
			parsed = parsed.Add(23*time.Hour + 59*time.Minute)
		}
		return parsed.Format("200601021504"), nil
	}
	return "", fmt.Errorf(
		"expected YYYY-MM-DD, YYYYMMDD, YYYYMMDDHHMM, or " +
			"YYYY-MM-DD HH:MM",
	)
}

// fetchPage fetches a page of results.
func (c *Client) fetchPage(ctx context.Context, pageURL string, firstPage bool) (*AtomFeed, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var lastErr error
	for i := 0; i < c.config.NumRetries; i++ {
		if err := c.waitRateLimit(ctx); err != nil {
			return nil, err
		}

		feed, err := c.fetchOnce(ctx, pageURL, firstPage)
		if err == nil {
			c.recordLastRequest()
			return feed, nil
		}
		if ctxErr := contextCauseError(ctx, err); ctxErr != nil {
			return nil, ctxErr
		}

		lastErr = err
		if i+1 < c.config.NumRetries {
			backoff := time.Second * time.Duration(i+1)
			if err := sleepContext(ctx, backoff); err != nil {
				return nil, err
			}
		}
	}

	return nil, fmt.Errorf("failed to get feed after %d retries: %w", c.config.NumRetries, lastErr)
}

func (c *Client) fetchOnce(ctx context.Context, pageURL string, firstPage bool) (*AtomFeed, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP error: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var feed AtomFeed
	if err := xml.Unmarshal(body, &feed); err != nil {
		return nil, err
	}

	if !firstPage && len(feed.Entries) == 0 {
		return nil, fmt.Errorf("no results found")
	}

	return &feed, nil
}

func contextCauseError(ctx context.Context, err error) error {
	ctxErr := ctx.Err()
	if ctxErr == nil {
		return nil
	}
	if err == nil {
		return ctxErr
	}
	if errors.Is(err, ctxErr) {
		return err
	}
	return fmt.Errorf("%w: %w", ctxErr, err)
}

func (c *Client) waitRateLimit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.config.DelaySeconds <= 0 {
		return nil
	}

	c.mu.Lock()
	if c.rateGate == nil {
		c.rateGate = make(chan struct{}, 1)
	}
	gate := c.rateGate
	c.mu.Unlock()

	select {
	case gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-gate }()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.mu.Lock()
		now := time.Now()
		target := c.nextRequest
		if c.lastRequest != nil {
			if fromLast := c.lastRequest.Add(c.config.DelaySeconds); fromLast.After(target) {
				target = fromLast
			}
		}
		if !target.After(now) {
			c.nextRequest = now.Add(c.config.DelaySeconds)
			c.mu.Unlock()
			return nil
		}
		wait := target.Sub(now)
		c.mu.Unlock()

		if err := sleepContext(ctx, wait); err != nil {
			return err
		}
	}
}

func (c *Client) recordLastRequest() {
	now := time.Now()
	c.mu.Lock()
	c.lastRequest = &now
	if c.config.DelaySeconds > 0 {
		if next := now.Add(c.config.DelaySeconds); next.After(c.nextRequest) {
			c.nextRequest = next
		}
	}
	c.mu.Unlock()
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// AtomFeed atom feed structure
type AtomFeed struct {
	XMLName      xml.Name    `xml:"feed"`
	Title        string      `xml:"title"`
	ID           string      `xml:"id"`
	Updated      string      `xml:"updated"`
	TotalResults string      `xml:"totalResults"`
	StartIndex   string      `xml:"startIndex"`
	ItemsPerPage string      `xml:"itemsPerPage"`
	Entries      []AtomEntry `xml:"entry"`
}

// AtomEntry atom entry structure
type AtomEntry struct {
	ID         string         `xml:"id"`
	Updated    string         `xml:"updated"`
	Published  string         `xml:"published"`
	Title      string         `xml:"title"`
	Summary    string         `xml:"summary"`
	Authors    []AtomAuthor   `xml:"author"`
	Categories []AtomCategory `xml:"category"`
	Links      []AtomLink     `xml:"link"`
}

// AtomAuthor atom author structure
type AtomAuthor struct {
	Name string `xml:"name"`
}

// AtomCategory atom category structure
type AtomCategory struct {
	Term string `xml:"term,attr"`
}

// AtomLink atom link structure
type AtomLink struct {
	Href  string `xml:"href,attr"`
	Rel   string `xml:"rel,attr"`
	Type  string `xml:"type,attr"`
	Title string `xml:"title,attr"`
}

// ArxivEntry arxiv entry structure
type ArxivEntry struct {
	Comment         string `xml:"http://arxiv.org/schemas/atom comment"`
	JournalRef      string `xml:"http://arxiv.org/schemas/atom journal_ref"`
	DOI             string `xml:"http://arxiv.org/schemas/atom doi"`
	PrimaryCategory struct {
		Term string `xml:"term,attr"`
	} `xml:"http://arxiv.org/schemas/atom primary_category"`
}

// parseEntry parse atom entry to result
func parseEntry(entry AtomEntry) (Result, error) {
	updated, _ := time.Parse(time.RFC3339, entry.Updated)
	published, _ := time.Parse(time.RFC3339, entry.Published)

	authors := make([]Author, len(entry.Authors))
	for i, author := range entry.Authors {
		authors[i] = Author{Name: author.Name}
	}

	categories := make([]string, len(entry.Categories))
	for i, category := range entry.Categories {
		categories[i] = category.Term
	}

	var primaryCategory string
	if len(categories) > 0 {
		primaryCategory = categories[0]
	}

	links := make([]Link, len(entry.Links))
	var pdfURL string
	for i, link := range entry.Links {
		links[i] = Link{
			Href:        link.Href,
			Title:       link.Title,
			Rel:         link.Rel,
			ContentType: link.Type,
		}
		if link.Rel == "related" && link.Type == "application/pdf" {
			pdfURL = link.Href
		}
	}

	entryID := entry.ID
	if strings.Contains(entryID, "arxiv.org/abs/") {
		entryID = strings.Split(entryID, "arxiv.org/abs/")[1]
	}

	return Result{
		EntryID:         entryID,
		Updated:         updated,
		Published:       published,
		Title:           strings.TrimSpace(entry.Title),
		Authors:         authors,
		Summary:         strings.TrimSpace(entry.Summary),
		Comment:         "",
		JournalRef:      "",
		DOI:             "",
		PrimaryCategory: primaryCategory,
		Categories:      categories,
		Links:           links,
		PdfURL:          pdfURL,
	}, nil
}
