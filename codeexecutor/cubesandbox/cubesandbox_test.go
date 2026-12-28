//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package cubesandbox

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	csdk "github.com/tencentcloud/CubeSandbox/sdk/go"

	"trpc.group/trpc-go/trpc-agent-go/artifact"
	"trpc.group/trpc-go/trpc-agent-go/artifact/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
)

type fakeCubeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu            sync.Mutex
	sandboxID     string
	state         string
	deleted       bool
	deleteCalls   int
	pauseCalls    int
	failDelete    bool
	lastCreateReq map[string]any
	lastAuth      string
	lastAPIKey    string

	dirs        map[string]bool
	files       map[string][]byte
	commands    []string
	cmdHandler  func(cmd string, req *http.Request) (stdout, stderr string, exitCode int, delay time.Duration)
	execHandler func(code, lang string) []map[string]any

	ptyInputs   []string
	ptyKilled   bool
	ptyStreamCh chan []byte
}

func newFakeCubeServer(t *testing.T) *fakeCubeServer {
	t.Helper()
	f := &fakeCubeServer{
		t:         t,
		sandboxID: "sbx-test-123",
		state:     "running",
		dirs:      map[string]bool{"/": true, "/tmp": true},
		files:     map[string][]byte{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCubeServer) hostPort() (string, int) {
	host, portStr, err := net.SplitHostPort(strings.TrimPrefix(f.srv.URL, "http://"))
	require.NoError(f.t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(f.t, err)
	return host, port
}

func (f *fakeCubeServer) baseOptions() []Option {
	host, port := f.hostPort()
	return []Option{
		WithAPIURL(f.srv.URL),
		WithAPIKey("test-key"),
		WithTemplate("tpl-test"),
		WithProxy(host, port, "http", "cube.app"),
	}
}

func (f *fakeCubeServer) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
		f.handleCreate(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/connect"):
		f.handleConnect(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pause"):
		f.handlePause(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
		f.handleGetInfo(w, r)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
		f.handleDelete(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/execute":
		f.handleExecute(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/filesystem.Filesystem/MakeDir":
		f.handleMakeDir(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/filesystem.Filesystem/Stat":
		f.handleStat(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/filesystem.Filesystem/ListDir":
		f.handleListDir(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/filesystem.Filesystem/Remove":
		f.handleRemove(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/files":
		f.handleWriteFile(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/files":
		f.handleReadFile(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/process.Process/Start":
		f.handleProcessStart(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/process.Process/SendInput":
		f.handleProcessSendInput(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/process.Process/SendSignal":
		f.handleProcessSendSignal(w, r)
	default:
		http.Error(w, "unhandled route: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

func (f *fakeCubeServer) handleCreate(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.lastCreateReq = body
	f.lastAuth = r.Header.Get("Authorization")
	f.lastAPIKey = r.Header.Get("X-API-Key")
	id := f.sandboxID
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"sandboxID":  id,
		"templateID": body["templateID"],
		"domain":     "cube.app",
	})
}

func (f *fakeCubeServer) handleConnect(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sandboxes/"), "/connect")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"sandboxID": id,
		"domain":    "cube.app",
	})
}

func (f *fakeCubeServer) handlePause(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	f.pauseCalls++
	f.state = "paused"
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeCubeServer) handleGetInfo(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	id := f.sandboxID
	state := f.state
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"sandboxID": id,
		"state":     state,
		"domain":    "cube.app",
	})
}

func (f *fakeCubeServer) handleDelete(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	f.deleteCalls++
	if f.failDelete {
		f.mu.Unlock()
		http.Error(w, `{"message":"delete failed"}`, http.StatusInternalServerError)
		return
	}
	if f.deleted {
		f.mu.Unlock()
		http.Error(w, `{"message":"sandbox not found"}`, http.StatusNotFound)
		return
	}
	f.deleted = true
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeCubeServer) handleExecute(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code     string `json:"code"`
		Language string `json:"language"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	var events []map[string]any
	if f.execHandler != nil {
		events = f.execHandler(body.Code, body.Language)
	} else {
		events = []map[string]any{
			{"type": "stdout", "text": "hello\n"},
			{"type": "result", "text": "42", "is_main_result": true},
		}
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	for _, ev := range events {
		b, _ := json.Marshal(ev)
		_, _ = w.Write(b)
		_, _ = w.Write([]byte("\n"))
	}
}

func (f *fakeCubeServer) handleMakeDir(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	cur := ""
	for _, seg := range strings.Split(strings.TrimPrefix(path.Clean(body.Path), "/"), "/") {
		if seg == "" {
			continue
		}
		cur += "/" + seg
		f.dirs[cur] = true
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"entry": map[string]any{
			"name": path.Base(body.Path),
			"type": "FILE_TYPE_DIRECTORY",
			"path": body.Path,
		},
	})
}

func (f *fakeCubeServer) handleStat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	p := path.Clean(body.Path)
	f.mu.Lock()
	data, isFile := f.files[p]
	isDir := f.dirs[p]
	f.mu.Unlock()

	if isFile {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"entry": map[string]any{
				"name": path.Base(p),
				"type": "FILE_TYPE_FILE",
				"path": p,
				"size": strconv.Itoa(len(data)),
			},
		})
		return
	}
	if isDir {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"entry": map[string]any{
				"name": path.Base(p),
				"type": "FILE_TYPE_DIRECTORY",
				"path": p,
			},
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":    "not_found",
		"message": "not found: " + p,
	})
}

func (f *fakeCubeServer) handleListDir(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	dir := path.Clean(body.Path)

	f.mu.Lock()
	if !f.dirs[dir] {
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    "not_found",
			"message": "not found",
		})
		return
	}
	seen := map[string]bool{}
	var entries []map[string]any
	for d := range f.dirs {
		if d != dir && path.Dir(d) == dir && !seen[d] {
			seen[d] = true
			entries = append(entries, map[string]any{
				"name": path.Base(d),
				"type": "FILE_TYPE_DIRECTORY",
				"path": d,
			})
		}
	}
	for fp, data := range f.files {
		if path.Dir(fp) == dir && !seen[fp] {
			seen[fp] = true
			entries = append(entries, map[string]any{
				"name": path.Base(fp),
				"type": "FILE_TYPE_FILE",
				"path": fp,
				"size": strconv.Itoa(len(data)),
			})
		}
	}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"entries": entries})
}

func (f *fakeCubeServer) handleRemove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	p := path.Clean(body.Path)
	prefix := p + "/"

	f.mu.Lock()
	existed := f.dirs[p]
	delete(f.dirs, p)
	if _, ok := f.files[p]; ok {
		existed = true
		delete(f.files, p)
	}
	for d := range f.dirs {
		if strings.HasPrefix(d, prefix) {
			delete(f.dirs, d)
		}
	}
	for fp := range f.files {
		if strings.HasPrefix(fp, prefix) {
			delete(f.files, fp)
		}
	}
	f.mu.Unlock()

	if !existed {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "not_found", "message": "not found"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{}"))
}

func (f *fakeCubeServer) handleWriteFile(w http.ResponseWriter, r *http.Request) {
	target := path.Clean(r.URL.Query().Get("path"))
	var content []byte
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		part, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		content, err = io.ReadAll(part)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	} else {
		var err error
		content, err = io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	f.mu.Lock()
	f.files[target] = content
	cur := ""
	for _, seg := range strings.Split(strings.TrimPrefix(path.Dir(target), "/"), "/") {
		if seg == "" {
			continue
		}
		cur += "/" + seg
		f.dirs[cur] = true
	}
	f.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (f *fakeCubeServer) handleReadFile(w http.ResponseWriter, r *http.Request) {
	target := path.Clean(r.URL.Query().Get("path"))
	f.mu.Lock()
	data, ok := f.files[target]
	f.mu.Unlock()
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func decodeConnectEnvelope(r io.Reader) ([]byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:5])
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func writeConnectFrame(w io.Writer, flags byte, payload any) {
	raw, _ := json.Marshal(payload)
	var hdr [5]byte
	hdr[0] = flags
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(raw)))
	_, _ = w.Write(hdr[:])
	_, _ = w.Write(raw)
}

func (f *fakeCubeServer) handleProcessStart(w http.ResponseWriter, r *http.Request) {
	raw, err := decodeConnectEnvelope(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req struct {
		Process struct {
			Cmd  string   `json:"cmd"`
			Args []string `json:"args"`
		} `json:"process"`
		PTY *struct {
			Size map[string]int `json:"size"`
		} `json:"pty"`
	}
	_ = json.Unmarshal(raw, &req)

	w.Header().Set("Content-Type", "application/connect+json")

	if req.PTY != nil {
		flusher, _ := w.(http.Flusher)
		writeConnectFrame(w, 0, map[string]any{
			"event": map[string]any{"start": map[string]any{"pid": 4242}},
		})
		if flusher != nil {
			flusher.Flush()
		}

		f.mu.Lock()
		ch := f.ptyStreamCh
		f.mu.Unlock()
		if ch != nil {
			for chunk := range ch {
				writeConnectFrame(w, 0, map[string]any{
					"event": map[string]any{
						"data": map[string]any{
							"pty": base64.StdEncoding.EncodeToString(chunk),
						},
					},
				})
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
		writeConnectFrame(w, 0, map[string]any{
			"event": map[string]any{
				"end": map[string]any{"exitCode": 0, "exited": true},
			},
		})
		writeConnectFrame(w, 2, map[string]any{})
		return
	}

	cmdStr := ""
	if len(req.Process.Args) >= 2 && req.Process.Args[len(req.Process.Args)-2] == "-c" {
		cmdStr = req.Process.Args[len(req.Process.Args)-1]
	}
	f.mu.Lock()
	f.commands = append(f.commands, cmdStr)
	handler := f.cmdHandler
	f.mu.Unlock()

	stdout, stderr, exitCode := "ok\n", "", 0
	var delay time.Duration
	if handler != nil {
		stdout, stderr, exitCode, delay = handler(cmdStr, r)
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}

	writeConnectFrame(w, 0, map[string]any{
		"event": map[string]any{"start": map[string]any{"pid": 100}},
	})
	if stdout != "" {
		writeConnectFrame(w, 0, map[string]any{
			"event": map[string]any{
				"data": map[string]any{
					"stdout": base64.StdEncoding.EncodeToString([]byte(stdout)),
				},
			},
		})
	}
	if stderr != "" {
		writeConnectFrame(w, 0, map[string]any{
			"event": map[string]any{
				"data": map[string]any{
					"stderr": base64.StdEncoding.EncodeToString([]byte(stderr)),
				},
			},
		})
	}
	writeConnectFrame(w, 0, map[string]any{
		"event": map[string]any{
			"end": map[string]any{"exitCode": exitCode, "exited": true},
		},
	})
	writeConnectFrame(w, 2, map[string]any{})
}

func (f *fakeCubeServer) handleProcessSendInput(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Input struct {
			PTY string `json:"pty"`
		} `json:"input"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	decoded, _ := base64.StdEncoding.DecodeString(body.Input.PTY)
	f.mu.Lock()
	f.ptyInputs = append(f.ptyInputs, string(decoded))
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{}"))
}

func (f *fakeCubeServer) handleProcessSendSignal(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	f.ptyKilled = true
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{}"))
}

func TestNewCreatePauseCloseLifecycle(t *testing.T) {
	srv := newFakeCubeServer(t)

	opts := append(srv.baseOptions(),
		WithSandboxTimeout(2*time.Minute),
		WithCreateOptions(csdk.CreateOptions{
			CPU:        csdk.Uint32Ptr(2000),
			Memory:     csdk.Uint32Ptr(1024),
			RootfsSize: "4Gi",
			VolumeMounts: []csdk.VolumeMount{
				{Name: "vol-1", Path: "/data", ReadOnly: true},
			},
		}),
	)
	ce, err := New(opts...)
	require.NoError(t, err)
	assert.Equal(t, "sbx-test-123", ce.SandboxID())
	assert.NotNil(t, ce.Sandbox())
	assert.NotNil(t, ce.Client())
	assert.Equal(t, "Bearer test-key", srv.lastAuth)
	assert.Equal(t, "test-key", srv.lastAPIKey)
	assert.Equal(t, "tpl-test", srv.lastCreateReq["templateID"])
	assert.Equal(t, float64(120), srv.lastCreateReq["timeout"])
	assert.Equal(t, float64(2000), srv.lastCreateReq["cpu"])
	assert.Equal(t, float64(1024), srv.lastCreateReq["memory"])
	assert.Equal(t, "4Gi", srv.lastCreateReq["rootfsSize"])

	// Pause relinquishes ownership so Close must not kill the paused sandbox.
	require.NoError(t, ce.Pause(context.Background()))
	assert.Equal(t, 1, srv.pauseCalls)

	require.NoError(t, ce.Close())
	assert.Equal(t, 0, srv.deleteCalls)
	assert.Empty(t, ce.SandboxID())
	assert.Nil(t, ce.Sandbox())
	assert.Nil(t, ce.Client())

	// Second Close is a no-op.
	require.NoError(t, ce.Close())
}

func TestCloseKillsOwnedAndHandlesRetry(t *testing.T) {
	srv := newFakeCubeServer(t)
	ce, err := New(srv.baseOptions()...)
	require.NoError(t, err)
	assert.Equal(t, float64(300), srv.lastCreateReq["timeout"], "default timeout should fall back to Config.Timeout (300s)")

	srv.failDelete = true
	err = ce.Close()
	require.Error(t, err)
	assert.Equal(t, "sbx-test-123", ce.SandboxID(), "failed close should leave executor retryable")

	srv.failDelete = false
	require.NoError(t, ce.Close())
	assert.Equal(t, 2, srv.deleteCalls)
	assert.Empty(t, ce.SandboxID())
}

func TestConnectIsNotOwned(t *testing.T) {
	srv := newFakeCubeServer(t)
	opts := append(srv.baseOptions(), WithSandboxID("sbx-existing"))
	ce, err := New(opts...)
	require.NoError(t, err)
	assert.Equal(t, "sbx-existing", ce.SandboxID())

	err = ce.Pause(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only owner")

	require.NoError(t, ce.Close())
	assert.Equal(t, 0, srv.deleteCalls)
}

func TestExecuteCode(t *testing.T) {
	srv := newFakeCubeServer(t)
	pngBytes := []byte("fake-png-bytes")
	srv.execHandler = func(code, lang string) []map[string]any {
		assert.Equal(t, "python", lang)
		return []map[string]any{
			{"type": "stdout", "text": "line1\n"},
			{"type": "stderr", "text": "warn1\nwarn2\n"},
			{
				"type":           "result",
				"text":           "42",
				"png":            base64.StdEncoding.EncodeToString(pngBytes),
				"is_main_result": true,
			},
			{
				"type":      "error",
				"name":      "ValueError",
				"value":     "bad input",
				"traceback": []string{"Traceback:", "ValueError: bad input"},
			},
		}
	}

	ce, err := New(srv.baseOptions()...)
	require.NoError(t, err)
	defer ce.Close()

	res, err := ce.ExecuteCode(context.Background(), codeexecutor.CodeExecutionInput{
		CodeBlocks: []codeexecutor.CodeBlock{
			{Language: "py", Code: "print('hi')"},
		},
	})
	require.NoError(t, err)
	assert.Contains(t, res.Output, "line1\n")
	assert.Contains(t, res.Output, "[stderr] warn1\n[stderr] warn2\n")
	assert.Contains(t, res.Output, "42")
	assert.Contains(t, res.Output, "[error] ValueError: bad input")
	require.Len(t, res.OutputFiles, 1)
	assert.Equal(t, "image/png", res.OutputFiles[0].MIMEType)
	assert.Equal(t, string(pngBytes), res.OutputFiles[0].Content)
}

func TestWorkspaceLifecycleAndFiles(t *testing.T) {
	srv := newFakeCubeServer(t)
	ce, err := New(append(srv.baseOptions(),
		WithSandboxRunBase("/tmp/custom"),
		WithWorkspacePersistence(WorkspacePersistencePerSession),
	)...)
	require.NoError(t, err)
	defer ce.Close()

	eng := ce.Engine()
	assert.True(t, eng.Describe().SupportsCleanEnv)

	ws1, err := ce.CreateWorkspace(context.Background(), "sess-1", codeexecutor.WorkspacePolicy{})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(ws1.Path, "/tmp/custom/sess_"))

	// Per-session mode produces deterministic paths.
	ws2, err := ce.CreateWorkspace(context.Background(), "sess-1", codeexecutor.WorkspacePolicy{})
	require.NoError(t, err)
	assert.Equal(t, ws1.Path, ws2.Path)

	// PutFiles writes content and rejects path escape.
	err = ce.PutFiles(context.Background(), ws1, []codeexecutor.PutFile{
		{Path: "out/hello.txt", Content: []byte("hello world"), Mode: 0o644},
		{Path: "work/run.sh", Content: []byte("#!/bin/sh\necho hi\n"), Mode: 0o755},
	})
	require.NoError(t, err)
	assert.Equal(t, []byte("hello world"), srv.files[path.Join(ws1.Path, "out/hello.txt")])

	err = ce.PutFiles(context.Background(), ws1, []codeexecutor.PutFile{
		{Path: "../escape.txt", Content: []byte("nope")},
	})
	require.Error(t, err)

	// StageDirectory streams local files via WriteFrom.
	hostDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(hostDir, "a.txt"), []byte("from-host"), 0o644))
	require.NoError(t, ce.StageDirectory(context.Background(), ws1, hostDir, "skills/demo", codeexecutor.StageOptions{ReadOnly: true}))
	assert.Equal(t, []byte("from-host"), srv.files[path.Join(ws1.Path, "skills/demo/a.txt")])

	// Collect matches globs and respects $OUTPUT_DIR normalization.
	collected, err := ce.Collect(context.Background(), ws1, []string{"$OUTPUT_DIR/*.txt"})
	require.NoError(t, err)
	require.Len(t, collected, 1)
	assert.Equal(t, "out/hello.txt", collected[0].Name)
	assert.Equal(t, "hello world", collected[0].Content)

	// CollectOutputs with Save rejects truncated files.
	_, err = ce.CollectOutputs(context.Background(), ws1, codeexecutor.OutputSpec{
		Globs:        []string{"out/*.txt"},
		MaxFileBytes: 4,
		Save:         true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "truncated")

	// CollectOutputs with Save persists artifacts cleanly when within bounds.
	artSvc := inmemory.NewService()
	artCtx := codeexecutor.WithArtifactService(context.Background(), artSvc)
	artCtx = codeexecutor.WithArtifactSession(artCtx, artifact.SessionInfo{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess",
	})
	mf, err := ce.CollectOutputs(artCtx, ws1, codeexecutor.OutputSpec{
		Globs:        []string{"out/*.txt"},
		Save:         true,
		NameTemplate: "run/",
	})
	require.NoError(t, err)
	require.Len(t, mf.Files, 1)
	assert.Equal(t, "run/out/hello.txt", mf.Files[0].SavedAs)

	// StageInputs loads the saved artifact back into the workspace.
	err = ce.StageInputs(artCtx, ws1, []codeexecutor.InputSpec{
		{From: "artifact://run/out/hello.txt", To: "work/reloaded.txt", Pin: true},
	})
	require.NoError(t, err)
	assert.Equal(t, []byte("hello world"), srv.files[path.Join(ws1.Path, "work/reloaded.txt")])

	// Cleanup removes the workspace tree.
	require.NoError(t, ce.Cleanup(context.Background(), ws1))
	_, exists := srv.files[path.Join(ws1.Path, "out/hello.txt")]
	assert.False(t, exists)
}

func TestRunProgramCleanEnvStdinAndTimeout(t *testing.T) {
	srv := newFakeCubeServer(t)
	var lastCmd string
	srv.cmdHandler = func(cmd string, _ *http.Request) (string, string, int, time.Duration) {
		lastCmd = cmd
		if strings.Contains(cmd, "sleep") {
			return "", "", 0, 500 * time.Millisecond
		}
		return "ran\n", "err\n", 7, 0
	}

	ce, err := New(append(srv.baseOptions(), WithMaxProgramTimeout(150*time.Millisecond))...)
	require.NoError(t, err)
	defer ce.Close()

	ws := codeexecutor.Workspace{ID: "w1", Path: "/tmp/run/w1"}

	// CleanEnv + Stdin
	res, err := ce.RunProgram(context.Background(), ws, codeexecutor.RunProgramSpec{
		Cmd:      "python3",
		Args:     []string{"-c", "print(1)"},
		Env:      map[string]string{"FOO": "bar"},
		CleanEnv: true,
		Stdin:    "hello stdin",
	})
	require.NoError(t, err)
	assert.Equal(t, "ran\n", res.Stdout)
	assert.Equal(t, "err\n", res.Stderr)
	assert.Equal(t, 7, res.ExitCode)
	assert.False(t, res.TimedOut)
	assert.Contains(t, lastCmd, "'-i'")
	assert.Contains(t, lastCmd, "'FOO=bar'")
	assert.Contains(t, lastCmd, "< '/tmp/run/w1/runs/")
	assert.Contains(t, lastCmd, "/.stdin'")

	// Timeout capped by WithMaxProgramTimeout sets TimedOut=true.
	res, err = ce.RunProgram(context.Background(), ws, codeexecutor.RunProgramSpec{
		Cmd:     "sleep",
		Args:    []string{"10"},
		Timeout: 5 * time.Second,
	})
	require.NoError(t, err)
	assert.True(t, res.TimedOut)
}

func TestStartProgramInteractivePTY(t *testing.T) {
	srv := newFakeCubeServer(t)
	srv.ptyStreamCh = make(chan []byte, 4)
	srv.ptyStreamCh <- []byte("first line\nsecond ")
	srv.ptyStreamCh <- []byte("line\n")

	ce, err := New(srv.baseOptions()...)
	require.NoError(t, err)
	defer ce.Close()

	ir, ok := ce.Engine().Runner().(codeexecutor.InteractiveProgramRunner)
	require.True(t, ok, "Engine().Runner() should implement InteractiveProgramRunner")

	ws := codeexecutor.Workspace{ID: "w1", Path: "/tmp/run/w1"}
	sess, err := ir.StartProgram(context.Background(), ws, codeexecutor.InteractiveProgramSpec{
		RunProgramSpec: codeexecutor.RunProgramSpec{
			Cmd: "python3",
		},
		TTY: true,
	})
	require.NoError(t, err)
	assert.NotEmpty(t, sess.ID())

	// Initial PTY command must NOT redirect stdin from /dev/null.
	require.NotEmpty(t, srv.ptyInputs)
	assert.NotContains(t, srv.ptyInputs[0], "/dev/null")

	require.NoError(t, sess.Write("print(1)", true))
	require.Eventually(t, func() bool {
		return strings.Contains(sess.Log(nil, nil).Output, "second line")
	}, 2*time.Second, 20*time.Millisecond)

	poll := sess.Poll(nil)
	assert.Equal(t, codeexecutor.ProgramStatusRunning, poll.Status)
	assert.Contains(t, poll.Output, "first line\nsecond line")

	close(srv.ptyStreamCh)
	require.Eventually(t, func() bool {
		st, ok := sess.(codeexecutor.ProgramStateProvider)
		return ok && st.State().Status == codeexecutor.ProgramStatusExited
	}, 2*time.Second, 20*time.Millisecond)

	rp, ok := sess.(codeexecutor.ProgramResultProvider)
	require.True(t, ok)
	assert.Equal(t, 0, rp.RunResult().ExitCode)

	require.NoError(t, sess.Close())
}

func TestProgramEnvArgsOrder(t *testing.T) {
	args, err := programEnvArgs(
		map[string]string{"WORKSPACE_DIR": "/tmp/ws"},
		map[string]string{"FOO": "bar"},
		true,
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"-i", "--", "FOO=bar", "PATH=" + minimalCleanEnvPath, "WORKSPACE_DIR=/tmp/ws"}, args)

	argsNoClean, err := programEnvArgs(
		map[string]string{"A": "1"},
		nil,
		false,
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"--", "A=1"}, argsNoClean)
}

func TestIsDirAlreadyExistsError(t *testing.T) {
	assert.True(t, isDirAlreadyExistsError(assert.AnError) == false)
	assert.True(t, isDirAlreadyExistsError(os.ErrExist))
	assert.True(t, isDirAlreadyExistsError(&csdk.APIError{Message: "directory already exists: /tmp/run/a"}))
}
