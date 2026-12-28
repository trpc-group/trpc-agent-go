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

// The zero value preserves host tool behavior. Sandbox paths are made
// relative to the executor's workspace before any filesystem operation.
type toolResultMediaFS struct {
	root *os.Root
}

func loadToolResultImages(result any) []toolResultImage {
	var media toolResultMediaFS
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
		media.root = root
	}
	paths := media.collectToolResultImagePaths(result)
	if len(paths) == 0 {
		return nil
	}

	images := make([]toolResultImage, 0, len(paths))
	for _, path := range paths {
		format, ok := toolResultImageFormat(path)
		if !ok {
			continue
		}
		data, ok := media.readImage(path)
		if !ok {
			continue
		}
		images = append(images, toolResultImage{
			Name: uploads.PreferredName(
				filepath.Base(path),
				"",
			),
			Data:   data,
			Format: format,
		})
		if len(images) >= maxToolResultImages {
			break
		}
	}

	if len(images) == 0 {
		return nil
	}
	return images
}

func (media toolResultMediaFS) stat(path string) (os.FileInfo, error) {
	if media.root != nil {
		return media.root.Stat(path)
	}
	return os.Stat(path)
}

func (media toolResultMediaFS) readImage(path string) ([]byte, bool) {
	info, err := media.stat(path)
	if err != nil || info.IsDir() || info.Size() > maxToolResultImageBytes {
		return nil, false
	}
	if media.root == nil {
		data, err := os.ReadFile(path)
		return data, err == nil
	}
	if !info.Mode().IsRegular() {
		return nil, false
	}
	file, err := media.root.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxToolResultImageBytes+1))
	return data, err == nil && int64(len(data)) <= maxToolResultImageBytes
}

func (media toolResultMediaFS) collectToolResultImagePaths(result any) []string {
	payload, ok := parseToolResultMediaPayload(result)
	if !ok {
		return nil
	}

	out := make([]string, 0, maxToolResultImages)
	seen := make(map[string]struct{})
	for _, raw := range payload.MediaFiles {
		out = media.appendToolResultImagePath(out, seen, raw)
		if len(out) >= maxToolResultImages {
			return out
		}
	}
	for _, raw := range payload.MediaDirs {
		out = media.appendToolResultImagePath(out, seen, raw)
		if len(out) >= maxToolResultImages {
			return out
		}
	}
	for _, raw := range toolResultOutputPaths(payload.Output) {
		out = media.appendToolResultImagePath(out, seen, raw)
		if len(out) >= maxToolResultImages {
			return out
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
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

func (media toolResultMediaFS) appendToolResultImagePath(
	out []string,
	seen map[string]struct{},
	raw string,
) []string {
	path, ok := resolveToolResultPath(raw)
	if !ok {
		return out
	}

	if media.root != nil {
		rel, err := filepath.Rel(media.root.Name(), path)
		if err != nil || !filepath.IsLocal(rel) {
			return out
		}
		path = rel
	}
	info, err := media.stat(path)
	if err != nil {
		return out
	}
	if !info.IsDir() {
		if _, ok := toolResultImageFormat(path); !ok {
			return out
		}
		return appendUniqueToolResultPath(out, seen, path)
	}

	return media.appendToolResultDirImages(out, seen, path)
}

func (media toolResultMediaFS) appendToolResultDirImages(
	out []string,
	seen map[string]struct{},
	root string,
) []string {
	var entries []os.DirEntry
	var err error
	if media.root != nil {
		entries, err = fs.ReadDir(media.root.FS(), filepath.ToSlash(root))
	} else {
		entries, err = os.ReadDir(root)
	}
	if err != nil {
		return out
	}
	for _, entry := range entries {
		if len(out) >= maxToolResultImages {
			return out
		}
		path := filepath.Join(root, entry.Name())
		if entry.IsDir() {
			out = media.appendToolResultDirImages(out, seen, path)
			continue
		}
		if _, ok := toolResultImageFormat(path); !ok {
			continue
		}
		out = appendUniqueToolResultPath(out, seen, path)
	}
	return out
}

func appendUniqueToolResultPath(
	out []string,
	seen map[string]struct{},
	path string,
) []string {
	clean := filepath.Clean(path)
	if _, ok := seen[clean]; ok {
		return out
	}
	seen[clean] = struct{}{}
	return append(out, clean)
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
	if trimmed == "" {
		return "", false
	}
	if path, ok := uploads.PathFromHostRef(trimmed); ok {
		return filepath.Clean(path), true
	}
	if filepath.IsAbs(trimmed) {
		return filepath.Clean(trimmed), true
	}
	return "", false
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
