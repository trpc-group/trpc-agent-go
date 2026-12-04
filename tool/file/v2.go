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
	isTopLevelOnly := !strings.Contains(slashPattern, "/") && !strings.Contains(slashPattern, "**")
	matchPattern := slashPattern
	if !caseSensitive {
		matchPattern = strings.ToLower(slashPattern)
	}
	if _, err := doublestar.Match(matchPattern, "probe"); err != nil {
		return nil, fmt.Errorf(
			"searching files with pattern '%s': %w",
			pattern,
			err,
		)
	}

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
	caseSensitive  bool
	isTopLevelOnly bool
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
		if st, statErr := os.Stat(fullPath); statErr == nil {
			isDir = st.IsDir()
		}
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
	ok, matchErr := doublestar.Match(w.matchPattern, candidate)
	if matchErr != nil || !ok {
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

// isGitPath reports whether a slashed relative path is inside or is a .git
// directory, which file search never descends into.
func isGitPath(slashed string) bool {
	return slashed == ".git" ||
		strings.HasPrefix(slashed, ".git/") ||
		strings.Contains(slashed, "/.git/")
}

// v2CheckSniffedText rejects a sniffed prefix that detects as a non-text
// MIME type or contains a NUL byte, reporting the detected MIME type.
func v2CheckSniffedText(sniff []byte) error {
	if len(sniff) == 0 {
		return nil
	}
	mimeType := http.DetectContentType(sniff)
	if strings.TrimSpace(mimeType) != "" && !codeexecutor.IsTextMIME(mimeType) {
		return notTextFileErr(mimeType)
	}
	if bytes.IndexByte(sniff, 0) >= 0 {
		return notTextFileErr(mimeType)
	}
	return nil
}

// v2LineWindow captures the lines of one start_line/num_lines range from a
// streamSliceFileV2 scan, enforcing the maxFileSize cap on the returned slice.
type v2LineWindow struct {
	start       int
	endTarget   int // 0 means through EOF
	maxSize     int64
	builder     strings.Builder
	capturedEnd int
}

// append captures line if it falls inside the requested range, joining
// captured lines with newlines and enforcing the size cap on the output.
func (w *v2LineWindow) append(line []byte, lineNum int, sniff []byte) error {
	if lineNum < w.start || (w.endTarget != 0 && lineNum > w.endTarget) {
		return nil
	}
	if bytes.IndexByte(line, 0) >= 0 {
		return notTextFileErr(http.DetectContentType(sniff))
	}
	if w.capturedEnd > 0 {
		w.builder.WriteByte('\n')
	}
	if w.maxSize > 0 && int64(w.builder.Len()+len(line)) > w.maxSize {
		return fmt.Errorf(
			"file is too large: %d > %d",
			w.builder.Len()+len(line),
			w.maxSize,
		)
	}
	w.builder.Write(line)
	w.capturedEnd = lineNum
	return nil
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
	sniff, sniffErr := br.Peek(512)
	if sniffErr != nil && sniffErr != io.EOF && sniffErr != bufio.ErrBufferFull {
		return "", 0, 0, 0, fmt.Errorf("reading file: %w", sniffErr)
	}
	if err := v2CheckSniffedText(sniff); err != nil {
		return "", 0, 0, 0, err
	}

	start, endTarget := v2ReadRange(req, f)

	var maxSize int64
	if f != nil {
		maxSize = f.maxFileSize
	}
	window := &v2LineWindow{
		start:     start,
		endTarget: endTarget,
		maxSize:   maxSize,
	}
	currentLine := 1
	endedWithNL := false
	var longLineParts []byte

	for {
		frag, readErr := br.ReadSlice('\n')
		if readErr == bufio.ErrBufferFull {
			if bytes.IndexByte(frag, 0) >= 0 {
				return "", 0, 0, 0, notTextFileErr(http.DetectContentType(sniff))
			}
			longLineParts = v2BufferLongFragment(longLineParts, frag, currentLine, start, endTarget)
			continue
		}

		if readErr == io.EOF && len(frag) == 0 && len(longLineParts) == 0 {
			break
		}

		lineBytes, hasNL := v2SplitLineFragment(frag, longLineParts, currentLine, start, endTarget)
		endedWithNL = hasNL
		longLineParts = longLineParts[:0]

		if err := window.append(lineBytes, currentLine, sniff); err != nil {
			return "", 0, 0, 0, err
		}

		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return "", 0, 0, 0, fmt.Errorf("reading file: %w", readErr)
		}
		currentLine++
	}

	// strings.Split("a\n", "\n") produces ["a", ""] (2 lines). When the file
	// ended with '\n', currentLine was already incremented to the trailing
	// empty line index before hitting EOF.
	totalLines := currentLine
	if endedWithNL {
		if err := window.append(nil, currentLine, sniff); err != nil {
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
		endTarget = start + limit - 1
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
		match, ok := f.searchSingleLocalFileV2(targetPath, reqPath, re)
		if ok {
			return match, nil
		}
		return nil, fmt.Errorf(
			"target path '%s' is a file, not a directory",
			reqPath,
		)
	}

	slashPattern := filepath.ToSlash(req.FilePattern)
	isTopLevelOnly := !strings.Contains(slashPattern, "/") && !strings.Contains(slashPattern, "**")
	matchPattern := slashPattern
	if !req.FileCaseSensitive {
		matchPattern = strings.ToLower(slashPattern)
	}
	if _, err := doublestar.Match(matchPattern, "probe"); err != nil {
		return nil, fmt.Errorf(
			"searching files with pattern '%s': %w",
			req.FilePattern,
			err,
		)
	}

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
		isTopLevelOnly: isTopLevelOnly,
	}
	walkErr := fastwalk.Walk(&conf, cleanRoot, func(fullPath string, d iofs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		match, skip := searcher.visit(fullPath, d)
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
	isTopLevelOnly bool
}

// visit applies the walk rules to one entry: prune .git and, for top-level
// patterns, every subdirectory; match the file pattern; and stream-search
// matching files. skip is the fastwalk directive for the entry; match is
// non-nil only for files that matched and produced results.
func (s *v2ContentSearcher) visit(fullPath string, d iofs.DirEntry) (match *fileMatch, skip error) {
	if fullPath == s.cleanRoot {
		return nil, nil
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
	ok, matchErr := doublestar.Match(s.matchPattern, candidate)
	if matchErr != nil || !ok {
		return nil, nil
	}

	relPath := filepath.Join(s.reqPath, rel)
	result, searchErr := s.f.searchFileContentStreamingV2(fullPath, relPath, s.re)
	if searchErr != nil || result == nil || len(result.Matches) == 0 {
		return nil, nil
	}
	return result, nil
}

func (f *fileToolSet) searchSingleLocalFileV2(
	fullPath string,
	reqPath string,
	re *regexp.Regexp,
) ([]*fileMatch, bool) {
	if strings.TrimSpace(fullPath) == "" || re == nil {
		return nil, false
	}
	st, err := os.Stat(fullPath)
	if err != nil || st.IsDir() {
		return nil, false
	}
	if st.Size() > f.maxFileSize {
		return []*fileMatch{}, true
	}
	match, err := f.searchFileContentStreamingV2(fullPath, reqPath, re)
	if err != nil || match == nil || len(match.Matches) == 0 {
		if err == nil {
			return []*fileMatch{}, true
		}
		return nil, false
	}
	return []*fileMatch{match}, true
}

// searchFileContentStreamingV2 scans a file line-by-line using a pooled 64 KB
// bufio.Reader buffer and matches re against raw []byte slices, allocating Go
// strings on the heap only for lines that actually match the regex.
func (f *fileToolSet) searchFileContentStreamingV2(
	fullPath string,
	relPath string,
	re *regexp.Regexp,
) (*fileMatch, error) {
	file, err := os.Open(fullPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() || (f != nil && f.maxFileSize > 0 && info.Size() > f.maxFileSize) {
		return &fileMatch{FilePath: relPath, Matches: []*lineMatch{}}, nil
	}

	maxMatches := 0
	if f != nil && f.maxMatchesPerFile > 0 {
		maxMatches = f.maxMatchesPerFile
	}

	if info.Size() == 0 {
		return v2EmptyFileMatch(relPath, re), nil
	}

	br := acquireV2Reader(file)
	defer releaseV2Reader(br)

	match, err := v2SniffSkipBinary(br, relPath)
	if match != nil || err != nil {
		return match, err
	}

	collector := newV2MatchCollector(re, maxMatches)
	lineNum := 1
	endedWithNL := false
	var longLineParts []byte

	for {
		frag, readErr := br.ReadSlice('\n')
		if readErr == bufio.ErrBufferFull {
			longLineParts = append(longLineParts, frag...)
			continue
		}

		if readErr == io.EOF && len(frag) == 0 && len(longLineParts) == 0 {
			break
		}

		lineBytes, hasNL := v2StripLineFragment(frag, longLineParts)
		endedWithNL = hasNL
		longLineParts = longLineParts[:0]

		collector.check(lineBytes, lineNum)

		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return nil, readErr
		}
		lineNum++
	}

	if endedWithNL {
		collector.check(nil, lineNum)
	}

	return collector.fileMatch(relPath), nil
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

// v2MatchCollector counts regex matches across a streaming file scan and
// keeps at most maxMatches of them (0 means unbounded).
type v2MatchCollector struct {
	re             *regexp.Regexp
	maxMatches     int
	matches        []*lineMatch
	totalMatches   int
	litPrefixBytes []byte
	litComplete    bool
}

// newV2MatchCollector prepares the LiteralPrefix prefilter of re so
// non-matching lines skip the full regex entirely.
func newV2MatchCollector(re *regexp.Regexp, maxMatches int) *v2MatchCollector {
	litPrefix, litComplete := re.LiteralPrefix()
	c := &v2MatchCollector{
		re:          re,
		maxMatches:  maxMatches,
		litComplete: litComplete,
	}
	if len(litPrefix) > 0 {
		c.litPrefixBytes = []byte(litPrefix)
	}
	return c
}

// check tests one line against the regex, counting every match and keeping
// the line string only for the first maxMatches matches.
func (c *v2MatchCollector) check(line []byte, lineNum int) {
	if len(c.litPrefixBytes) > 0 {
		if !bytes.Contains(line, c.litPrefixBytes) {
			return
		}
		if c.litComplete {
			c.record(line, lineNum)
			return
		}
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
