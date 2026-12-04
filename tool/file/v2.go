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
	walkErr := fastwalk.Walk(&conf, cleanRoot, func(fullPath string, d iofs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if fullPath == cleanRoot {
			return nil
		}
		name := d.Name()
		isDir := d.IsDir()
		if isDir && name == ".git" {
			return fastwalk.SkipDir
		}
		if d.Type()&iofs.ModeSymlink != 0 {
			if st, statErr := os.Stat(fullPath); statErr == nil {
				isDir = st.IsDir()
			}
		}

		rel := strings.TrimPrefix(fullPath, rootPrefix)
		if rel == "" || rel == "." || rel == ".." {
			return nil
		}
		slashed := filepath.ToSlash(rel)
		if slashed == ".git" || strings.HasPrefix(slashed, ".git/") || strings.Contains(slashed, "/.git/") {
			if isDir {
				return fastwalk.SkipDir
			}
			return nil
		}

		candidate := slashed
		if !caseSensitive {
			candidate = strings.ToLower(slashed)
		}
		ok, matchErr := doublestar.Match(matchPattern, candidate)
		if matchErr != nil || !ok {
			if isDir && isTopLevelOnly {
				return fastwalk.SkipDir
			}
			return nil
		}

		mu.Lock()
		matches = append(matches, v2MatchedEntry{
			relPath: rel,
			isDir:   isDir,
		})
		mu.Unlock()
		if isDir && isTopLevelOnly {
			return fastwalk.SkipDir
		}
		return nil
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
	if len(sniff) > 0 {
		mimeType := http.DetectContentType(sniff)
		if strings.TrimSpace(mimeType) != "" && !codeexecutor.IsTextMIME(mimeType) {
			return "", 0, 0, 0, notTextFileErr(mimeType)
		}
		if bytes.IndexByte(sniff, 0) >= 0 {
			return "", 0, 0, 0, notTextFileErr(mimeType)
		}
	}

	start := 1
	if req.StartLine != nil {
		start = *req.StartLine
	}
	limit := 0 // 0 means through EOF
	if req.NumLines != nil {
		limit = *req.NumLines
	} else if f != nil && f.maxLinesPerRead > 0 {
		limit = f.maxLinesPerRead
	}
	endTarget := 0
	if limit > 0 {
		endTarget = start + limit - 1
	}

	var (
		builder       strings.Builder
		currentLine   = 1
		capturedEnd   = 0
		endedWithNL   = false
		longLineParts []byte
	)

	appendLine := func(line []byte) error {
		if currentLine >= start && (endTarget == 0 || currentLine <= endTarget) {
			if bytes.IndexByte(line, 0) >= 0 {
				return notTextFileErr(http.DetectContentType(sniff))
			}
			if capturedEnd > 0 {
				builder.WriteByte('\n')
			}
			if f != nil && f.maxFileSize > 0 && int64(builder.Len()+len(line)) > f.maxFileSize {
				return fmt.Errorf(
					"file is too large: %d > %d",
					builder.Len()+len(line),
					f.maxFileSize,
				)
			}
			builder.Write(line)
			capturedEnd = currentLine
		}
		return nil
	}

	for {
		frag, readErr := br.ReadSlice('\n')
		if readErr == bufio.ErrBufferFull {
			if bytes.IndexByte(frag, 0) >= 0 {
				return "", 0, 0, 0, notTextFileErr(http.DetectContentType(sniff))
			}
			if currentLine >= start && (endTarget == 0 || currentLine <= endTarget) {
				longLineParts = append(longLineParts, frag...)
			} else {
				longLineParts = append(longLineParts[:0], byte('x'))
			}
			continue
		}

		if readErr == io.EOF && len(frag) == 0 && len(longLineParts) == 0 {
			break
		}

		hasNL := len(frag) > 0 && frag[len(frag)-1] == '\n'
		lineBytes := frag
		if hasNL {
			lineBytes = frag[:len(frag)-1]
			endedWithNL = true
		} else {
			endedWithNL = false
		}

		if len(longLineParts) > 0 {
			if currentLine >= start && (endTarget == 0 || currentLine <= endTarget) {
				longLineParts = append(longLineParts, lineBytes...)
				lineBytes = longLineParts
			} else {
				lineBytes = nil
			}
			longLineParts = longLineParts[:0]
		}

		if err := appendLine(lineBytes); err != nil {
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
		if err := appendLine(nil); err != nil {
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
	if capturedEnd == 0 {
		capturedEnd = totalLines
	}
	return builder.String(), start, capturedEnd, totalLines, nil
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
	walkErr := fastwalk.Walk(&conf, cleanRoot, func(fullPath string, d iofs.DirEntry, err error) error {
		if err != nil || fullPath == cleanRoot {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || isTopLevelOnly {
				return fastwalk.SkipDir
			}
			return nil
		}
		rel := strings.TrimPrefix(fullPath, rootPrefix)
		if rel == "" || rel == "." || rel == ".." {
			return nil
		}
		slashed := filepath.ToSlash(rel)
		if slashed == ".git" || strings.HasPrefix(slashed, ".git/") || strings.Contains(slashed, "/.git/") {
			return nil
		}

		candidate := slashed
		if !req.FileCaseSensitive {
			candidate = strings.ToLower(slashed)
		}
		ok, matchErr := doublestar.Match(matchPattern, candidate)
		if matchErr != nil || !ok {
			return nil
		}

		relPath := filepath.Join(reqPath, rel)
		match, searchErr := f.searchFileContentStreamingV2(fullPath, relPath, re)
		if searchErr != nil || match == nil || len(match.Matches) == 0 {
			return nil
		}
		mu.Lock()
		fileMatches = append(fileMatches, match)
		mu.Unlock()
		return nil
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
		return out, nil
	}

	br := acquireV2Reader(file)
	defer releaseV2Reader(br)

	// Binary NUL sniff on first <=512 bytes.
	sniff, sniffErr := br.Peek(512)
	if sniffErr != nil && sniffErr != io.EOF && sniffErr != bufio.ErrBufferFull {
		return nil, sniffErr
	}
	if bytes.IndexByte(sniff, 0) >= 0 {
		return &fileMatch{FilePath: relPath, Matches: []*lineMatch{}}, nil
	}

	var (
		matches       []*lineMatch
		totalMatches  = 0
		lineNum       = 1
		endedWithNL   = false
		longLineParts []byte
	)

	litPrefix, litComplete := re.LiteralPrefix()
	var litPrefixBytes []byte
	if len(litPrefix) > 0 {
		litPrefixBytes = []byte(litPrefix)
	}

	checkLine := func(line []byte) {
		if len(litPrefixBytes) > 0 {
			if !bytes.Contains(line, litPrefixBytes) {
				return
			}
			if litComplete {
				totalMatches++
				if maxMatches <= 0 || len(matches) < maxMatches {
					matches = append(matches, &lineMatch{
						LineNumber:  lineNum,
						LineContent: string(line),
					})
				}
				return
			}
		}
		if re.Match(line) {
			totalMatches++
			if maxMatches <= 0 || len(matches) < maxMatches {
				matches = append(matches, &lineMatch{
					LineNumber:  lineNum,
					LineContent: string(line),
				})
			}
		}
	}

	for {
		frag, readErr := br.ReadSlice('\n')
		if readErr == bufio.ErrBufferFull {
			longLineParts = append(longLineParts, frag...)
			continue
		}

		if readErr == io.EOF && len(frag) == 0 && len(longLineParts) == 0 {
			break
		}

		hasNL := len(frag) > 0 && frag[len(frag)-1] == '\n'
		lineBytes := frag
		if hasNL {
			lineBytes = frag[:len(frag)-1]
			endedWithNL = true
		} else {
			endedWithNL = false
		}

		if len(longLineParts) > 0 {
			longLineParts = append(longLineParts, lineBytes...)
			lineBytes = longLineParts
			longLineParts = longLineParts[:0]
		}

		checkLine(lineBytes)

		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return nil, readErr
		}
		lineNum++
	}

	if endedWithNL {
		checkLine(nil)
	}

	if totalMatches == 0 {
		return &fileMatch{FilePath: relPath, Matches: []*lineMatch{}}, nil
	}

	out := &fileMatch{
		FilePath: relPath,
		Matches:  matches,
	}
	if maxMatches > 0 && totalMatches > maxMatches {
		out.Message = fmt.Sprintf(
			"Found %d matches in file '%s' (showing first %d; refine content_pattern for more specific matches)",
			totalMatches,
			relPath,
			maxMatches,
		)
		return out, nil
	}
	out.Message = fmt.Sprintf(
		"Found %d matches in file '%s'",
		totalMatches,
		relPath,
	)
	return out, nil
}
