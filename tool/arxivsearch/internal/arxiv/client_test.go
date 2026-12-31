//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package arxiv

import (
	"context"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClient_buildQueryURL tests the buildQueryURL method of the Client struct.
func TestClient_buildQueryURL(t *testing.T) {
	type fields struct {
		baseURL     string
		config      ClientConfig
		httpClient  *http.Client
		lastRequest *time.Time
	}
	type args struct {
		search     Search
		start      int
		maxResults int
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    string
		wantErr bool
	}{
		{
			name: "normal case with all fields",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					Query:     "quantum computing",
					IDList:    []string{"1234.5678", "8765.4321"},
					SortBy:    SortCriterionRelevance,
					SortOrder: SortOrderDescending,
				},
				start:      0,
				maxResults: 10,
			},
			want: "http://arxiv.org?id_list=1234.5678%2C8765.4321&max_results=10&search_query=quantum+computing&sortBy=relevance&sortOrder=descending&start=0",
		},
		{
			name: "empty IDList",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					Query:     "test",
					IDList:    []string{},
					SortBy:    "",
					SortOrder: "",
				},
				start:      5,
				maxResults: 20,
			},
			want: "http://arxiv.org?max_results=20&search_query=test&start=5",
		},
		{
			name: "zero value sort parameters",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					Query:     "another query",
					IDList:    []string{},
					SortBy:    "",
					SortOrder: "",
				},
				start:      10,
				maxResults: 100,
			},
			want: "http://arxiv.org?max_results=100&search_query=another+query&start=10",
		},
		{
			name: "negative start value",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					Query:     "negative start",
					IDList:    []string{"1234.5678"},
					SortBy:    SortCriterionLastUpdatedDate,
					SortOrder: SortOrderAscending,
				},
				start:      -5,
				maxResults: 5,
			},
			want: "http://arxiv.org?id_list=1234.5678&max_results=5&search_query=negative+start&sortBy=lastUpdatedDate&sortOrder=ascending",
		},
		{
			name: "special characters in query",
			fields: fields{
				baseURL: "http://example.com",
			},
			args: args{
				search: Search{
					Query:     "hello world!",
					IDList:    []string{},
					SortBy:    "",
					SortOrder: "",
				},
				start:      0,
				maxResults: 1,
			},
			want: "http://example.com?max_results=1&search_query=hello+world%21&start=0",
		},
		{
			name: "submitted date range with query",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					Query:             "cat:cs.AI",
					SubmittedDateFrom: "2022-06-01",
					SubmittedDateTo:   "2022-06-30",
				},
				start:      0,
				maxResults: 10,
			},
			want: "http://arxiv.org?max_results=10&search_query=%28cat%3Acs.AI%29+AND+submittedDate%3A%5B202206010000+TO+202206302359%5D&start=0",
		},
		{
			name: "submitted date range groups compound query",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					Query:             "cat:cs.AI OR cat:cs.LG",
					SubmittedDateFrom: "2022-06-01",
					SubmittedDateTo:   "2022-06-30",
				},
				start:      0,
				maxResults: 10,
			},
			want: "http://arxiv.org?max_results=10&search_query=%28cat%3Acs.AI+OR+cat%3Acs.LG%29+AND+submittedDate%3A%5B202206010000+TO+202206302359%5D&start=0",
		},
		{
			name: "submitted date range only",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					SubmittedDateFrom: "2016-08-11",
					SubmittedDateTo:   "2016-08-11",
				},
				start:      0,
				maxResults: 5,
			},
			want: "http://arxiv.org?max_results=5&search_query=submittedDate%3A%5B201608110000+TO+201608112359%5D&start=0",
		},
		{
			name: "submitted date from only",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					Query:             "cat:cs.AI",
					SubmittedDateFrom: "2022-06-01",
				},
				start:      0,
				maxResults: 5,
			},
			want: "http://arxiv.org?max_results=5&search_query=%28cat%3Acs.AI%29+AND+submittedDate%3A%5B202206010000+TO+999912312359%5D&start=0",
		},
		{
			name: "submitted date to only",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					SubmittedDateTo: "2022-06-30",
				},
				start:      0,
				maxResults: 5,
			},
			want: "http://arxiv.org?max_results=5&search_query=submittedDate%3A%5B199001010000+TO+202206302359%5D&start=0",
		},
		{
			name: "invalid submitted date",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					Query:             "cat:cs.AI",
					SubmittedDateFrom: "2022-13-01",
				},
				start:      0,
				maxResults: 5,
			},
			wantErr: true,
		},
		{
			name: "duplicate submitted date clause",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					Query:             "cat:cs.AI AND submittedDate:[202201010000 TO 202201312359]",
					SubmittedDateFrom: "2022-06-01",
				},
				start:      0,
				maxResults: 5,
			},
			wantErr: true,
		},
		{
			name: "inverted submitted date range",
			fields: fields{
				baseURL: "http://arxiv.org",
			},
			args: args{
				search: Search{
					Query:             "cat:cs.AI",
					SubmittedDateFrom: "2022-12-31",
					SubmittedDateTo:   "2022-01-01",
				},
				start:      0,
				maxResults: 5,
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{
				BaseURL:     tt.fields.baseURL,
				config:      tt.fields.config,
				httpClient:  tt.fields.httpClient,
				lastRequest: tt.fields.lastRequest,
			}
			got, err := c.buildQueryURL(tt.args.search, tt.args.start, tt.args.maxResults)
			if (err != nil) != tt.wantErr {
				t.Errorf("Client.buildQueryURL() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("Client.buildQueryURL() = \n%v, \nwant \n%v", got, tt.want)
			}
		})
	}
}

func TestNormalizeArxivDateBound(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		upper   bool
		want    string
		wantErr bool
	}{
		{name: "lower date", raw: "2022-06-01", want: "202206010000"},
		{name: "upper date", raw: "20220630", upper: true, want: "202206302359"},
		{name: "minute", raw: "202206011234", want: "202206011234"},
		{name: "date time text", raw: "2022-06-01 12:34", want: "202206011234"},
		{name: "bad date", raw: "2022-02-31", wantErr: true},
		{name: "unexpected date character", raw: "2022-0x6-01", wantErr: true},
		{name: "bad shape", raw: "2022", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeArxivDateBound(tt.raw, tt.upper)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestNewClient tests the NewClient function.
func TestNewClient(t *testing.T) {
	type args struct {
		config ClientConfig
	}
	tests := []struct {
		name       string
		args       args
		wantConfig ClientConfig
	}{
		{
			name: "normal configuration",
			args: args{
				config: ClientConfig{
					PageSize:     50,
					DelaySeconds: 5 * time.Second,
					NumRetries:   5,
				},
			},
			wantConfig: ClientConfig{
				PageSize:     50,
				DelaySeconds: 5 * time.Second,
				NumRetries:   5,
			},
		},
		{
			name: "zero page size uses default",
			args: args{
				config: ClientConfig{
					PageSize:     0,
					DelaySeconds: 5 * time.Second,
					NumRetries:   5,
				},
			},
			wantConfig: ClientConfig{
				PageSize:     100,
				DelaySeconds: 5 * time.Second,
				NumRetries:   5,
			},
		},
		{
			name: "zero delay seconds uses default",
			args: args{
				config: ClientConfig{
					PageSize:     50,
					DelaySeconds: 0,
					NumRetries:   5,
				},
			},
			wantConfig: ClientConfig{
				PageSize:     50,
				DelaySeconds: 3 * time.Second,
				NumRetries:   5,
			},
		},
		{
			name: "zero num retries uses default",
			args: args{
				config: ClientConfig{
					PageSize:     50,
					DelaySeconds: 5 * time.Second,
					NumRetries:   0,
				},
			},
			wantConfig: ClientConfig{
				PageSize:     50,
				DelaySeconds: 5 * time.Second,
				NumRetries:   3,
			},
		},
		{
			name: "all fields zero use defaults",
			args: args{
				config: ClientConfig{
					PageSize:     0,
					DelaySeconds: 0,
					NumRetries:   0,
				},
			},
			wantConfig: ClientConfig{
				PageSize:     100,
				DelaySeconds: 3 * time.Second,
				NumRetries:   3,
			},
		},
		{
			name: "negative values use defaults",
			args: args{
				config: ClientConfig{
					PageSize:     -10,
					DelaySeconds: -1 * time.Second,
					NumRetries:   -1,
				},
			},
			wantConfig: ClientConfig{
				PageSize:     100,
				DelaySeconds: 3 * time.Second,
				NumRetries:   3,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewClient(tt.args.config)

			assert.Equal(t, tt.wantConfig, got.config, "config mismatch")

			assert.Equal(t, baseURL, got.BaseURL, "BaseURL should be default")

			assert.Equal(t, 30*time.Second, got.httpClient.Timeout, "HTTP client timeout mismatch")

			assert.Nil(t, got.lastRequest, "lastRequest should be nil initially")
		})
	}
}

func parseTime(t string) time.Time {
	parsed, _ := time.Parse(time.RFC3339, t)
	return parsed
}

// Test_parseEntry tests the parseEntry function
func Test_parseEntry(t *testing.T) {
	type args struct {
		entry AtomEntry
	}
	tests := []struct {
		name    string
		args    args
		want    Result
		wantErr bool
	}{
		{
			name: "normal case with all fields",
			args: args{
				entry: AtomEntry{
					ID:        "http://arxiv.org/abs/1234.5678v1",
					Updated:   "2023-01-01T12:00:00Z",
					Published: "2023-01-01T10:00:00Z",
					Title:     "  Test Paper  ",
					Summary:   "Test summary  ",
					Authors: []AtomAuthor{
						{Name: "Author1"},
						{Name: "Author2"},
					},
					Categories: []AtomCategory{
						{Term: "cs.AI"},
						{Term: "cs.LG"},
					},
					Links: []AtomLink{
						{
							Href:  "http://arxiv.org/pdf/1234.5678v1",
							Rel:   "related",
							Type:  "application/pdf",
							Title: "pdf",
						},
						{
							Href:  "http://example.com/html",
							Rel:   "alternate",
							Type:  "text/html",
							Title: "html",
						},
					},
				},
			},
			want: Result{
				EntryID:   "1234.5678v1",
				Updated:   parseTime("2023-01-01T12:00:00Z"),
				Published: parseTime("2023-01-01T10:00:00Z"),
				Title:     "Test Paper",
				Summary:   "Test summary",
				Authors: []Author{
					{Name: "Author1"},
					{Name: "Author2"},
				},
				Categories:      []string{"cs.AI", "cs.LG"},
				PrimaryCategory: "cs.AI",
				Links: []Link{
					{
						Href:        "http://arxiv.org/pdf/1234.5678v1",
						Title:       "pdf",
						Rel:         "related",
						ContentType: "application/pdf",
					},
					{
						Href:        "http://example.com/html",
						Title:       "html",
						Rel:         "alternate",
						ContentType: "text/html",
					},
				},
				PdfURL: "http://arxiv.org/pdf/1234.5678v1",
			},
			wantErr: false,
		},
		{
			name: "ID without arxiv.org/abs/",
			args: args{
				entry: AtomEntry{
					ID:         "http://example.com/1234",
					Updated:    "2023-01-01T12:00:00Z",
					Published:  "2023-01-01T10:00:00Z",
					Title:      "Test Paper",
					Summary:    "Test summary",
					Authors:    []AtomAuthor{{Name: "Author1"}},
					Categories: []AtomCategory{{Term: "cs.AI"}},
					Links:      []AtomLink{},
				},
			},
			want: Result{
				EntryID:         "http://example.com/1234",
				Updated:         parseTime("2023-01-01T12:00:00Z"),
				Published:       parseTime("2023-01-01T10:00:00Z"),
				Title:           "Test Paper",
				Summary:         "Test summary",
				Authors:         []Author{{Name: "Author1"}},
				Categories:      []string{"cs.AI"},
				PrimaryCategory: "cs.AI",
				Links:           []Link{},
				PdfURL:          "",
			},
			wantErr: false,
		},
		{
			name: "no PDF link",
			args: args{
				entry: AtomEntry{
					ID:         "http://arxiv.org/abs/1234.5678v1",
					Updated:    "2023-01-01T12:00:00Z",
					Published:  "2023-01-01T10:00:00Z",
					Title:      "Test Paper",
					Summary:    "Test summary",
					Authors:    []AtomAuthor{{Name: "Author1"}},
					Categories: []AtomCategory{{Term: "cs.AI"}},
					Links: []AtomLink{
						{
							Href:  "http://example.com/html",
							Rel:   "alternate",
							Type:  "text/html",
							Title: "html",
						},
					},
				},
			},
			want: Result{
				EntryID:         "1234.5678v1",
				Updated:         parseTime("2023-01-01T12:00:00Z"),
				Published:       parseTime("2023-01-01T10:00:00Z"),
				Title:           "Test Paper",
				Summary:         "Test summary",
				Authors:         []Author{{Name: "Author1"}},
				Categories:      []string{"cs.AI"},
				PrimaryCategory: "cs.AI",
				Links: []Link{
					{
						Href:        "http://example.com/html",
						Title:       "html",
						Rel:         "alternate",
						ContentType: "text/html",
					},
				},
				PdfURL: "",
			},
			wantErr: false,
		},
		{
			name: "multiple PDF links",
			args: args{
				entry: AtomEntry{
					ID:         "http://arxiv.org/abs/1234.5678v1",
					Updated:    "2023-01-01T12:00:00Z",
					Published:  "2023-01-01T10:00:00Z",
					Title:      "Test Paper",
					Summary:    "Test summary",
					Authors:    []AtomAuthor{{Name: "Author1"}},
					Categories: []AtomCategory{{Term: "cs.AI"}},
					Links: []AtomLink{
						{
							Href: "first.pdf",
							Rel:  "related",
							Type: "application/pdf",
						},
						{
							Href: "second.pdf",
							Rel:  "related",
							Type: "application/pdf",
						},
					},
				},
			},
			want: Result{
				EntryID:         "1234.5678v1",
				Updated:         parseTime("2023-01-01T12:00:00Z"),
				Published:       parseTime("2023-01-01T10:00:00Z"),
				Title:           "Test Paper",
				Summary:         "Test summary",
				Authors:         []Author{{Name: "Author1"}},
				Categories:      []string{"cs.AI"},
				PrimaryCategory: "cs.AI",
				Links: []Link{
					{
						Href:        "first.pdf",
						Rel:         "related",
						ContentType: "application/pdf",
					},
					{
						Href:        "second.pdf",
						Rel:         "related",
						ContentType: "application/pdf",
					},
				},
				PdfURL: "second.pdf",
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseEntry(tt.args.entry)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseEntry() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestClient_Search tests the Search method of the Client.
func TestClient_Search(t *testing.T) {
	t.Run("normal case", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			feed := AtomFeed{
				TotalResults: "2",
				Entries: []AtomEntry{
					{
						ID:         "http://arxiv.org/abs/1234.5678v1",
						Title:      "Test Paper 1",
						Summary:    "Summary 1",
						Authors:    []AtomAuthor{{Name: "Author1"}},
						Categories: []AtomCategory{{Term: "cs.AI"}},
						Links: []AtomLink{
							{Href: "http://arxiv.org/pdf/1234.5678v1", Rel: "related", Type: "application/pdf"},
						},
					},
					{
						ID:         "http://arxiv.org/abs/8765.4321v1",
						Title:      "Test Paper 2",
						Summary:    "Summary 2",
						Authors:    []AtomAuthor{{Name: "Author2"}},
						Categories: []AtomCategory{{Term: "cs.LG"}},
						Links: []AtomLink{
							{Href: "http://arxiv.org/pdf/8765.4321v1", Rel: "related", Type: "application/pdf"},
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/atom+xml")
			xml.NewEncoder(w).Encode(feed)
		}))
		defer server.Close()

		client := &Client{
			BaseURL:    server.URL,
			config:     DefaultConfig(),
			httpClient: server.Client(),
		}

		search := NewSearch("test")
		results, err := client.Search(context.Background(), search)

		require.NoError(t, err)
		require.Len(t, results, 2)

		result1 := results[0]
		assert.Equal(t, "1234.5678v1", result1.EntryID)
		assert.Equal(t, "Test Paper 1", result1.Title)
		assert.Equal(t, "Summary 1", result1.Summary)
		assert.Equal(t, "cs.AI", result1.PrimaryCategory)
		assert.Equal(t, "http://arxiv.org/pdf/1234.5678v1", result1.PdfURL)

		result2 := results[1]
		assert.Equal(t, "8765.4321v1", result2.EntryID)
		assert.Equal(t, "Test Paper 2", result2.Title)
	})

	t.Run("max results with pagination", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start, _ := strconv.Atoi(r.URL.Query().Get("start"))
			if start == 0 {
				feed := AtomFeed{
					TotalResults: "5",
					Entries: []AtomEntry{
						{ID: "1", Title: "Test1"},
						{ID: "2", Title: "Test2"},
					},
				}
				xml.NewEncoder(w).Encode(feed)
			} else if start == 2 {
				feed := AtomFeed{
					TotalResults: "5",
					Entries: []AtomEntry{
						{ID: "3", Title: "Test3"},
						{ID: "4", Title: "Test4"},
						{ID: "5", Title: "Test5"},
					},
				}
				xml.NewEncoder(w).Encode(feed)
			}
		}))
		defer server.Close()

		client := &Client{
			BaseURL:    server.URL,
			config:     ClientConfig{PageSize: 2, NumRetries: 3},
			httpClient: server.Client(),
		}

		maxResults := 3
		search := NewSearch("test", WithMaxResults(maxResults))
		results, err := client.Search(context.Background(), search)

		require.NoError(t, err)
		require.Len(t, results, 3)
		assert.Equal(t, "1", results[0].EntryID)
		assert.Equal(t, "2", results[1].EntryID)
		assert.Equal(t, "3", results[2].EntryID)
	})

	t.Run("fetch page error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		client := &Client{
			BaseURL:    server.URL,
			config:     ClientConfig{NumRetries: 3},
			httpClient: server.Client(),
		}

		search := NewSearch("test")
		_, err := client.Search(context.Background(), search)

		assert.Error(t, err)
	})

	t.Run("parse entry", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			feed := AtomFeed{
				TotalResults: "1",
				Entries: []AtomEntry{
					{Title: "Test"},
				},
			}
			xml.NewEncoder(w).Encode(feed)
		}))
		defer server.Close()

		client := &Client{
			BaseURL:    server.URL,
			config:     DefaultConfig(),
			httpClient: server.Client(),
		}

		search := NewSearch("test")
		results, err := client.Search(context.Background(), search)

		require.NoError(t, err)
		assert.Len(t, results, 1)
	})

	t.Run("test limit", func(t *testing.T) {
		delay := 2 * time.Second
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			feed := AtomFeed{
				TotalResults: "2",
				Entries: []AtomEntry{
					{ID: "1", Title: "Test1"},
					{ID: "2", Title: "Test2"},
				},
			}
			xml.NewEncoder(w).Encode(feed)
		}))
		defer server.Close()

		client := &Client{
			BaseURL:     server.URL,
			config:      ClientConfig{DelaySeconds: delay, PageSize: 2},
			httpClient:  server.Client(),
			lastRequest: nil,
		}

		_, err := client.Search(context.Background(), NewSearch("test"))
		assert.Error(t, err)
	})

	t.Run("retry", func(t *testing.T) {
		attempt := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempt++
			if attempt < 3 {
				w.WriteHeader(http.StatusInternalServerError)
			} else {
				feed := AtomFeed{
					TotalResults: "1",
					Entries: []AtomEntry{
						{ID: "1", Title: "Test"},
					},
				}
				xml.NewEncoder(w).Encode(feed)
			}
		}))
		defer server.Close()

		client := &Client{
			BaseURL:    server.URL,
			config:     ClientConfig{NumRetries: 3},
			httpClient: server.Client(),
		}

		_, err := client.Search(context.Background(), NewSearch("test"))
		require.NoError(t, err)
		assert.Equal(t, 3, attempt)
	})

	t.Run("max results nil uses page size", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "100", r.URL.Query().Get("max_results"))
			feed := AtomFeed{
				TotalResults: "100",
				Entries:      make([]AtomEntry, 100),
			}
			xml.NewEncoder(w).Encode(feed)
		}))
		defer server.Close()

		client := &Client{
			BaseURL:    server.URL,
			config:     ClientConfig{PageSize: 100},
			httpClient: server.Client(),
		}

		search := NewSearch("test")
		_, err := client.Search(context.Background(), search)

		assert.Error(t, err)
	})

	t.Run("empty entries on subsequent page", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start, _ := strconv.Atoi(r.URL.Query().Get("start"))
			if start == 0 {
				feed := AtomFeed{
					TotalResults: "3",
					Entries: []AtomEntry{
						{ID: "1", Title: "Test1"},
					},
				}
				xml.NewEncoder(w).Encode(feed)
			} else {
				feed := AtomFeed{
					TotalResults: "3",
					Entries:      []AtomEntry{},
				}
				xml.NewEncoder(w).Encode(feed)
			}
		}))
		defer server.Close()

		client := &Client{
			BaseURL:    server.URL,
			config:     ClientConfig{PageSize: 1, NumRetries: 3},
			httpClient: server.Client(),
		}

		search := NewSearch("test", WithMaxResults(3))
		results, err := client.Search(context.Background(), search)

		require.NoError(t, err)
		assert.Len(t, results, 1)
	})
}

func TestSearchAdvancesByReturnedPageLength(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		feed := AtomFeed{TotalResults: "4"}
		if start < 4 {
			feed.Entries = []AtomEntry{{ID: strconv.Itoa(start), Title: "Paper " + strconv.Itoa(start)}}
		}
		assert.NoError(t, xml.NewEncoder(w).Encode(feed))
	}))
	defer server.Close()

	client := &Client{BaseURL: server.URL, config: ClientConfig{NumRetries: 1}, httpClient: server.Client()}
	results, err := client.Search(context.Background(), NewSearch("test", WithMaxResults(3)))
	require.NoError(t, err)
	require.Len(t, results, 3)
	for i, result := range results {
		assert.Equal(t, "Paper "+strconv.Itoa(i), result.Title)
	}
}

func TestSearchFollowUpRequestsRemainingResults(t *testing.T) {
	type pageRequest struct {
		start      int
		maxResults int
	}
	var requests []pageRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		maxResults, _ := strconv.Atoi(r.URL.Query().Get("max_results"))
		requests = append(requests, pageRequest{start: start, maxResults: maxResults})
		feed := AtomFeed{TotalResults: "10"}
		if start < 10 {
			feed.Entries = []AtomEntry{{ID: strconv.Itoa(start), Title: "Paper " + strconv.Itoa(start)}}
		}
		assert.NoError(t, xml.NewEncoder(w).Encode(feed))
	}))
	defer server.Close()

	client := &Client{BaseURL: server.URL, config: ClientConfig{NumRetries: 1}, httpClient: server.Client()}
	results, err := client.Search(context.Background(), NewSearch("test", WithMaxResults(4)))
	require.NoError(t, err)
	require.Len(t, results, 4)
	assert.Equal(t, []pageRequest{
		{start: 0, maxResults: 4},
		{start: 1, maxResults: 3},
		{start: 2, maxResults: 2},
		{start: 3, maxResults: 1},
	}, requests)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestClient_SearchContextCancellation(t *testing.T) {
	t.Run("canceled before request", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusOK)
				return
			}
			calls.Add(1)
		}))
		defer server.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		client := &Client{BaseURL: server.URL, config: ClientConfig{NumRetries: 3}, httpClient: server.Client()}
		_, err := client.Search(ctx, NewSearch("test", WithMaxResults(1)))
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, calls.Load())
	})

	t.Run("canceled during in-flight HTTP request", func(t *testing.T) {
		started := make(chan struct{})
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusOK)
				return
			}
			if calls.Add(1) == 1 {
				close(started)
			}
			<-r.Context().Done()
		}))
		defer server.Close()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started
			cancel()
		}()

		client := &Client{BaseURL: server.URL, config: ClientConfig{NumRetries: 3}, httpClient: server.Client()}
		_, err := client.Search(ctx, NewSearch("test", WithMaxResults(1)))
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, int32(1), calls.Load())
	})

	t.Run("canceled during retry backoff", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusOK)
				return
			}
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		baseTransport := server.Client().Transport
		if baseTransport == nil {
			baseTransport = http.DefaultTransport
		}
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := baseTransport.RoundTrip(r)
				if err == nil && resp.StatusCode == http.StatusInternalServerError {
					// Cancel only after the 500 response has been delivered so the
					// client deterministically enters the 1s retry backoff sleep.
					go func() {
						time.Sleep(40 * time.Millisecond)
						cancel()
					}()
				}
				return resp, err
			}),
		}

		start := time.Now()
		client := &Client{BaseURL: server.URL, config: ClientConfig{NumRetries: 3}, httpClient: httpClient}
		_, err := client.Search(ctx, NewSearch("test", WithMaxResults(1)))
		elapsed := time.Since(start)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, int32(1), calls.Load())
		assert.GreaterOrEqual(t, elapsed, 30*time.Millisecond)
		assert.Less(t, elapsed, 500*time.Millisecond)
	})

	t.Run("canceled during rate limit wait on follow-up page", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusOK)
				return
			}
			calls.Add(1)
			feed := AtomFeed{
				TotalResults: "3",
				Entries:      []AtomEntry{{ID: "1", Title: "Paper 1"}},
			}
			assert.NoError(t, xml.NewEncoder(w).Encode(feed))
		}))
		defer server.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		start := time.Now()
		client := &Client{
			BaseURL:    server.URL,
			config:     ClientConfig{DelaySeconds: 5 * time.Second, NumRetries: 1},
			httpClient: server.Client(),
		}
		_, err := client.Search(ctx, NewSearch("test", WithMaxResults(3)))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, int32(1), calls.Load())
		assert.Less(t, time.Since(start), 500*time.Millisecond)
	})

	t.Run("canceled during follow-up page HTTP request returns error", func(t *testing.T) {
		followUpStarted := make(chan struct{})
		var once sync.Once
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.URL.Query().Get("start") == "0" {
				feed := AtomFeed{
					TotalResults: "3",
					Entries:      []AtomEntry{{ID: "1", Title: "Paper 1"}},
				}
				assert.NoError(t, xml.NewEncoder(w).Encode(feed))
				return
			}
			once.Do(func() { close(followUpStarted) })
			<-r.Context().Done()
		}))
		defer server.Close()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-followUpStarted
			cancel()
		}()

		client := &Client{BaseURL: server.URL, config: ClientConfig{NumRetries: 1}, httpClient: server.Client()}
		_, err := client.Search(ctx, NewSearch("test", WithMaxResults(3)))
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("non-context follow-up error still returns partial results", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("start") == "0" {
				feed := AtomFeed{
					TotalResults: "3",
					Entries:      []AtomEntry{{ID: "1", Title: "Paper 1"}},
				}
				assert.NoError(t, xml.NewEncoder(w).Encode(feed))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		client := &Client{BaseURL: server.URL, config: ClientConfig{NumRetries: 1}, httpClient: server.Client()}
		results, err := client.Search(context.Background(), NewSearch("test", WithMaxResults(3)))
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, "Paper 1", results[0].Title)
	})

	t.Run("non-context error with canceled context preserves context error", func(t *testing.T) {
		connErr := errors.New("connection reset by peer")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		client := &Client{
			BaseURL: "http://arxiv.invalid/query",
			config:  ClientConfig{NumRetries: 3},
			httpClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					cancel()
					return nil, connErr
				}),
			},
		}
		_, err := client.Search(ctx, NewSearch("test", WithMaxResults(1)))
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, connErr)
	})

	t.Run("follow-up non-context error with canceled context preserves context error", func(t *testing.T) {
		connErr := errors.New("follow-up transport failure")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusOK)
				return
			}
			feed := AtomFeed{
				TotalResults: "3",
				Entries:      []AtomEntry{{ID: "1", Title: "Paper 1"}},
			}
			assert.NoError(t, xml.NewEncoder(w).Encode(feed))
		}))
		defer server.Close()

		baseTransport := server.Client().Transport
		if baseTransport == nil {
			baseTransport = http.DefaultTransport
		}
		client := &Client{
			BaseURL: server.URL,
			config:  ClientConfig{NumRetries: 1},
			httpClient: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Query().Get("start") == "0" {
						return baseTransport.RoundTrip(r)
					}
					cancel()
					return nil, connErr
				}),
			},
		}
		_, err := client.Search(ctx, NewSearch("test", WithMaxResults(3)))
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, connErr)
	})

	t.Run("nil context defaults to background", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			feed := AtomFeed{
				TotalResults: "1",
				Entries:      []AtomEntry{{ID: "1", Title: "Paper 1"}},
			}
			assert.NoError(t, xml.NewEncoder(w).Encode(feed))
		}))
		defer server.Close()

		client := &Client{BaseURL: server.URL, config: ClientConfig{NumRetries: 1}, httpClient: server.Client()}
		//nolint:staticcheck // Intentionally verifying nil context handling.
		results, err := client.Search(nil, NewSearch("test", WithMaxResults(1)))
		require.NoError(t, err)
		require.Len(t, results, 1)
	})

	t.Run("invalid base URL and malformed XML return errors", func(t *testing.T) {
		badURLClient := &Client{
			BaseURL:    "://bad-url",
			config:     ClientConfig{DelaySeconds: 5 * time.Second, NumRetries: 3},
			httpClient: http.DefaultClient,
		}
		start := time.Now()
		_, err := badURLClient.Search(context.Background(), NewSearch("test", WithMaxResults(1)))
		require.Error(t, err)
		assert.Less(t, time.Since(start), 500*time.Millisecond)
		assert.True(t, badURLClient.nextRequest.IsZero(), "invalid URL should not consume a rate-limit slot")

		xmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("<feed><broken"))
		}))
		defer xmlSrv.Close()
		badXMLClient := &Client{BaseURL: xmlSrv.URL, config: ClientConfig{NumRetries: 1}, httpClient: xmlSrv.Client()}
		_, err = badXMLClient.Search(context.Background(), NewSearch("test", WithMaxResults(1)))
		require.Error(t, err)
	})

	t.Run("contextCauseError handles nil error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.ErrorIs(t, contextCauseError(ctx, nil), context.Canceled)
	})
}

func TestClient_SearchConcurrentRateLimit(t *testing.T) {
	const workers = 4
	const delay = 40 * time.Millisecond
	const tolerance = 10 * time.Millisecond

	var mu sync.Mutex
	var timestamps []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		mu.Lock()
		timestamps = append(timestamps, time.Now())
		mu.Unlock()
		feed := AtomFeed{
			TotalResults: "1",
			Entries:      []AtomEntry{{ID: "1", Title: "Paper 1"}},
		}
		assert.NoError(t, xml.NewEncoder(w).Encode(feed))
	}))
	defer server.Close()

	client := &Client{
		BaseURL:    server.URL,
		config:     ClientConfig{DelaySeconds: delay, NumRetries: 1},
		httpClient: server.Client(),
	}

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results, err := client.Search(context.Background(), NewSearch("test", WithMaxResults(1)))
			if err != nil {
				errs <- err
				return
			}
			if len(results) != 1 {
				errs <- assert.AnError
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, timestamps, workers)
	for i := 1; i < len(timestamps); i++ {
		gap := timestamps[i].Sub(timestamps[i-1])
		assert.GreaterOrEqual(
			t,
			gap,
			delay-tolerance,
			"adjacent requests %d and %d arrived too close together: %v",
			i-1,
			i,
			gap,
		)
	}
}

func TestClient_SearchCanceledWaitDoesNotLeakRateLimitSlot(t *testing.T) {
	const delay = 60 * time.Millisecond
	const canceledWaiters = 8

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		calls.Add(1)
		feed := AtomFeed{
			TotalResults: "1",
			Entries:      []AtomEntry{{ID: "1", Title: "Paper 1"}},
		}
		assert.NoError(t, xml.NewEncoder(w).Encode(feed))
	}))
	defer server.Close()

	client := &Client{
		BaseURL:    server.URL,
		config:     ClientConfig{DelaySeconds: delay, NumRetries: 1},
		httpClient: server.Client(),
	}

	// First request establishes the initial rate-limit window.
	results, err := client.Search(context.Background(), NewSearch("test", WithMaxResults(1)))
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, int32(1), calls.Load())
	firstDone := time.Now()

	// Launch multiple concurrent waiters that all expire before the next slot.
	var wg sync.WaitGroup
	waitErrs := make(chan error, canceledWaiters)
	for i := 0; i < canceledWaiters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
			defer cancel()
			_, searchErr := client.Search(ctx, NewSearch("test", WithMaxResults(1)))
			waitErrs <- searchErr
		}()
	}
	wg.Wait()
	close(waitErrs)

	for waitErr := range waitErrs {
		require.ErrorIs(t, waitErr, context.DeadlineExceeded)
	}
	assert.Equal(t, int32(1), calls.Load(), "canceled waiters should not issue HTTP requests")

	// A healthy caller should only wait for the original single delay window,
	// not for 8 additional leaked slots (8 * 60ms = 480ms).
	results, err = client.Search(context.Background(), NewSearch("test", WithMaxResults(1)))
	elapsed := time.Since(firstDone)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, int32(2), calls.Load())
	assert.GreaterOrEqual(t, elapsed, delay-10*time.Millisecond)
	assert.Less(t, elapsed, 4*delay)
}
