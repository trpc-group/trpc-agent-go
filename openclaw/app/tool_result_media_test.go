//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"

	"trpc.group/trpc-go/trpc-agent-go/openclaw/internal/debugrecorder"
	"trpc.group/trpc-go/trpc-agent-go/openclaw/internal/octool"
	"trpc.group/trpc-go/trpc-agent-go/openclaw/internal/uploads"
)

type mediaTestSandbox struct {
	root   string
	output string
}

func (s mediaTestSandbox) CreateWorkspace(
	_ context.Context, id string, _ codeexecutor.WorkspacePolicy,
) (codeexecutor.Workspace, error) {
	return codeexecutor.Workspace{ID: id, Path: s.root}, nil
}

func (mediaTestSandbox) Cleanup(context.Context, codeexecutor.Workspace) error {
	return nil
}

func (s mediaTestSandbox) RunProgram(
	context.Context, codeexecutor.Workspace, codeexecutor.RunProgramSpec,
) (codeexecutor.RunResult, error) {
	return codeexecutor.RunResult{Stdout: s.output}, nil
}

func (s mediaTestSandbox) run(t *testing.T) *tool.ToolResultMessagesInput {
	t.Helper()
	engine := codeexecutor.NewEngine(s, nil, s)
	execTool := octool.NewSandboxExecCommandTool(engine)
	result, err := execTool.(tool.CallableTool).Call(
		context.Background(), []byte(`{"command":"render"}`),
	)
	require.NoError(t, err)
	body, err := json.Marshal(result)
	require.NoError(t, err)
	receipt := model.NewToolMessage("call", configKeyExecCommand, string(body))
	return &tool.ToolResultMessagesInput{
		ToolName:           execTool.Declaration().Name,
		Declaration:        execTool.Declaration(),
		Result:             result,
		DefaultToolMessage: receipt,
	}
}

func TestSandboxToolResultImagesStayInWorkspace(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	root := filepath.Join(parent, "session")
	other := filepath.Join(parent, "session-other")
	outside := writeTestFile(t, other, "other.png", []byte("other"))
	inside := writeTestFile(t, root, "frame.png", []byte("frame"))
	writeTestFile(t, root, "frames/next.jpg", []byte("next"))
	if runtime.GOOS != "windows" {
		link := filepath.Join(root, "frames", "link.png")
		require.NoError(t, os.Symlink(outside, link))
		require.NoError(t, os.Symlink(
			filepath.Join("..", "session-other"), filepath.Join(root, "linked-dir"),
		))
	}

	sandbox := mediaTestSandbox{root: root, output: "MEDIA: " + outside +
		"\nMEDIA_DIR: " + other +
		"\nMEDIA_DIR: " + filepath.Join(root, "linked-dir") +
		"\nMEDIA: " + uploads.HostRef(inside) +
		"\nMEDIA_DIR: " + filepath.Join(root, "frames")}
	in := sandbox.run(t)
	cfg := codeExecutorOptions{Type: codeExecutorTypeSandbox}
	cb := toolResultMessagesForExecutor(cfg)
	got, err := cb(context.Background(), in)
	require.NoError(t, err)
	require.IsType(t, []model.Message{}, got)
	msgs := got.([]model.Message)
	require.Len(t, msgs, 2)
	require.Equal(t, in.DefaultToolMessage, msgs[0])
	require.Len(t, msgs[1].ContentParts, 2)
	require.Equal(t, []byte("frame"), msgs[1].ContentParts[0].Image.Data)
	require.Equal(t, []byte("next"), msgs[1].ContentParts[1].Image.Data)
}

func TestSandboxToolResultImageLinks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires a supported sandbox platform")
	}

	t.Run("skipped files do not consume the image budget", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "frames")
		writeTestFile(t, dir, "z.png", []byte("last"))
		outside := writeTestImage(t, "other.png")
		for i := 0; i < maxToolResultImages; i++ {
			name := string(rune('a'+i)) + ".png"
			require.NoError(t, os.Symlink(outside, filepath.Join(dir, name)))
		}
		in := mediaTestSandbox{root: root, output: "MEDIA_DIR: " + dir}.run(t)
		got := loadToolResultImages(in.Result)
		require.Len(t, got, 1)
		require.Equal(t, []byte("last"), got[0].Data)
	})

	t.Run("absolute links stay within the workspace", func(t *testing.T) {
		root := t.TempDir()
		inside := writeTestFile(t, root, "frames/a.png", []byte("inside"))
		outside := writeTestImage(t, "outside.png")
		link := filepath.Join(root, "visible.png")
		other := filepath.Join(root, "other.png")
		require.NoError(t, os.Symlink(inside, link))
		require.NoError(t, os.Symlink(outside, other))
		nested := filepath.Join(root, "nested.png")
		require.NoError(t, os.Symlink(other, nested))
		in := mediaTestSandbox{root: root, output: "MEDIA: " + other +
			"\nMEDIA: " + nested + "\nMEDIA: " + link}.run(t)
		got := loadToolResultImages(in.Result)
		require.Len(t, got, 1)
		require.Equal(t, "visible.png", got[0].Name)
		require.Equal(t, []byte("inside"), got[0].Data)
	})

	t.Run("skip chained absolute links inside the workspace", func(t *testing.T) {
		root := t.TempDir()
		file := writeTestFile(t, root, "frame.png", []byte("inside"))
		direct := filepath.Join(root, "direct.png")
		chained := filepath.Join(root, "chained.png")
		require.NoError(t, os.Symlink(file, direct))
		require.NoError(t, os.Symlink(direct, chained))
		require.FileExists(t, chained)

		in := mediaTestSandbox{root: root, output: "MEDIA: " + chained}.run(t)
		require.Empty(t, loadToolResultImages(in.Result))
	})

	t.Run("skip absolute links in parent directories inside the workspace", func(t *testing.T) {
		root := t.TempDir()
		file := writeTestFile(t, root, "frames/a.png", []byte("inside"))
		album := filepath.Join(root, "album")
		require.NoError(t, os.Symlink(filepath.Dir(file), album))
		path := filepath.Join(album, "a.png")
		require.FileExists(t, path)

		in := mediaTestSandbox{root: root, output: "MEDIA: " + path}.run(t)
		require.Empty(t, loadToolResultImages(in.Result))
	})

	t.Run("resolve links before parent components", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "sub/deeper"), 0o700))
		require.NoError(t, os.Symlink("sub/deeper", filepath.Join(root, "redirect")))
		top := writeTestFile(t, root, "frame.png", []byte("top"))
		writeTestFile(t, root, "sub/frame.png", []byte("target"))

		// Keep ".." intact so the filesystem resolves redirect first.
		rel := "redirect/../frame.png"
		abs := root + "/.//" + rel
		absolute := filepath.Join(root, "absolute.png")
		relative := filepath.Join(root, "relative.png")
		require.NoError(t, os.Symlink(abs, absolute))
		require.NoError(t, os.Symlink(rel, relative))
		in := mediaTestSandbox{root: root, output: "MEDIA: " + absolute +
			"\nMEDIA: " + relative + "\nMEDIA: " + uploads.HostRef(abs) +
			"\nMEDIA: " + top}.run(t)
		require.Equal(t, []toolResultImage{
			{Name: "absolute.png", Format: "png", Data: []byte("target")},
			{Name: "relative.png", Format: "png", Data: []byte("target")},
			{Name: "frame.png", Format: "png", Data: []byte("target")},
			{Name: "frame.png", Format: "png", Data: []byte("top")},
		}, loadToolResultImages(in.Result))
	})

	t.Run("directory traversal retains the resolved parent", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "sub/deeper"), 0o700))
		require.NoError(t, os.Symlink("sub/deeper", filepath.Join(root, "redirect")))
		writeTestFile(t, root, "frames/a.jpg", []byte("wrong"))
		writeTestFile(t, root, "sub/frames/a.jpg", []byte("target"))
		other := writeTestFile(t, root, "other.jpg", []byte("linked"))
		require.NoError(t, os.Symlink(other, filepath.Join(root, "sub/frames/b.jpg")))
		dir := filepath.Join(root, "album")
		require.NoError(t, os.Symlink(root+"/redirect/../frames", dir))
		in := mediaTestSandbox{root: root, output: "MEDIA_DIR: " + dir}.run(t)
		require.Equal(t, []toolResultImage{
			{Name: "a.jpg", Format: "jpg", Data: []byte("target")},
			{Name: "b.jpg", Format: "jpg", Data: []byte("linked")},
		}, loadToolResultImages(in.Result))
	})

	t.Run("parent outside the workspace has no fallback", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "workspace")
		writeTestFile(t, parent, "frame.png", []byte("outside"))
		writeTestFile(t, root, "frame.png", []byte("wrong"))
		require.NoError(t, os.Symlink(".", filepath.Join(root, "redirect")))
		link := filepath.Join(root, "absolute.png")
		require.NoError(t, os.Symlink(root+"/redirect/../frame.png", link))
		in := mediaTestSandbox{root: root, output: "MEDIA: " + link +
			"\nMEDIA: " + root + "/redirect/../frame.png" +
			"\nMEDIA_DIR: " + root + "/redirect/../"}.run(t)
		require.Empty(t, loadToolResultImages(in.Result))
	})

	t.Run("directory entries resolve inside the same root", func(t *testing.T) {
		root := t.TempDir()
		inside := writeTestFile(t, root, "src/frame.jpg", []byte("frame"))
		dir := filepath.Join(root, "frames")
		require.NoError(t, os.Mkdir(dir, 0o700))
		require.NoError(t, os.Symlink(inside, filepath.Join(dir, "a.jpg")))
		require.NoError(t, os.Symlink(
			filepath.Join("..", "src", "frame.jpg"), filepath.Join(dir, "b.jpg"),
		))
		require.NoError(t, os.Symlink(dir, filepath.Join(dir, "loop.png")))
		in := mediaTestSandbox{root: root, output: "MEDIA_DIR: " + dir}.run(t)
		require.Equal(t, []toolResultImage{
			{Name: "a.jpg", Format: "jpg", Data: []byte("frame")},
			{Name: "b.jpg", Format: "jpg", Data: []byte("frame")},
		}, loadToolResultImages(in.Result))
	})

	t.Run("canonical workspace path", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		alias := filepath.Join(t.TempDir(), "alias")
		require.NoError(t, os.Symlink(root, alias))
		file := writeTestFile(t, root, "frame.jpg", []byte("frame"))
		in := mediaTestSandbox{root: alias, output: "MEDIA: " + file}.run(t)
		got := loadToolResultImages(in.Result)
		require.Len(t, got, 1)
		require.Equal(t, []byte("frame"), got[0].Data)

		both := "MEDIA: " + filepath.Join(alias, "frame.jpg") +
			"\nMEDIA: " + root + "/./frame.jpg" +
			"\nMEDIA_DIR: " + uploads.HostRef(root+"/")
		in = mediaTestSandbox{root: alias, output: both}.run(t)
		require.Equal(t, got, loadToolResultImages(in.Result))
	})

	t.Run("equivalent workspace prefixes", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "workspace")
		writeTestFile(t, root, "first.png", []byte("first"))
		writeTestFile(t, root, "second.png", []byte("second"))
		writeTestFile(t, parent, "workspace-other/third.png", []byte("other"))
		in := mediaTestSandbox{root: root, output: "MEDIA: " +
			parent + "/./workspace/first.png\nMEDIA: " +
			parent + "//workspace/second.png\nMEDIA: " +
			parent + "/./workspace-other/third.png"}.run(t)
		require.Equal(t, []toolResultImage{
			{Name: "first.png", Format: "png", Data: []byte("first")},
			{Name: "second.png", Format: "png", Data: []byte("second")},
		}, loadToolResultImages(in.Result))
	})

	t.Run("equivalent parent paths share one slot", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o700))
		want := []string{"a.png", "b.png", "c.png", "d.png", "e.png", "f.png"}
		output := "MEDIA: " + root + "/sub/../a.png"
		for _, name := range want {
			output += "\nMEDIA: " + writeTestFile(t, root, name, []byte(name))
		}
		in := mediaTestSandbox{root: root, output: output}.run(t)
		var names []string
		for _, image := range loadToolResultImages(in.Result) {
			names = append(names, image.Name)
		}
		require.Equal(t, want, names)
	})

	t.Run("absolute directory link with trailing separator", func(t *testing.T) {
		root := t.TempDir()
		file := writeTestFile(t, root, "frames/a.png", []byte("inside"))
		link := filepath.Join(root, "album")
		require.NoError(t, os.Symlink(filepath.Dir(file), link))
		for _, suffix := range []string{"", "/", "/."} {
			output := "MEDIA_DIR: " + link + suffix
			in := mediaTestSandbox{root: root, output: output}.run(t)
			require.Equal(t, []toolResultImage{
				{Name: "a.png", Format: "png", Data: []byte("inside")},
			}, loadToolResultImages(in.Result), "suffix %q", suffix)
		}
	})

	t.Run("trailing separator still requires a workspace directory", func(t *testing.T) {
		root := t.TempDir()
		file := writeTestFile(t, root, "image.png", []byte("inside"))
		outside := writeTestImage(t, "outside.png")
		other := filepath.Join(root, "other")
		link := filepath.Join(root, "file.png")
		require.NoError(t, os.Symlink(filepath.Dir(outside), other))
		require.NoError(t, os.Symlink(file, link))
		in := mediaTestSandbox{root: root, output: "MEDIA_DIR: " + other +
			"/\nMEDIA: " + link + "/\nMEDIA: " + file + "/"}.run(t)
		require.Empty(t, loadToolResultImages(in.Result))
	})

	t.Run("unresolvable references keep the default receipt", func(t *testing.T) {
		root := t.TempDir()
		other := writeTestImage(t, "other.png")
		dir := filepath.Join(root, "other")
		require.NoError(t, os.Symlink(filepath.Dir(other), dir))
		missing := filepath.Join(root, "missing.png")
		loop := filepath.Join(root, "loop.png")
		require.NoError(t, os.Symlink(loop, loop))
		note := writeTestFile(t, root, "notes.txt", []byte("text"))
		in := mediaTestSandbox{root: root, output: "MEDIA: " + missing +
			"\nMEDIA: " + filepath.Join(dir, "other.png") +
			"\nMEDIA: " + loop + "\nMEDIA: " + note}.run(t)
		cfg := codeExecutorOptions{Type: codeExecutorTypeSandbox}
		cb := toolResultMessagesForExecutor(cfg)
		got, err := cb(context.Background(), in)
		require.NoError(t, err)
		require.Nil(t, got)
	})
}

func TestSandboxImageReadRechecksFileAfterLookup(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation may require elevated privileges")
	}
	dir := t.TempDir()
	file := writeTestFile(t, dir, "frame.png", []byte("frame"))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	loader := toolResultImageLoader{root: root}
	name, info := loader.stat("frame.png")
	require.NotNil(t, info)

	// Simulate the command replacing the file between lookup and open.
	require.NoError(t, os.Rename(file, file+".old"))
	writeTestFile(t, dir, "frame.png", []byte("replacement"))
	_, ok := loader.readImage(name, info)
	require.False(t, ok)

	require.NoError(t, os.Remove(file))
	require.NoError(t, os.Symlink(writeTestImage(t, "other.png"), file))
	_, ok = loader.readImage(name, info)
	require.False(t, ok)

	require.NoError(t, os.Remove(file))
	require.NoError(t, os.Mkdir(file, 0o700))
	_, ok = loader.readImage(name, info)
	require.False(t, ok)
}

func TestSandboxToolResultImagesRequireWorkspace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg := codeExecutorOptions{Type: codeExecutorTypeSandbox}
	cb := toolResultMessagesForExecutor(cfg)
	got, err := cb(ctx, nil)
	require.NoError(t, err)
	require.Nil(t, got)
	root := t.TempDir()
	path := writeTestFile(t, root, "frame.png", []byte("frame"))
	output := "MEDIA: " + path
	for _, dir := range []string{"", filepath.Join(root, "missing")} {
		in := mediaTestSandbox{root: dir, output: output}.run(t)
		got, err := cb(ctx, in)
		require.NoError(t, err)
		require.Nil(t, got)
	}

	// A callback can return the same JSON without the trusted workspace.
	in := mediaTestSandbox{root: root, output: output}.run(t)
	var rewritten map[string]any
	body := in.DefaultToolMessage.(model.Message).Content
	require.NoError(t, json.Unmarshal([]byte(body), &rewritten))
	require.Equal(t, map[string]any{
		"status": "exited", "output": output, "media_files": []any{path},
	}, rewritten)
	rewritten["sandboxRoot"] = root
	in.Result = rewritten
	got, err = cb(ctx, in)
	require.NoError(t, err)
	require.Nil(t, got)

	in.ToolName = "alias"
	got, err = cb(ctx, in)
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestOpenClawToolResultMessages_AttachesMediaFiles(t *testing.T) {
	t.Parallel()

	path := writeTestImage(
		t,
		"00ed39bb50144ce9ebef3aab-frame.png",
	)
	defaultMsg := model.Message{
		Role:     model.RoleTool,
		ToolID:   "tool-1",
		ToolName: "exec_command",
		Content:  "{}",
	}

	cb := toolResultMessagesForExecutor(codeExecutorOptions{})
	got, err := cb(
		context.Background(),
		&tool.ToolResultMessagesInput{
			ToolName:           "exec_command",
			DefaultToolMessage: defaultMsg,
			Result: map[string]any{
				"media_files": []string{path},
			},
		},
	)
	require.NoError(t, err)

	msgs, ok := got.([]model.Message)
	require.True(t, ok)
	require.Len(t, msgs, 2)
	require.Equal(t, defaultMsg, msgs[0])
	require.Contains(t, msgs[1].Content, "frame.png")
	require.Len(t, msgs[1].ContentParts, 1)
	require.NotNil(t, msgs[1].ContentParts[0].Image)
	require.Equal(
		t,
		[]byte("fake-image"),
		msgs[1].ContentParts[0].Image.Data,
	)
}

func TestOpenClawToolResultMessages_AttachesOutputImagePaths(t *testing.T) {
	t.Parallel()

	path := writeTestImage(t, "video-note_last-frame.png")
	defaultMsg := model.Message{
		Role:    model.RoleTool,
		ToolID:  "tool-1",
		Content: "{}",
	}

	got, err := openClawToolResultMessages(
		context.Background(),
		&tool.ToolResultMessagesInput{
			DefaultToolMessage: defaultMsg,
			Result: map[string]any{
				"output": toolResultMediaLineFile + " " + path + "\n",
			},
		},
	)
	require.NoError(t, err)

	msgs, ok := got.([]model.Message)
	require.True(t, ok)
	require.Len(t, msgs, 2)
	require.Contains(
		t,
		msgs[1].Content,
		"video-note_last-frame.png",
	)
	require.Len(t, msgs[1].ContentParts, 1)
}

func TestOpenClawToolResultMessages_RecordsTraceEvent(t *testing.T) {
	t.Parallel()

	path := writeTestImage(t, "frame.png")
	mode, err := debugrecorder.ParseMode("full")
	require.NoError(t, err)
	rec, err := debugrecorder.New(t.TempDir(), mode)
	require.NoError(t, err)

	trace, err := rec.Start(debugrecorder.TraceStart{
		Channel:   "telegram",
		UserID:    "u1",
		SessionID: "s1",
		MessageID: "m1",
		RequestID: "r1",
		Source:    "test",
	})
	require.NoError(t, err)

	ctx := debugrecorder.WithTrace(context.Background(), trace)
	_, err = openClawToolResultMessages(
		ctx,
		&tool.ToolResultMessagesInput{
			DefaultToolMessage: model.Message{
				Role: model.RoleTool,
			},
			Result: map[string]any{
				"media_files": []string{path},
			},
		},
	)
	require.NoError(t, err)
	require.NoError(t, trace.Close(
		debugrecorder.TraceEnd{Status: "ok"},
	))

	data, err := debugrecorder.ReadEventsFile(trace.Dir())
	require.NoError(t, err)
	require.Contains(t, string(data), toolResultImagesTraceKind)
	require.Contains(t, string(data), "frame.png")
}

func TestOpenClawToolResultMessages_ConsumesAttachmentBudget(
	t *testing.T,
) {
	t.Parallel()

	root := t.TempDir()
	pathA := writeTestFile(t, root, "a.png", []byte("a"))
	pathB := writeTestFile(t, root, "b.png", []byte("b"))
	defaultMsg := model.Message{
		Role:    model.RoleTool,
		ToolID:  "tool-1",
		Content: "{}",
	}
	ctx := tool.WithToolResultAttachmentBudget(context.Background(), 1)

	got, err := openClawToolResultMessages(
		ctx,
		&tool.ToolResultMessagesInput{
			ToolName:           "exec_command",
			DefaultToolMessage: defaultMsg,
			Result: map[string]any{
				"media_files": []string{pathA, pathB},
			},
		},
	)
	require.NoError(t, err)

	msgs, ok := got.([]model.Message)
	require.True(t, ok)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ContentParts, 1)

	got, err = openClawToolResultMessages(
		ctx,
		&tool.ToolResultMessagesInput{
			ToolName:           "exec_command",
			DefaultToolMessage: defaultMsg,
			Result: map[string]any{
				"media_files": []string{pathA},
			},
		},
	)
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestToolResultImageMessages_Guards(t *testing.T) {
	t.Parallel()

	out, err := toolResultImageMessages(context.Background(), nil)
	require.NoError(t, err)
	require.Nil(t, out)

	out, err = openClawToolResultMessages(
		context.Background(),
		&tool.ToolResultMessagesInput{
			DefaultToolMessage: "not-a-model-message",
			Result: map[string]any{
				"media_files": []string{"/tmp/missing.png"},
			},
		},
	)
	require.NoError(t, err)
	require.Nil(t, out)
}

func TestLoadToolResultImages_WalksDirsAndDeduplicates(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	nested := filepath.Join(root, "frames")
	require.NoError(t, os.MkdirAll(nested, 0o755))

	pathA := writeTestFile(t, nested, "frame.png", []byte("png"))
	pathB := writeTestFile(t, root, "cover.jpg", []byte("jpg"))
	writeTestFile(t, root, "notes.txt", []byte("note"))

	got := loadToolResultImages(map[string]any{
		"media_files": []string{
			uploads.HostRef(pathA),
			pathA,
		},
		"media_dirs": []string{root},
		"output": "MEDIA: " + pathB + "\n" +
			"MEDIA_DIR: " + uploads.HostRef(root),
	})

	require.Equal(t, []toolResultImage{
		{Name: "frame.png", Format: "png", Data: []byte("png")},
		{Name: "cover.jpg", Format: "jpg", Data: []byte("jpg")},
	}, got)
}

func TestLoadToolResultImages_FiltersBySizeAndFormat(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, root, "frame.webp", []byte("webp"))
	writeTestFile(t, root, "notes.txt", []byte("note"))

	largePath := filepath.Join(root, "large.png")
	require.NoError(
		t,
		os.WriteFile(
			largePath,
			make([]byte, maxToolResultImageBytes+1),
			0o600,
		),
	)

	got := loadToolResultImages(map[string]any{
		"media_dirs": []string{root},
	})

	require.Len(t, got, 1)
	require.Equal(t, "frame.webp", got[0].Name)
	require.Equal(t, "webp", got[0].Format)
	require.Equal(t, []byte("webp"), got[0].Data)
}

func TestLoadToolResultImages_SkipsMissingAndTrimmedPaths(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	goodPath := writeTestFile(t, root, "good.png", []byte("png"))
	nestedDir := filepath.Join(root, "nested")
	require.NoError(t, os.MkdirAll(nestedDir, 0o755))
	nestedPath := writeTestFile(t, nestedDir, "nested.jpg", []byte("jpg"))
	writeTestFile(t, root, "notes.txt", []byte("note"))

	got := loadToolResultImages(map[string]any{
		"media_files": []string{
			" `" + goodPath + "` ",
			filepath.Join(root, "missing.png"),
		},
		"media_dirs": []string{root},
	})

	require.Len(t, got, 2)
	require.Equal(t, "good.png", got[0].Name)
	require.Equal(t, []byte("png"), got[0].Data)
	require.Equal(t, "nested.jpg", got[1].Name)
	require.Equal(t, []byte("jpg"), got[1].Data)

	require.Empty(t, loadToolResultImages(map[string]any{
		"media_files": []string{"relative.png"},
	}))

	gotPath, ok := resolveToolResultPath(" `" + nestedPath + "` ")
	require.True(t, ok)
	require.Equal(t, nestedPath, gotPath)
}

func TestLoadToolResultImages_StopsAtLimit(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	for i := 0; i < maxToolResultImages+2; i++ {
		name := filepath.Join("frames", "image-"+string(rune('a'+i))+".png")
		writeTestFile(t, root, name, []byte("png"))
	}

	got := loadToolResultImages(map[string]any{
		"media_dirs": []string{root},
	})
	require.Len(t, got, maxToolResultImages)

	in := mediaTestSandbox{root: root, output: "MEDIA_DIR: " + root}.run(t)
	require.Equal(t, got, loadToolResultImages(in.Result))
}

func TestParseToolResultMediaPayload_RejectsUnsupportedInput(t *testing.T) {
	t.Parallel()

	require.Empty(t, loadToolResultImages(nil))

	_, ok := parseToolResultMediaPayload(map[string]any{
		"bad": func() {},
	})
	require.False(t, ok)
}

func TestToolResultPathHelpers(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := writeTestFile(t, root, "clip.gif", []byte("gif"))
	hostRef := uploads.HostRef(path)

	got, ok := toolResultPathFromLine("MEDIA: `" + hostRef + "`")
	require.True(t, ok)
	require.Equal(t, path, got)

	_, ok = toolResultPathFromLine(path)
	require.False(t, ok)

	_, ok = toolResultPathFromLine("MEDIA: relative.png")
	require.False(t, ok)

	require.Equal(
		t,
		[]string{path},
		toolResultOutputPaths("noise\nMEDIA: "+hostRef+"\n"),
	)

	got, ok = resolveToolResultPath(hostRef)
	require.True(t, ok)
	require.Equal(t, path, got)

	_, ok = resolveToolResultPath("relative.png")
	require.False(t, ok)

	require.Equal(t, "gif", mustToolResultImageFormat(t, path))
	require.Equal(
		t,
		"Image attached for direct inspection.",
		toolResultImageMessageText([]toolResultImage{{}}),
	)
	require.Equal(
		t,
		"Images attached for direct inspection: "+
			"one.png, two.jpg.",
		toolResultImageMessageText([]toolResultImage{
			{Name: "one.png"},
			{Name: "two.jpg"},
		}),
	)
}

func TestOpenClawToolResultMessages_IgnoresBareDirectoryOutput(
	t *testing.T,
) {
	t.Parallel()

	root := t.TempDir()
	path := writeTestFile(t, root, "frame.png", []byte("png"))
	defaultMsg := model.Message{
		Role:    model.RoleTool,
		ToolID:  "tool-1",
		Content: "{}",
	}

	got, err := openClawToolResultMessages(
		context.Background(),
		&tool.ToolResultMessagesInput{
			DefaultToolMessage: defaultMsg,
			Result: map[string]any{
				"output": root + "\n",
			},
		},
	)
	require.NoError(t, err)
	require.Nil(t, got)

	paths := toolResultOutputPaths(root + "\n")
	require.Nil(t, paths)
	require.FileExists(t, path)
}

func writeTestImage(t *testing.T, name string) string {
	t.Helper()

	return writeTestFile(t, t.TempDir(), name, []byte("fake-image"))
}

func writeTestFile(
	t *testing.T,
	dir string,
	name string,
	data []byte,
) string {
	t.Helper()

	path := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func mustToolResultImageFormat(t *testing.T, path string) string {
	t.Helper()

	format, ok := toolResultImageFormat(path)
	require.True(t, ok)
	return format
}
