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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/google/uuid"
	csdk "github.com/tencentcloud/CubeSandbox/sdk/go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
	atrace "trpc.group/trpc-go/trpc-agent-go/telemetry/trace"
)

// Compile-time checks for workspace runtime interfaces.
var (
	_ codeexecutor.WorkspaceManager         = (*workspaceRuntime)(nil)
	_ codeexecutor.WorkspaceFS              = (*workspaceRuntime)(nil)
	_ codeexecutor.ProgramRunner            = (*workspaceRuntime)(nil)
	_ codeexecutor.InteractiveProgramRunner = (*workspaceRuntime)(nil)
)

const (
	defaultSandboxRunBase = "/tmp/run"
	defaultRunTimeout     = 30 * time.Second
	defaultStageTimeout   = 60 * time.Second
	defaultMaxFiles       = 100
	defaultMaxFileBytes   = 4 * 1024 * 1024
	defaultMaxTotalBytes  = 64 * 1024 * 1024
	minimalCleanEnvPath   = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

	inputSchemeArtifact  = "artifact://"
	inputSchemeHost      = "host://"
	inputSchemeWorkspace = "workspace://"
	inputSchemeSkill     = "skill://"
)

type workspaceRuntime struct {
	ce                   *CodeExecutor
	runBase              string
	workspacePersistence WorkspacePersistenceMode
}

func newWorkspaceRuntime(c *CodeExecutor) *workspaceRuntime {
	base := strings.TrimSpace(c.sandboxRunBase)
	if base == "" {
		base = defaultSandboxRunBase
	}
	return &workspaceRuntime{
		ce:                   c,
		runBase:              base,
		workspacePersistence: c.workspacePersistence,
	}
}

// WorkspacePerInvocation reports whether agent tools acquire a fresh workspace
// for each invocation.
func (r *workspaceRuntime) WorkspacePerInvocation() bool {
	return r != nil && r.workspacePersistence == WorkspacePersistencePerTurn
}

func (r *workspaceRuntime) sandboxAndFiles() (*csdk.Sandbox, *csdk.Files, error) {
	if r == nil || r.ce == nil {
		return nil, nil, errors.New("cubesandbox: sandbox not initialized")
	}
	sbx, err := r.ce.activeSandbox()
	if err != nil {
		return nil, nil, err
	}
	files := sbx.Files()
	if r.ce.user != "" {
		files = files.ForUser(r.ce.user)
	}
	return sbx, files, nil
}

func (r *workspaceRuntime) allocateWorkspacePath(execID string) (string, error) {
	id := strings.TrimSpace(execID)
	if r.workspacePersistence == WorkspacePersistencePerSession {
		if id == "" {
			return "", errors.New("cubesandbox: empty execID in per-session persistence mode")
		}
		sum := sha256.Sum256([]byte(id))
		return path.Join(r.runBase, "sess_"+hex.EncodeToString(sum[:8])), nil
	}
	if id == "" {
		id = "exec"
	}
	return path.Join(r.runBase, sanitizePathSegment(id)+"_"+uuid.NewString()[:8]), nil
}

func sanitizePathSegment(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "ws"
	}
	if len(out) > 48 {
		return out[:48]
	}
	return out
}

// CreateWorkspace creates an isolated workspace directory tree inside the
// sandbox using native envd filesystem RPCs.
func (r *workspaceRuntime) CreateWorkspace(
	ctx context.Context,
	execID string,
	pol codeexecutor.WorkspacePolicy,
) (codeexecutor.Workspace, error) {
	_, span := atrace.Tracer.Start(ctx, codeexecutor.SpanWorkspaceCreate)
	span.SetAttributes(attribute.String(codeexecutor.AttrExecID, execID))
	defer span.End()
	_ = pol

	_, files, err := r.sandboxAndFiles()
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return codeexecutor.Workspace{}, err
	}

	wsPath, err := r.allocateWorkspacePath(execID)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return codeexecutor.Workspace{}, err
	}
	dirs := []string{
		wsPath,
		path.Join(wsPath, codeexecutor.DirSkills),
		path.Join(wsPath, codeexecutor.DirWork),
		path.Join(wsPath, codeexecutor.DirRuns),
		path.Join(wsPath, codeexecutor.DirOut),
	}
	for _, d := range dirs {
		if err := ensureParentDir(ctx, files, d, nil); err != nil {
			span.SetStatus(codes.Error, err.Error())
			return codeexecutor.Workspace{}, fmt.Errorf("cubesandbox: create workspace dir %q: %w", d, err)
		}
	}

	metaPath := path.Join(wsPath, codeexecutor.MetaFileName)
	exists, err := files.Exists(ctx, metaPath)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return codeexecutor.Workspace{}, fmt.Errorf("cubesandbox: check workspace metadata: %w", err)
	}
	if !exists {
		if err := files.Write(ctx, metaPath, []byte("{}\n")); err != nil {
			span.SetStatus(codes.Error, err.Error())
			return codeexecutor.Workspace{}, fmt.Errorf("cubesandbox: init workspace metadata: %w", err)
		}
	}
	return codeexecutor.Workspace{ID: execID, Path: wsPath}, nil
}

// Cleanup removes the workspace directory from the sandbox.
func (r *workspaceRuntime) Cleanup(
	ctx context.Context,
	ws codeexecutor.Workspace,
) error {
	_, span := atrace.Tracer.Start(ctx, codeexecutor.SpanWorkspaceCleanup)
	span.SetAttributes(attribute.String(codeexecutor.AttrPath, ws.Path))
	defer span.End()
	if ws.Path == "" {
		return nil
	}
	_, files, err := r.sandboxAndFiles()
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	if err := files.Remove(ctx, ws.Path); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	return nil
}

// PutFiles writes files into the sandbox workspace via envd.
func (r *workspaceRuntime) PutFiles(
	ctx context.Context,
	ws codeexecutor.Workspace,
	putFiles []codeexecutor.PutFile,
) error {
	_, span := atrace.Tracer.Start(ctx, codeexecutor.SpanWorkspaceStageFiles)
	span.SetAttributes(attribute.Int(codeexecutor.AttrCount, len(putFiles)))
	defer span.End()
	if len(putFiles) == 0 {
		return nil
	}
	sbx, files, err := r.sandboxAndFiles()
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	var chmodPaths []struct {
		path string
		mode uint32
	}
	madeDirs := make(map[string]bool)
	for _, f := range putFiles {
		full, err := resolveWorkspacePath(ws.Path, f.Path)
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			return err
		}
		if err := ensureParentDir(ctx, files, path.Dir(full), madeDirs); err != nil {
			span.SetStatus(codes.Error, err.Error())
			return err
		}
		if err := files.Write(ctx, full, f.Content); err != nil {
			span.SetStatus(codes.Error, err.Error())
			return fmt.Errorf("cubesandbox: write file %q: %w", f.Path, err)
		}
		if f.Mode != 0 {
			chmodPaths = append(chmodPaths, struct {
				path string
				mode uint32
			}{path: full, mode: f.Mode & 0o777})
		}
	}

	if len(chmodPaths) > 0 {
		if err := r.applyModes(ctx, sbx, chmodPaths); err != nil {
			span.SetStatus(codes.Error, err.Error())
			return err
		}
	}
	return nil
}

func (r *workspaceRuntime) applyModes(
	ctx context.Context,
	sbx *csdk.Sandbox,
	items []struct {
		path string
		mode uint32
	},
) error {
	var sb strings.Builder
	sb.WriteString("set -e")
	for _, item := range items {
		sb.WriteString(fmt.Sprintf("; chmod %04o %s", item.mode, shellQuote(item.path)))
	}
	res, err := sbx.Commands().Run(ctx, sb.String(), csdk.CommandOptions{
		Timeout: defaultStageTimeout,
		User:    r.ce.user,
	})
	if err != nil {
		return fmt.Errorf("cubesandbox: chmod staged files: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("cubesandbox: chmod staged files failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// StageDirectory copies a host directory into the sandbox workspace using
// streaming uploads (Files.WriteFrom).
func (r *workspaceRuntime) StageDirectory(
	ctx context.Context,
	ws codeexecutor.Workspace,
	src string,
	to string,
	opt codeexecutor.StageOptions,
) error {
	_, span := atrace.Tracer.Start(ctx, codeexecutor.SpanWorkspaceStageDir)
	span.SetAttributes(
		attribute.String(codeexecutor.AttrHostPath, src),
		attribute.String(codeexecutor.AttrTo, to),
		attribute.Bool(codeexecutor.AttrMountUsed, false),
	)
	defer span.End()

	if strings.TrimSpace(src) == "" {
		return errors.New("cubesandbox: hostPath is empty")
	}
	abs, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	resolvedSrc, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return err
	}
	srcInfo, err := os.Stat(resolvedSrc)
	if err != nil {
		return err
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("cubesandbox: hostPath %q is not a directory", src)
	}
	sbx, files, err := r.sandboxAndFiles()
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	destRoot, err := resolveWorkspaceDir(ws.Path, to)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	madeDirs := make(map[string]bool)
	if err := ensureParentDir(ctx, files, destRoot, madeDirs); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	var modeFiles []struct {
		path string
		mode uint32
	}
	err = filepath.WalkDir(resolvedSrc, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(resolvedSrc, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := path.Join(destRoot, filepath.ToSlash(rel))
		if d.IsDir() {
			return ensureParentDir(ctx, files, target, madeDirs)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if err := ensureParentDir(ctx, files, path.Dir(target), madeDirs); err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		uploadErr := files.WriteFrom(ctx, target, f)
		_ = f.Close()
		if uploadErr != nil {
			return fmt.Errorf("cubesandbox: upload %q: %w", rel, uploadErr)
		}
		if mode := uint32(info.Mode().Perm()); mode != 0 && mode != 0o644 {
			modeFiles = append(modeFiles, struct {
				path string
				mode uint32
			}{path: target, mode: mode})
		}
		return nil
	})
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	if len(modeFiles) > 0 {
		if err := r.applyModes(ctx, sbx, modeFiles); err != nil {
			span.SetStatus(codes.Error, err.Error())
			return err
		}
	}
	if opt.ReadOnly {
		res, err := sbx.Commands().Run(ctx, "chmod -R a-w "+shellQuote(destRoot), csdk.CommandOptions{
			Timeout: defaultStageTimeout,
			User:    r.ce.user,
		})
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			return fmt.Errorf("cubesandbox: set read-only permissions: %w", err)
		}
		if res.ExitCode != 0 {
			err := fmt.Errorf("cubesandbox: chmod -R a-w failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
			span.SetStatus(codes.Error, err.Error())
			return err
		}
	}
	return nil
}

// Collect reads files matching patterns from the sandbox workspace.
func (r *workspaceRuntime) Collect(
	ctx context.Context,
	ws codeexecutor.Workspace,
	patterns []string,
) ([]codeexecutor.File, error) {
	_, span := atrace.Tracer.Start(ctx, codeexecutor.SpanWorkspaceCollect)
	span.SetAttributes(attribute.StringSlice(codeexecutor.AttrPatterns, patterns))
	defer span.End()

	if len(patterns) == 0 {
		return nil, nil
	}
	mf, err := r.CollectOutputs(ctx, ws, codeexecutor.OutputSpec{
		Globs:  patterns,
		Inline: true,
	})
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}
	out := make([]codeexecutor.File, 0, len(mf.Files))
	for _, ref := range mf.Files {
		out = append(out, codeexecutor.File{
			Name:      ref.Name,
			Content:   ref.Content,
			MIMEType:  ref.MIMEType,
			SizeBytes: ref.SizeBytes,
			Truncated: ref.Truncated,
		})
	}
	return out, nil
}

// StageInputs maps external inputs into the sandbox workspace and records
// input metadata in workspace metadata.json.
func (r *workspaceRuntime) StageInputs(
	ctx context.Context,
	ws codeexecutor.Workspace,
	specs []codeexecutor.InputSpec,
) error {
	if len(specs) == 0 {
		return nil
	}
	sbx, files, err := r.sandboxAndFiles()
	if err != nil {
		return err
	}

	return codeexecutor.WithWorkspaceMetadataLock(ctx, ws.Path, func(ctx context.Context) error {
		md, err := r.loadMetadata(ctx, files, ws.Path)
		if err != nil {
			return err
		}
		for _, sp := range specs {
			to := strings.TrimSpace(sp.To)
			if to == "" {
				to = path.Join(codeexecutor.DirWork, "inputs", inputBaseName(sp.From))
			}
			dest, err := resolveWorkspacePath(ws.Path, to)
			if err != nil {
				return err
			}

			mode := strings.ToLower(strings.TrimSpace(sp.Mode))
			if mode == "" {
				mode = "copy"
			}
			rec := codeexecutor.InputRecord{
				From:      sp.From,
				To:        to,
				Mode:      mode,
				Timestamp: time.Now(),
			}

			switch {
			case strings.HasPrefix(sp.From, inputSchemeArtifact):
				ref := strings.TrimPrefix(sp.From, inputSchemeArtifact)
				name, ver, err := codeexecutor.ParseArtifactRef(ref)
				if err != nil {
					return err
				}
				if sp.Pin && ver == nil {
					ver = pinnedArtifactVersion(md, name, to)
				}
				data, _, actualVer, err := codeexecutor.LoadArtifactHelper(ctx, name, ver)
				if err != nil {
					return err
				}
				if err := ensureParentDir(ctx, files, path.Dir(dest), nil); err != nil {
					return err
				}
				if err := files.Write(ctx, dest, data); err != nil {
					return fmt.Errorf("cubesandbox: write artifact %q: %w", name, err)
				}
				rec.Resolved = name
				rec.Version = &actualVer

			case strings.HasPrefix(sp.From, inputSchemeHost):
				hostPath := strings.TrimPrefix(sp.From, inputSchemeHost)
				info, err := os.Stat(hostPath)
				if err != nil {
					return err
				}
				if info.IsDir() {
					if err := r.StageDirectory(ctx, ws, hostPath, to, codeexecutor.StageOptions{}); err != nil {
						return err
					}
				} else {
					if err := ensureParentDir(ctx, files, path.Dir(dest), nil); err != nil {
						return err
					}
					f, err := os.Open(hostPath)
					if err != nil {
						return err
					}
					uploadErr := files.WriteFrom(ctx, dest, f)
					_ = f.Close()
					if uploadErr != nil {
						return fmt.Errorf("cubesandbox: upload host input %q: %w", hostPath, uploadErr)
					}
				}
				rec.Resolved = hostPath

			case strings.HasPrefix(sp.From, inputSchemeWorkspace):
				rel := strings.TrimPrefix(sp.From, inputSchemeWorkspace)
				src, err := resolveWorkspacePath(ws.Path, rel)
				if err != nil {
					return err
				}
				if err := r.copyOrLinkInSandbox(ctx, sbx, src, dest, mode); err != nil {
					return err
				}
				rec.Resolved = src

			case strings.HasPrefix(sp.From, inputSchemeSkill):
				rel := strings.TrimPrefix(sp.From, inputSchemeSkill)
				src, err := resolveWorkspacePath(path.Join(ws.Path, codeexecutor.DirSkills), rel)
				if err != nil {
					return err
				}
				if err := r.copyOrLinkInSandbox(ctx, sbx, src, dest, mode); err != nil {
					return err
				}
				rec.Resolved = src

			default:
				return fmt.Errorf("cubesandbox: unsupported input scheme: %s", sp.From)
			}

			md.Inputs = append(md.Inputs, rec)
		}

		return r.saveMetadata(ctx, files, ws.Path, md)
	})
}

func inputBaseName(from string) string {
	rest := from
	switch {
	case strings.HasPrefix(from, inputSchemeArtifact):
		ref := strings.TrimPrefix(from, inputSchemeArtifact)
		if name, _, err := codeexecutor.ParseArtifactRef(ref); err == nil {
			rest = name
		} else {
			rest = ref
		}
	case strings.HasPrefix(from, inputSchemeHost):
		rest = strings.TrimPrefix(from, inputSchemeHost)
	case strings.HasPrefix(from, inputSchemeWorkspace):
		rest = strings.TrimPrefix(from, inputSchemeWorkspace)
	case strings.HasPrefix(from, inputSchemeSkill):
		rest = strings.TrimPrefix(from, inputSchemeSkill)
	}
	base := path.Base(filepath.ToSlash(strings.TrimRight(rest, "/")))
	if base == "" || base == "." || base == "/" {
		return "input"
	}
	return base
}

func (r *workspaceRuntime) copyOrLinkInSandbox(
	ctx context.Context,
	sbx *csdk.Sandbox,
	src string,
	dest string,
	mode string,
) error {
	op := "cp -a"
	if strings.EqualFold(strings.TrimSpace(mode), "link") {
		op = "ln -sfn"
	}
	script := fmt.Sprintf("mkdir -p %s && rm -rf %s && %s %s %s",
		shellQuote(path.Dir(dest)), shellQuote(dest), op, shellQuote(src), shellQuote(dest))
	res, err := sbx.Commands().Run(ctx, script, csdk.CommandOptions{
		Timeout: defaultStageTimeout,
		User:    r.ce.user,
	})
	if err != nil {
		return fmt.Errorf("cubesandbox: stage workspace input: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("cubesandbox: stage workspace input failed (exit %d): %s",
			res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (r *workspaceRuntime) loadMetadata(
	ctx context.Context,
	files *csdk.Files,
	wsPath string,
) (codeexecutor.WorkspaceMetadata, error) {
	raw, err := files.ReadBytes(ctx, path.Join(wsPath, codeexecutor.MetaFileName))
	if err != nil {
		if isNotFoundError(err) {
			return codeexecutor.WorkspaceMetadata{}, nil
		}
		return codeexecutor.WorkspaceMetadata{}, fmt.Errorf("cubesandbox: read workspace metadata: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return codeexecutor.WorkspaceMetadata{}, nil
	}
	var md codeexecutor.WorkspaceMetadata
	if err := json.Unmarshal(raw, &md); err != nil {
		return codeexecutor.WorkspaceMetadata{}, fmt.Errorf("cubesandbox: parse workspace metadata: %w", err)
	}
	return md, nil
}

func (r *workspaceRuntime) saveMetadata(
	ctx context.Context,
	files *csdk.Files,
	wsPath string,
	md codeexecutor.WorkspaceMetadata,
) error {
	raw, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		return err
	}
	return files.Write(ctx, path.Join(wsPath, codeexecutor.MetaFileName), raw)
}

func pinnedArtifactVersion(
	md codeexecutor.WorkspaceMetadata,
	name string,
	to string,
) *int {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(to) == "" {
		return nil
	}
	for i := len(md.Inputs) - 1; i >= 0; i-- {
		rec := md.Inputs[i]
		if rec.To != to || rec.Version == nil {
			continue
		}
		if rec.Resolved == name {
			return rec.Version
		}
		if strings.HasPrefix(rec.From, inputSchemeArtifact) {
			ref := strings.TrimPrefix(rec.From, inputSchemeArtifact)
			rname, _, err := codeexecutor.ParseArtifactRef(ref)
			if err == nil && rname == name {
				return rec.Version
			}
		}
	}
	return nil
}

// CollectOutputs lists files via envd, matches them against spec.Globs, and
// optionally saves matched files as artifacts.
func (r *workspaceRuntime) CollectOutputs(
	ctx context.Context,
	ws codeexecutor.Workspace,
	spec codeexecutor.OutputSpec,
) (codeexecutor.OutputManifest, error) {
	_, files, err := r.sandboxAndFiles()
	if err != nil {
		return codeexecutor.OutputManifest{}, err
	}
	globs := codeexecutor.NormalizeGlobs(spec.Globs)
	if len(globs) == 0 {
		return codeexecutor.OutputManifest{}, nil
	}

	entries, err := r.listMatchingFiles(ctx, files, ws.Path, globs)
	if err != nil {
		return codeexecutor.OutputManifest{}, err
	}

	maxFiles := spec.MaxFiles
	if maxFiles <= 0 {
		maxFiles = defaultMaxFiles
	}
	maxFileBytes := spec.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = defaultMaxFileBytes
	}
	maxTotal := spec.MaxTotalBytes
	if maxTotal <= 0 {
		maxTotal = defaultMaxTotalBytes
	}
	left := maxTotal

	mf := codeexecutor.OutputManifest{}
	count := 0
	for _, entry := range entries {
		if count >= maxFiles || left <= 0 {
			mf.LimitsHit = true
			break
		}
		if codeexecutor.IsRootMetadataTempPath(entry.rel) {
			continue
		}
		limit := maxFileBytes
		if limit > left {
			limit = left
		}

		data, size, truncated, err := readBoundedFile(ctx, files, entry.full, entry.size, limit)
		if err != nil {
			return codeexecutor.OutputManifest{}, err
		}
		if truncated {
			mf.LimitsHit = true
		}
		if truncated && spec.Save {
			return codeexecutor.OutputManifest{}, fmt.Errorf(
				"cannot save truncated output file: %s", entry.rel,
			)
		}
		left -= int64(len(data))
		mime := http.DetectContentType(data)
		ref := codeexecutor.FileRef{
			Name:      entry.rel,
			MIMEType:  mime,
			SizeBytes: size,
			Truncated: truncated,
		}
		if spec.Inline {
			ref.Content = string(data)
		}
		if spec.Save {
			saveName := entry.rel
			if spec.NameTemplate != "" {
				saveName = spec.NameTemplate + entry.rel
			}
			ver, err := codeexecutor.SaveArtifactHelper(ctx, saveName, data, mime)
			if err != nil {
				return codeexecutor.OutputManifest{}, err
			}
			ref.SavedAs = saveName
			ref.Version = ver
		}
		mf.Files = append(mf.Files, ref)
		count++
	}
	return mf, nil
}

type matchedFile struct {
	rel  string
	full string
	size int64
}

func (r *workspaceRuntime) listMatchingFiles(
	ctx context.Context,
	files *csdk.Files,
	wsPath string,
	globs []string,
) ([]matchedFile, error) {
	var results []matchedFile
	prefix := strings.TrimRight(wsPath, "/") + "/"

	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := files.List(ctx, dir)
		if err != nil {
			if isNotFoundError(err) {
				return nil
			}
			return err
		}
		for _, entry := range entries {
			full := entry.Path
			if full == "" {
				full = path.Join(dir, entry.Name)
			}
			if entry.IsDir() {
				if err := walk(full); err != nil {
					return err
				}
				continue
			}
			rel := strings.TrimPrefix(full, prefix)
			if matchesAnyGlob(rel, globs) {
				results = append(results, matchedFile{
					rel:  rel,
					full: full,
					size: entry.Size,
				})
			}
		}
		return nil
	}

	if err := walk(wsPath); err != nil {
		return nil, err
	}
	sort.Slice(results, func(i, j int) bool {
		return results[i].rel < results[j].rel
	})
	return results, nil
}

func matchesAnyGlob(rel string, globs []string) bool {
	for _, g := range globs {
		if ok, err := doublestar.Match(g, rel); err == nil && ok {
			return true
		}
	}
	return false
}

func readBoundedFile(
	ctx context.Context,
	files *csdk.Files,
	fullPath string,
	reportedSize int64,
	limit int64,
) ([]byte, int64, bool, error) {
	rc, err := files.ReadStream(ctx, fullPath)
	if err != nil {
		return nil, 0, false, fmt.Errorf("cubesandbox: read file %q: %w", fullPath, err)
	}
	defer rc.Close()

	buf, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, 0, false, fmt.Errorf("cubesandbox: read file %q: %w", fullPath, err)
	}
	truncated := int64(len(buf)) > limit
	if truncated {
		buf = buf[:limit]
	}
	size := int64(len(buf))
	if reportedSize > size {
		size = reportedSize
	}
	if truncated && size <= limit {
		size = limit + 1
	}
	return buf, size, truncated, nil
}

// RunProgram executes a command inside the sandbox workspace via envd's
// Commands.Run API.
func (r *workspaceRuntime) RunProgram(
	ctx context.Context,
	ws codeexecutor.Workspace,
	spec codeexecutor.RunProgramSpec,
) (res codeexecutor.RunResult, err error) {
	_, span := atrace.Tracer.Start(ctx, codeexecutor.SpanWorkspaceRun)
	span.SetAttributes(
		attribute.String(codeexecutor.AttrCmd, spec.Cmd),
		attribute.String(codeexecutor.AttrCwd, spec.Cwd),
	)
	defer func() {
		span.SetAttributes(
			attribute.Int(codeexecutor.AttrExitCode, res.ExitCode),
			attribute.Bool(codeexecutor.AttrTimedOut, res.TimedOut),
		)
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	if spec.Cmd == "" {
		return codeexecutor.RunResult{}, errors.New("cubesandbox: command is empty")
	}
	if strings.ContainsRune(spec.Cmd, 0) {
		return codeexecutor.RunResult{}, errors.New("cubesandbox: command must not contain NUL")
	}
	for _, arg := range spec.Args {
		if strings.ContainsRune(arg, 0) {
			return codeexecutor.RunResult{}, errors.New("cubesandbox: program arguments must not contain NUL")
		}
	}

	sbx, files, err := r.sandboxAndFiles()
	if err != nil {
		return codeexecutor.RunResult{}, err
	}

	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = defaultRunTimeout
	}
	if r.ce.maxProgramTimeout > 0 && timeout > r.ce.maxProgramTimeout {
		timeout = r.ce.maxProgramTimeout
	}

	cwd, err := resolveWorkspaceDir(ws.Path, spec.Cwd)
	if err != nil {
		return codeexecutor.RunResult{}, err
	}

	baseEnv, runDir, outDir := buildWorkspaceEnv(ws.Path)
	stdinPath := ""
	if spec.Stdin != "" {
		if err := ensureParentDir(ctx, files, runDir, nil); err != nil {
			return codeexecutor.RunResult{}, err
		}
		stdinPath = path.Join(runDir, ".stdin")
		if err := files.Write(ctx, stdinPath, []byte(spec.Stdin)); err != nil {
			return codeexecutor.RunResult{}, fmt.Errorf("cubesandbox: write stdin file: %w", err)
		}
		defer func() {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = files.Remove(rmCtx, stdinPath)
			rmCancel()
		}()
	}

	cmdLine, err := buildProgramCommandLine(runDir, outDir, cwd, baseEnv, spec, stdinPath, true)
	if err != nil {
		return codeexecutor.RunResult{}, err
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		outMu     sync.Mutex
		stdoutBuf strings.Builder
		stderrBuf strings.Builder
	)
	start := time.Now()
	cmdRes, runErr := sbx.Commands().Run(runCtx, cmdLine, csdk.CommandOptions{
		Timeout: timeout,
		Cwd:     ws.Path,
		User:    r.ce.user,
		OnStdout: func(chunk string) {
			outMu.Lock()
			stdoutBuf.WriteString(chunk)
			outMu.Unlock()
		},
		OnStderr: func(chunk string) {
			outMu.Lock()
			stderrBuf.WriteString(chunk)
			outMu.Unlock()
		},
	})
	dur := time.Since(start)

	if runErr != nil {
		// Distinguish per-program timeout from parent context cancellation.
		if ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			outMu.Lock()
			so, se := stdoutBuf.String(), stderrBuf.String()
			outMu.Unlock()
			return codeexecutor.RunResult{
				Stdout:   so,
				Stderr:   se,
				Duration: dur,
				TimedOut: true,
			}, nil
		}
		return codeexecutor.RunResult{Duration: dur}, runErr
	}

	return codeexecutor.RunResult{
		Stdout:   cmdRes.Stdout,
		Stderr:   cmdRes.Stderr,
		ExitCode: cmdRes.ExitCode,
		Duration: dur,
	}, nil
}

func buildWorkspaceEnv(wsPath string) (map[string]string, string, string) {
	skillsDir := path.Join(wsPath, codeexecutor.DirSkills)
	workDir := path.Join(wsPath, codeexecutor.DirWork)
	outDir := path.Join(wsPath, codeexecutor.DirOut)
	runDir := path.Join(
		wsPath, codeexecutor.DirRuns,
		"run_"+time.Now().Format("20060102T150405.000")+"_"+uuid.NewString()[:8],
	)
	baseEnv := map[string]string{
		codeexecutor.WorkspaceEnvDirKey: wsPath,
		codeexecutor.EnvSkillsDir:       skillsDir,
		codeexecutor.EnvWorkDir:         workDir,
		codeexecutor.EnvOutputDir:       outDir,
		codeexecutor.EnvRunDir:          runDir,
	}
	return baseEnv, runDir, outDir
}

func buildProgramCommandLine(
	runDir string,
	outDir string,
	cwd string,
	baseEnv map[string]string,
	spec codeexecutor.RunProgramSpec,
	stdinPath string,
	closeStdin bool,
) (string, error) {
	envArgs, err := programEnvArgs(baseEnv, spec.Env, spec.CleanEnv)
	if err != nil {
		return "", err
	}

	var cmdParts []string
	cmdParts = append(cmdParts, "/usr/bin/env")
	cmdParts = append(cmdParts, envArgs...)
	cmdParts = append(cmdParts, spec.Cmd)
	cmdParts = append(cmdParts, spec.Args...)

	quoted := make([]string, len(cmdParts))
	for i, p := range cmdParts {
		quoted[i] = shellQuote(p)
	}
	execCmd := strings.Join(quoted, " ")

	var sb strings.Builder
	sb.WriteString("/bin/mkdir -p -- ")
	sb.WriteString(shellQuote(runDir))
	sb.WriteByte(' ')
	sb.WriteString(shellQuote(outDir))
	sb.WriteString(" && cd -- ")
	sb.WriteString(shellQuote(cwd))
	sb.WriteString(" && exec ")
	sb.WriteString(execCmd)
	if stdinPath != "" {
		sb.WriteString(" < ")
		sb.WriteString(shellQuote(stdinPath))
	} else if closeStdin {
		sb.WriteString(" < /dev/null")
	}
	return sb.String(), nil
}

func programEnvArgs(
	baseEnv map[string]string,
	userEnv map[string]string,
	cleanEnv bool,
) ([]string, error) {
	merged := make(map[string]string, len(baseEnv)+len(userEnv)+1)
	if cleanEnv {
		merged["PATH"] = minimalCleanEnvPath
	}
	for k, v := range baseEnv {
		merged[k] = v
	}
	for k, v := range userEnv {
		merged[k] = v
	}

	keys := make([]string, 0, len(merged))
	for k := range merged {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return nil, fmt.Errorf("cubesandbox: invalid environment variable name %q", k)
		}
		if strings.ContainsRune(merged[k], 0) {
			return nil, fmt.Errorf("cubesandbox: environment variable %q contains NUL", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	args := make([]string, 0, len(keys)+2)
	if cleanEnv {
		args = append(args, "-i")
	}
	args = append(args, "--")
	for _, k := range keys {
		args = append(args, k+"="+merged[k])
	}
	return args, nil
}

func resolveWorkspaceDir(wsPath, rel string) (string, error) {
	if wsPath == "" {
		return "", errors.New("cubesandbox: workspace path is empty")
	}
	cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(rel)))
	if cleaned == "" || cleaned == "." {
		return wsPath, nil
	}
	return resolveWorkspacePath(wsPath, rel)
}

func resolveWorkspacePath(wsPath, rel string) (string, error) {
	if wsPath == "" {
		return "", errors.New("cubesandbox: workspace path is empty")
	}
	cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(rel)))
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return "", fmt.Errorf("cubesandbox: invalid workspace path: %q", rel)
	}
	if strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("cubesandbox: path escapes workspace: %q", rel)
	}
	return path.Join(wsPath, cleaned), nil
}

func ensureParentDir(
	ctx context.Context,
	files *csdk.Files,
	dir string,
	seen map[string]bool,
) error {
	if dir == "" || dir == "." || dir == "/" {
		return nil
	}
	if seen != nil && seen[dir] {
		return nil
	}
	if _, err := files.MakeDir(ctx, dir); err != nil {
		if !isDirAlreadyExistsError(err) {
			return fmt.Errorf("cubesandbox: create directory %q: %w", dir, err)
		}
	}
	if seen != nil {
		seen[dir] = true
	}
	return nil
}

func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	var notFound *csdk.NotFoundError
	if errors.As(err, &notFound) {
		return true
	}
	var apiErr *csdk.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "not found")
}

func isDirAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already exists") || strings.Contains(msg, "file exists")
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
