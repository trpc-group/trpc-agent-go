//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package httpfetch provides the HTTP webfetch tool.
package httpfetch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	pdfpkg "github.com/dslipak/pdf"
	"golang.org/x/net/html"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
	"trpc.group/trpc-go/trpc-agent-go/tool/webfetch/internal/urlfilter"
)

const (
	defaultTimeout = 30 * time.Second
	maxURLs        = 20

	maxHTTPErrorBodyLength = 512
)

var errNoVisibleHTMLText = errors.New("HTML response contained no visible text")

// Option configures the WebFetch tool.
type Option func(*config)

type config struct {
	httpClient            *http.Client
	timeout               time.Duration
	timeoutSet            bool
	maxContentLength      int
	maxTotalContentLength int
	allowedDomains        []string
	blockedDomains        []string
	mainContentOnly       bool
	blockSearchPages      bool
	detectBlockedPages    bool
}

// WithHTTPClient sets the HTTP client.
func WithHTTPClient(c *http.Client) Option {
	return func(cfg *config) {
		cfg.httpClient = c
	}
}

// WithMaxContentLength sets the maximum content length for a single URL.
// 0 means unlimited.
func WithMaxContentLength(limit int) Option {
	return func(cfg *config) {
		cfg.maxContentLength = limit
	}
}

// WithMaxTotalContentLength sets the maximum total content length for all URLs.
// 0 means unlimited.
func WithMaxTotalContentLength(limit int) Option {
	return func(cfg *config) {
		cfg.maxTotalContentLength = limit
	}
}

// WithAllowedDomains sets the list of allowed domains or URL patterns.
// If provided, only URLs matching one of these patterns (host and optional path prefix) will be allowed.
// Examples: "example.com" (allows all paths), "example.com/docs" (allows /docs/...).
func WithAllowedDomains(domains []string) Option {
	return func(cfg *config) {
		cfg.allowedDomains = domains
	}
}

// WithBlockedDomains sets the list of blocked domains or URL patterns.
// URLs matching one of these patterns will be blocked.
func WithBlockedDomains(domains []string) Option {
	return func(cfg *config) {
		cfg.blockedDomains = domains
	}
}

// WithMainContentExtraction enables heuristic main-content extraction for
// HTML pages. It is off by default to preserve full-page conversion.
func WithMainContentExtraction(enabled bool) Option {
	return func(cfg *config) {
		cfg.mainContentOnly = enabled
	}
}

// WithSearchResultPageBlocking makes web_fetch reject common search-engine
// result pages. It is off by default for SDK compatibility; applications that
// provide dedicated search tools can enable it to keep web_fetch focused on
// known result URLs.
func WithSearchResultPageBlocking(enabled bool) Option {
	return func(cfg *config) {
		cfg.blockSearchPages = enabled
	}
}

// WithBlockedPageDetection makes web_fetch return a structured error when an
// otherwise successful response looks like a CAPTCHA, Cloudflare, or anti-bot
// challenge page. It is off by default for SDK compatibility.
func WithBlockedPageDetection(enabled bool) Option {
	return func(cfg *config) {
		cfg.detectBlockedPages = enabled
	}
}

// WithTimeout sets the HTTP request timeout. When combined with WithHTTPClient,
// the custom client's Transport/Proxy/Jar settings are preserved via shallow
// copy - the caller's original *http.Client is never mutated.
// Passing 0 explicitly disables the default 30s timeout (Go http.Client
// treats Timeout==0 as "no timeout"). Negative values are ignored.
func WithTimeout(timeout time.Duration) Option {
	return func(cfg *config) {
		if timeout < 0 {
			return
		}
		cfg.timeout = timeout
		cfg.timeoutSet = true
	}
}

// fetchRequest is the input for the tool.
type fetchRequest struct {
	URLS []string `json:"urls" jsonschema:"description=The list of URLs to fetch content from"`
}

// fetchResponse is the output.
type fetchResponse struct {
	Results []resultItem `json:"results"`
	Summary string       `json:"summary"`
}

type resultItem struct {
	RetrievedURL string `json:"retrieved_url"`
	StatusCode   int    `json:"status_code,omitempty"`
	ContentType  string `json:"content_type,omitempty"`
	Content      string `json:"content,omitempty"`
	Error        string `json:"error,omitempty"`
}

// resolveHTTPClient builds the final *http.Client from config, applying
// nil fallback and timeout override via shallow copy - the caller's
// original client is never mutated.
func resolveHTTPClient(cfg *config) *http.Client {
	client := cfg.httpClient
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}
	if cfg.timeoutSet {
		cloned := *client
		cloned.Timeout = cfg.timeout
		client = &cloned
	}
	return client
}

// NewTool creates the web-fetch tool.
func NewTool(opts ...Option) tool.CallableTool {
	cfg := &config{
		httpClient: &http.Client{Timeout: defaultTimeout},
	}
	for _, opt := range opts {
		opt(cfg)
	}

	client := resolveHTTPClient(cfg)

	t := &webFetchTool{
		client:                client,
		maxContentLength:      cfg.maxContentLength,
		maxTotalContentLength: cfg.maxTotalContentLength,
		mainContentOnly:       cfg.mainContentOnly,
		blockSearchPages:      cfg.blockSearchPages,
		detectBlockedPages:    cfg.detectBlockedPages,
	}

	// Register urlValidators
	// 1. Blocked domains
	for _, blocked := range cfg.blockedDomains {
		t.urlValidators = append(t.urlValidators, urlfilter.URLValidator{
			Filter: urlfilter.NewBlockPatternFilter(blocked),
			ErrMsg: fmt.Sprintf("URL matches blocked pattern: %s", blocked),
		})
	}

	// 2. Allowed domains
	if len(cfg.allowedDomains) > 0 {
		t.urlValidators = append(t.urlValidators, urlfilter.URLValidator{
			Filter: urlfilter.NewAllowPatternsFilter(cfg.allowedDomains),
			ErrMsg: "URL does not match any allowed pattern",
		})
	}

	return function.NewFunctionTool(
		t.fetch,
		function.WithName("web_fetch"),
		function.WithDescription(t.description()),
	)
}

type webFetchTool struct {
	client                *http.Client
	maxContentLength      int
	maxTotalContentLength int
	mainContentOnly       bool
	blockSearchPages      bool
	detectBlockedPages    bool
	urlValidators         []urlfilter.URLValidator
}

func (t *webFetchTool) description() string {
	desc := "Fetches and extracts text content from a list of URLs. " +
		"Supports up to 20 URLs. Useful for summarizing, comparing, " +
		"or extracting information from web pages. Supports HTML, " +
		"text-like responses, JSON, and PDFs."
	if t.blockSearchPages {
		desc += " Search-result pages are blocked; use dedicated " +
			"search tools first, then fetch known result URLs."
	}
	if t.detectBlockedPages {
		desc += " CAPTCHA, Cloudflare, unusual-traffic, and anti-bot " +
			"challenge pages are reported as blocked instead of " +
			"returned as usable content."
	}
	return desc
}

func (t *webFetchTool) fetch(ctx context.Context, req fetchRequest) (fetchResponse, error) {
	if len(req.URLS) == 0 {
		return fetchResponse{Summary: "No URLs provided"}, nil
	}

	// Deduplicate URLs
	uniqueURLs := make(map[string]struct{})
	var targetURLs []string
	for _, u := range req.URLS {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if _, exists := uniqueURLs[u]; !exists {
			uniqueURLs[u] = struct{}{}
			targetURLs = append(targetURLs, u)
		}
	}

	if len(targetURLs) > maxURLs {
		targetURLs = targetURLs[:maxURLs]
	}

	var wg sync.WaitGroup
	results := make([]resultItem, len(targetURLs))

	for i, u := range targetURLs {
		wg.Add(1)
		go func(index int, urlStr string) {
			defer wg.Done()
			item := t.fetchOne(ctx, urlStr)
			results[index] = item
		}(i, u)
	}
	wg.Wait()

	// Apply total length limit
	if t.maxTotalContentLength > 0 {
		currentTotal := 0
		for i := range results {
			if results[i].Error != "" {
				continue
			}
			contentLen := len(results[i].Content)
			if currentTotal >= t.maxTotalContentLength {
				results[i].Content = "" // Or maybe a note like "[Truncated due to total limit]"
				results[i].Error = "Content truncated due to total length limit"
			} else if currentTotal+contentLen > t.maxTotalContentLength {
				allowed := t.maxTotalContentLength - currentTotal
				results[i].Content = truncateString(results[i].Content, allowed)
				currentTotal += len(results[i].Content)
			} else {
				currentTotal += contentLen
			}
		}
	}

	return fetchResponse{
		Results: results,
		Summary: fmt.Sprintf("Fetched %d URLs", len(targetURLs)),
	}, nil
}

func (t *webFetchTool) fetchOne(ctx context.Context, urlStr string) resultItem {
	item := resultItem{
		RetrievedURL: urlStr,
	}

	if err := urlfilter.CheckURL(t.urlValidators, urlStr); err != nil {
		item.Error = err.Error()
		return item
	}
	if t.blockSearchPages {
		if name, ok := blockedSearchResultPage(urlStr); ok {
			item.Error = blockedSearchResultPageError(name)
			return item
		}
	}

	req, err := http.NewRequestWithContext(ctx, "GET", urlStr, nil)
	if err != nil {
		return item
	}
	req.Header.Set("User-Agent", "trpc-agent-go/web-fetch")

	resp, err := t.client.Do(req)
	if err != nil {
		item.Error = err.Error()
		return item
	}
	defer resp.Body.Close()
	if t.blockSearchPages && resp.Request != nil &&
		resp.Request.URL != nil {
		if name, ok := blockedSearchResultPage(
			resp.Request.URL.String(),
		); ok {
			item.Error = blockedSearchResultPageError(name)
			return item
		}
	}

	contentType := resp.Header.Get("Content-Type")
	// Parse media type (ignore parameters like charset)
	item.ContentType = strings.Split(contentType, ";")[0]
	item.ContentType = strings.ToLower(strings.TrimSpace(item.ContentType))
	item.StatusCode = resp.StatusCode

	if item.StatusCode < 200 || item.StatusCode >= 300 {
		item.Error = httpStatusError(resp, t.detectBlockedPages)
		return item
	}

	var content string
	var processErr error

	if item.ContentType == "text/html" {
		content, processErr = convertHTMLToMarkdownWithOptions(
			resp.Body,
			t.mainContentOnly,
		)
	} else if item.ContentType == "application/pdf" {
		content, processErr = readPDFAsText(
			resp.Body,
			t.maxContentLength,
		)
	} else if isSupportedTextType(item.ContentType) {
		content, processErr = readBodyAsString(resp.Body)
	} else {
		item.Error = unsupportedContentTypeError(item.ContentType)
		return item
	}

	if processErr != nil {
		item.Error = processErr.Error()
		return item
	}
	if t.detectBlockedPages {
		if reason, ok := blockedFetchPageReason(content); ok {
			item.Content = ""
			item.Error = blockedFetchPageError(reason)
			return item
		}
	}

	// Apply per-URL limit
	if t.maxContentLength > 0 && len(content) > t.maxContentLength {
		content = truncateString(content, t.maxContentLength)
	}

	item.Content = content
	return item
}

func httpStatusError(resp *http.Response, detectBlockedPages bool) string {
	msg := fmt.Sprintf("HTTP status %s", resp.Status)
	if snippet := httpErrorBodySnippet(resp); snippet != "" {
		msg += "; body: " + snippet
		if detectBlockedPages {
			if reason, ok := blockedFetchPageReason(snippet); ok {
				msg += "; " + blockedFetchPageError(reason)
			}
		}
	}
	return msg
}

func httpErrorBodySnippet(resp *http.Response) string {
	data, err := io.ReadAll(io.LimitReader(
		resp.Body,
		maxHTTPErrorBodyLength+1,
	))
	if err != nil {
		return ""
	}
	truncated := len(data) > maxHTTPErrorBodyLength
	if truncated {
		data = data[:maxHTTPErrorBodyLength]
	}
	text := string(data)
	contentType := strings.Split(resp.Header.Get("Content-Type"), ";")[0]
	if strings.EqualFold(strings.TrimSpace(contentType), "text/html") {
		if converted, err := convertHTMLToMarkdownWithOptions(
			bytes.NewReader(data),
			true,
		); err == nil {
			text = converted
		}
	}
	text = strings.ToValidUTF8(text, "")
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return ""
	}
	if truncated {
		text += "..."
	}
	return text
}

func unsupportedContentTypeError(contentType string) string {
	contentType = strings.TrimSpace(contentType)
	if contentType == "" {
		contentType = "unknown"
	}
	msg := fmt.Sprintf("unsupported content type: %s", contentType)
	return msg + "; web_fetch extracts HTML, text-like responses, JSON, " +
		"and PDFs. For other binary documents, download the file and " +
		"use an appropriate document-reading tool instead."
}

type searchResultPageRule struct {
	Name      string
	Host      string
	Paths     []string
	QueryKeys []string
}

var searchResultPageRules = []searchResultPageRule{
	{
		Name:      "DuckDuckGo search",
		Host:      "duckduckgo.com",
		Paths:     []string{"/"},
		QueryKeys: []string{"q"},
	},
	{
		Name:      "DuckDuckGo HTML search",
		Host:      "html.duckduckgo.com",
		Paths:     []string{"/html", "/html/"},
		QueryKeys: []string{"q"},
	},
	{
		Name:      "DuckDuckGo Lite search",
		Host:      "lite.duckduckgo.com",
		Paths:     []string{"/lite", "/lite/"},
		QueryKeys: []string{"q"},
	},
	{
		Name:      "Google search",
		Host:      "google.com",
		Paths:     []string{"/search"},
		QueryKeys: []string{"q"},
	},
	{
		Name:      "Google Scholar search",
		Host:      "scholar.google.com",
		Paths:     []string{"/scholar"},
		QueryKeys: []string{"q"},
	},
	{
		Name:      "Google cached search",
		Host:      "webcache.googleusercontent.com",
		Paths:     []string{"/search"},
		QueryKeys: []string{"q"},
	},
	{
		Name:      "Bing search",
		Host:      "bing.com",
		Paths:     []string{"/search"},
		QueryKeys: []string{"q"},
	},
	{
		Name:      "Brave Search",
		Host:      "search.brave.com",
		Paths:     []string{"/search"},
		QueryKeys: []string{"q"},
	},
	{
		Name:      "Yahoo search",
		Host:      "search.yahoo.com",
		Paths:     []string{"/search"},
		QueryKeys: []string{"p", "q"},
	},
}

func blockedSearchResultPage(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	host := normalizeSearchHost(u.Hostname())
	if host == "" {
		return "", false
	}
	path := strings.ToLower(strings.TrimSpace(u.Path))
	if path == "" {
		path = "/"
	}
	for i := range searchResultPageRules {
		rule := searchResultPageRules[i]
		if !hostMatchesSearchDomain(host, rule.Host) {
			continue
		}
		if !searchResultPathMatches(path, rule.Paths) {
			continue
		}
		if !searchResultQueryMatches(u, rule.QueryKeys) {
			continue
		}
		return rule.Name, true
	}
	return "", false
}

func normalizeSearchHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimSuffix(host, ".")
	return strings.TrimPrefix(host, "www.")
}

func hostMatchesSearchDomain(host string, domain string) bool {
	domain = normalizeSearchHost(domain)
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func searchResultPathMatches(path string, allowed []string) bool {
	for _, raw := range allowed {
		allowedPath := strings.ToLower(strings.TrimSpace(raw))
		if allowedPath == "" {
			continue
		}
		if path == allowedPath {
			return true
		}
		if strings.HasSuffix(allowedPath, "/") {
			continue
		}
		if strings.HasPrefix(path, allowedPath+"/") {
			return true
		}
	}
	return false
}

func searchResultQueryMatches(u *url.URL, keys []string) bool {
	if len(keys) == 0 {
		return true
	}
	query := u.Query()
	for _, key := range keys {
		if strings.TrimSpace(query.Get(key)) != "" {
			return true
		}
	}
	return false
}

func blockedSearchResultPageError(name string) string {
	return "web_fetch search-result page is blocked: " + name +
		". Use dedicated search tools first, then use web_fetch for " +
		"known result URLs, APIs, archives, or direct source pages."
}

func blockedFetchPageReason(text string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return "", false
	}
	if looksLikeCloudflareChallenge(lower) {
		return "Cloudflare or browser challenge", true
	}
	if containsAll(lower, "unusual traffic", "computer network") ||
		containsAll(lower, "systems have detected", "unusual traffic") {
		return "unusual-traffic warning", true
	}
	if strings.Contains(lower, "captcha") &&
		containsAny(lower, "verify", "human", "robot", "challenge") {
		return "CAPTCHA challenge", true
	}
	if containsAny(
		lower,
		"verify you are human",
		"checking if the site connection is secure",
		"review the security of your connection",
		"enable javascript and cookies to continue",
	) {
		return "human-verification challenge", true
	}
	if looksLikeShortBotChallenge(lower) {
		return "bot-check challenge", true
	}
	return "", false
}

func looksLikeShortBotChallenge(text string) bool {
	if len(text) > 1200 || !containsAny(
		text,
		"bot check",
		"anti-bot",
		"anti automation",
		"anti-automation",
	) {
		return false
	}
	return containsAny(
		text,
		"access denied",
		"blocked",
		"challenge",
		"enable javascript",
		"security check",
		"verify",
	)
}

func looksLikeCloudflareChallenge(text string) bool {
	if isShortJustAMomentPage(text) {
		return true
	}
	if containsAny(
		text,
		"# just a moment",
		"<title>just a moment",
		"\njust a moment",
	) {
		return true
	}
	if strings.Contains(text, "just a moment") &&
		containsAny(
			text,
			"cloudflare",
			"security of your connection",
			"checking your browser",
		) {
		return true
	}
	return containsAny(
		text,
		"cloudflare ray id",
		"checking your browser before accessing",
	)
}

func isShortJustAMomentPage(text string) bool {
	compact := strings.Join(strings.Fields(text), " ")
	compact = strings.Trim(compact, ".!。 \t\r\n")
	if len(compact) > 80 {
		return false
	}
	return compact == "just a moment"
}

func blockedFetchPageError(reason string) string {
	return "web_fetch page appears blocked by CAPTCHA, Cloudflare, " +
		"unusual-traffic, bot-check, or anti-automation protection. " +
		"Treat this route as blocked and switch to dedicated search " +
		"tools, direct source URLs, APIs, archives, or existing " +
		"evidence instead of retrying it. Detected: " + reason + "."
}

func containsAny(text string, values ...string) bool {
	for _, value := range values {
		if strings.Contains(text, value) {
			return true
		}
	}
	return false
}

func containsAll(text string, values ...string) bool {
	for _, value := range values {
		if !strings.Contains(text, value) {
			return false
		}
	}
	return true
}

// truncateString truncates a string to n bytes, ensuring valid UTF-8.
func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// If we cut exactly at n, check if it's a valid boundary.
	// Simple approach: convert to runes if we cared about rune count, but "length" usually implies bytes/storage.
	// However, chopping bytes can split characters.
	// Safe approach: iterate runes until byte count exceeds n.

	if n <= 0 {
		return ""
	}

	var sb strings.Builder
	currentLen := 0
	for _, r := range s {
		rLen := len(string(r))
		if currentLen+rLen > n {
			break
		}
		sb.WriteRune(r)
		currentLen += rLen
	}
	return sb.String()
}

func isSupportedTextType(mediaType string) bool {
	switch mediaType {
	case "application/json",
		"text/plain",
		"text/xml",
		"text/css",
		"text/javascript",
		"text/csv",
		"text/rtf":
		return true
	default:
		return false
	}
}

// readBodyAsString reads the entire content of an io.Reader into a string.
func readBodyAsString(r io.Reader) (string, error) {
	buf := new(strings.Builder)
	_, err := io.Copy(buf, r)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}
	return buf.String(), nil
}

const pdfLineYTolerance = 2.0

func readPDFAsText(r io.Reader, maxBodyBytes int) (string, error) {
	data, err := readPDFBody(r, maxBodyBytes)
	if err != nil {
		return "", err
	}
	reader, err := pdfpkg.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("read pdf: %w", err)
	}

	var text strings.Builder
	pageCount := reader.NumPage()
	for pageIndex := 1; pageIndex <= pageCount; pageIndex++ {
		pageText, err := readPDFPageText(reader.Page(pageIndex))
		if err != nil {
			return "", fmt.Errorf("read pdf page %d: %w", pageIndex, err)
		}
		pageText = strings.TrimSpace(pageText)
		if pageText == "" {
			continue
		}
		if text.Len() > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(pageText)
	}
	return strings.ToValidUTF8(text.String(), ""), nil
}

func readPDFBody(r io.Reader, maxBodyBytes int) ([]byte, error) {
	if maxBodyBytes <= 0 {
		data, err := io.ReadAll(r)
		if err != nil {
			return nil, fmt.Errorf("failed to read response body: %w", err)
		}
		return data, nil
	}
	data, err := io.ReadAll(io.LimitReader(r, int64(maxBodyBytes)+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	if len(data) > maxBodyBytes {
		return nil, fmt.Errorf(
			"pdf response body exceeds per-url content limit of %d bytes",
			maxBodyBytes,
		)
	}
	return data, nil
}

func readPDFPageText(page pdfpkg.Page) (text string, err error) {
	if page.V.IsNull() {
		return "", nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("read pdf page content: %v", recovered)
		}
	}()
	return pdfPageText(page.Content().Text), nil
}

func pdfPageText(text []pdfpkg.Text) string {
	if len(text) == 0 {
		return ""
	}
	fragments := append([]pdfpkg.Text(nil), text...)
	sort.Sort(pdfpkg.TextVertical(fragments))

	var b strings.Builder
	var last pdfpkg.Text
	haveLast := false
	for _, fragment := range fragments {
		if fragment.S == "" {
			continue
		}
		if haveLast {
			if math.Abs(fragment.Y-last.Y) > pdfLineYTolerance {
				trimTrailingSpaces(&b)
				b.WriteByte('\n')
			} else if shouldSeparatePDFText(last, fragment) {
				b.WriteByte(' ')
			}
		}
		b.WriteString(fragment.S)
		last = fragment
		haveLast = true
	}
	return b.String()
}

func shouldSeparatePDFText(prev, next pdfpkg.Text) bool {
	if strings.HasSuffix(prev.S, " ") || strings.HasPrefix(next.S, " ") {
		return false
	}
	gap := next.X - (prev.X + prev.W)
	if gap <= 0 {
		return false
	}
	size := math.Max(prev.FontSize, next.FontSize)
	if size <= 0 {
		size = 12
	}
	return gap > size*0.25
}

func trimTrailingSpaces(b *strings.Builder) {
	s := b.String()
	trimmed := strings.TrimRight(s, " \t")
	if len(trimmed) == len(s) {
		return
	}
	b.Reset()
	b.WriteString(trimmed)
}

func convertHTMLToMarkdown(r io.Reader) (string, error) {
	return convertHTMLToMarkdownWithOptions(r, false)
}

func convertHTMLToMarkdownWithOptions(
	r io.Reader,
	mainContentOnly bool,
) (string, error) {
	bodyBytes, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}

	conv := converter.NewConverter(
		converter.WithPlugins(
			base.NewBasePlugin(),
			commonmark.NewCommonmarkPlugin(),
		),
	)
	source := markdownSourceHTML(bodyBytes, mainContentOnly)
	markdown, err := conv.ConvertString(source)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(markdown) == "" {
		text, fallbackErr := htmlVisibleTextFallback([]byte(source))
		if errors.Is(fallbackErr, errNoVisibleHTMLText) {
			return markdown, nil
		}
		if fallbackErr != nil {
			return "", fallbackErr
		}
		return text, nil
	}

	return markdown, nil
}

func htmlVisibleTextFallback(raw []byte) (string, error) {
	return htmlVisibleTextFallbackFromReader(bytes.NewReader(raw), raw)
}

func htmlVisibleTextFallbackFromReader(
	r io.Reader,
	_ []byte,
) (string, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return "", fmt.Errorf("parse HTML for visible-text fallback: %w", err)
	}

	var chunks []string
	walkHTML(doc, func(n *html.Node) {
		if n.Type != html.TextNode || hasInvisibleHTMLAncestor(n.Parent) {
			return
		}
		text := strings.Join(strings.Fields(n.Data), " ")
		if text != "" {
			chunks = append(chunks, text)
		}
	})
	if len(chunks) == 0 {
		return "", errNoVisibleHTMLText
	}
	return strings.Join(chunks, "\n"), nil
}

func markdownSourceHTML(raw []byte, mainContentOnly bool) string {
	if !mainContentOnly {
		return string(raw)
	}

	doc, err := html.Parse(bytes.NewReader(raw))
	if err != nil {
		return string(raw)
	}

	node := preferredContentNode(doc)
	if node == nil {
		node = doc
	}
	removeNoisyHTMLNodes(node)

	var out strings.Builder
	if err := html.Render(&out, node); err != nil {
		return string(raw)
	}
	if strings.TrimSpace(out.String()) == "" {
		return string(raw)
	}
	return out.String()
}

func preferredContentNode(root *html.Node) *html.Node {
	if node := findHTMLNode(root, func(n *html.Node) bool {
		return n.Type == html.ElementNode && htmlAttr(n, "role") == "main"
	}); node != nil {
		return node
	}
	if node := findHTMLNode(root, func(n *html.Node) bool {
		return n.Type == html.ElementNode &&
			(n.Data == "main" || n.Data == "article")
	}); node != nil {
		return node
	}
	return bestContentNode(root)
}

func bestContentNode(root *html.Node) *html.Node {
	var best *html.Node
	bestScore := 0
	walkHTML(root, func(n *html.Node) {
		if !isContentCandidateNode(n) {
			return
		}
		score := visibleTextLen(n)
		if score > bestScore {
			best = n
			bestScore = score
		}
	})
	return best
}

func isContentCandidateNode(n *html.Node) bool {
	if n == nil || n.Type != html.ElementNode || isNoisyHTMLNode(n) {
		return false
	}
	switch strings.ToLower(n.Data) {
	case "main", "article", "section", "div":
		return true
	default:
		return false
	}
}

func visibleTextLen(n *html.Node) int {
	if n == nil || isNoisyHTMLNode(n) {
		return 0
	}
	if n.Type == html.TextNode {
		return len(strings.TrimSpace(n.Data))
	}
	total := 0
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		total += visibleTextLen(child)
	}
	return total
}

func walkHTML(root *html.Node, visit func(*html.Node)) {
	if root == nil {
		return
	}
	visit(root)
	for child := root.FirstChild; child != nil; child = child.NextSibling {
		walkHTML(child, visit)
	}
}

func findHTMLNode(
	root *html.Node,
	matches func(*html.Node) bool,
) *html.Node {
	if root == nil {
		return nil
	}
	if matches(root) {
		return root
	}
	for child := root.FirstChild; child != nil; child = child.NextSibling {
		if found := findHTMLNode(child, matches); found != nil {
			return found
		}
	}
	return nil
}

func removeNoisyHTMLNodes(root *html.Node) {
	for child := root.FirstChild; child != nil; {
		next := child.NextSibling
		if isNoisyHTMLNode(child) {
			root.RemoveChild(child)
		} else {
			removeNoisyHTMLNodes(child)
		}
		child = next
	}
}

func isNoisyHTMLNode(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	if isInvisibleHTMLNode(n) {
		return true
	}
	switch strings.ToLower(n.Data) {
	case "nav", "header", "footer", "form":
		return true
	}
	return false
}

func hasInvisibleHTMLAncestor(n *html.Node) bool {
	for n != nil {
		if isInvisibleHTMLNode(n) {
			return true
		}
		n = n.Parent
	}
	return false
}

func isInvisibleHTMLNode(n *html.Node) bool {
	if n == nil || n.Type != html.ElementNode {
		return false
	}
	switch strings.ToLower(n.Data) {
	case "script", "style", "noscript", "template", "svg":
		return true
	}
	if hasHTMLAttr(n, "hidden") {
		return true
	}
	if strings.EqualFold(htmlAttr(n, "aria-hidden"), "true") {
		return true
	}
	style := strings.ToLower(htmlAttr(n, "style"))
	return strings.Contains(style, "display:none") ||
		strings.Contains(style, "display: none") ||
		strings.Contains(style, "visibility:hidden") ||
		strings.Contains(style, "visibility: hidden")
}

func htmlAttr(n *html.Node, key string) string {
	if n == nil {
		return ""
	}
	for i := range n.Attr {
		if strings.EqualFold(n.Attr[i].Key, key) {
			return strings.TrimSpace(n.Attr[i].Val)
		}
	}
	return ""
}

func hasHTMLAttr(n *html.Node, key string) bool {
	if n == nil {
		return false
	}
	for i := range n.Attr {
		if strings.EqualFold(n.Attr[i].Key, key) {
			return true
		}
	}
	return false
}
