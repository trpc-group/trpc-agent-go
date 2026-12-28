//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package envdfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	filesystem "trpc.group/trpc-go/trpc-agent-go/codeexecutor/e2b/internal/envdfs/spec"
	"trpc.group/trpc-go/trpc-agent-go/codeexecutor/e2b/internal/envdfs/spec/filesystemconnect"
)

type filesystemHandler struct {
	filesystemconnect.UnimplementedFilesystemHandler
	mu          sync.Mutex
	files       map[string][]byte
	directories map[string]bool
	calls       []string
}

func (h *filesystemHandler) Stat(_ context.Context, r *connect.Request[filesystem.StatRequest]) (*connect.Response[filesystem.StatResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	data, ok := h.files[r.Msg.Path]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("missing file"))
	}
	return connect.NewResponse(&filesystem.StatResponse{Entry: &filesystem.EntryInfo{Path: r.Msg.Path, Size: int64(len(data)), Mode: 0o600}}), nil
}
func (h *filesystemHandler) MakeDir(_ context.Context, r *connect.Request[filesystem.MakeDirRequest]) (*connect.Response[filesystem.MakeDirResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.directories[r.Msg.Path] {
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("directory exists"))
	}
	h.directories[r.Msg.Path] = true
	h.calls = append(h.calls, "mkdir:"+r.Msg.Path)
	return connect.NewResponse(&filesystem.MakeDirResponse{Entry: &filesystem.EntryInfo{Path: r.Msg.Path}}), nil
}
func (h *filesystemHandler) Move(_ context.Context, r *connect.Request[filesystem.MoveRequest]) (*connect.Response[filesystem.MoveResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	data, ok := h.files[r.Msg.Source]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("missing source"))
	}
	h.files[r.Msg.Destination] = data
	delete(h.files, r.Msg.Source)
	h.calls = append(h.calls, "move:"+r.Msg.Source+":"+r.Msg.Destination)
	return connect.NewResponse(&filesystem.MoveResponse{Entry: &filesystem.EntryInfo{Path: r.Msg.Destination}}), nil
}
func (h *filesystemHandler) Remove(_ context.Context, r *connect.Request[filesystem.RemoveRequest]) (*connect.Response[filesystem.RemoveResponse], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.files, r.Msg.Path)
	delete(h.directories, r.Msg.Path)
	h.calls = append(h.calls, "remove:"+r.Msg.Path)
	return connect.NewResponse(&filesystem.RemoveResponse{}), nil
}
func newFilesystemServer(t *testing.T) (*Client, *filesystemHandler) {
	t.Helper()
	h := &filesystemHandler{files: map[string][]byte{}, directories: map[string]bool{}}
	_, rpc := filesystemconnect.NewFilesystemHandler(h)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, key := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
			if r.Method == http.MethodGet || r.URL.Path == filesystemconnect.FilesystemStatProcedure {
				assert.Equal(t, "request-id", r.Header.Get(key))
			} else {
				assert.NotContains(t, r.Header, key)
			}
		}
		assert.Equal(t, "token", r.Header.Get("X-Access-Token"))
		assert.Equal(t, "Basic YWxpY2U6", r.Header.Get("Authorization"))
		if strings.HasPrefix(r.URL.Path, "/filesystem.Filesystem/") {
			rpc.ServeHTTP(w, r)
			return
		}
		assert.Equal(t, "/files", r.URL.Path)
		assert.Equal(t, "alice", r.URL.Query().Get("username"))
		path := r.URL.Query().Get("path")
		switch r.Method {
		case http.MethodPost:
			reader, err := r.MultipartReader()
			if !assert.NoError(t, err) {
				http.Error(w, "multipart", 400)
				return
			}
			part, err := reader.NextPart()
			if !assert.NoError(t, err) {
				http.Error(w, "part", 400)
				return
			}
			assert.Equal(t, "file", part.FormName())
			assert.Equal(t, "upload", part.FileName())
			data, err := io.ReadAll(part)
			assert.NoError(t, err)
			_, err = reader.NextPart()
			assert.ErrorIs(t, err, io.EOF)
			h.mu.Lock()
			h.files[path] = data
			h.mu.Unlock()
			_, _ = w.Write([]byte(`[{"path":"written"}]`))
		case http.MethodGet:
			h.mu.Lock()
			data, ok := h.files[path]
			h.mu.Unlock()
			if !ok {
				http.Error(w, "missing file", 404)
				return
			}
			http.ServeContent(w, r, "download", time.Time{}, bytes.NewReader(data))
		default:
			t.Errorf("unexpected method %s", r.Method)
			http.Error(w, "unexpected", 500)
		}
	}))
	t.Cleanup(server.Close)
	headers := http.Header{"Authorization": {"Basic YWxpY2U6"}, "X-Access-Token": {"token"}, "Content-Type": {"wrong"}, "Range": {"bytes=10-20"}, "Accept-Encoding": {"gzip"}, "Connect-Timeout-Ms": {"1"}}
	headers.Set("Idempotency-Key", "request-id")
	headers.Set("X-Idempotency-Key", "request-id")
	client, err := NewClient(server.URL, server.Client(), headers)
	require.NoError(t, err)
	headers.Set("X-Access-Token", "changed")
	return client, h
}

// fixedSource adapts test readers whose reads never block.
func fixedSource(r io.Reader) func(context.Context) io.Reader {
	return func(context.Context) io.Reader { return r }
}

func TestFilesystemProtocolLifecycle(t *testing.T) {
	c, h := newFilesystemServer(t)
	ctx := context.Background()
	require.NoError(t, c.MakeDir(ctx, "/work"))
	require.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(c.MakeDir(ctx, "/work")))
	for _, data := range [][]byte{nil, []byte("\x00中文\n__E2B_B64_END__\n"), bytes.Repeat([]byte{0xff, 0x00, 0x0a}, 100000)} {
		path := "/work/a ?#&+\n中文.bin"
		require.NoError(t, c.Write(ctx, path, fixedSource(bytes.NewReader(data))))
		info, err := c.Stat(ctx, path)
		require.NoError(t, err)
		assert.Equal(t, int64(len(data)), info.Size)
		assert.EqualValues(t, 0o600, info.Mode)
		for _, limit := range []int64{1, 17, int64(len(data)) + 1} {
			got, err := c.Read(ctx, path, limit)
			require.NoError(t, err)
			assert.Equal(t, int64(len(data)), got.Size)
			assert.True(t, bytes.Equal(data[:min(int64(len(data)), limit)], got.Content))
		}
		require.NoError(t, c.Write(ctx, "/replacement", fixedSource(strings.NewReader("old"))))
		require.NoError(t, c.Move(ctx, path, "/replacement"))
		_, err = c.Stat(ctx, path)
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
		require.NoError(t, c.Remove(ctx, "/replacement"))
		require.NoError(t, c.Remove(ctx, "/replacement"))
	}
	require.NoError(t, c.Remove(ctx, "/work"))
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Empty(t, h.files)
	assert.Empty(t, h.directories)
}
func TestConcurrentFiles(t *testing.T) {
	c, _ := newFilesystemServer(t)
	for i := 0; i < 8; i++ {
		i := i
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			path := fmt.Sprintf("/file-%d", i)
			require.NoError(t, c.Write(context.Background(), path, fixedSource(strings.NewReader(path))))
			r, err := c.Read(context.Background(), path, 100)
			require.NoError(t, err)
			assert.Equal(t, path, string(r.Content))
		})
	}
}
func TestFilesystemErrorsAndNoRetry(t *testing.T) {
	c, _ := newFilesystemServer(t)
	_, err := c.Read(context.Background(), "/missing", 10)
	var status *HTTPError
	require.ErrorAs(t, err, &status)
	assert.Equal(t, 404, status.StatusCode)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(c.Move(context.Background(), "/missing", "/dest")))
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(503)
		_, _ = w.Write([]byte(strings.Repeat("x", 8192)))
	}))
	defer srv.Close()
	c, err = NewClient(srv.URL, srv.Client(), nil)
	require.NoError(t, err)
	err = c.Write(context.Background(), "/file", fixedSource(strings.NewReader("data")))
	require.ErrorAs(t, err, &status)
	assert.Equal(t, 503, status.StatusCode)
	assert.Len(t, status.Body, 4096)
	assert.EqualValues(t, 1, calls.Load())
}
func TestClientValidation(t *testing.T) {
	for _, base := range []string{"invalid", "https://u:p@example.com", "http://remote.test", "ftp://localhost", "https://example.com/path", "https://example.com?q=x", "https://example.com#x"} {
		_, err := NewClient(base, nil, nil)
		require.Error(t, err, base)
	}
	_, err := NewClient("http://localhost:1234", nil, http.Header{"X-Access-Token": {"secret"}})
	require.ErrorContains(t, err, "HTTPS")
	_, err = NewClient("https://remote.test", nil, http.Header{"Authorization": {"Basic bad"}})
	require.ErrorContains(t, err, "invalid Basic")
	c, err := NewClient("http://localhost:1234", nil, nil)
	require.NoError(t, err)
	require.Error(t, c.Write(nil, "/file", fixedSource(strings.NewReader("data"))))
	require.Error(t, c.Write(context.Background(), "/file", nil))
	require.Error(t, c.Write(context.Background(), "/file", fixedSource(nil)))
	require.Error(t, c.Remove(context.Background(), ""))
	require.Error(t, c.Move(context.Background(), "/file", "bad\x00path"))
	_, err = c.Read(context.Background(), "/file", 0)
	require.Error(t, err)
	var zero Client
	require.Error(t, zero.Remove(context.Background(), "/file"))
	var absent *Client
	require.Error(t, absent.Remove(context.Background(), "/file"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.Read(ctx, "/file", 1)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Stat(ctx, "/file")
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, c.Write(ctx, "/file", fixedSource(strings.NewReader("x"))), context.Canceled)
	require.ErrorIs(t, c.MakeDir(ctx, "/dir"), context.Canceled)
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type countedBody struct {
	io.Reader
	read   int
	closed bool
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read += n
	return n, err
}
func (b *countedBody) Close() error { b.closed = true; return nil }
func TestReadResponseBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		status                        int
		length                        int64
		cr, encoding, body, wantError string
		wantSize                      int64
	}{
		{name: "ignored range", status: 200, length: 100, body: strings.Repeat("x", 100), wantSize: 100},
		{name: "range", status: 206, length: 4, cr: "bytes 0-3/100", body: "1234", wantSize: 100},
		{name: "chunked final range", status: 206, length: -1, cr: "bytes 0-1/2", body: "12", wantSize: 2},
		{name: "chunked excess data", status: 206, length: -1, cr: "bytes 0-1/2", body: "1234", wantError: "content range"},
		{name: "short response", status: 200, length: 4, body: "12", wantError: "unexpected EOF"},
		{name: "wrong offset", status: 206, length: 4, cr: "bytes 1-4/100", body: "1234", wantError: "content range"},
		{name: "missing total", status: 206, length: 4, cr: "bytes 0-3/*", body: "1234", wantError: "content range"},
		{name: "wrong size", status: 206, length: 4, cr: "bytes 0-3/3", body: "1234", wantError: "content range"},
		{name: "gzip", status: 200, length: 4, encoding: "gzip", body: "1234", wantError: "content encoding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &countedBody{Reader: strings.NewReader(tc.body)}
			supplied := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				assert.Equal(t, "bytes=0-3", r.Header.Get("Range"))
				assert.Equal(t, "identity", r.Header.Get("Accept-Encoding"))
				return &http.Response{StatusCode: tc.status, ContentLength: tc.length, Header: http.Header{"Content-Range": {tc.cr}, "Content-Encoding": {tc.encoding}}, Body: body}, nil
			})}
			c, err := NewClient("https://envd.test", supplied, nil)
			require.NoError(t, err)
			result, err := c.Read(context.Background(), "/file", 4)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantSize, result.Size)
			}
			assert.LessOrEqual(t, body.read, 4)
			assert.True(t, body.closed)
		})
	}
}
func TestReadUnknownLengthUsesStat(t *testing.T) {
	h := &filesystemHandler{files: map[string][]byte{
		"/file":  []byte("abcdef"),
		"/short": []byte("abcdef"),
		"/long":  []byte("abcdef"),
	}}
	_, rpc := filesystemconnect.NewFilesystemHandler(h)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/files" {
			rpc.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		switch r.URL.Query().Get("path") {
		case "/short":
			_, _ = io.WriteString(w, "ab")
		case "/long":
			_, _ = io.WriteString(w, "abcdefgh")
		default:
			_, _ = io.WriteString(w, "abcdef")
		}
	}))
	defer srv.Close()
	transport := &http.Transport{MaxConnsPerHost: 1}
	defer transport.CloseIdleConnections()
	c, err := NewClient(srv.URL, &http.Client{Transport: transport, Timeout: 5 * time.Second}, nil)
	require.NoError(t, err)
	got, err := c.Read(context.Background(), "/file", 3)
	require.NoError(t, err)
	assert.EqualValues(t, 6, got.Size)
	assert.Equal(t, "abc", string(got.Content))

	got, err = c.Read(context.Background(), "/file", 10)
	require.NoError(t, err)
	assert.Equal(t, "abcdef", string(got.Content))
	assert.EqualValues(t, 6, got.Size)

	got, err = c.Read(context.Background(), "/short", 10)
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Equal(t, "ab", string(got.Content))
	_, err = c.Read(context.Background(), "/long", 10)
	assert.Error(t, err)

	// A successful download can race with removal before the size lookup.
	_, err = c.Read(context.Background(), "/vanished", 3)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

type symlinkHandler struct {
	filesystemconnect.UnimplementedFilesystemHandler
	link *filesystem.EntryInfo
}

func (h *symlinkHandler) Stat(_ context.Context, req *connect.Request[filesystem.StatRequest]) (*connect.Response[filesystem.StatResponse], error) {
	entry := &filesystem.EntryInfo{Size: 6}
	if req.Msg.Path == "/work/link" {
		entry = h.link
	}
	return connect.NewResponse(&filesystem.StatResponse{Entry: entry}), nil
}
func TestReadUnknownLengthFollowsStatSymlink(t *testing.T) {
	link := func(target string) *filesystem.EntryInfo {
		return &filesystem.EntryInfo{Size: int64(len(target)), Permissions: "Lrwxrwxrwx", SymlinkTarget: &target}
	}
	for _, tc := range []struct {
		name      string
		entry     *filesystem.EntryInfo
		wantError string
	}{
		{"absolute", link("/work/target"), ""},
		{"relative", link("target"), ""},
		{"cycle", link("/work/link"), "too many symlinks"},
		{"missing target", &filesystem.EntryInfo{Permissions: "Lrwxrwxrwx"}, "usable download size"},
		{"empty target", link(""), "empty symlink target"},
		{"missing entry", nil, "stat returned no entry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rpc := filesystemconnect.NewFilesystemHandler(&symlinkHandler{link: tc.entry})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/files" {
					rpc.ServeHTTP(w, r)
					return
				}
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
				_, _ = w.Write([]byte("abcdef"))
			}))
			defer server.Close()
			c, err := NewClient(server.URL, server.Client(), nil)
			require.NoError(t, err)
			got, err := c.Read(context.Background(), "/work/link", 3)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			assert.EqualValues(t, 6, got.Size)
			assert.Equal(t, "abc", string(got.Content))
		})
	}
}

func TestReadCancellationAndTimeout(t *testing.T) {
	for _, bodyPhase := range []bool{false, true} {
		t.Run(fmt.Sprint(bodyPhase), func(t *testing.T) {
			started := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if bodyPhase {
					w.Header().Set("Content-Length", "10")
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
				}
				close(started)
				<-r.Context().Done()
			}))
			defer srv.Close()
			c, err := NewClient(srv.URL, srv.Client(), nil)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := c.Read(ctx, "/file", 10); done <- err }()
			<-started
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("read did not stop")
			}
		})
	}
}
func TestRedirectAndClientConfiguration(t *testing.T) {
	var leaked atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Add(1) }))
	defer target.Close()
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL+"/files", 302) }))
	defer source.Close()
	supplied := source.Client()
	supplied.Timeout = time.Second
	var policies atomic.Int32
	supplied.CheckRedirect = func(*http.Request, []*http.Request) error { policies.Add(1); return nil }
	originalTransport := supplied.Transport
	c, err := NewClient(source.URL, supplied, http.Header{"X-Access-Token": {"secret"}})
	require.NoError(t, err)
	_, err = c.Read(context.Background(), "/file", 10)
	require.ErrorContains(t, err, "outside configured origin")
	assert.Zero(t, leaked.Load())
	assert.EqualValues(t, 1, policies.Load())
	assert.Same(t, originalTransport, supplied.Transport)
	assert.Equal(t, time.Second, supplied.Timeout)
	err = c.Write(context.Background(), "/file", fixedSource(strings.NewReader("data")))
	require.ErrorContains(t, err, "redirect of a mutation")
	assert.Zero(t, leaked.Load())
}

func TestReadRejectsRedirectToDifferentFile(t *testing.T) {
	h := &filesystemHandler{files: map[string][]byte{"/a": []byte("original")}}
	_, rpc := filesystemconnect.NewFilesystemHandler(h)
	var downloads, stats atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/files" {
			stats.Add(1)
			rpc.ServeHTTP(w, r)
			return
		}
		if r.URL.Query().Get("path") == "/a" {
			http.Redirect(w, r, "/files?path=%2Fb", http.StatusFound)
			return
		}
		downloads.Add(1)
		// Without a length, the client would combine /b's data with Stat(/a).
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("other"))
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, srv.Client(), nil)
	require.NoError(t, err)
	got, err := c.Read(context.Background(), "/a", 3)
	require.ErrorContains(t, err, "download target", "returned %+v", got)
	assert.Empty(t, got)
	assert.Zero(t, downloads.Load())
	assert.Zero(t, stats.Load())
}

func TestReadRedirectPreservesDownloadTarget(t *testing.T) {
	for _, tc := range []struct {
		name, location string
		allowed        bool
	}{
		{"same target", "https://envd.test:443/files?path=%2Fa#download", true},
		{"different endpoint", "/other?path=%2Fa", false},
		{"different user", "/files?path=%2Fa&username=other", false},
		{"ambiguous path", "/files?path=%2Fa&path=%2Fb", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			transport := roundTripper(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: http.StatusFound,
						Header: http.Header{"Location": {tc.location}}, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, ContentLength: 2,
					Body: io.NopCloser(strings.NewReader("ok"))}, nil
			})
			c, err := NewClient("https://envd.test", &http.Client{Transport: transport}, nil)
			require.NoError(t, err)
			got, err := c.Read(context.Background(), "/a", 2)
			if !tc.allowed {
				require.ErrorContains(t, err, "download target")
				require.Equal(t, 1, calls)
				return
			}
			require.NoError(t, err)
			require.Equal(t, ReadResult{Content: []byte("ok"), Size: 2}, got)
		})
	}
}

func TestReadRedirectPolicy(t *testing.T) {
	rejected := errors.New("redirect rejected by caller")
	for _, custom := range []bool{false, true} {
		t.Run(fmt.Sprintf("custom=%t", custom), func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: roundTripper(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls > 10 {
					return nil, errors.New("redirect limit exceeded")
				}
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"http://localhost:80" + req.URL.RequestURI()}},
					Body:       http.NoBody,
				}, nil
			})}
			if custom {
				client.CheckRedirect = func(*http.Request, []*http.Request) error { return rejected }
			}
			c, err := NewClient("http://localhost", client, nil)
			require.NoError(t, err)
			_, err = c.Read(context.Background(), "/file", 1)
			if custom {
				require.ErrorIs(t, err, rejected)
				assert.Equal(t, 1, calls)
			} else {
				require.ErrorContains(t, err, "too many redirects")
				assert.Equal(t, 10, calls)
			}
		})
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestTransferResponseInterrupted(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			errRead := errors.New("interrupted response")
			body := &countedBody{Reader: io.MultiReader(strings.NewReader("ab"), failingReader{errRead})}
			calls := 0
			transport := roundTripper(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Body != nil {
					defer req.Body.Close()
					_, err := io.Copy(io.Discard, req.Body)
					require.NoError(t, err)
				}
				return &http.Response{StatusCode: http.StatusOK, ContentLength: 4, Body: body}, nil
			})
			c, err := NewClient("https://envd.test", &http.Client{Transport: transport}, nil)
			require.NoError(t, err)
			if method == http.MethodGet {
				result, err := c.Read(context.Background(), "/file", 4)
				require.ErrorIs(t, err, errRead)
				assert.Equal(t, "ab", string(result.Content))
			} else {
				require.ErrorIs(t, c.Write(context.Background(), "/file", fixedSource(strings.NewReader("data"))), errRead)
			}
			assert.True(t, body.closed)
			assert.Equal(t, 1, calls)
		})
	}
}

func TestWriteEarlyResponseReleasesSource(t *testing.T) {
	var pending io.ReadCloser
	transport := roundTripper(func(req *http.Request) (*http.Response, error) {
		pending = req.Body
		return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
	})
	c, err := NewClient("https://envd.test", &http.Client{Transport: transport}, nil)
	require.NoError(t, err)
	source := &countedBody{Reader: strings.NewReader("data")}
	var status *HTTPError
	require.ErrorAs(t, c.Write(context.Background(), "/file", fixedSource(source)), &status)
	require.Equal(t, http.StatusForbidden, status.StatusCode)
	// A transport may still be processing the request after returning a response.
	defer pending.Close()
	_, err = io.Copy(io.Discard, pending)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	assert.Zero(t, source.read)
	assert.False(t, source.closed)
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

func TestWriteEarlyResponseStopsActiveRead(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusOK} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			testWriteEarlyResponseStopsActiveRead(t, code)
		})
	}
}

func testWriteEarlyResponseStopsActiveRead(t *testing.T, code int) {
	t.Helper()
	started := make(chan struct{})
	finished := make(chan struct{})
	copied := make(chan error, 1)
	transport := roundTripper(func(req *http.Request) (*http.Response, error) {
		go func() {
			defer req.Body.Close()
			_, err := io.Copy(io.Discard, req.Body)
			copied <- err
		}()
		select {
		case <-started:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		return &http.Response{
			StatusCode: code,
			Body:       io.NopCloser(strings.NewReader("denied")),
		}, nil
	})
	c, err := NewClient("https://envd.test", &http.Client{Transport: transport}, nil)
	require.NoError(t, err)
	// The caller's deadline only bounds a broken implementation. The early
	// response itself must stop the read without canceling the caller.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = c.Write(ctx, "/file", func(readCtx context.Context) io.Reader {
		return readFunc(func([]byte) (int, error) {
			close(started)
			defer close(finished)
			<-readCtx.Done()
			return 0, readCtx.Err()
		})
	})
	require.NoError(t, ctx.Err())
	if code == http.StatusOK {
		assert.ErrorContains(t, err, "incomplete upload")
	} else {
		var status *HTTPError
		require.ErrorAs(t, err, &status)
		require.Equal(t, code, status.StatusCode)
		require.Equal(t, "denied", status.Body)
	}
	select {
	case <-finished:
	default:
		t.Fatal("Write returned while the source was still in use")
	}
	select {
	case err := <-copied:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal("transport did not finish reading")
	}
}

func TestWriteClientTimeoutStopsActiveRead(t *testing.T) {
	// This transport cannot return until the source unblocks.
	transport := roundTripper(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		_, err := io.Copy(io.Discard, req.Body)
		return nil, err
	})
	c, err := NewClient("https://envd.test", &http.Client{Transport: transport, Timeout: 100 * time.Millisecond}, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var readErr error
	err = c.Write(ctx, "/file", func(readCtx context.Context) io.Reader {
		return readFunc(func([]byte) (int, error) {
			<-readCtx.Done()
			readErr = readCtx.Err()
			return 0, readErr
		})
	})
	require.NoError(t, ctx.Err())
	require.ErrorIs(t, readErr, context.DeadlineExceeded)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestWriteReaderFailureAndCancellation(t *testing.T) {
	readErr := errors.New("source read failed")
	var calls int
	c, err := NewClient("https://envd.test", &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		_, err := io.Copy(io.Discard, r.Body)
		return nil, err
	})}, nil)
	require.NoError(t, err)
	require.ErrorIs(t, c.Write(context.Background(), "/file", fixedSource(failingReader{readErr})), readErr)
	assert.Equal(t, 1, calls)

	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	c, err = NewClient(server.URL, server.Client(), nil)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- c.Write(ctx, "/file", fixedSource(strings.NewReader("partial write may have occurred")))
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not stop")
	}
}

func TestUnsupportedFilesystemHasNoFallback(t *testing.T) {
	_, rpc := filesystemconnect.NewFilesystemHandler(&filesystemconnect.UnimplementedFilesystemHandler{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			assert.Equal(t, "/filesystem.Filesystem/MakeDir", r.URL.Path)
		case 2:
			assert.Equal(t, "/filesystem.Filesystem/Remove", r.URL.Path)
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
		rpc.ServeHTTP(w, r)
	}))
	defer server.Close()
	c, err := NewClient(server.URL, server.Client(), nil)
	require.NoError(t, err)
	err = c.MakeDir(context.Background(), "/work")
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
	assert.EqualValues(t, 1, calls.Load())
	err = c.Remove(context.Background(), "/work")
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
	assert.EqualValues(t, 2, calls.Load())
}

func TestWriteEarlyOKWithPipeEOFOnCancel(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, 2, r.ProtoMajor)
		select {
		case <-started:
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	c, err := NewClient(server.URL, server.Client(), nil)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pr, pw := io.Pipe()
	defer pr.Close()
	err = c.Write(ctx, "/file", func(readCtx context.Context) io.Reader {
		// Closing the writer on cancellation releases Read with EOF.
		context.AfterFunc(readCtx, func() { _ = pw.Close() })
		return readFunc(func(p []byte) (int, error) {
			close(started)
			return pr.Read(p)
		})
	})
	require.NoError(t, ctx.Err())
	require.ErrorContains(t, err, "incomplete upload")
}
