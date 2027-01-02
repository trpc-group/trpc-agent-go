//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package httpfetch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pdfpkg "github.com/dslipak/pdf"
	"github.com/go-pdf/fpdf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type errReader struct{}

func (errReader) Read(_ []byte) (int, error) {
	return 0, errors.New("read failed")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(
	req *http.Request,
) (*http.Response, error) {
	return f(req)
}

func TestBlockedFetchPageReasonIgnoresSecurityArticleTerms(t *testing.T) {
	t.Parallel()

	reason, blocked := blockedFetchPageReason(
		"This security article compares anti-bot systems, CAPTCHA " +
			"providers, and bot check terminology without blocking access.",
	)
	require.False(t, blocked)
	require.Empty(t, reason)

	reason, blocked = blockedFetchPageReason(
		"Anti-bot security check: access blocked; verify to continue.",
	)
	require.True(t, blocked)
	require.Contains(t, reason, "bot-check")
}

func TestWebFetch(t *testing.T) {
	// Mock server
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/page1" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><h1>Hello</h1><p>World</p></body></html>`)
		} else if r.URL.Path == "/page2" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><div>Foo Bar</div></body></html>`)
		} else {
			w.WriteHeader(404)
		}
	}))
	defer ts.Close()

	tool := NewTool()

	// We call the tool via the interface
	args := fmt.Sprintf(`{"urls": ["%s/page1", "%s/page2"]}`, ts.URL, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp, ok := res.(fetchResponse)
	require.True(t, ok, "Response should be of type fetchResponse")

	assert.Len(t, resp.Results, 2)

	// Order isn't guaranteed due to concurrency, so we check existence.
	foundPage1 := false
	foundPage2 := false

	for _, r := range resp.Results {
		if r.RetrievedURL == ts.URL+"/page1" {
			assert.Contains(t, r.Content, "# Hello")
			assert.Contains(t, r.Content, "World")
			assert.Equal(t, http.StatusOK, r.StatusCode)
			assert.Equal(t, "text/html", r.ContentType)
			foundPage1 = true
		}
		if r.RetrievedURL == ts.URL+"/page2" {
			assert.Contains(t, r.Content, "Foo Bar")
			assert.Equal(t, http.StatusOK, r.StatusCode)
			assert.Equal(t, "text/html", r.ContentType)
			foundPage2 = true
		}
	}

	assert.True(t, foundPage1, "Should have found page1")
	assert.True(t, foundPage2, "Should have found page2")

	// Test 404 case
	args404 := fmt.Sprintf(`{"urls": ["%s/nonexistent"]}`, ts.URL)

	res404, err404 := tool.Call(context.Background(), []byte(args404))
	require.NoError(t, err404)

	resp404, ok404 := res404.(fetchResponse)
	require.True(t, ok404, "Response should be of type fetchResponse")
	assert.Len(t, resp404.Results, 1)
	assert.Equal(t, ts.URL+"/nonexistent", resp404.Results[0].RetrievedURL)
	assert.Equal(t, http.StatusNotFound, resp404.Results[0].StatusCode)
	assert.Equal(t, "", resp404.Results[0].ContentType) // 404 response might not have a content type
	assert.Contains(t, resp404.Results[0].Error, "HTTP status 404")
}

func TestWebFetch_NoURLs(t *testing.T) {
	tool := NewTool()
	res, err := tool.Call(context.Background(), []byte(`{"urls": []}`))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	assert.Empty(t, resp.Results)
	assert.Equal(t, "No URLs provided", resp.Summary)
}

func TestWebFetch_HTTPErrorIncludesStatusTextAndBodySnippet(
	t *testing.T,
) {
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(
				w,
				`<html><body><h1>Too Many Requests</h1></body></html>`,
			)
		},
	))
	defer ts.Close()

	tool := NewTool()
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	require.Len(t, resp.Results, 1)
	require.Empty(t, resp.Results[0].Content)
	require.Contains(
		t,
		resp.Results[0].Error,
		"HTTP status 429 Too Many Requests",
	)
	require.Contains(t, resp.Results[0].Error, "Too Many Requests")
}

func TestWebFetch_HTTPErrorIncludesBlockedPageHintWhenEnabled(
	t *testing.T,
) {
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(
				w,
				`<html><head><title>Just a moment...</title></head>`+
					`<body>Checking if the site connection is secure.</body>`,
			)
		},
	))
	defer ts.Close()

	tool := NewTool(WithBlockedPageDetection(true))
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	require.Len(t, resp.Results, 1)
	require.Empty(t, resp.Results[0].Content)
	require.Contains(t, resp.Results[0].Error, "HTTP status 403")
	require.Contains(t, resp.Results[0].Error, "page appears blocked")
	require.Contains(t, resp.Results[0].Error, "Cloudflare")
}

func TestWebFetch_HTTPErrorDetectsShortJustAMomentBody(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "Just a moment......")
		},
	))
	defer ts.Close()

	tool := NewTool(WithBlockedPageDetection(true))
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	require.Len(t, resp.Results, 1)
	require.Empty(t, resp.Results[0].Content)
	require.Contains(t, resp.Results[0].Error, "HTTP status 403")
	require.Contains(t, resp.Results[0].Error, "page appears blocked")
	require.Contains(t, resp.Results[0].Error, "Cloudflare")
}

func TestWebFetch_BlocksSearchResultPagesWhenEnabled(t *testing.T) {
	tool := NewTool(WithSearchResultPageBlocking(true))
	args := `{"urls": ["https://www.google.com/search?q=openclaw"]}`

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	require.Len(t, resp.Results, 1)
	require.Empty(t, resp.Results[0].Content)
	require.Contains(
		t,
		resp.Results[0].Error,
		"web_fetch search-result page is blocked",
	)
	require.Contains(t, resp.Results[0].Error, "Google search")
}

func TestWebFetch_BlocksRedirectedSearchResultPages(t *testing.T) {
	redirects := 0
	client := &http.Client{
		Transport: roundTripFunc(func(
			req *http.Request,
		) (*http.Response, error) {
			if req.URL.Host == "example.com" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header: http.Header{
						"Location": []string{
							"https://www.google.com/search?q=openclaw",
						},
					},
					Body:    http.NoBody,
					Request: req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"text/html"},
				},
				Body: io.NopCloser(strings.NewReader(
					"<html><body>results</body></html>",
				)),
				Request: req,
			}, nil
		}),
		CheckRedirect: func(
			_ *http.Request,
			_ []*http.Request,
		) error {
			redirects++
			return nil
		},
	}
	tool := NewTool(
		WithHTTPClient(client),
		WithSearchResultPageBlocking(true),
	)

	res, err := tool.Call(
		context.Background(),
		[]byte(`{"urls":["https://example.com/start"]}`),
	)
	require.NoError(t, err)
	response := res.(fetchResponse)
	require.Equal(t, 1, redirects)
	require.Len(t, response.Results, 1)
	require.Contains(
		t,
		response.Results[0].Error,
		"web_fetch search-result page is blocked",
	)
}

func TestWebFetch_DetectsBlockedPagesWhenEnabled(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(
				w,
				`<html><head><title>Just a moment...</title></head>`+
					`<body>Checking if the site connection is secure.</body>`,
			)
		},
	))
	defer ts.Close()

	tool := NewTool(WithBlockedPageDetection(true))
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	require.Len(t, resp.Results, 1)
	require.Empty(t, resp.Results[0].Content)
	require.Contains(t, resp.Results[0].Error, "page appears blocked")
	require.Contains(t, resp.Results[0].Error, "Cloudflare")
}

func TestWebFetch_PlainText(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8") // With params to test cleaning
		fmt.Fprint(w, "This is plain text content.")
	}))
	defer ts.Close()

	tool := NewTool()
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp, ok := res.(fetchResponse)
	require.True(t, ok, "Response should be of type fetchResponse")
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, ts.URL, resp.Results[0].RetrievedURL)
	assert.Equal(t, http.StatusOK, resp.Results[0].StatusCode)
	assert.Equal(t, "text/plain", resp.Results[0].ContentType)
	assert.Equal(t, "This is plain text content.", resp.Results[0].Content)
}

func TestWebFetch_JSON(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"key": "value", "number": 123}`)
	}))
	defer ts.Close()

	tool := NewTool()
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp, ok := res.(fetchResponse)
	require.True(t, ok, "Response should be of type fetchResponse")
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, ts.URL, resp.Results[0].RetrievedURL)
	assert.Equal(t, http.StatusOK, resp.Results[0].StatusCode)
	assert.Equal(t, "application/json", resp.Results[0].ContentType)
	assert.Equal(t, `{"key": "value", "number": 123}`, resp.Results[0].Content)
}

func TestWebFetch_UnsupportedType(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprint(w, `binary data`)
	}))
	defer ts.Close()

	tool := NewTool()
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp, ok := res.(fetchResponse)
	require.True(t, ok, "Response should be of type fetchResponse")
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, ts.URL, resp.Results[0].RetrievedURL)
	assert.Equal(t, http.StatusOK, resp.Results[0].StatusCode)
	assert.Equal(t, "application/octet-stream", resp.Results[0].ContentType)
	assert.Empty(t, resp.Results[0].Content)
	assert.Contains(t, resp.Results[0].Error, "unsupported content type: application/octet-stream")
}

func TestWebFetch_PDF(t *testing.T) {
	pdfBytes := createPDFBytes(t, []string{
		"Quarterly reference works flyer",
		"Life sciences collection",
	})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(pdfBytes)
	}))
	defer ts.Close()

	tool := NewTool()
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp, ok := res.(fetchResponse)
	require.True(t, ok, "Response should be of type fetchResponse")
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, "application/pdf", resp.Results[0].ContentType)
	assert.Empty(t, resp.Results[0].Error)
	assert.Contains(t, resp.Results[0].Content, "Quarterly reference")
	assert.Contains(t, resp.Results[0].Content, "Life sciences")
	assert.Contains(t, resp.Results[0].Content, "works flyer\nLife")
}

func TestWebFetch_PDFRespectsPerURLBodyLimit(t *testing.T) {
	pdfBytes := createPDFBytes(t, []string{
		"Quarterly reference works flyer",
	})
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(pdfBytes)
	}))
	defer ts.Close()

	tool := NewTool(WithMaxContentLength(len(pdfBytes) - 1))
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp, ok := res.(fetchResponse)
	require.True(t, ok, "Response should be of type fetchResponse")
	require.Len(t, resp.Results, 1)
	assert.Equal(t, "application/pdf", resp.Results[0].ContentType)
	assert.Empty(t, resp.Results[0].Content)
	assert.Contains(t, resp.Results[0].Error, "per-url content limit")
}

func TestWebFetch_InvalidPDFReportsParseError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		fmt.Fprint(w, `%PDF-1.7`)
	}))
	defer ts.Close()

	tool := NewTool()
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp, ok := res.(fetchResponse)
	require.True(t, ok, "Response should be of type fetchResponse")
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, "application/pdf", resp.Results[0].ContentType)
	assert.Empty(t, resp.Results[0].Content)
	assert.Contains(t, resp.Results[0].Error, "read pdf")
}

func TestReadPDFPageText_NullPage(t *testing.T) {
	text, err := readPDFPageText(pdfpkg.Page{})
	require.NoError(t, err)
	assert.Empty(t, text)
}

func TestReadPDFBody(t *testing.T) {
	data, err := readPDFBody(strings.NewReader("abcdef"), 0)
	require.NoError(t, err)
	assert.Equal(t, []byte("abcdef"), data)

	data, err = readPDFBody(strings.NewReader("abc"), 3)
	require.NoError(t, err)
	assert.Equal(t, []byte("abc"), data)

	_, err = readPDFBody(strings.NewReader("abcd"), 3)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "per-url content limit")

	_, err = readPDFBody(&failReader{}, 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read response body")

	_, err = readPDFBody(&failReader{}, 3)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read response body")
}

func TestPDFPageTextFormatsFragments(t *testing.T) {
	text := pdfPageText([]pdfpkg.Text{
		{S: "Second line", X: 10, Y: 80, W: 60, FontSize: 12},
		{S: "World ", X: 30, Y: 100, W: 30, FontSize: 12},
		{S: "", X: 5, Y: 100, W: 0, FontSize: 12},
		{S: "Hello", X: 10, Y: 100, W: 15, FontSize: 12},
	})

	assert.Equal(t, "Hello World\nSecond line", text)
	assert.Empty(t, pdfPageText(nil))
}

func TestShouldSeparatePDFText(t *testing.T) {
	assert.False(t, shouldSeparatePDFText(
		pdfpkg.Text{S: "Hello ", X: 0, W: 10, FontSize: 12},
		pdfpkg.Text{S: "World", X: 30, FontSize: 12},
	))
	assert.False(t, shouldSeparatePDFText(
		pdfpkg.Text{S: "Hello", X: 0, W: 10, FontSize: 12},
		pdfpkg.Text{S: " World", X: 30, FontSize: 12},
	))
	assert.False(t, shouldSeparatePDFText(
		pdfpkg.Text{S: "Hello", X: 0, W: 10, FontSize: 12},
		pdfpkg.Text{S: "World", X: 9, FontSize: 12},
	))
	assert.False(t, shouldSeparatePDFText(
		pdfpkg.Text{S: "Hello", X: 0, W: 10, FontSize: 12},
		pdfpkg.Text{S: "World", X: 12, FontSize: 12},
	))
	assert.True(t, shouldSeparatePDFText(
		pdfpkg.Text{S: "Hello", X: 0, W: 10, FontSize: 12},
		pdfpkg.Text{S: "World", X: 30, FontSize: 12},
	))
	assert.True(t, shouldSeparatePDFText(
		pdfpkg.Text{S: "Hello", X: 0, W: 1},
		pdfpkg.Text{S: "World", X: 5},
	))
}

func TestTrimTrailingSpaces(t *testing.T) {
	var b strings.Builder
	b.WriteString("already clean")
	trimTrailingSpaces(&b)
	assert.Equal(t, "already clean", b.String())

	b.WriteString(" \t")
	trimTrailingSpaces(&b)
	assert.Equal(t, "already clean", b.String())
}

func TestWebFetch_PerUrlLimit(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "1234567890")
	}))
	defer ts.Close()

	// Limit to 5 bytes
	tool := NewTool(WithMaxContentLength(5))
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp, ok := res.(fetchResponse)
	require.True(t, ok)
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, "12345", resp.Results[0].Content)
	assert.Equal(t, "text/plain", resp.Results[0].ContentType)
}

func TestWebFetch_TotalLimit(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "12345")
	}))
	defer ts.Close()

	// Total limit 7. Fetch two URLs (5 bytes each).
	// 1st: 5 bytes. Total 5. (OK)
	// 2nd: 5 bytes. Total 10 > 7. Truncate 2nd to 2 bytes (7-5).
	// Note: Order depends on concurrency, but results array is ordered by input.
	// The implementation applies total limit strictly on result array order.

	tool := NewTool(WithMaxTotalContentLength(7))
	args := fmt.Sprintf(`{"urls": ["%s/1", "%s/2"]}`, ts.URL, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp, ok := res.(fetchResponse)
	require.True(t, ok)
	assert.Len(t, resp.Results, 2)

	// The implementation iterates results in order.
	// Result 0: "12345" (len 5)
	// Result 1: "12" (len 2) -> Total 7

	assert.Equal(t, "12345", resp.Results[0].Content)
	assert.Equal(t, "text/plain", resp.Results[0].ContentType)
	assert.Equal(t, "12", resp.Results[1].Content)
	assert.Equal(t, "text/plain", resp.Results[1].ContentType)
}

func TestWebFetch_TruncateUTF8(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		// "你好" is 6 bytes (3 per rune).
		fmt.Fprint(w, "你好")
	}))
	defer ts.Close()

	// Limit to 4 bytes.
	// "你" is 3 bytes. "好" is 3 bytes.
	// 4 bytes is not enough for "你好".
	// truncateString iterates runes.
	// Rune 1 '你': len 3. Current 3 <= 4. Keep.
	// Rune 2 '好': len 3. Current 3+3=6 > 4. Stop.
	// Result should be "你" (3 bytes).

	tool := NewTool(WithMaxContentLength(4))
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp, ok := res.(fetchResponse)
	require.True(t, ok)
	assert.Equal(t, "你", resp.Results[0].Content)
	assert.Equal(t, "text/plain", resp.Results[0].ContentType)
}

func TestConvertHTMLToMarkdown(t *testing.T) {
	htmlContent := `
		<html>
		<head>
			<title>Test Page</title>
			<style>body { color: red; }</style>
		</head>
		<body>
			<h1>Header</h1>
			<h2>Subheader</h2>
			<script>console.log("ignore");</script>
			<p>Paragraph text.</p>
			<ul>
				<li>Item 1</li>
				<li>Item 2</li>
			</ul>
			<p>Check <a href="http://example.com">this link</a>.</p>
			<p><b>Bold</b> and <i>Italic</i></p>
		</body>
		</html>
	`
	// Mock reader
	result, err := convertHTMLToMarkdown(strings.NewReader(htmlContent))
	require.NoError(t, err)

	// Debug output if test fails
	t.Logf("Converted Markdown:%s", result)

	// Check expected markdown content
	expectedParts := []string{
		"# Header",
		"## Subheader",
		"Paragraph text.",
		"- Item 1",
		"- Item 2",
		"Check [this link](http://example.com).",
		"**Bold**",
		"*Italic*",
	}

	for _, part := range expectedParts {
		assert.Contains(t, result, part)
	}

	assert.NotContains(t, result, "console.log")
	assert.NotContains(t, result, "color: red")
}

func TestConvertHTMLToMarkdownKeepsFullPageByDefault(t *testing.T) {
	htmlContent := `
		<html>
		<body>
			<header>Useful header notice</header>
			<main><p>Main article text.</p></main>
			<form><label>Useful form label</label></form>
			<footer>Useful footer citation</footer>
		</body>
		</html>`

	result, err := convertHTMLToMarkdown(strings.NewReader(htmlContent))
	require.NoError(t, err)

	assert.Contains(t, result, "Useful header notice")
	assert.Contains(t, result, "Main article text")
	assert.Contains(t, result, "Useful form label")
	assert.Contains(t, result, "Useful footer citation")
}

func TestConvertHTMLToMarkdownCanPreferMainContent(t *testing.T) {
	htmlContent := `
		<html>
		<body>
			<nav>` + strings.Repeat("Main menu navigation. ", 200) + `</nav>
			<div id="article-body">
				<h1>Moon</h1>
				<table class="infobox">
					<tr><th>Periapsis</th><td>356,400-370,400 km</td></tr>
				</table>
				<p>The Moon is Earth's only natural satellite.</p>
			</div>
			<footer>Footer links</footer>
		</body>
		</html>`

	result, err := convertHTMLToMarkdownWithOptions(
		strings.NewReader(htmlContent),
		true,
	)
	require.NoError(t, err)

	assert.Contains(t, result, "Moon")
	assert.Contains(t, result, "Periapsis")
	assert.Contains(t, result, "356,400-370,400 km")
	assert.NotContains(t, result, "Main menu navigation")
	assert.NotContains(t, result, "Footer links")
}

func TestHTMLVisibleTextFallbackKeepsVisiblePageText(t *testing.T) {
	htmlContent := `
		<html>
		<body>
			<header>Useful header notice</header>
			<script>console.log("hidden")</script>
			<style>.hidden { display: none }</style>
			<div>Visible <span>article</span> text.</div>
			<p hidden>Hidden paragraph.</p>
			<p aria-hidden="true">Aria hidden paragraph.</p>
			<p style="display: none">CSS hidden paragraph.</p>
			<footer>Useful footer citation</footer>
		</body>
		</html>`

	result, err := htmlVisibleTextFallback([]byte(htmlContent))
	require.NoError(t, err)

	assert.Contains(t, result, "Useful header notice")
	assert.Contains(t, result, "Visible")
	assert.Contains(t, result, "article")
	assert.Contains(t, result, "text.")
	assert.Contains(t, result, "Useful footer citation")
	assert.NotContains(t, result, "console.log")
	assert.NotContains(t, result, "display: none")
	assert.NotContains(t, result, "Hidden paragraph")
	assert.NotContains(t, result, "Aria hidden paragraph")
	assert.NotContains(t, result, "CSS hidden paragraph")
}

func TestHTMLVisibleTextFallbackReportsEmptyContent(t *testing.T) {
	result, err := htmlVisibleTextFallback([]byte(`
		<html>
		<body>
			<script>console.log("hidden")</script>
			<style>body { color: red }</style>
		</body>
		</html>`))

	require.Error(t, err)
	assert.Empty(t, result)
	assert.Contains(t, err.Error(), "no visible text")
}

func TestHTMLVisibleTextFallbackReportsParseFailure(t *testing.T) {
	result, err := htmlVisibleTextFallbackFromReader(
		errReader{},
		[]byte("  visible fallback text  "),
	)

	require.Error(t, err)
	assert.Empty(t, result)
	assert.Contains(t, err.Error(), "parse HTML for visible-text fallback")
}

func TestHTMLVisibleTextFallbackReportsParseFailureWithEmptyRawText(
	t *testing.T,
) {
	result, err := htmlVisibleTextFallbackFromReader(errReader{}, nil)

	require.Error(t, err)
	assert.Empty(t, result)
	assert.Contains(t, err.Error(), "parse HTML for visible-text fallback")
}

func TestConvertHTMLToMarkdownKeepsEmptyVisibleHTMLSuccessful(t *testing.T) {
	result, err := convertHTMLToMarkdown(strings.NewReader(`
		<html>
		<body>
			<script>console.log("hidden")</script>
			<style>body { color: red }</style>
		</body>
		</html>`))

	require.NoError(t, err)
	assert.Empty(t, result)
}

func TestWebFetch_MainContentExtractionOption(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `
<html><body>
  <nav>Navigation text</nav>
  <main><h1>Main Heading</h1><p>Main body.</p></main>
  <footer>Footer citation</footer>
</body></html>`)
		},
	))
	defer ts.Close()

	tool := NewTool(WithMainContentExtraction(true))
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)
	resp := res.(fetchResponse)

	require.Len(t, resp.Results, 1)
	assert.Contains(t, resp.Results[0].Content, "Main Heading")
	assert.Contains(t, resp.Results[0].Content, "Main body")
	assert.NotContains(t, resp.Results[0].Content, "Navigation text")
	assert.NotContains(t, resp.Results[0].Content, "Footer citation")
}

func TestWebFetch_WithHTTPClient(t *testing.T) {
	client := &http.Client{Timeout: defaultTimeout}
	tool := NewTool(WithHTTPClient(client))

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "OK")
	}))
	defer ts.Close()

	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)
	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)
	resp := res.(fetchResponse)
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, "OK", resp.Results[0].Content)
}

// failReader is an io.Reader that returns an error on Read.
type failReader struct{}

func (f *failReader) Read(p []byte) (n int, err error) {
	return 0, errors.New("simulated read error")
}

func TestReadBodyAsString_Error(t *testing.T) {
	_, err := readBodyAsString(&failReader{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read response body")
}

func TestConvertHTMLToMarkdown_ReadError(t *testing.T) {
	_, err := convertHTMLToMarkdown(&failReader{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "simulated read error")
}

func TestTruncateString_EdgeCases(t *testing.T) {
	assert.Equal(t, "", truncateString("hello", 0))
	assert.Equal(t, "", truncateString("hello", -1))
	assert.Equal(t, "h", truncateString("hello", 1))
	// Test UTF-8 splitting
	// "你好" -> bytes: [e4 bd a0 e5 a5 bd]
	// limit 4. "你" is 3 bytes. "好" is 3 bytes. 3 <= 4. Result "你"
	assert.Equal(t, "你", truncateString("你好", 4))
	// limit 2. "你" is 3 bytes. 0+3 > 2. Result ""
	assert.Equal(t, "", truncateString("你好", 2))
}

func TestWebFetch_InvalidURL(t *testing.T) {
	// Test http.NewRequestWithContext error
	// URL with control character should fail parsing/request creation
	tool := NewTool()
	// A URL with a space is invalid for NewRequest
	args := `{"urls": ["http://example.com/ foo"]}`
	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)
	resp := res.(fetchResponse)
	assert.Len(t, resp.Results, 1)
	assert.NotEmpty(t, resp.Results[0].Error)
}

func TestWebFetch_ClientDoError(t *testing.T) {
	// Simulate a client error (e.g., connection refused)
	// We can use a closed server URL or invalid port
	tool := NewTool()
	args := `{"urls": ["http://127.0.0.1:0"]}` // Invalid port 0 usually fails immediately or connection refused
	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)
	resp := res.(fetchResponse)
	assert.Len(t, resp.Results, 1)
	assert.NotEmpty(t, resp.Results[0].Error)
}

func TestFetch_TotalLimitExact(t *testing.T) {
	// Test exact limit match
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "abc")
	}))
	defer ts.Close()

	tool := NewTool(WithMaxTotalContentLength(3))
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)
	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)
	resp := res.(fetchResponse)
	assert.Equal(t, "abc", resp.Results[0].Content)
}

func TestFetch_TotalLimitExceeded(t *testing.T) {
	// Test limit exceeded where next item is skipped entirely?
	// Code:
	// if currentTotal >= t.maxTotalContentLength { results[i].Content = ""; Error = "..." }

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "abc")
	}))
	defer ts.Close()

	// Limit 2. Fetch "abc". Should be truncated to "ab". Next should be skipped.
	tool := NewTool(WithMaxTotalContentLength(2))
	args := fmt.Sprintf(`{"urls": ["%s/1", "%s/2"]}`, ts.URL, ts.URL)
	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)
	resp := res.(fetchResponse)

	assert.Equal(t, "ab", resp.Results[0].Content)

	// The second one should be marked as truncated/skipped
	// In loop: currentTotal becomes 2.
	// Next iter: currentTotal (2) >= limit (2).
	assert.Empty(t, resp.Results[1].Content)
	assert.Contains(t, resp.Results[1].Error, "truncated due to total length limit")
}

// ============================================================================
// URL Filtering Tests
// ============================================================================

func TestWebFetch_WithAllowedDomains(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "Allowed content")
	}))
	defer ts.Close()

	// Only allow localhost
	tool := NewTool(WithAllowedDomains([]string{"127.0.0.1"}))

	// This should be allowed
	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)
	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, "Allowed content", resp.Results[0].Content)
	assert.Empty(t, resp.Results[0].Error)
}

func TestWebFetch_WithAllowedDomains_Blocked(t *testing.T) {
	// Only allow example.com
	tool := NewTool(WithAllowedDomains([]string{"example.com"}))

	// Try to fetch from google.com (should be blocked)
	args := `{"urls": ["https://google.com"]}`
	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	assert.Len(t, resp.Results, 1)
	assert.NotEmpty(t, resp.Results[0].Error)
	assert.Contains(t, resp.Results[0].Error, "does not match any allowed pattern")
}

func TestWebFetch_WithBlockedDomains(t *testing.T) {
	// Block malicious.com
	tool := NewTool(WithBlockedDomains([]string{"malicious.com"}))

	// Try to fetch from blocked domain
	args := `{"urls": ["https://malicious.com/page"]}`
	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	assert.Len(t, resp.Results, 1)
	assert.NotEmpty(t, resp.Results[0].Error)
	assert.Contains(t, resp.Results[0].Error, "matches blocked pattern")
}

func TestWebFetch_WithBlockedDomains_Allowed(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "Not blocked")
	}))
	defer ts.Close()

	// Block example.com but allow localhost
	tool := NewTool(WithBlockedDomains([]string{"example.com"}))

	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)
	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, "Not blocked", resp.Results[0].Content)
	assert.Empty(t, resp.Results[0].Error)
}

func TestWebFetch_CombinedFilters(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "Success")
	}))
	defer ts.Close()

	// Allow 127.0.0.1 and block nothing specific
	tool := NewTool(
		WithAllowedDomains([]string{"127.0.0.1"}),
		WithBlockedDomains([]string{"evil.com"}),
	)

	args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)
	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, "Success", resp.Results[0].Content)
}

func TestWebFetch_SearchResultPageRules(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
		ok   bool
	}{
		{
			name: "DuckDuckGo main search",
			raw:  "https://duckduckgo.com/?q=openclaw",
			want: "DuckDuckGo search",
			ok:   true,
		},
		{
			name: "DuckDuckGo HTML search",
			raw:  "https://html.duckduckgo.com/html/?q=openclaw",
			want: "DuckDuckGo HTML search",
			ok:   true,
		},
		{
			name: "DuckDuckGo Lite search",
			raw:  "https://lite.duckduckgo.com/lite/?q=openclaw",
			want: "DuckDuckGo Lite search",
			ok:   true,
		},
		{
			name: "Google search",
			raw:  "https://www.google.com/search?q=openclaw",
			want: "Google search",
			ok:   true,
		},
		{
			name: "Google Scholar search",
			raw:  "https://scholar.google.com/scholar?q=openclaw",
			want: "Google Scholar search",
			ok:   true,
		},
		{
			name: "Google cached search",
			raw:  "https://webcache.googleusercontent.com/search?q=cache:x",
			want: "Google cached search",
			ok:   true,
		},
		{
			name: "Brave Search",
			raw:  "https://search.brave.com/search?q=openclaw",
			want: "Brave Search",
			ok:   true,
		},
		{
			name: "Bing search",
			raw:  "https://www.bing.com/search?q=openclaw",
			want: "Bing search",
			ok:   true,
		},
		{
			name: "Yahoo search",
			raw:  "https://search.yahoo.com/search?p=openclaw",
			want: "Yahoo search",
			ok:   true,
		},
		{
			name: "DuckDuckGo homepage without query",
			raw:  "https://duckduckgo.com/",
		},
		{
			name: "Google normal page",
			raw:  "https://www.google.com/about/",
		},
		{
			name: "Google search subpage without query",
			raw:  "https://www.google.com/search/about",
		},
		{
			name: "Google cached search subpage without query",
			raw:  "https://webcache.googleusercontent.com/search/about",
		},
		{
			name: "Bing search subpage without query",
			raw:  "https://www.bing.com/search/overview",
		},
		{
			name: "Brave Search subpage without query",
			raw:  "https://search.brave.com/search/help",
		},
		{
			name: "Yahoo search subpage without query",
			raw:  "https://search.yahoo.com/search/help",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := blockedSearchResultPage(tt.raw)
			require.Equal(t, tt.ok, ok)
			require.Equal(t, tt.want, got)
		})
	}
}

// ============================================================================
// Additional Edge Case Tests
// ============================================================================

func TestWebFetch_DuplicateURLs(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "content")
	}))
	defer ts.Close()

	// Submit same URL twice - should be deduplicated
	tool := NewTool()
	args := fmt.Sprintf(`{"urls": ["%s", "%s", "%s"]}`, ts.URL, ts.URL, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	// Should only fetch once due to deduplication
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, "content", resp.Results[0].Content)
	assert.Contains(t, resp.Summary, "Fetched 1 URLs")
}

func TestWebFetch_EmptyURLs(t *testing.T) {
	// Test with empty strings in URL list
	tool := NewTool()
	args := `{"urls": ["", "  ", ""]}`

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	assert.Empty(t, resp.Results)
	// After trimming and deduplication, empty URLs result in "Fetched 0 URLs"
	assert.Equal(t, "Fetched 0 URLs", resp.Summary)
}

func TestWebFetch_MixedEmptyAndValid(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "valid")
	}))
	defer ts.Close()

	// Mix of empty and valid URLs
	tool := NewTool()
	args := fmt.Sprintf(`{"urls": ["", "%s", "  ", "%s", ""]}`, ts.URL, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	// Should only fetch the one unique valid URL
	assert.Len(t, resp.Results, 1)
	assert.Equal(t, "valid", resp.Results[0].Content)
}

func TestWebFetch_MaxURLsLimit(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "ok")
	}))
	defer ts.Close()

	// Generate 25 unique URLs (more than maxURLs=20)
	urls := make([]string, 25)
	for i := 0; i < 25; i++ {
		urls[i] = fmt.Sprintf("%s/page%d", ts.URL, i)
	}

	tool := NewTool()
	args := fmt.Sprintf(`{"urls": ["%s"]}`, strings.Join(urls, `","`))

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	// Should only fetch first 20 due to limit
	assert.Len(t, resp.Results, 20)
	assert.Contains(t, resp.Summary, "Fetched 20 URLs")
}

func TestWebFetch_SupportedTextTypes(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		content     string
		supported   bool
	}{
		{"application/json", "application/json", `{"test": "json"}`, true},
		{"text/plain", "text/plain", "plain text", true},
		{"text/xml", "text/xml", "<xml>data</xml>", true},
		{"text/css", "text/css", "body { color: red; }", true},
		{"text/javascript", "text/javascript", "console.log('test');", true},
		{"text/csv", "text/csv", "a,b,c\n1,2,3", true},
		{"text/rtf", "text/rtf", "{\\rtf1 test}", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				fmt.Fprint(w, tt.content)
			}))
			defer ts.Close()

			tool := NewTool()
			args := fmt.Sprintf(`{"urls": ["%s"]}`, ts.URL)

			res, err := tool.Call(context.Background(), []byte(args))
			require.NoError(t, err)

			resp := res.(fetchResponse)
			assert.Len(t, resp.Results, 1)

			if tt.supported {
				assert.Equal(t, tt.content, resp.Results[0].Content)
				assert.Empty(t, resp.Results[0].Error)
			} else {
				assert.NotEmpty(t, resp.Results[0].Error)
			}
		})
	}
}

func TestIsSupportedTextType(t *testing.T) {
	// Direct function test
	assert.True(t, isSupportedTextType("application/json"))
	assert.True(t, isSupportedTextType("text/plain"))
	assert.True(t, isSupportedTextType("text/xml"))
	assert.True(t, isSupportedTextType("text/css"))
	assert.True(t, isSupportedTextType("text/javascript"))
	assert.True(t, isSupportedTextType("text/csv"))
	assert.True(t, isSupportedTextType("text/rtf"))

	assert.False(t, isSupportedTextType("application/pdf"))
	assert.False(t, isSupportedTextType("image/png"))
	assert.False(t, isSupportedTextType("video/mp4"))
	assert.False(t, isSupportedTextType(""))
}

func createPDFBytes(t *testing.T, lines []string) []byte {
	t.Helper()

	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.AddPage()
	pdf.SetFont("Arial", "", 12)
	for _, line := range lines {
		pdf.Cell(40, 10, line)
		pdf.Ln(10)
	}
	var buf bytes.Buffer
	require.NoError(t, pdf.Output(&buf))
	return buf.Bytes()
}

func TestWebFetch_TotalLimitWithError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "error") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "12345")
	}))
	defer ts.Close()

	// Total limit 10. First URL errors, second succeeds
	tool := NewTool(WithMaxTotalContentLength(10))
	args := fmt.Sprintf(`{"urls": ["%s/error", "%s/ok"]}`, ts.URL, ts.URL)

	res, err := tool.Call(context.Background(), []byte(args))
	require.NoError(t, err)

	resp := res.(fetchResponse)
	assert.Len(t, resp.Results, 2)

	// First should have error (not counted toward total)
	assert.NotEmpty(t, resp.Results[0].Error)

	// Second should succeed with full content
	assert.Equal(t, "12345", resp.Results[1].Content)
}

func TestTruncateString_ExactLength(t *testing.T) {
	// Test when string length equals limit
	assert.Equal(t, "hello", truncateString("hello", 5))
	assert.Equal(t, "hello", truncateString("hello", 10))
}

// applyOpts builds a config and calls the production resolveHTTPClient,
// so tests exercise the same code path as NewTool.
func applyOpts(opts ...Option) *http.Client {
	cfg := &config{
		httpClient: &http.Client{Timeout: defaultTimeout},
	}
	for _, opt := range opts {
		opt(cfg)
	}
	return resolveHTTPClient(cfg)
}

func TestWithTimeout_Standalone(t *testing.T) {
	client := applyOpts(WithTimeout(60 * time.Second))
	assert.Equal(t, 60*time.Second, client.Timeout)
}

func TestWithTimeout_DoesNotMutateOriginalClient(t *testing.T) {
	original := &http.Client{
		Timeout:   10 * time.Second,
		Transport: http.DefaultTransport,
	}

	client := applyOpts(WithHTTPClient(original), WithTimeout(99*time.Second))

	assert.Equal(t, 99*time.Second, client.Timeout)
	assert.Equal(t, 10*time.Second, original.Timeout, "original client timeout must not be mutated")
	assert.Equal(t, http.DefaultTransport, original.Transport, "original client transport must be preserved")
}

func TestWithTimeout_PreservesCustomTransport(t *testing.T) {
	customTransport := &http.Transport{MaxIdleConns: 42}
	original := &http.Client{
		Timeout:   5 * time.Second,
		Transport: customTransport,
	}

	client := applyOpts(WithHTTPClient(original), WithTimeout(120*time.Second))

	assert.Equal(t, 120*time.Second, client.Timeout)
	assert.Equal(t, customTransport, client.Transport, "custom transport must be preserved after WithTimeout")
}

func TestWithTimeout_ZeroDisablesDefault(t *testing.T) {
	client := applyOpts(WithTimeout(0))
	assert.Equal(t, time.Duration(0), client.Timeout, "WithTimeout(0) should disable default timeout")
}

func TestWithTimeout_NegativeIgnored(t *testing.T) {
	client := applyOpts(WithTimeout(-1 * time.Second))
	assert.Equal(t, defaultTimeout, client.Timeout, "negative timeout should be ignored, keeping default")
}

func TestWithHTTPClient_NilFallsBackToDefault(t *testing.T) {
	client := applyOpts(WithHTTPClient(nil))
	assert.NotNil(t, client)
	assert.Equal(t, defaultTimeout, client.Timeout)
}

func TestWithHTTPClient_NilPlusTimeout(t *testing.T) {
	client := applyOpts(WithHTTPClient(nil), WithTimeout(45*time.Second))
	assert.NotNil(t, client)
	assert.Equal(t, 45*time.Second, client.Timeout)
}

func TestWithTimeout_OrderIndependent(t *testing.T) {
	custom := &http.Client{Timeout: 5 * time.Second, Transport: http.DefaultTransport}

	client1 := applyOpts(WithHTTPClient(custom), WithTimeout(60*time.Second))
	client2 := applyOpts(WithTimeout(60*time.Second), WithHTTPClient(custom))

	assert.Equal(t, 60*time.Second, client1.Timeout)
	assert.Equal(t, 60*time.Second, client2.Timeout)
	assert.Equal(t, 5*time.Second, custom.Timeout, "original must not be mutated regardless of order")
}

func TestWebFetchMixedCaseHTML(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "Text/HTML; charset=UTF-8")
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprint(w, "<html><body><p>Page text</p></body></html>")
	}))
	defer ts.Close()

	for _, path := range []string{"/", "/missing"} {
		args := fmt.Sprintf(`{"urls":[%q]}`, ts.URL+path)
		res, err := NewTool().Call(context.Background(), []byte(args))
		require.NoError(t, err)
		items := res.(fetchResponse).Results
		require.Len(t, items, 1)
		if path == "/" {
			require.Empty(t, items[0].Error)
			require.Contains(t, items[0].Content, "Page text")
			require.NotContains(t, items[0].Content, "<p>")
		} else {
			require.Contains(t, items[0].Error, "Page text")
			require.NotContains(t, items[0].Error, "<p>")
		}
	}
}
