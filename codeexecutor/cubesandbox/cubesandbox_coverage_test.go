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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	csdk "github.com/tencentcloud/CubeSandbox/sdk/go"

	"trpc.group/trpc-go/trpc-agent-go/artifact"
	"trpc.group/trpc-go/trpc-agent-go/artifact/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
)

func generateTestCAPEM(t *testing.T) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestOptionsAndHelpers(t *testing.T) {
	srv := newFakeCubeServer(t)
	host, port := srv.hostPort()

	baseCfg := csdk.Config{
		APIURL:        srv.srv.URL,
		APIKey:        "cfg-key",
		TemplateID:    "tpl-cfg",
		ProxyNodeIP:   host,
		ProxyPortHTTP: port,
		ProxyScheme:   "http",
		SandboxDomain: "cube.app",
	}

	ce, err := NewWithContext(nil,
		WithConfig(baseCfg),
		WithRequestTimeout(10*time.Second),
		WithExecutionTimeout(20*time.Second),
		WithTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12}),
		WithLanguage("bash"),
		WithUser("sandbox"),
	)
	require.NoError(t, err)
	defer ce.Close()

	assert.Equal(t, codeexecutor.CodeBlockDelimiter{Start: "```", End: "```"}, ce.CodeBlockDelimiter())
	assert.Equal(t, "bash", ce.defaultLanguage)
	assert.Equal(t, "sandbox", ce.user)
	assert.True(t, ce.ensureRuntime().WorkspacePerInvocation())

	// Connect with WithConnectOptions + WithHTTPClient.
	ceConn, err := NewWithContext(context.Background(),
		WithConfig(baseCfg),
		WithSandboxID("sbx-conn-1"),
		WithConnectOptions(csdk.ConnectOptions{DistributionScope: []string{"node-1"}}),
		WithHTTPClient(&http.Client{Timeout: 5 * time.Second}),
	)
	require.NoError(t, err)
	assert.Equal(t, "sbx-conn-1", ceConn.SandboxID())
	require.NoError(t, ceConn.Close())

	// Operations on closed executor return error.
	_, err = ceConn.ExecuteCode(context.Background(), codeexecutor.CodeExecutionInput{
		CodeBlocks: []codeexecutor.CodeBlock{{Code: "print(1)"}},
	})
	require.Error(t, err)
	require.Error(t, ceConn.Pause(context.Background()))
}

func TestBuildTLSConfigFromEnv(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		t.Setenv("SSL_CERT_FILE", "")
		t.Setenv("SSL_CERT_DIR", "")
		assert.Nil(t, buildTLSConfigFromEnv())
	})

	t.Run("file_and_dir_with_mixed_entries", func(t *testing.T) {
		pemA := generateTestCAPEM(t)
		pemB := generateTestCAPEM(t)

		dir := t.TempDir()
		certFile := filepath.Join(dir, "a.pem")
		require.NoError(t, os.WriteFile(certFile, pemA, 0o600))

		certDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(certDir, "b.crt"), pemB, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(certDir, "bad.pem"), []byte("not-a-pem"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(certDir, "ignore.txt"), pemB, 0o600))
		require.NoError(t, os.Mkdir(filepath.Join(certDir, "subdir"), 0o700))

		t.Setenv("SSL_CERT_FILE", certFile)
		t.Setenv("SSL_CERT_DIR", certDir)
		cfg := buildTLSConfigFromEnv()
		require.NotNil(t, cfg)
		assert.NotNil(t, cfg.RootCAs)
		assert.Equal(t, uint16(tls.VersionTLS12), cfg.MinVersion)
	})

	t.Run("missing_paths", func(t *testing.T) {
		t.Setenv("SSL_CERT_FILE", filepath.Join(t.TempDir(), "missing.pem"))
		t.Setenv("SSL_CERT_DIR", filepath.Join(t.TempDir(), "missing-dir"))
		cfg := buildTLSConfigFromEnv()
		require.NotNil(t, cfg)
		assert.NotNil(t, cfg.RootCAs)
	})
}

func TestControlPlaneAPIKeyNotLeakedToDataPlane(t *testing.T) {
	var seenHeaders []struct {
		host   string
		apiKey string
	}
	rt := &controlPlaneAPIKeyTransport{
		base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			seenHeaders = append(seenHeaders, struct {
				host   string
				apiKey string
			}{host: req.URL.Host, apiKey: req.Header.Get("X-API-Key")})
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
		apiHost: "api.e2b.app",
		apiKey:  "secret-key",
	}

	req1, _ := http.NewRequest(http.MethodPost, "https://api.e2b.app/sandboxes", nil)
	_, err := rt.RoundTrip(req1)
	require.NoError(t, err)

	req2, _ := http.NewRequest(http.MethodPost, "https://49983-sbx1.e2b.app/files", nil)
	_, err = rt.RoundTrip(req2)
	require.NoError(t, err)

	require.Len(t, seenHeaders, 2)
	assert.Equal(t, "secret-key", seenHeaders[0].apiKey)
	assert.Empty(t, seenHeaders[1].apiKey, "API key must not be sent to data-plane host")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPickLanguageAndExtractResult(t *testing.T) {
	assert.Equal(t, "python", pickLanguage("", ""))
	assert.Equal(t, "bash", pickLanguage("auto", "bash"))
	assert.Equal(t, "python", pickLanguage("python3", ""))
	assert.Equal(t, "javascript", pickLanguage("node", ""))
	assert.Equal(t, "typescript", pickLanguage("ts", ""))
	assert.Equal(t, "bash", pickLanguage("sh", ""))
	assert.Equal(t, "r", pickLanguage("R", ""))
	assert.Equal(t, "java", pickLanguage("java", ""))
	assert.Equal(t, "julia", pickLanguage("julia", ""))

	idx := 0
	files, text := extractFromResult(csdk.Result{
		Text:     "plain",
		HTML:     "<b>hi</b>",
		Markdown: "# title",
		PNG:      "!!!not-base64!!!",
		JPEG:     base64.StdEncoding.EncodeToString([]byte("jpg")),
		PDF:      base64.StdEncoding.EncodeToString([]byte("pdf")),
		SVG:      "<svg/>",
		Latex:    `\alpha`,
	}, 0, &idx)
	assert.Equal(t, "plain\n<b>hi</b>\n# title", text)
	require.Len(t, files, 5)
	assert.Equal(t, "!!!not-base64!!!", files[0].Content)
	assert.Equal(t, "jpg", files[1].Content)
	assert.Equal(t, "pdf", files[2].Content)
	assert.Equal(t, "<svg/>", files[3].Content)
	assert.Equal(t, `\alpha`, files[4].Content)
}

func TestWorkspacePersistenceAndPathValidation(t *testing.T) {
	srv := newFakeCubeServer(t)

	// Per-turn mode allows empty execID and sanitizes special/long IDs.
	ceTurn, err := New(srv.baseOptions()...)
	require.NoError(t, err)
	defer ceTurn.Close()

	rtTurn := ceTurn.ensureRuntime()
	assert.True(t, rtTurn.WorkspacePerInvocation())
	wsEmpty, err := ceTurn.CreateWorkspace(context.Background(), "", codeexecutor.WorkspacePolicy{})
	require.NoError(t, err)
	assert.Contains(t, wsEmpty.Path, "/exec_")

	longID := strings.Repeat("a/b!", 30)
	wsLong, err := ceTurn.CreateWorkspace(context.Background(), longID, codeexecutor.WorkspacePolicy{})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(wsLong.Path, "/tmp/run/"))
	assert.Equal(t, "ws", sanitizePathSegment("///"))

	// Per-session mode rejects empty execID.
	ceSess, err := New(append(srv.baseOptions(), WithWorkspacePersistence(WorkspacePersistencePerSession))...)
	require.NoError(t, err)
	defer ceSess.Close()

	assert.False(t, ceSess.ensureRuntime().WorkspacePerInvocation())
	_, err = ceSess.CreateWorkspace(context.Background(), "   ", codeexecutor.WorkspacePolicy{})
	require.Error(t, err)

	// resolveWorkspaceDir accepts "." and "" as workspace root, rejects "..".
	dir, err := resolveWorkspaceDir("/tmp/run/w1", "")
	require.NoError(t, err)
	assert.Equal(t, "/tmp/run/w1", dir)

	dir, err = resolveWorkspaceDir("/tmp/run/w1", ".")
	require.NoError(t, err)
	assert.Equal(t, "/tmp/run/w1", dir)

	dir, err = resolveWorkspaceDir("/tmp/run/w1", "work/sub")
	require.NoError(t, err)
	assert.Equal(t, "/tmp/run/w1/work/sub", dir)

	_, err = resolveWorkspaceDir("/tmp/run/w1", "../escape")
	require.Error(t, err)

	_, err = resolveWorkspaceDir("", ".")
	require.Error(t, err)
}

func TestStageDirectorySymlinkAndValidation(t *testing.T) {
	srv := newFakeCubeServer(t)
	ce, err := New(srv.baseOptions()...)
	require.NoError(t, err)
	defer ce.Close()

	ws, err := ce.CreateWorkspace(context.Background(), "stage-test", codeexecutor.WorkspacePolicy{})
	require.NoError(t, err)

	// Empty hostPath rejected.
	require.Error(t, ce.StageDirectory(context.Background(), ws, "", "work", codeexecutor.StageOptions{}))

	// Non-directory hostPath rejected.
	tmp := t.TempDir()
	singleFile := filepath.Join(tmp, "notadir.txt")
	require.NoError(t, os.WriteFile(singleFile, []byte("x"), 0o600))
	require.Error(t, ce.StageDirectory(context.Background(), ws, singleFile, "work", codeexecutor.StageOptions{}))

	// Symlink pointing to directory is followed, and to="." stages into workspace root.
	realDir := filepath.Join(tmp, "real")
	require.NoError(t, os.MkdirAll(filepath.Join(realDir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(realDir, "sub", "secret.txt"), []byte("topsecret"), 0o600))
	linkDir := filepath.Join(tmp, "link")
	require.NoError(t, os.Symlink(realDir, linkDir))

	require.NoError(t, ce.StageDirectory(context.Background(), ws, linkDir, ".", codeexecutor.StageOptions{}))
	assert.Equal(t, []byte("topsecret"), srv.files[path.Join(ws.Path, "sub/secret.txt")])
}

func TestStageInputsAllSchemesAndMetadataSafety(t *testing.T) {
	srv := newFakeCubeServer(t)
	ce, err := New(srv.baseOptions()...)
	require.NoError(t, err)
	defer ce.Close()

	ws, err := ce.CreateWorkspace(context.Background(), "inputs-test", codeexecutor.WorkspacePolicy{})
	require.NoError(t, err)

	// Prepare host file and host dir.
	hostDir := t.TempDir()
	hostFile := filepath.Join(hostDir, "note.txt")
	require.NoError(t, os.WriteFile(hostFile, []byte("host-file"), 0o644))
	subDir := filepath.Join(hostDir, "bundle")
	require.NoError(t, os.Mkdir(subDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(subDir, "item.txt"), []byte("dir-item"), 0o644))

	// Prepare artifact service.
	artSvc := inmemory.NewService()
	artCtx := codeexecutor.WithArtifactService(context.Background(), artSvc)
	artCtx = codeexecutor.WithArtifactSession(artCtx, artifact.SessionInfo{
		AppName: "app", UserID: "u", SessionID: "s",
	})
	_, err = codeexecutor.SaveArtifactHelper(artCtx, "report.txt", []byte("v0"), "text/plain")
	require.NoError(t, err)

	// Stage empty To (defaults to work/inputs/<base>) across artifact, host file, host dir, workspace, skill.
	require.NoError(t, ce.StageInputs(artCtx, ws, []codeexecutor.InputSpec{
		{From: "artifact://report.txt@0", Pin: true},
		{From: "host://" + hostFile},
		{From: "host://" + subDir, To: "work/bundle"},
		{From: "workspace://work/inputs/note.txt", To: "work/copied.txt", Mode: "copy"},
		{From: "skill://demo/a.txt", To: "work/linked.txt", Mode: "link"},
	}))
	assert.Equal(t, []byte("v0"), srv.files[path.Join(ws.Path, "work/inputs/report.txt")])
	assert.Equal(t, []byte("host-file"), srv.files[path.Join(ws.Path, "work/inputs/note.txt")])
	assert.Equal(t, []byte("dir-item"), srv.files[path.Join(ws.Path, "work/bundle/item.txt")])

	// Re-stage with Pin: true uses pinned version even after newer artifact version exists.
	_, err = codeexecutor.SaveArtifactHelper(artCtx, "report.txt", []byte("v1"), "text/plain")
	require.NoError(t, err)
	require.NoError(t, ce.StageInputs(artCtx, ws, []codeexecutor.InputSpec{
		{From: "artifact://report.txt", To: "work/inputs/report.txt", Pin: true},
	}))
	assert.Equal(t, []byte("v0"), srv.files[path.Join(ws.Path, "work/inputs/report.txt")])

	// Unsupported scheme returns error.
	require.Error(t, ce.StageInputs(artCtx, ws, []codeexecutor.InputSpec{
		{From: "ftp://example.com/a.txt", To: "work/a.txt"},
	}))

	// Corrupt metadata.json is NOT silently overwritten.
	srv.files[path.Join(ws.Path, codeexecutor.MetaFileName)] = []byte("{invalid json")
	err = ce.StageInputs(artCtx, ws, []codeexecutor.InputSpec{
		{From: "host://" + hostFile, To: "work/fail.txt"},
	})
	require.Error(t, err)
	assert.Equal(t, []byte("{invalid json"), srv.files[path.Join(ws.Path, codeexecutor.MetaFileName)])

	// Empty specs is a no-op; Cleanup on empty path and missing path succeed.
	require.NoError(t, ce.StageInputs(artCtx, ws, nil))
	require.NoError(t, ce.Cleanup(context.Background(), codeexecutor.Workspace{}))
	require.NoError(t, ce.Cleanup(context.Background(), codeexecutor.Workspace{Path: "/tmp/run/does-not-exist"}))
}

func TestRunProgramValidationAndCollectLimits(t *testing.T) {
	srv := newFakeCubeServer(t)
	ce, err := New(srv.baseOptions()...)
	require.NoError(t, err)
	defer ce.Close()

	ws, err := ce.CreateWorkspace(context.Background(), "run-val", codeexecutor.WorkspacePolicy{})
	require.NoError(t, err)

	// Validation errors.
	_, err = ce.RunProgram(context.Background(), ws, codeexecutor.RunProgramSpec{Cmd: ""})
	require.Error(t, err)
	_, err = ce.RunProgram(context.Background(), ws, codeexecutor.RunProgramSpec{Cmd: "bad\x00cmd"})
	require.Error(t, err)
	_, err = ce.RunProgram(context.Background(), ws, codeexecutor.RunProgramSpec{Cmd: "echo", Args: []string{"a\x00b"}})
	require.Error(t, err)
	_, err = ce.RunProgram(context.Background(), ws, codeexecutor.RunProgramSpec{Cmd: "echo", Env: map[string]string{"BAD=KEY": "1"}})
	require.Error(t, err)
	_, err = ce.RunProgram(context.Background(), ws, codeexecutor.RunProgramSpec{Cmd: "echo", Env: map[string]string{"OK": "val\x00"}})
	require.Error(t, err)

	// Cwd "." is accepted as workspace root.
	res, err := ce.RunProgram(context.Background(), ws, codeexecutor.RunProgramSpec{
		Cmd: "echo", Args: []string{"hi"}, Cwd: ".",
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode)

	// Collect with empty patterns returns nil; CollectOutputs enforces MaxFiles.
	files, err := ce.Collect(context.Background(), ws, nil)
	require.NoError(t, err)
	assert.Nil(t, files)

	require.NoError(t, ce.PutFiles(context.Background(), ws, []codeexecutor.PutFile{
		{Path: "out/1.txt", Content: []byte("1111"), Mode: 0o600},
		{Path: "out/2.txt", Content: []byte("2222"), Mode: 0o600},
	}))
	mf, err := ce.CollectOutputs(context.Background(), ws, codeexecutor.OutputSpec{
		Globs:    []string{"out/*.txt"},
		MaxFiles: 1,
		Inline:   true,
	})
	require.NoError(t, err)
	assert.True(t, mf.LimitsHit)
	require.Len(t, mf.Files, 1)
}

func TestStartProgramForwardingBoundsAndKill(t *testing.T) {
	srv := newFakeCubeServer(t)
	srv.ptyStreamCh = make(chan []byte, 4)

	ce, err := New(srv.baseOptions()...)
	require.NoError(t, err)
	defer ce.Close()

	ws := codeexecutor.Workspace{ID: "w1", Path: "/tmp/run/w1"}

	// Validation errors.
	_, err = ce.StartProgram(context.Background(), ws, codeexecutor.InteractiveProgramSpec{})
	require.Error(t, err)
	_, err = ce.StartProgram(context.Background(), ws, codeexecutor.InteractiveProgramSpec{
		RunProgramSpec: codeexecutor.RunProgramSpec{Cmd: "a\x00b"},
	})
	require.Error(t, err)

	// Forwarded StartProgram with Cwd "." and CleanEnv.
	sess, err := ce.StartProgram(context.Background(), ws, codeexecutor.InteractiveProgramSpec{
		RunProgramSpec: codeexecutor.RunProgramSpec{
			Cmd:      "python3",
			Cwd:      ".",
			CleanEnv: true,
			Stdin:    "init\n",
		},
		TTY: true,
	})
	require.NoError(t, err)

	// Launch script is written to runDir and executed via /bin/sh.
	require.NotEmpty(t, srv.ptyInputs)
	assert.Contains(t, srv.ptyInputs[0], "exec /bin/sh '/tmp/run/w1/runs/")
	assert.Contains(t, srv.ptyInputs[0], "/.pty_launch.sh'")

	// Exercise Poll with limit, Log with offset & limit, and Kill.
	srv.ptyStreamCh <- []byte("l1\nl2\nl3\npartial")
	require.Eventually(t, func() bool {
		return strings.Contains(sess.Log(nil, nil).Output, "partial")
	}, 2*time.Second, 20*time.Millisecond)

	lim := 2
	p1 := sess.Poll(&lim)
	assert.Equal(t, "l1\nl2", p1.Output)
	assert.Equal(t, 0, p1.Offset)
	assert.Equal(t, 2, p1.NextOffset)

	off := 1
	lim1 := 1
	lg := sess.Log(&off, &lim1)
	assert.Equal(t, "l2", lg.Output)

	require.NoError(t, sess.Kill(time.Second))
	assert.True(t, srv.ptyKilled)

	close(srv.ptyStreamCh)
	require.NoError(t, sess.Close())

	// Direct ptySession maxLines and maxBytes bounds check.
	bounded := newPtySession("id", nil, 2, 10)
	bounded.appendOutput("aaaa\nbbbb\ncccc\n")
	assert.True(t, bounded.truncated)
	assert.LessOrEqual(t, len(bounded.lines), 2)
	assert.LessOrEqual(t, bounded.output.Len(), 10)
}
