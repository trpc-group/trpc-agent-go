//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package file

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/charlievieth/fastwalk"
	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const v2StreamBufferSize = 64 * 1024

var v2BufioReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, v2StreamBufferSize)
	},
}

func acquireV2Reader(r io.Reader) *bufio.Reader {
	br := v2BufioReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	return br
}

func releaseV2Reader(br *bufio.Reader) {
	br.Reset(nil)
	v2BufioReaderPool.Put(br)
}

// WithEngineV2 enables or disables the v2 file engine powered by parallel
// fastwalk directory traversal and streaming pooled-buffer line I/O.
func WithEngineV2(enabled bool) Option {
	return func(f *fileToolSet) {
		f.engineV2 = enabled
	}
}

// NewToolSetV2 creates a file operation tool set with the v2 parallel fastwalk
// and streaming pooled-buffer I/O engine enabled by default.
func NewToolSetV2(opts ...Option) (tool.ToolSet, error) {
	allOpts := make([]Option, 0, len(opts)+1)
	allOpts = append(allOpts, WithEngineV2(true))
	allOpts = append(allOpts, opts...)
	return NewToolSet(allOpts...)
}

type v2MatchedEntry struct {
	relPath string
	isDir   bool
}

// matchFilesV2 walks targetPath in parallel using fastwalk, prunes .git
// directories at traversal time, and returns matching relative paths.
func (f *fileToolSet) matchFilesV2(
	targetPath string,
	pattern string,
	caseSensitive bool,
) ([]string, error) {
	entries, err := f.matchFilesWithTypeV2(targetPath, pattern, caseSensitive)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.relPath
	}
	return out, nil
}

// matchFilesWithTypeV2 walks targetPath concurrently using fastwalk and returns
// both the matched relative path and whether each entry is a directory,
// avoiding a second os.Stat syscall per matched file in search_file.
func (f *fileToolSet) matchFilesWithTypeV2(
	targetPath string,
	pattern string,
	caseSensitive bool,
) ([]v2MatchedEntry, error) {
	if pattern == "" {
		return nil, errors.New("pattern cannot be empty")
	}
	slashPattern := filepath.ToSlash(pattern)
	matchPattern := slashPattern
	if !caseSensitive {
		matchPattern = strings.ToLower(slashPattern)
	}
	if !doublestar.ValidatePattern(matchPattern) {
		return nil, fmt.Errorf(
			"searching files with pattern '%s': %w",
			pattern,
			doublestar.ErrBadPattern,
		)
	}
	matchAlts := v2ExpandBraces(matchPattern)
	isTopLevelOnly := v2AllAltsTopLevelOnly(matchAlts)

	cleanRoot := filepath.Clean(targetPath)
	rootPrefix := cleanRoot
	if rootPrefix != string(filepath.Separator) {
		rootPrefix += string(filepath.Separator)
	}

	var (
		mu      sync.Mutex
		matches []v2MatchedEntry
	)
	conf := fastwalk.Config{
		Follow: false,
	}
	walker := &v2PatternWalker{
		cleanRoot:      cleanRoot,
		rootPrefix:     rootPrefix,
		matchPattern:   matchPattern,
		matchAlts:      matchAlts,
		caseSensitive:  caseSensitive,
		isTopLevelOnly: isTopLevelOnly,
	}
	walkErr := fastwalk.Walk(&conf, cleanRoot, func(fullPath string, d iofs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		matched, skip := walker.visit(fullPath, d)
		if matched != nil {
			mu.Lock()
			matches = append(matches, *matched)
			mu.Unlock()
		}
		return skip
	})
	if walkErr != nil {
		return nil, fmt.Errorf(
			"searching files with pattern '%s': %w",
			pattern,
			walkErr,
		)
	}

	slices.SortFunc(matches, func(a, b v2MatchedEntry) int {
		return strings.Compare(a.relPath, b.relPath)
	})
	return matches, nil
}

// v2PatternWalker holds the per-walk matching decisions for one
// matchFilesWithTypeV2 invocation so the fastwalk callback stays small.
type v2PatternWalker struct {
	cleanRoot      string
	rootPrefix     string
	matchPattern   string
	matchAlts      []string
	caseSensitive  bool
	isTopLevelOnly bool
	traversedMu    sync.Mutex
	traversed      map[string]bool
}

// markTraversed records a symlink's resolved target and reports whether it is
// new. A target seen before is part of a symlink cycle, so the caller skips it.
func (w *v2PatternWalker) markTraversed(fullPath string) bool {
	target, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		return false
	}
	w.traversedMu.Lock()
	defer w.traversedMu.Unlock()
	if w.traversed == nil {
		w.traversed = map[string]bool{}
	}
	if w.traversed[target] {
		return false
	}
	w.traversed[target] = true
	return true
}

// resolveSymlink classifies one symlink entry and reports what to do with it.
// A broken target is skipped (nil isDir, nil skip); a directory symlink is
// traversed like a real directory via ErrTraverseLink, with SkipDir when its
// resolved target was already traversed (a cycle); a file symlink resolves to
// its target type. A non-nil isDir continues the walk with that type.
func (w *v2PatternWalker) resolveSymlink(fullPath string) (isDir *bool, skip error) {
	st, statErr := os.Stat(fullPath)
	if statErr != nil {
		// A broken symlink has no classifiable target; skip it, matching the
		// v1 engine's behavior when its classification stat fails.
		return nil, nil
	}
	if !st.IsDir() {
		dir := false
		return &dir, nil
	}
	if !w.markTraversed(fullPath) {
		return nil, fastwalk.SkipDir
	}
	return nil, fastwalk.ErrTraverseLink
}

// visit applies the walk rules to one directory entry: skip the root and
// .git trees, resolve symlinks to their real type, drop non-matching entries,
// and report a match. skip is the fastwalk directive for the entry (nil to
// continue); matched is non-nil only for entries that match the pattern.
func (w *v2PatternWalker) visit(fullPath string, d iofs.DirEntry) (matched *v2MatchedEntry, skip error) {
	if fullPath == w.cleanRoot {
		return nil, nil
	}
	isDir := d.IsDir()
	if isDir && d.Name() == ".git" {
		return nil, fastwalk.SkipDir
	}
	if d.Type()&iofs.ModeSymlink != 0 {
		dir, skip := w.resolveSymlink(fullPath)
		if skip != nil {
			return nil, skip
		}
		if dir == nil {
			return nil, nil
		}
		isDir = *dir
	}

	rel := strings.TrimPrefix(fullPath, w.rootPrefix)
	if rel == "" || rel == "." || rel == ".." {
		return nil, nil
	}
	slashed := filepath.ToSlash(rel)
	if isGitPath(slashed) {
		if isDir {
			return nil, fastwalk.SkipDir
		}
		return nil, nil
	}

	candidate := slashed
	if !w.caseSensitive {
		candidate = strings.ToLower(slashed)
	}
	return w.matchCandidate(rel, candidate, isDir)
}

// matchCandidate applies the pattern decision for one candidate path.
func (w *v2PatternWalker) matchCandidate(rel, candidate string, isDir bool) (matched *v2MatchedEntry, skip error) {
	if !v2MatchGlobAlts(w.matchAlts, candidate, isDir) {
		if isDir && w.isTopLevelOnly {
			return nil, fastwalk.SkipDir
		}
		return nil, nil
	}
	if isDir && w.isTopLevelOnly {
		return &v2MatchedEntry{relPath: rel, isDir: isDir}, fastwalk.SkipDir
	}
	return &v2MatchedEntry{relPath: rel, isDir: isDir}, nil
}

// v2MatchGlob matches a slashed candidate path against matchPattern while
// preserving doublestar.Glob's directory semantics for brace alternatives,
// trailing slashes, and trailing recursive "/**" segments.
func v2MatchGlob(matchPattern, candidate string, isDir bool) bool {
	return v2MatchGlobAlts(v2ExpandBraces(matchPattern), candidate, isDir)
}

func v2MatchGlobAlts(alts []string, candidate string, isDir bool) bool {
	for _, alt := range alts {
		if v2MatchSingleGlob(alt, candidate, isDir) {
			return true
		}
	}
	return false
}

func v2MatchSingleGlob(matchPattern, candidate string, isDir bool) bool {
	if strings.HasSuffix(matchPattern, "/") {
		if !isDir {
			return false
		}
		dirPattern := strings.TrimRight(matchPattern, "/")
		if dirPattern == "" {
			return false
		}
		return v2MatchSingleGlob(dirPattern, candidate, true)
	}
	ok, err := doublestar.Match(matchPattern, candidate)
	if err != nil || !ok {
		return false
	}
	if !isDir && requiresDirectory(matchPattern, candidate) {
		return false
	}
	return true
}

func v2AllAltsTopLevelOnly(alts []string) bool {
	if len(alts) == 0 {
		return false
	}
	for _, alt := range alts {
		trimmed := strings.TrimRight(alt, "/")
		if trimmed == "" || strings.Contains(trimmed, "/") || strings.Contains(trimmed, "**") {
			return false
		}
	}
	return true
}

func v2ExpandBraces(pattern string) []string {
	openIdx, closeIdx, ok := v2FindBraceSpan(pattern)
	if !ok {
		return []string{pattern}
	}
	prefix := pattern[:openIdx]
	suffix := pattern[closeIdx+1:]
	parts := v2SplitBraceBody(pattern[openIdx+1 : closeIdx])
	var out []string
	for _, part := range parts {
		out = append(out, v2ExpandBraces(prefix+part+suffix)...)
	}
	return out
}

func v2FindBraceSpan(pattern string) (openIdx, closeIdx int, ok bool) {
	openIdx = -1
	depth := 0
	inClass := false
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		if c == '\\' {
			i++
			continue
		}
		if inClass {
			if c == ']' {
				inClass = false
			}
			continue
		}
		switch c {
		case '[':
			inClass = true
		case '{':
			if depth == 0 {
				openIdx = i
			}
			depth++
		case '}':
			if depth > 0 {
				depth--
				if depth == 0 {
					return openIdx, i, true
				}
			}
		}
	}
	return -1, -1, false
}

func v2SplitBraceBody(body string) []string {
	var parts []string
	start := 0
	depth := 0
	inClass := false
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c == '\\' {
			i++
			continue
		}
		if inClass {
			if c == ']' {
				inClass = false
			}
			continue
		}
		switch c {
		case '[':
			inClass = true
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, body[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, body[start:])
}

// requiresDirectory reports whether a slash pattern's trailing recursive
// segment (e.g. "leaf/**") only matched this regular file by letting "/**"
// consume an empty suffix without any proper directory ancestor (including the
// walk root "") matching the prefix.
func requiresDirectory(matchPattern, candidate string) bool {
	if !strings.HasSuffix(matchPattern, "/**") {
		return false
	}
	prefix := matchPattern
	for strings.HasSuffix(prefix, "/**") {
		prefix = strings.TrimSuffix(prefix, "/**")
		prefix = strings.TrimRight(prefix, "/")
	}
	if prefix == "" {
		return true
	}
	return !v2HasMatchingAncestor(prefix, candidate)
}

func v2HasMatchingAncestor(prefix, candidate string) bool {
	if ok, err := doublestar.Match(prefix, ""); err == nil && ok {
		return true
	}
	for i := 0; i < len(candidate); i++ {
		if candidate[i] != '/' {
			continue
		}
		if ok, err := doublestar.Match(prefix, candidate[:i]); err == nil && ok {
			return true
		}
	}
	return false
}

// isGitPath reports whether a slashed relative path is inside or is a .git
// directory, which file search never descends into.
func isGitPath(slashed string) bool {
	return slashed == ".git" ||
		strings.HasPrefix(slashed, ".git/") ||
		strings.HasSuffix(slashed, "/.git") ||
		strings.Contains(slashed, "/.git/")
}

// v2CheckSniffedText rejects a sniffed prefix that detects as a non-text
// MIME type or contains a NUL byte, returning the detected MIME type string
// so callers retain the initial prefix diagnostic across reader buffer refills.
func v2CheckSniffedText(sniff []byte) (string, error) {
	if len(sniff) == 0 {
		return http.DetectContentType(nil), nil
	}
	mimeType := http.DetectContentType(sniff)
	if strings.TrimSpace(mimeType) != "" && !codeexecutor.IsTextMIME(mimeType) {
		return "", notTextFileErr(mimeType)
	}
	if bytes.IndexByte(sniff, 0) >= 0 {
		return "", notTextFileErr(mimeType)
	}
	return mimeType, nil
}

func v2LineInRange(lineNum, start, endTarget int) bool {
	return lineNum >= start && (endTarget == 0 || lineNum <= endTarget)
}

// v2LineWindow captures the lines of one start_line/num_lines range from a
// streamSliceFileV2 scan, enforcing the maxFileSize cap on the returned slice.
type v2LineWindow struct {
	start       int
	endTarget   int // 0 means through EOF
	hasMaxSize  bool
	maxSize     int64
	builder     strings.Builder
	capturedEnd int
}

func (w *v2LineWindow) attemptedSize(pendingLen int) int64 {
	sep := 0
	if w.capturedEnd > 0 {
		sep = 1
	}
	return int64(w.builder.Len() + sep + pendingLen)
}

// append captures line if it falls inside the requested range, joining
// captured lines with newlines and enforcing the size cap on the output.
func (w *v2LineWindow) append(line []byte, lineNum int, mimeType string) error {
	if !v2LineInRange(lineNum, w.start, w.endTarget) {
		return nil
	}
	if bytes.IndexByte(line, 0) >= 0 {
		return notTextFileErr(mimeType)
	}
	attempted := w.attemptedSize(len(line))
	if w.hasMaxSize && attempted > w.maxSize {
		return w.sizeErr(attempted)
	}
	if w.capturedEnd > 0 {
		w.builder.WriteByte('\n')
	}
	w.builder.Write(line)
	w.capturedEnd = lineNum
	return nil
}

// checkFragment rejects a fragment that contains a NUL byte, wherever it sits
// in the file relative to the requested window.
func (w *v2LineWindow) checkFragment(frag []byte, mimeType string) error {
	if bytes.IndexByte(frag, 0) >= 0 {
		return notTextFileErr(mimeType)
	}
	return nil
}

// overBudget reports whether the selected bytes accumulated so far for the
// current line already exceed the output budget, returning the attempted size.
func (w *v2LineWindow) overBudget(pending []byte) (int64, bool) {
	if !w.hasMaxSize {
		return 0, false
	}
	attempted := w.attemptedSize(len(pending))
	return attempted, attempted > w.maxSize
}

// sizeErr is the output-size-cap error shared by the accumulation check and
// the per-line append.
func (w *v2LineWindow) sizeErr(attempted int64) error {
	return fmt.Errorf(
		"file is too large: %d > %d",
		attempted,
		w.maxSize,
	)
}

// readFileFromDiskOrCacheV2 implements streaming line-windowed file reading
// using a pooled 64 KB bufio.Reader so reading a 100-line window from a large
// log file never loads or splits the entire file in memory.
func (f *fileToolSet) readFileFromDiskOrCacheV2(
	ctx context.Context,
	req *readFileRequest,
	rsp *readFileResponse,
) error {
	filePath, err := f.resolveReadPath(req.FileName)
	if err != nil {
		rsp.Message = fmt.Sprintf("Error: %v", err)
		return err
	}
	stat, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			if ok, cacheErr := f.readFileFromCache(ctx, req, rsp); ok {
				return cacheErr
			}
		}
		rsp.Message = fmt.Sprintf(
			"Error: cannot access file '%s': %v. %s",
			req.FileName,
			err,
			f.missingFileHint(),
		)
		return fmt.Errorf(
			"accessing file '%s' under base directory '%s': %w",
			req.FileName,
			f.baseDir,
			err,
		)
	}
	if stat.IsDir() {
		rsp.Message = fmt.Sprintf(
			"Error: target path '%s' is a directory",
			req.FileName,
		)
		return fmt.Errorf(
			"target path '%s' is a directory",
			req.FileName,
		)
	}

	// Preserve maxFileSize guard for unranged reads or when file size exceeds
	// maxFileSize without an explicit line range. When an explicit bounded
	// range (start_line / num_lines) is provided on a large file, stream the
	// file and enforce maxFileSize on the returned slice.
	hasExplicitLineWindow := req.StartLine != nil || req.NumLines != nil
	if stat.Size() > f.maxFileSize && !hasExplicitLineWindow {
		rsp.Message = fmt.Sprintf(
			"Error: file is too large: %d > %d",
			stat.Size(),
			f.maxFileSize,
		)
		return fmt.Errorf(
			"file is too large: %d > %d",
			stat.Size(),
			f.maxFileSize,
		)
	}

	if stat.Size() == 0 {
		rsp.Contents = ""
		rsp.Message = fmt.Sprintf(
			"Successfully read %s, but file is empty",
			req.FileName,
		)
		return nil
	}

	chunk, startLine, endLine, totalLines, err := f.streamSliceFileV2(
		ctx,
		filePath,
		req,
	)
	if err != nil {
		rsp.Message = fmt.Sprintf("Error: %v", err)
		return err
	}

	chunk, replaced := sanitizeText(chunk)
	rsp.Contents = chunk
	rsp.Message = fmt.Sprintf(
		"Successfully read %s, start line: %d, "+
			"end line: %d, total lines: %d",
		req.FileName,
		startLine,
		endLine,
		totalLines,
	)
	if replaced {
		rsp.Message += invalidUTF8Note
	}
	rsp.Message += f.unrangedLineTruncationNote(req, endLine, totalLines)
	return nil
}

func (f *fileToolSet) streamSliceFileV2(
	ctx context.Context,
	filePath string,
	req *readFileRequest,
) (string, int, int, int, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", 0, 0, 0, fmt.Errorf("reading file: %w", err)
	}
	defer file.Close()

	br := acquireV2Reader(file)
	defer releaseV2Reader(br)

	// Sniff first <=512 bytes for MIME type and NUL-byte check.
	mimeType, err := v2PeekSniff(br)
	if err != nil {
		return "", 0, 0, 0, err
	}

	start, endTarget := v2ReadRange(req, f)

	window, err := f.newV2LineWindow(start, endTarget)
	if err != nil {
		return "", 0, 0, 0, err
	}
	currentLine := 1
	endedWithNL := false
	var longLineParts []byte

	for {
		// A cancelled caller must be able to stop a large-file scan instead of
		// waiting for the EOF pass that computes totalLines.
		if err := ctx.Err(); err != nil {
			return "", 0, 0, 0, err
		}
		frag, readErr := br.ReadSlice('\n')
		if readErr == bufio.ErrBufferFull {
			// Every fragment is checked for NUL, selected or not: a binary
			// byte anywhere in the file makes the whole read fail like v1,
			// not just a byte inside the requested window. Selected lines
			// count against the output budget while they grow, so a
			// multi-gigabyte selected line cannot exhaust memory before the
			// size cap fires.
			if err := v2BufferFullFragment(
				window, &longLineParts, frag, currentLine, start, endTarget, mimeType,
			); err != nil {
				return "", 0, 0, 0, err
			}
			continue
		}

		if readErr == io.EOF && len(frag) == 0 && len(longLineParts) == 0 {
			break
		}

		_, hasNL, err := v2ConsumeFragment(
			window, frag, longLineParts, currentLine, start, endTarget, mimeType,
		)
		if err != nil {
			return "", 0, 0, 0, err
		}
		endedWithNL = hasNL
		longLineParts = longLineParts[:0]

		stop, stopErr := v2ReadOutcome(readErr)
		if stop {
			if stopErr != nil {
				return "", 0, 0, 0, stopErr
			}
			break
		}
		currentLine++
	}

	// strings.Split("a\n", "\n") produces ["a", ""] (2 lines). When the file
	// ended with '\n', currentLine was already incremented to the trailing
	// empty line index before hitting EOF.
	totalLines := currentLine
	if endedWithNL {
		if err := window.append(nil, currentLine, mimeType); err != nil {
			return "", 0, 0, 0, err
		}
	}

	if start > totalLines {
		return "", 0, 0, totalLines, fmt.Errorf(
			"start line is out of range, start line: %d, "+
				"total lines: %d",
			start,
			totalLines,
		)
	}
	capturedEnd := window.capturedEnd
	if capturedEnd == 0 {
		capturedEnd = totalLines
	}
	return window.builder.String(), start, capturedEnd, totalLines, nil
}

// v2ReadRange resolves the start_line/num_lines window of a ranged read: an
// explicit num_lines wins, then the set's default line cap, then unbounded.
func v2ReadRange(req *readFileRequest, f *fileToolSet) (start, endTarget int) {
	start = 1
	if req.StartLine != nil {
		start = *req.StartLine
	}
	limit := 0 // 0 means through EOF
	if req.NumLines != nil {
		limit = *req.NumLines
	} else if f != nil && f.maxLinesPerRead > 0 {
		limit = f.maxLinesPerRead
	}
	if limit > 0 {
		// Clamp instead of overflowing: a start_line/num_lines pair whose
		// sum exceeds math.MaxInt must still read through EOF, not wrap to a
		// negative end that rejects every line.
		if limit > math.MaxInt-start+1 {
			endTarget = math.MaxInt
		} else {
			endTarget = start + limit - 1
		}
	}
	return start, endTarget
}

// v2BufferLongFragment accumulates one buffer-sized fragment of a line longer
// than the pooled reader. Fragments of lines inside the range are kept; a line
// outside keeps a one-byte placeholder so the loop still detects a pending
// long line without holding its content.
func v2BufferLongFragment(longLineParts, frag []byte, lineNum, start, endTarget int) []byte {
	if lineNum >= start && (endTarget == 0 || lineNum <= endTarget) {
		return append(longLineParts, frag...)
	}
	return append(longLineParts[:0], byte('x'))
}

// v2SplitLineFragment strips the trailing newline of a ReadSlice fragment and
// joins it with any buffered long-line parts. Lines outside the capture range
// keep a one-byte placeholder in longLineParts (so the loop still detects a
// pending long line) but are not captured.
func v2SplitLineFragment(frag, longLineParts []byte, lineNum, start, endTarget int) (line []byte, endedWithNL bool) {
	endedWithNL = len(frag) > 0 && frag[len(frag)-1] == '\n'
	line = frag
	if endedWithNL {
		line = frag[:len(frag)-1]
	}
	if len(longLineParts) == 0 {
		return line, endedWithNL
	}
	if lineNum >= start && (endTarget == 0 || lineNum <= endTarget) {
		line = append(longLineParts, line...)
	} else {
		line = nil
	}
	return line, endedWithNL
}

// searchContentLocalV2 combines parallel fastwalk directory traversal with
// streaming pooled-buffer byte-slice regex matching so non-matching lines
// perform zero heap allocations.
func (f *fileToolSet) searchContentLocalV2(
	ctx context.Context,
	reqPath string,
	req *searchContentRequest,
	re *regexp.Regexp,
) ([]*fileMatch, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if matches, ok := f.searchSinglePath(ctx, reqPath, re); ok {
		return matches, nil
	}
	if matches, ok := f.searchSkillCache(ctx, reqPath, req, re); ok {
		return matches, nil
	}

	targetPath, err := f.resolvePath(reqPath)
	if err != nil {
		return nil, err
	}
	stat, err := os.Stat(targetPath)
	if err != nil {
		return nil, fmt.Errorf("accessing path '%s': %w", reqPath, err)
	}
	if !stat.IsDir() {
		match, ok, singleErr := f.searchSingleLocalFileV2(ctx, targetPath, reqPath, re)
		if singleErr != nil {
			return nil, singleErr
		}
		if ok {
			return match, nil
		}
		return nil, fmt.Errorf(
			"target path '%s' is a file, not a directory",
			reqPath,
		)
	}

	slashPattern := filepath.ToSlash(req.FilePattern)
	matchPattern := slashPattern
	if !req.FileCaseSensitive {
		matchPattern = strings.ToLower(slashPattern)
	}
	if !doublestar.ValidatePattern(matchPattern) {
		return nil, fmt.Errorf(
			"searching files with pattern '%s': %w",
			req.FilePattern,
			doublestar.ErrBadPattern,
		)
	}
	matchAlts := v2ExpandBraces(matchPattern)
	isTopLevelOnly := v2AllAltsTopLevelOnly(matchAlts)

	cleanRoot := filepath.Clean(targetPath)
	rootPrefix := cleanRoot
	if rootPrefix != string(filepath.Separator) {
		rootPrefix += string(filepath.Separator)
	}

	var (
		mu          sync.Mutex
		fileMatches []*fileMatch
	)
	conf := fastwalk.Config{
		Follow: false,
	}
	searcher := &v2ContentSearcher{
		f:              f,
		req:            req,
		reqPath:        reqPath,
		re:             re,
		cleanRoot:      cleanRoot,
		rootPrefix:     rootPrefix,
		matchPattern:   matchPattern,
		matchAlts:      matchAlts,
		isTopLevelOnly: isTopLevelOnly,
	}
	walkErr := fastwalk.Walk(&conf, cleanRoot, func(fullPath string, d iofs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return nil
		}
		match, skip := searcher.visit(ctx, fullPath, d)
		if match != nil {
			mu.Lock()
			fileMatches = append(fileMatches, match)
			mu.Unlock()
		}
		return skip
	})
	if walkErr != nil {
		return nil, fmt.Errorf(
			"searching files with pattern '%s': %w",
			req.FilePattern,
			walkErr,
		)
	}
	return fileMatches, nil
}

// v2ContentSearcher holds the per-file decisions of one search_content walk
// so the fastwalk callback stays small.
type v2ContentSearcher struct {
	f              *fileToolSet
	req            *searchContentRequest
	reqPath        string
	re             *regexp.Regexp
	cleanRoot      string
	rootPrefix     string
	matchPattern   string
	matchAlts      []string
	isTopLevelOnly bool
	traversedMu    sync.Mutex
	traversed      map[string]bool
}

// markTraversed records a symlink's resolved target and reports whether it is
// new. A target seen before is part of a symlink cycle, so the caller skips it.
func (s *v2ContentSearcher) markTraversed(fullPath string) bool {
	target, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		return false
	}
	s.traversedMu.Lock()
	defer s.traversedMu.Unlock()
	if s.traversed == nil {
		s.traversed = map[string]bool{}
	}
	if s.traversed[target] {
		return false
	}
	s.traversed[target] = true
	return true
}

// visit applies the walk rules to one entry: prune .git and, for top-level
// patterns, every subdirectory; match the file pattern; and stream-search
// matching files. skip is the fastwalk directive for the entry; match is
// non-nil only for files that matched and produced results.
func (s *v2ContentSearcher) resolveSymlink(fullPath string) (done bool, skip error) {
	st, statErr := os.Stat(fullPath)
	if statErr != nil {
		return true, nil
	}
	if st.IsDir() {
		if s.markTraversed(fullPath) {
			return true, fastwalk.ErrTraverseLink
		}
		return true, nil
	}
	return false, nil
}

func v2ContextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func (s *v2ContentSearcher) visit(ctx context.Context, fullPath string, d iofs.DirEntry) (match *fileMatch, skip error) {
	if fullPath == s.cleanRoot {
		return nil, nil
	}
	if d.Type()&iofs.ModeSymlink != 0 {
		if done, skip := s.resolveSymlink(fullPath); done {
			return nil, skip
		}
	}
	if d.IsDir() {
		if d.Name() == ".git" || s.isTopLevelOnly {
			return nil, fastwalk.SkipDir
		}
		return nil, nil
	}
	rel := strings.TrimPrefix(fullPath, s.rootPrefix)
	if rel == "" || rel == "." || rel == ".." {
		return nil, nil
	}
	slashed := filepath.ToSlash(rel)
	if isGitPath(slashed) {
		return nil, nil
	}

	candidate := slashed
	if !s.req.FileCaseSensitive {
		candidate = strings.ToLower(slashed)
	}
	if !v2MatchGlobAlts(s.matchAlts, candidate, false) {
		return nil, nil
	}

	relPath := filepath.Join(s.reqPath, rel)
	result, searchErr := s.f.searchFileContentStreamingV2(ctx, fullPath, relPath, s.re)
	if searchErr != nil {
		return nil, v2ContextErr(ctx)
	}
	if result == nil || len(result.Matches) == 0 {
		return nil, nil
	}
	return result, nil
}

func (f *fileToolSet) searchSingleLocalFileV2(
	ctx context.Context,
	fullPath string,
	reqPath string,
	re *regexp.Regexp,
) ([]*fileMatch, bool, error) {
	if strings.TrimSpace(fullPath) == "" || re == nil {
		return nil, false, nil
	}
	st, err := os.Stat(fullPath)
	if err != nil || st.IsDir() {
		return nil, false, nil
	}
	if st.Size() > f.maxFileSize {
		return []*fileMatch{}, true, nil
	}
	match, err := f.searchFileContentStreamingV2(ctx, fullPath, reqPath, re)
	if err != nil {
		return nil, false, v2ContextErr(ctx)
	}
	if match == nil || len(match.Matches) == 0 {
		return []*fileMatch{}, true, nil
	}
	return []*fileMatch{match}, true, nil
}

// searchFileContentStreamingV2 scans a file line-by-line using a pooled 64 KB
// bufio.Reader buffer and matches re against raw []byte slices, allocating Go
// strings on the heap only for lines that actually match the regex.
func (f *fileToolSet) searchFileContentStreamingV2(
	ctx context.Context,
	fullPath string,
	relPath string,
	re *regexp.Regexp,
) (*fileMatch, error) {
	if err := v2ContextErr(ctx); err != nil {
		return nil, err
	}
	file, err := os.Open(fullPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	skip, match, err := f.v2SearchPreamble(file, relPath, re)
	if skip || err != nil || match != nil {
		return match, err
	}

	maxMatches := 0
	if f != nil && f.maxMatchesPerFile > 0 {
		maxMatches = f.maxMatchesPerFile
	}

	br := acquireV2Reader(file)
	defer releaseV2Reader(br)

	m, err := v2SniffSkipBinary(br, relPath)
	if m != nil || err != nil {
		return m, err
	}

	return v2ScanReaderMatches(ctx, br, relPath, re, maxMatches)
}

func v2ScanReaderMatches(
	ctx context.Context,
	br *bufio.Reader,
	relPath string,
	re *regexp.Regexp,
	maxMatches int,
) (*fileMatch, error) {
	collector := newV2MatchCollector(re, maxMatches)
	lineNum := 1
	endedWithNL := false
	var longLineParts []byte

	for {
		if err := v2ContextErr(ctx); err != nil {
			return nil, err
		}
		frag, readErr := br.ReadSlice('\n')
		if readErr == bufio.ErrBufferFull {
			if v2FragmentHasNUL(frag) {
				return v2NoMatchResult(relPath), nil
			}
			longLineParts = append(longLineParts, frag...)
			continue
		}

		if readErr == io.EOF && len(frag) == 0 && len(longLineParts) == 0 {
			break
		}

		if v2FragmentHasNUL(frag) {
			return v2NoMatchResult(relPath), nil
		}
		lineBytes, hasNL := v2StripLineFragment(frag, longLineParts)
		endedWithNL = hasNL
		longLineParts = longLineParts[:0]

		collector.check(lineBytes, lineNum)

		if stop, stopErr := v2ReadOutcome(readErr); stop {
			if stopErr != nil {
				return nil, stopErr
			}
			break
		}
		lineNum++
	}

	if endedWithNL {
		collector.check(nil, lineNum)
	}

	return collector.fileMatch(relPath), nil
}

// v2ConsumeFragment processes one completed ReadSlice fragment of a ranged
// read: NUL bytes fail the read, the line is assembled with its buffered
// long-line parts, and captured lines are appended to the window.
func v2ConsumeFragment(
	window *v2LineWindow,
	frag, longLineParts []byte,
	lineNum, start, endTarget int,
	mimeType string,
) (line []byte, endedWithNL bool, err error) {
	if err := window.checkFragment(frag, mimeType); err != nil {
		return nil, false, err
	}
	line, endedWithNL = v2SplitLineFragment(frag, longLineParts, lineNum, start, endTarget)
	if err := window.append(line, lineNum, mimeType); err != nil {
		return nil, false, err
	}
	return line, endedWithNL, nil
}

// v2BufferFullFragment handles one buffer-sized fragment of a line longer
// than the pooled reader during a ranged read: NUL bytes anywhere fail the
// read, the fragment joins the selected line's accumulation, and the growing
// selected bytes are checked against the output budget.
func v2BufferFullFragment(
	window *v2LineWindow,
	longLineParts *[]byte,
	frag []byte,
	lineNum, start, endTarget int,
	mimeType string,
) error {
	if v2FragmentHasNUL(frag) {
		return notTextFileErr(mimeType)
	}
	*longLineParts = v2BufferLongFragment(*longLineParts, frag, lineNum, start, endTarget)
	if v2LineInRange(lineNum, start, endTarget) {
		if attempted, exceeded := window.overBudget(*longLineParts); exceeded {
			return window.sizeErr(attempted)
		}
	}
	return nil
}

// newV2LineWindow builds the capture window for one ranged read, carrying the
// set's output size cap.
func (f *fileToolSet) newV2LineWindow(start, endTarget int) (*v2LineWindow, error) {
	var maxSize int64
	hasMaxSize := f != nil
	if f != nil {
		maxSize = f.maxFileSize
	}
	return &v2LineWindow{
		start:      start,
		endTarget:  endTarget,
		hasMaxSize: hasMaxSize,
		maxSize:    maxSize,
	}, nil
}

// v2ReadOutcome classifies a ReadSlice error after a fragment was consumed:
// EOF stops the scan cleanly, any other error surfaces wrapped, and a nil
// error continues the loop.
func v2ReadOutcome(readErr error) (stop bool, err error) {
	if readErr == nil {
		return false, nil
	}
	if readErr == io.EOF {
		return true, nil
	}
	return true, fmt.Errorf("reading file: %w", readErr)
}

// v2FragmentHasNUL reports whether a scanned fragment contains a binary NUL
// byte.
func v2FragmentHasNUL(frag []byte) bool {
	return bytes.IndexByte(frag, 0) >= 0
}

// v2NoMatchResult is the empty result a binary (NUL-containing) file gets from
// content search: no matches, and earlier matches discarded.
func v2NoMatchResult(relPath string) *fileMatch {
	return &fileMatch{FilePath: relPath, Matches: []*lineMatch{}}
}

// v2StripLineFragment strips the trailing newline of a ReadSlice fragment and
// joins it with any buffered long-line parts.
func v2StripLineFragment(frag, longLineParts []byte) (line []byte, endedWithNL bool) {
	endedWithNL = len(frag) > 0 && frag[len(frag)-1] == '\n'
	line = frag
	if endedWithNL {
		line = frag[:len(frag)-1]
	}
	if len(longLineParts) == 0 {
		return line, endedWithNL
	}
	return append(longLineParts, line...), endedWithNL
}

// v2SniffSkipBinary peeks the first bytes of br and returns a no-match result
// when they contain a NUL byte (a binary file). A nil match with nil error
// means the scan should proceed.
func v2SniffSkipBinary(br *bufio.Reader, relPath string) (*fileMatch, error) {
	sniff, sniffErr := br.Peek(512)
	if sniffErr != nil && sniffErr != io.EOF && sniffErr != bufio.ErrBufferFull {
		return nil, sniffErr
	}
	if bytes.IndexByte(sniff, 0) >= 0 {
		return &fileMatch{FilePath: relPath, Matches: []*lineMatch{}}, nil
	}
	return nil, nil
}

// v2EmptyFileMatch builds the result of scanning a zero-byte file: a regex
// matching the empty string matches the (single, empty) line 1.
func v2EmptyFileMatch(relPath string, re *regexp.Regexp) *fileMatch {
	out := &fileMatch{
		FilePath: relPath,
		Matches:  []*lineMatch{},
	}
	if re.Match(nil) {
		out.Matches = append(out.Matches, &lineMatch{
			LineNumber:  1,
			LineContent: "",
		})
		out.Message = fmt.Sprintf("Found 1 matches in file '%s'", relPath)
	}
	return out
}

// v2PeekSniff peeks the pooled reader's first bytes and rejects a prefix that
// detects as a non-text MIME type or contains a NUL byte, returning the
// detected MIME string so later errors preserve the initial prefix diagnostic.
func v2PeekSniff(br *bufio.Reader) (string, error) {
	sniff, sniffErr := br.Peek(512)
	if sniffErr != nil && sniffErr != io.EOF && sniffErr != bufio.ErrBufferFull {
		return "", fmt.Errorf("reading file: %w", sniffErr)
	}
	return v2CheckSniffedText(sniff)
}

// v2SearchPreamble applies the per-file gates that decide a content search
// before any line is read: directories and over-cap files yield an empty
// result, zero-byte files yield the empty-line match, and everything else
// proceeds. skip reports the search is finished (match carries its result).
func (f *fileToolSet) v2SearchPreamble(
	file *os.File,
	relPath string,
	re *regexp.Regexp,
) (skip bool, match *fileMatch, err error) {
	info, err := file.Stat()
	if err != nil {
		return false, nil, err
	}
	if info.IsDir() || (f != nil && info.Size() > f.maxFileSize) {
		return true, v2NoMatchResult(relPath), nil
	}
	if info.Size() == 0 {
		return true, v2EmptyFileMatch(relPath, re), nil
	}
	return false, nil, nil
}

// v2MatchCollector counts regex matches across a streaming file scan and
// keeps at most maxMatches of them (0 means unbounded).
type v2MatchCollector struct {
	re             *regexp.Regexp
	maxMatches     int
	matches        []*lineMatch
	totalMatches   int
	litPrefixBytes []byte
}

// newV2MatchCollector prepares the LiteralPrefix prefilter of re so
// non-matching lines skip the full regex entirely.
func newV2MatchCollector(re *regexp.Regexp, maxMatches int) *v2MatchCollector {
	litPrefix, _ := re.LiteralPrefix()
	c := &v2MatchCollector{
		re:         re,
		maxMatches: maxMatches,
	}
	if len(litPrefix) > 0 {
		c.litPrefixBytes = []byte(litPrefix)
	}
	return c
}

// check tests one line against the regex, counting every match and keeping
// the line string only for the first maxMatches matches.
func (c *v2MatchCollector) check(line []byte, lineNum int) {
	if len(c.litPrefixBytes) > 0 && !bytes.Contains(line, c.litPrefixBytes) {
		return
	}
	if c.re.Match(line) {
		c.record(line, lineNum)
	}
}

func (c *v2MatchCollector) record(line []byte, lineNum int) {
	c.totalMatches++
	if c.maxMatches <= 0 || len(c.matches) < c.maxMatches {
		c.matches = append(c.matches, &lineMatch{
			LineNumber:  lineNum,
			LineContent: string(line),
		})
	}
}

// fileMatch assembles the scan result, including the truncation note when
// more matches were found than kept.
func (c *v2MatchCollector) fileMatch(relPath string) *fileMatch {
	if c.totalMatches == 0 {
		return &fileMatch{FilePath: relPath, Matches: []*lineMatch{}}
	}
	out := &fileMatch{
		FilePath: relPath,
		Matches:  c.matches,
	}
	if c.maxMatches > 0 && c.totalMatches > c.maxMatches {
		out.Message = fmt.Sprintf(
			"Found %d matches in file '%s' (showing first %d; refine content_pattern for more specific matches)",
			c.totalMatches,
			relPath,
			c.maxMatches,
		)
		return out
	}
	out.Message = fmt.Sprintf(
		"Found %d matches in file '%s'",
		c.totalMatches,
		relPath,
	)
	return out
}
