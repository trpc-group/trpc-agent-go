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
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"

	"trpc.group/trpc-go/trpc-agent-go/openclaw/internal/debugrecorder"
	"trpc.group/trpc-go/trpc-agent-go/openclaw/internal/octool"
	"trpc.group/trpc-go/trpc-agent-go/openclaw/internal/uploads"
)

const (
	toolResultMediaLineFile = "MEDIA:"
	toolResultMediaLineDir  = "MEDIA_DIR:"

	openClawToolResultAttachmentBudget = 6

	maxToolResultImages = openClawToolResultAttachmentBudget

	maxToolResultImageBytes int64 = 12 << 20

	toolResultImagesTraceKind = "tool.result.images"
)

const (
	toolResultSingleImageText = "Image attached for " +
		"direct inspection: %s."
	toolResultMultiImageText = "Images attached for " +
		"direct inspection: %s."
)

type toolResultMediaPayload struct {
	Output     string   `json:"output,omitempty"`
	MediaFiles []string `json:"media_files,omitempty"`
	MediaDirs  []string `json:"media_dirs,omitempty"`
}

type toolResultImage struct {
	Name   string
	Data   []byte
	Format string
}

func toolResultMessagesForExecutor(
	cfg codeExecutorOptions,
) tool.ToolResultMessagesFunc {
	if !isSandboxCodeExecutor(cfg) {
		return openClawToolResultMessages
	}
	return func(
		ctx context.Context, in *tool.ToolResultMessagesInput,
	) (any, error) {
		// An after-tool callback may replace the result. Without the
		// executor's workspace, keep the receipt and skip file lookups.
		if in == nil {
			return nil, nil
		}
		isExec := in.ToolName == configKeyExecCommand ||
			(in.Declaration != nil && in.Declaration.Name == configKeyExecCommand)
		if _, ok := octool.SandboxExecRoot(in.Result); isExec && !ok {
			return nil, nil
		}
		return openClawToolResultMessages(ctx, in)
	}
}

func openClawToolResultMessages(
	ctx context.Context,
	in *tool.ToolResultMessagesInput,
) (any, error) {
	out, err := toolResultImageMessages(ctx, in)
	if out != nil || err != nil {
		return out, err
	}
	return mcpImageResultMessages(ctx, in)
}

func toolResultImageMessages(
	ctx context.Context,
	in *tool.ToolResultMessagesInput,
) (any, error) {
	if in == nil {
		return nil, nil
	}

	defaultMsg, ok := in.DefaultToolMessage.(model.Message)
	if !ok {
		return nil, nil
	}

	images := loadToolResultImages(in.Result)
	if len(images) == 0 {
		return nil, nil
	}
	allowed := tool.ReserveToolResultAttachments(ctx, len(images))
	if allowed <= 0 {
		return nil, nil
	}
	if allowed < len(images) {
		images = images[:allowed]
	}

	recordToolResultImages(ctx, in.ToolName, images)

	userMsg := model.Message{
		Role:    model.RoleUser,
		Content: toolResultImageMessageText(images),
	}
	for _, img := range images {
		userMsg.AddImageData(
			img.Data,
			mcpImageDetailAuto,
			img.Format,
		)
	}

	return []model.Message{defaultMsg, userMsg}, nil
}

type toolResultImageLoader struct {
	root          *os.Root
	canonicalRoot string
	seen          map[string]os.FileInfo
	images        []toolResultImage
}

func loadToolResultImages(result any) []toolResultImage {
	payload, ok := parseToolResultMediaPayload(result)
	if !ok {
		return nil
	}
	loader := toolResultImageLoader{seen: make(map[string]os.FileInfo)}
	if dir, sandbox := octool.SandboxExecRoot(result); sandbox {
		if dir == "" {
			return nil
		}
		dir, err := filepath.Abs(dir)
		if err != nil {
			return nil
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil
		}
		defer root.Close()
		loader.root = root
		// Only resolve the executor's workspace on the host. Both names
		// map to the same open root for all command-provided paths.
		loader.canonicalRoot, _ = filepath.EvalSymlinks(dir)
	}

	for _, paths := range [][]string{
		payload.MediaFiles,
		payload.MediaDirs,
		toolResultOutputPaths(payload.Output),
	} {
		for _, raw := range paths {
			path, ok := resolveToolResultPath(raw)
			if !ok {
				continue
			}
			if loader.root != nil {
				path = loader.workspacePath(path)
				if path == "" {
					continue
				}
			} else {
				path = filepath.Clean(path)
			}
			loader.addPath(path, true)
			if len(loader.seen) >= maxToolResultImages {
				return loader.images
			}
		}
	}
	return loader.images
}

// Remove redundant separators and "." inside a path. Keep the leading root
// and any final directory requirement. Only os.Root may resolve "..".
func compactSandboxMediaPath(path string) string {
	const sep = string(filepath.Separator)
	if !strings.Contains(path, sep+sep) && !strings.Contains(path, sep+"."+sep) {
		return path
	}
	parts := strings.Split(path, sep)
	kept := parts[:0]
	for i, part := range parts {
		if i > 0 && i < len(parts)-1 && (part == "" || part == ".") {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, sep)
}

func (l *toolResultImageLoader) workspacePath(path string) string {
	const sep = string(filepath.Separator)
	path = compactSandboxMediaPath(path)
	for _, dir := range []string{l.root.Name(), l.canonicalRoot} {
		if dir == "" {
			continue
		}
		if path == dir {
			return "."
		}
		rel, ok := strings.CutPrefix(path, strings.TrimSuffix(dir, sep)+sep)
		if !ok {
			continue
		}
		if rel == "" || strings.HasSuffix(rel, sep) {
			rel += "."
		}
		return rel
	}
	return ""
}

func (l *toolResultImageLoader) stat(path string) (string, os.FileInfo) {
	if l.root == nil {
		info, _ := os.Stat(path)
		return path, info
	}
	info, err := l.root.Stat(path)
	if err == nil {
		return path, info
	}

	// Root.Stat rejects absolute links. Translate an in-workspace target
	// back to a relative name, then let the same root check it again.
	// A trailing slash is represented as "/.". Look up the link itself,
	// but still require its target to be a directory.
	name, dirOnly := strings.CutSuffix(path, string(filepath.Separator)+".")
	link := sandboxMediaLink(l.root, name)
	if !filepath.IsAbs(link) {
		return "", nil
	}
	target := l.workspacePath(link)
	if target == "" {
		return "", nil
	}
	info, _ = l.root.Stat(target)
	if dirOnly && (info == nil || !info.IsDir()) {
		return "", nil
	}
	return target, info
}

func (l *toolResultImageLoader) readImage(
	path string, info os.FileInfo,
) ([]byte, bool) {
	if info == nil || info.IsDir() || info.Size() > maxToolResultImageBytes {
		return nil, false
	}
	if l.root == nil {
		data, err := os.ReadFile(path)
		return data, err == nil
	}
	if !info.Mode().IsRegular() {
		return nil, false
	}
	file, err := l.root.OpenFile(path, sandboxMediaOpenFlags, 0)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	// A command can replace the entry between Stat and OpenFile.
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(file, maxToolResultImageBytes+1))
	return data, err == nil && int64(len(data)) <= maxToolResultImageBytes
}

func parseToolResultMediaPayload(
	result any,
) (toolResultMediaPayload, bool) {
	if result == nil {
		return toolResultMediaPayload{}, false
	}

	body, err := json.Marshal(result)
	if err != nil {
		return toolResultMediaPayload{}, false
	}

	var payload toolResultMediaPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return toolResultMediaPayload{}, false
	}
	return payload, true
}

// Equivalent paths may include ".." after a symlink. Compare file identity
// after rooted lookup while keeping explicitly different attachment names.
func (l *toolResultImageLoader) alreadyAttached(
	path string, info os.FileInfo,
) bool {
	if l.root == nil || info == nil {
		return false
	}
	for prev, file := range l.seen {
		if os.SameFile(info, file) && filepath.Base(path) == filepath.Base(prev) {
			return true
		}
	}
	return false
}

func (l *toolResultImageLoader) addPath(path string, allowDir bool) {
	if _, ok := l.seen[path]; ok {
		return
	}
	format, image := toolResultImageFormat(path)
	if !image && !allowDir {
		return
	}
	target, info := l.stat(path)
	if allowDir {
		if info == nil {
			return
		}
		if info.IsDir() {
			l.addDir(target)
			return
		}
	}
	if !image || l.alreadyAttached(path, info) {
		return
	}

	data, ok := l.readImage(target, info)
	// Host tools keep their existing candidate limit. Rejected sandbox
	// entries must not displace readable images later in the directory.
	if ok || l.root == nil {
		l.seen[path] = info
	}
	if ok {
		l.images = append(l.images, toolResultImage{
			Name:   uploads.PreferredName(filepath.Base(path), ""),
			Data:   data,
			Format: format,
		})
	}
}

func (l *toolResultImageLoader) readDir(dir string) ([]os.DirEntry, error) {
	if l.root == nil {
		return os.ReadDir(dir)
	}
	if name := filepath.ToSlash(dir); fs.ValidPath(name) {
		return fs.ReadDir(l.root.FS(), name)
	}
	// fs.FS rejects "..". Let the workspace resolve the directory first.
	sub, err := l.root.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer sub.Close()
	return fs.ReadDir(sub.FS(), ".")
}

func (l *toolResultImageLoader) addDir(dir string) {
	entries, err := l.readDir(dir)
	if err != nil {
		return
	}
	// filepath.Join would collapse parent components before the next lookup.
	const sep = string(filepath.Separator)
	prefix := strings.TrimSuffix(dir, sep) + sep
	if dir == "." {
		prefix = ""
	}
	for _, entry := range entries {
		if len(l.seen) >= maxToolResultImages {
			return
		}
		// Do not descend into symlinked directories during a recursive walk.
		l.addPath(prefix+entry.Name(), entry.IsDir())
	}
}

func toolResultOutputPaths(output string) []string {
	if strings.TrimSpace(output) == "" {
		return nil
	}

	out := make([]string, 0, 2)
	for _, line := range strings.Split(output, "\n") {
		path, ok := toolResultPathFromLine(line)
		if !ok {
			continue
		}
		out = append(out, path)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func toolResultPathFromLine(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", false
	}

	switch {
	case strings.HasPrefix(trimmed, toolResultMediaLineDir):
		trimmed = strings.TrimSpace(
			strings.TrimPrefix(trimmed, toolResultMediaLineDir),
		)
	case strings.HasPrefix(trimmed, toolResultMediaLineFile):
		trimmed = strings.TrimSpace(
			strings.TrimPrefix(trimmed, toolResultMediaLineFile),
		)
	default:
		return "", false
	}

	return resolveToolResultPath(trimmed)
}

func resolveToolResultPath(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.Trim(trimmed, "`\"'")
	return uploads.PathFromHostRef(trimmed)
}

func toolResultImageFormat(path string) (string, bool) {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".png":
		return "png", true
	case ".jpg":
		return "jpg", true
	case ".jpeg":
		return "jpeg", true
	case ".webp":
		return "webp", true
	case ".gif":
		return "gif", true
	default:
		return "", false
	}
}

func toolResultImageMessageText(images []toolResultImage) string {
	names := make([]string, 0, len(images))
	for _, img := range images {
		name := strings.TrimSpace(img.Name)
		if name == "" {
			continue
		}
		names = append(names, name)
	}
	list := strings.Join(names, ", ")
	if list == "" {
		if len(images) == 1 {
			return "Image attached for direct inspection."
		}
		return "Images attached for direct inspection."
	}
	if len(images) == 1 {
		return fmt.Sprintf(toolResultSingleImageText, list)
	}
	return fmt.Sprintf(toolResultMultiImageText, list)
}

func recordToolResultImages(
	ctx context.Context,
	toolName string,
	images []toolResultImage,
) {
	trace := debugrecorder.TraceFromContext(ctx)
	if trace == nil || len(images) == 0 {
		return
	}

	names := make([]string, 0, len(images))
	for _, img := range images {
		if name := strings.TrimSpace(img.Name); name != "" {
			names = append(names, name)
		}
	}
	_ = trace.Record(toolResultImagesTraceKind, map[string]any{
		"tool_name": toolName,
		"images":    names,
		"count":     len(images),
	})
}
