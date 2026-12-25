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
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/codeexecutor"
	"trpc.group/trpc-go/trpc-agent-go/internal/toolcache"
)

func TestV2_ParityWithV1_ReadSearchAndGlob(t *testing.T) {
	tempDir := t.TempDir()
	populateBenchmarkWorkspace(t, tempDir, 40, 20)

	tsV1, err := NewToolSet(WithBaseDir(tempDir), WithEngineV2(false))
	require.NoError(t, err)
	fV1 := tsV1.(*fileToolSet)

	tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
	require.NoError(t, err)
	fV2 := tsV2.(*fileToolSet)

	ctx := context.Background()

	// 1. Parity on unranged read_file (default 100-line cap on 2,400-line log).
	readReq := &readFileRequest{FileName: "cluster_events.log"}
	r1, err1 := fV1.readFile(ctx, readReq)
	r2, err2 := fV2.readFile(ctx, readReq)
	require.NoError(t, err1)
	require.NoError(t, err2)
	assert.Equal(t, r1.Contents, r2.Contents)
	assert.Equal(t, r1.Message, r2.Message)

	// 2. Parity on ranged read_file (mid-file slice).
	start := 500
	num := 50
	rangedReq := &readFileRequest{
		FileName:  "cluster_events.log",
		StartLine: &start,
		NumLines:  &num,
	}
	r1, err1 = fV1.readFile(ctx, rangedReq)
	r2, err2 = fV2.readFile(ctx, rangedReq)
	require.NoError(t, err1)
	require.NoError(t, err2)
	assert.Equal(t, r1.Contents, r2.Contents)
	assert.Equal(t, r1.Message, r2.Message)

	// 3. Parity on search_file (**/*.go, skipping .git).
	sfReq := &searchFileRequest{
		Pattern:       "**/*.go",
		CaseSensitive: true,
	}
	sf1, err1 := fV1.searchFile(ctx, sfReq)
	sf2, err2 := fV2.searchFile(ctx, sfReq)
	require.NoError(t, err1)
	require.NoError(t, err2)
	slices.Sort(sf1.Files)
	slices.Sort(sf2.Files)
	assert.Equal(t, sf1.Files, sf2.Files)
	assert.Equal(t, sf1.Folders, sf2.Folders)

	// 4. Parity on search_content across the workspace.
	scReq := &searchContentRequest{
		FilePattern:          "**/*",
		ContentPattern:       "ERR_PG_POOL_EXHAUSTED|HandlerTarget42",
		FileCaseSensitive:    false,
		ContentCaseSensitive: true,
	}
	sc1, err1 := fV1.searchContent(ctx, scReq)
	sc2, err2 := fV2.searchContent(ctx, scReq)
	require.NoError(t, err1)
	require.NoError(t, err2)
	sortFileMatches(sc1.FileMatches)
	sortFileMatches(sc2.FileMatches)
	assert.Equal(t, sc1.FileMatches, sc2.FileMatches)
}

func TestV2_ReadFile_StreamingRangedReadBeyondMaxFileSize(t *testing.T) {
	tempDir := t.TempDir()
	// Create a 1.5 MB log file (exceeds default 1 MB maxFileSize).
	var sb strings.Builder
	for i := 1; i <= 15000; i++ {
		fmt.Fprintf(&sb, "2026-12-03T10:00:00Z line=%05d service=checkout-api payload=%s\n", i, strings.Repeat("x", 60))
	}
	largePath := filepath.Join(tempDir, "huge.log")
	require.NoError(t, os.WriteFile(largePath, []byte(sb.String()), 0644))

	tsV1, err := NewToolSet(WithBaseDir(tempDir), WithEngineV2(false))
	require.NoError(t, err)
	fV1 := tsV1.(*fileToolSet)

	tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
	require.NoError(t, err)
	fV2 := tsV2.(*fileToolSet)

	start := 1000
	num := 25
	req := &readFileRequest{
		FileName:  "huge.log",
		StartLine: &start,
		NumLines:  &num,
	}

	// v1 rejects any file > 1 MB even when a 25-line slice is requested.
	_, errV1 := fV1.readFile(context.Background(), req)
	require.Error(t, errV1)
	assert.Contains(t, errV1.Error(), "file is too large")

	// v2 streams the 25-line slice from the 1.5 MB file without loading the full file.
	rspV2, errV2 := fV2.readFile(context.Background(), req)
	require.NoError(t, errV2)
	assert.Contains(t, rspV2.Contents, "line=01000")
	assert.Contains(t, rspV2.Contents, "line=01024")
	assert.Contains(t, rspV2.Message, "start line: 1000, end line: 1024, total lines: 15001")
}

func TestV2_EdgeCases_LongLines_TrailingNewline_BinaryAndUTF8(t *testing.T) {
	tempDir := t.TempDir()

	// 1. Trailing newline parity ("a\nb\n" => 3 lines).
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "trailing.txt"), []byte("a\nb\n"), 0644))
	// 2. Long line > 64 KB (buffer boundary test).
	longLine := "PREFIX_" + strings.Repeat("A", 80*1024) + "_SUFFIX"
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "long.txt"), []byte("line1\n"+longLine+"\nline3"), 0644))
	// 3. Invalid UTF-8 repair.
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "badutf8.txt"), []byte("hello\xffworld\nsecond"), 0644))

	tsV1, err := NewToolSet(WithBaseDir(tempDir), WithEngineV2(false))
	require.NoError(t, err)
	fV1 := tsV1.(*fileToolSet)

	tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
	require.NoError(t, err)
	fV2 := tsV2.(*fileToolSet)

	ctx := context.Background()
	for _, name := range []string{"trailing.txt", "long.txt", "badutf8.txt"} {
		req := &readFileRequest{FileName: name}
		r1, err1 := fV1.readFile(ctx, req)
		r2, err2 := fV2.readFile(ctx, req)
		require.NoError(t, err1, name)
		require.NoError(t, err2, name)
		assert.Equal(t, r1.Contents, r2.Contents, name)
		assert.Equal(t, r1.Message, r2.Message, name)
	}

	// Search content on > 64 KB long line.
	scReq := &searchContentRequest{
		FilePattern:          "long.txt",
		ContentPattern:       "_SUFFIX",
		FileCaseSensitive:    true,
		ContentCaseSensitive: true,
	}
	sc1, err1 := fV1.searchContent(ctx, scReq)
	sc2, err2 := fV2.searchContent(ctx, scReq)
	require.NoError(t, err1)
	require.NoError(t, err2)
	assert.Equal(t, sc1.FileMatches, sc2.FileMatches)
}

func sortFileMatches(matches []*fileMatch) {
	slices.SortFunc(matches, func(a, b *fileMatch) int {
		return strings.Compare(a.FilePath, b.FilePath)
	})
}

func populateBenchmarkWorkspace(tb testing.TB, dir string, numSourceFiles int, numGitObjects int) {
	tb.Helper()
	// 1. Create a ~935 KB (6,000-line) noisy microservice log file (< 1 MB defaultMaxFileSize).
	var logBuilder strings.Builder
	for i := 1; i <= 6000; i++ {
		if i%600 == 0 {
			fmt.Fprintf(
				&logBuilder,
				"2026-12-03T10:00:00Z level=FATAL service=checkout-api request_id=req-9941-%04d error_code=ERR_PG_POOL_EXHAUSTED msg=\"database connection pool exhausted after 5000ms wait\"\n",
				i,
			)
		} else {
			fmt.Fprintf(
				&logBuilder,
				"2026-12-03T10:00:00Z level=INFO service=catalog-svc request_id=req-%05d status=200 latency_ms=14 detail=\"routine payload chunk_id=%d replica=us-east-1a\"\n",
				i,
				i,
			)
		}
	}
	require.NoError(tb, os.WriteFile(filepath.Join(dir, "cluster_events.log"), []byte(logBuilder.String()), 0644))

	// 2. Create nested Go source packages.
	for i := 0; i < numSourceFiles; i++ {
		pkgDir := filepath.Join(dir, fmt.Sprintf("pkg/module_%02d/sub_%02d", i/10, i%10))
		require.NoError(tb, os.MkdirAll(pkgDir, 0755))
		var src strings.Builder
		src.WriteString("package sub\n\n")
		for line := 1; line <= 120; line++ {
			if i == 42 && line == 60 {
				src.WriteString("// HandlerTarget42 marks the target symbol we search for.\n")
			} else {
				fmt.Fprintf(&src, "func helper_%d_%d() int { return %d }\n", i, line, line)
			}
		}
		require.NoError(tb, os.WriteFile(filepath.Join(pkgDir, fmt.Sprintf("service_%03d.go", i)), []byte(src.String()), 0644))
	}

	// 3. Create a realistic .git/objects directory with loose object files + binary asset.
	for i := 0; i < numGitObjects; i++ {
		gitObjDir := filepath.Join(dir, ".git", "objects", fmt.Sprintf("%02x", i%256))
		require.NoError(tb, os.MkdirAll(gitObjDir, 0755))
		require.NoError(tb, os.WriteFile(
			filepath.Join(gitObjDir, fmt.Sprintf("deadbeef%04d", i)),
			[]byte("blob 128\x00binary git object payload that should never be walked"),
			0644,
		))
	}
	require.NoError(tb, os.WriteFile(filepath.Join(dir, "binary.bin"), []byte("ELF\x00\x01\x02ERR_PG_POOL_EXHAUSTED"), 0644))
}

func BenchmarkReadFile_950KBLog_V1_vs_V2(b *testing.B) {
	tempDir := b.TempDir()
	populateBenchmarkWorkspace(b, tempDir, 5, 5)

	tsV1, err := NewToolSet(WithBaseDir(tempDir), WithEngineV2(false))
	require.NoError(b, err)
	fV1 := tsV1.(*fileToolSet)

	tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
	require.NoError(b, err)
	fV2 := tsV2.(*fileToolSet)

	ctx := context.Background()
	start := 4500
	num := 100
	req := &readFileRequest{
		FileName:  "cluster_events.log",
		StartLine: &start,
		NumLines:  &num,
	}

	b.Run("V1_ReadFile_FullSplit", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rsp, err := fV1.readFile(ctx, req)
			if err != nil || len(rsp.Contents) == 0 {
				b.Fatalf("unexpected error: %v", err)
			}
		}
	})

	b.Run("V2_StreamingPooledBufio", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rsp, err := fV2.readFile(ctx, req)
			if err != nil || len(rsp.Contents) == 0 {
				b.Fatalf("unexpected error: %v", err)
			}
		}
	})
}

func BenchmarkSearchContent_950KBLog_V1_vs_V2(b *testing.B) {
	tempDir := b.TempDir()
	populateBenchmarkWorkspace(b, tempDir, 5, 5)

	tsV1, err := NewToolSet(WithBaseDir(tempDir), WithEngineV2(false))
	require.NoError(b, err)
	fV1 := tsV1.(*fileToolSet)

	tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
	require.NoError(b, err)
	fV2 := tsV2.(*fileToolSet)

	ctx := context.Background()
	req := &searchContentRequest{
		FilePattern:          "*.log",
		ContentPattern:       "ERR_PG_POOL_EXHAUSTED",
		FileCaseSensitive:    true,
		ContentCaseSensitive: true,
	}

	b.Run("V1_ReadFile_StringSplit", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rsp, err := fV1.searchContent(ctx, req)
			if err != nil || len(rsp.FileMatches) != 1 {
				b.Fatalf("unexpected result: err=%v matches=%d", err, len(rsp.FileMatches))
			}
		}
	})

	b.Run("V2_StreamingByteRegex", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rsp, err := fV2.searchContent(ctx, req)
			if err != nil || len(rsp.FileMatches) != 1 {
				b.Fatalf("unexpected result: err=%v matches=%d", err, len(rsp.FileMatches))
			}
		}
	})
}

func BenchmarkSearchContent_MonorepoWithGit_V1_vs_V2(b *testing.B) {
	tempDir := b.TempDir()
	populateBenchmarkWorkspace(b, tempDir, 300, 600)

	tsV1, err := NewToolSet(WithBaseDir(tempDir), WithEngineV2(false))
	require.NoError(b, err)
	fV1 := tsV1.(*fileToolSet)

	tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
	require.NoError(b, err)
	fV2 := tsV2.(*fileToolSet)

	ctx := context.Background()
	req := &searchContentRequest{
		FilePattern:          "**/*.go",
		ContentPattern:       "HandlerTarget42",
		FileCaseSensitive:    true,
		ContentCaseSensitive: true,
	}

	b.Run("V1_Doublestar_ReadFile_Split", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rsp, err := fV1.searchContent(ctx, req)
			if err != nil || len(rsp.FileMatches) != 1 {
				b.Fatalf("unexpected result: err=%v matches=%d", err, len(rsp.FileMatches))
			}
		}
	})

	b.Run("V2_Fastwalk_StreamingByteRegex", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rsp, err := fV2.searchContent(ctx, req)
			if err != nil || len(rsp.FileMatches) != 1 {
				b.Fatalf("unexpected result: err=%v matches=%d", err, len(rsp.FileMatches))
			}
		}
	})
}

func BenchmarkSearchFile_MonorepoWithGit_V1_vs_V2(b *testing.B) {
	tempDir := b.TempDir()
	populateBenchmarkWorkspace(b, tempDir, 300, 600)

	tsV1, err := NewToolSet(WithBaseDir(tempDir), WithEngineV2(false))
	require.NoError(b, err)
	fV1 := tsV1.(*fileToolSet)

	tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
	require.NoError(b, err)
	fV2 := tsV2.(*fileToolSet)

	ctx := context.Background()
	req := &searchFileRequest{
		Pattern:       "**/*",
		CaseSensitive: true,
	}

	b.Run("V1_Doublestar_PostFilterGit_ExtraStat", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rsp, err := fV1.searchFile(ctx, req)
			if err != nil || len(rsp.Files) == 0 {
				b.Fatalf("unexpected result: err=%v", err)
			}
		}
	})

	b.Run("V2_Fastwalk_SkipGit_DirentType", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rsp, err := fV2.searchFile(ctx, req)
			if err != nil || len(rsp.Files) == 0 {
				b.Fatalf("unexpected result: err=%v", err)
			}
		}
	})
}

func TestV2_ReviewFixes(t *testing.T) {
	ctx := context.Background()

	t.Run("nested git dir excluded from v1 glob and v2 walk", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(tempDir, "project", ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "project", ".git", "config"), []byte("x"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(tempDir, "project", "git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "project", "git", "keep.txt"), []byte("y"), 0o644))

		tsV1, err := NewToolSet(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV1 := tsV1.(*fileToolSet)
		sf1, err := fV1.searchFile(ctx, &searchFileRequest{Pattern: "**/*"})
		require.NoError(t, err)
		for _, dir := range sf1.Folders {
			assert.NotContains(t, dir, ".git", "nested .git directory must not be returned")
		}

		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		sf2, err := fV2.searchFile(ctx, &searchFileRequest{Pattern: "**/*"})
		require.NoError(t, err)
		for _, dir := range sf2.Folders {
			assert.NotContains(t, dir, ".git", "nested .git directory must not be returned")
		}
		assert.NotEmpty(t, sf2.Files, "project/git/keep.txt must still be found")
	})

	t.Run("max matches applies to cached and ref content sources", func(t *testing.T) {
		// The bounded helper caps every source that builds matches through
		// searchTextContent, not just the disk scan.
		tempDir := t.TempDir()
		tsV2, err := NewToolSetV2(WithBaseDir(tempDir), WithMaxMatchesPerFile(2))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		content := "needle line\n" + strings.Repeat("other\n", 3) + "needle line\nneedle line\n"
		match := searchTextContent("cached.txt", content, regexp.MustCompile(`needle`))
		bounded := fV2.boundedFileMatch(match)
		require.Len(t, bounded.Matches, 2)
		assert.Contains(t, bounded.Message, "showing first 2")
	})

	t.Run("directory symlink traversal parity", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(tempDir, "real"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "real", "x.go"), []byte("package real"), 0o644))
		require.NoError(t, os.Symlink(filepath.Join(tempDir, "real"), filepath.Join(tempDir, "alias")))

		tsV1, err := NewToolSet(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV1 := tsV1.(*fileToolSet)
		sf1, err := fV1.searchFile(ctx, &searchFileRequest{Pattern: "alias/**/*.go", CaseSensitive: true})
		require.NoError(t, err)
		require.NotEmpty(t, sf1.Files, "v1 finds aliased file through dir symlink")

		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		sf2, err := fV2.searchFile(ctx, &searchFileRequest{Pattern: "alias/**/*.go", CaseSensitive: true})
		require.NoError(t, err)
		assert.Equal(t, sf1.Files, sf2.Files, "v2 must traverse directory symlinks like v1")
	})

	t.Run("broken symlink skipped by both engines", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "real.txt"), []byte("x"), 0o644))
		require.NoError(t, os.Symlink(filepath.Join(tempDir, "missing"), filepath.Join(tempDir, "broken.txt")))

		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		sf2, err := fV2.searchFile(ctx, &searchFileRequest{Pattern: "*.txt"})
		require.NoError(t, err)
		assert.NotContains(t, sf2.Files, "broken.txt", "broken symlink must be skipped")
	})

	t.Run("huge num_lines reads through EOF instead of wrapping", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "three.txt"), []byte("one\ntwo\nthree\n"), 0o644))
		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		rsp, err := fV2.readFile(ctx, &readFileRequest{
			FileName:  "three.txt",
			StartLine: intPtr(2),
			NumLines:  intPtr(math.MaxInt),
		})
		require.NoError(t, err)
		assert.Equal(t, "two\nthree\n", rsp.Contents)
		assert.Contains(t, rsp.Message, "end line: 4")
	})

	t.Run("NUL after the requested window still rejects the read", func(t *testing.T) {
		tempDir := t.TempDir()
		content := strings.Repeat("a", 600) + "\n" + "with\x00nul\n"
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "lateNul.txt"), []byte(content), 0o644))
		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		one := 1
		rsp, err := fV2.readFile(ctx, &readFileRequest{
			FileName:  "lateNul.txt",
			StartLine: intPtr(1),
			NumLines:  &one,
		})
		require.Error(t, err, "binary file must be rejected even when the NUL is outside the window")
		require.Contains(t, rsp.Message, "text file")
	})

	t.Run("sniffed MIME type survives reader buffer refill before late NUL", func(t *testing.T) {
		tempDir := t.TempDir()
		// Fill exactly one 64 KiB reader buffer with plain ASCII ending in '\n',
		// followed immediately by a PNG signature + NUL so the refilled buffer
		// starts with PNG bytes (which would re-sniff as image/png).
		pngTail := "\x89PNG\r\n\x1a\n\x00\n"
		require.Equal(t, "image/png", http.DetectContentType([]byte(pngTail)))
		content := strings.Repeat("a", v2StreamBufferSize-1) + "\n" + pngTail
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "refillNul.txt"), []byte(content), 0o644))
		tsV2, err := NewToolSetV2(WithBaseDir(tempDir), WithMaxFileSize(256*1024))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		rsp, err := fV2.readFile(ctx, &readFileRequest{
			FileName:  "refillNul.txt",
			StartLine: intPtr(1),
			NumLines:  intPtr(1),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "text/plain")
		assert.NotContains(t, err.Error(), "image/png")
		assert.Contains(t, rsp.Message, "text/plain")
	})

	t.Run("NUL after early content-search matches discards the file in V1 and V2", func(t *testing.T) {
		tempDir := t.TempDir()
		content := strings.Repeat("a", 600) + "\nneedle\nwith\x00nul\n"
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "lateNulNeedle.txt"), []byte(content), 0o644))

		tsV1, err := NewToolSet(WithBaseDir(tempDir), WithEngineV2(false))
		require.NoError(t, err)
		fV1 := tsV1.(*fileToolSet)
		scV1, err := fV1.searchContent(ctx, &searchContentRequest{
			FilePattern:       "lateNulNeedle.txt",
			ContentPattern:    "needle",
			FileCaseSensitive: true,
		})
		require.NoError(t, err)
		assert.Empty(t, scV1.FileMatches, "v1 must discard files containing a NUL beyond byte 512")

		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		scV2, err := fV2.searchContent(ctx, &searchContentRequest{
			FilePattern:       "lateNulNeedle.txt",
			ContentPattern:    "needle",
			FileCaseSensitive: true,
		})
		require.NoError(t, err)
		assert.Empty(t, scV2.FileMatches, "v2 must discard files containing a NUL beyond byte 512")
	})

	t.Run("in-memory content search skips NUL-containing files", func(t *testing.T) {
		inv := agent.NewInvocation()
		toolcache.StoreSkillRunOutputFiles(inv, []codeexecutor.File{
			{Name: "nul.txt", Content: "needle\nwith\x00nul\n", MIMEType: "text/plain"},
			{Name: "clean.txt", Content: "needle\nok\n", MIMEType: "text/plain"},
		})
		invCtx := agent.NewInvocationContext(context.Background(), inv)

		for _, v2 := range []bool{false, true} {
			ts, err := NewToolSet(WithBaseDir(t.TempDir()), WithEngineV2(v2))
			require.NoError(t, err)
			f := ts.(*fileToolSet)

			refRes, err := f.searchContent(invCtx, &searchContentRequest{
				FilePattern:    "workspace://nul.txt",
				ContentPattern: "needle",
			})
			require.NoError(t, err)
			assert.Empty(t, refRes.FileMatches)

			listRes, err := f.searchContent(invCtx, &searchContentRequest{
				Path:           "workspace://",
				FilePattern:    "*.txt",
				ContentPattern: "needle",
			})
			require.NoError(t, err)
			require.Len(t, listRes.FileMatches, 1)
			assert.Equal(t, "workspace://clean.txt", listRes.FileMatches[0].FilePath)
		}
	})

	t.Run("anchored literal regex still runs full regex match in V2", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(tempDir, "anchors.txt"),
			[]byte("prefix needle suffix\nneedle\n"),
			0o644,
		))
		tsV1, err := NewToolSet(WithBaseDir(tempDir), WithEngineV2(false))
		require.NoError(t, err)
		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)

		req := &searchContentRequest{
			FilePattern:          "anchors.txt",
			ContentPattern:       "^needle$",
			FileCaseSensitive:    true,
			ContentCaseSensitive: true,
		}
		scV1, err := tsV1.(*fileToolSet).searchContent(ctx, req)
		require.NoError(t, err)
		scV2, err := tsV2.(*fileToolSet).searchContent(ctx, req)
		require.NoError(t, err)
		require.Len(t, scV2.FileMatches, 1)
		require.Len(t, scV2.FileMatches[0].Matches, 1)
		assert.Equal(t, 2, scV2.FileMatches[0].Matches[0].LineNumber)
		assert.Equal(t, scV1.FileMatches, scV2.FileMatches)
	})

	t.Run("directory-aware and recursive wildcard patterns match V1 parity", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "leaf"), []byte("needle\n"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(tempDir, "branch"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "branch", "y.go"), []byte("needle\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "branch", "branch"), []byte("needle\n"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(tempDir, "src", "sub"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "src", "a.go"), []byte("needle\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "src", "sub", "b.go"), []byte("needle\n"), 0o644))

		tsV1, err := NewToolSet(WithBaseDir(tempDir), WithEngineV2(false))
		require.NoError(t, err)
		fV1 := tsV1.(*fileToolSet)

		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)

		patterns := []string{
			"leaf/**",
			"branch/**",
			"{leaf/**,branch/**}",
			"{leaf/**,src/a.go}",
			"{*/,*.go}",
			"**/**",
			"**/branch/**",
			"*/",
			"src/*/",
			"**/",
		}
		for _, pat := range patterns {
			sfV1, err := fV1.searchFile(ctx, &searchFileRequest{Pattern: pat, CaseSensitive: true})
			require.NoError(t, err, "v1 searchFile(%q)", pat)
			sfV2, err := fV2.searchFile(ctx, &searchFileRequest{Pattern: pat, CaseSensitive: true})
			require.NoError(t, err, "v2 searchFile(%q)", pat)
			slices.Sort(sfV1.Files)
			slices.Sort(sfV2.Files)
			slices.Sort(sfV1.Folders)
			slices.Sort(sfV2.Folders)
			if pat == "**/**" {
				// doublestar.Glob visits nested "**" segments multiple times without deduplicating.
				sfV1.Files = slices.Compact(sfV1.Files)
				sfV1.Folders = slices.Compact(sfV1.Folders)
			}
			assert.Equal(t, sfV1.Files, sfV2.Files, "files parity for pattern %q", pat)
			assert.Equal(t, sfV1.Folders, sfV2.Folders, "folders parity for pattern %q", pat)

			scV1, err := fV1.searchContent(ctx, &searchContentRequest{
				FilePattern:          pat,
				ContentPattern:       "needle",
				FileCaseSensitive:    true,
				ContentCaseSensitive: true,
			})
			require.NoError(t, err, "v1 searchContent(%q)", pat)
			scV2, err := fV2.searchContent(ctx, &searchContentRequest{
				FilePattern:          pat,
				ContentPattern:       "needle",
				FileCaseSensitive:    true,
				ContentCaseSensitive: true,
			})
			require.NoError(t, err, "v2 searchContent(%q)", pat)
			pathsV1 := make([]string, len(scV1.FileMatches))
			for i, m := range scV1.FileMatches {
				pathsV1[i] = m.FilePath
			}
			pathsV2 := make([]string, len(scV2.FileMatches))
			for i, m := range scV2.FileMatches {
				pathsV2[i] = m.FilePath
			}
			slices.Sort(pathsV1)
			slices.Sort(pathsV2)
			if pat == "**/**" {
				pathsV1 = slices.Compact(pathsV1)
			}
			assert.Equal(t, pathsV1, pathsV2, "content search parity for pattern %q", pat)
		}
	})

	t.Run("ranged read and local content search honour cancellation", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "cancel.txt"), []byte("one\ntwo\n"), 0o644))
		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = fV2.readFile(canceledCtx, &readFileRequest{
			FileName:  "cancel.txt",
			StartLine: intPtr(1),
			NumLines:  intPtr(1),
		})
		require.Error(t, err, "cancelled context must stop the ranged read")

		_, err = fV2.searchContent(canceledCtx, &searchContentRequest{
			FilePattern:    "**/*.txt",
			ContentPattern: "one",
		})
		require.ErrorIs(t, err, context.Canceled, "cancelled context must stop V2 directory content search")

		_, err = fV2.searchContent(canceledCtx, &searchContentRequest{
			Path:           "cancel.txt",
			FilePattern:    "*.txt",
			ContentPattern: "one",
		})
		require.ErrorIs(t, err, context.Canceled, "cancelled context must stop V2 single-file content search")
	})

	t.Run("zero maxFileSize cap enforced on ranged reads and directory content search", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "nonempty.txt"), []byte("\nhello\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "empty.txt"), nil, 0o644))

		tsZero, err := NewToolSetV2(WithBaseDir(tempDir), WithMaxFileSize(0))
		require.NoError(t, err)
		fZero := tsZero.(*fileToolSet)

		// Non-empty ranged selection exceeds the 0-byte cap.
		_, err = fZero.readFile(ctx, &readFileRequest{
			FileName:  "nonempty.txt",
			StartLine: intPtr(2),
			NumLines:  intPtr(1),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "file is too large: 5 > 0")

		// Zero-byte ranged selection (empty line 1) still fits within 0 bytes.
		rspEmptyLine, err := fZero.readFile(ctx, &readFileRequest{
			FileName:  "nonempty.txt",
			StartLine: intPtr(1),
			NumLines:  intPtr(1),
		})
		require.NoError(t, err)
		assert.Empty(t, rspEmptyLine.Contents)

		// Directory content search skips nonempty files under maxFileSize=0 while keeping empty files.
		sc, err := fZero.searchContent(ctx, &searchContentRequest{
			FilePattern:    "*.txt",
			ContentPattern: "^$",
		})
		require.NoError(t, err)
		require.Len(t, sc.FileMatches, 1)
		assert.Equal(t, "empty.txt", sc.FileMatches[0].FilePath)
	})

	t.Run("oversized selected line reports attempted size and streams >64KiB rejection", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "short_over.txt"), []byte(strings.Repeat("x", 300)), 0o644))
		tsShort, err := NewToolSetV2(WithBaseDir(tempDir), WithMaxFileSize(64))
		require.NoError(t, err)
		_, err = tsShort.(*fileToolSet).readFile(ctx, &readFileRequest{
			FileName:  "short_over.txt",
			StartLine: intPtr(1),
			NumLines:  intPtr(1),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "file is too large: 300 > 64")

		// A single line longer than the 64 KiB reader buffer exercises
		// v2BufferFullFragment while streaming and fails before EOF.
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "long_over.txt"), []byte(strings.Repeat("y", 150*1024)), 0o644))
		tsLong, err := NewToolSetV2(WithBaseDir(tempDir), WithMaxFileSize(80*1024))
		require.NoError(t, err)
		_, err = tsLong.(*fileToolSet).readFile(ctx, &readFileRequest{
			FileName:  "long_over.txt",
			StartLine: intPtr(1),
			NumLines:  intPtr(1),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), fmt.Sprintf("file is too large: %d > %d", 128*1024, 80*1024))
	})

	t.Run("unselected >64KiB line after full-budget output does not trigger size error", func(t *testing.T) {
		tempDir := t.TempDir()
		// Line 1 exactly fills the 64-byte maxFileSize; line 2 exceeds the
		// 64 KiB reader buffer and is outside the requested range.
		content := strings.Repeat("a", 64) + "\n" + strings.Repeat("b", 150*1024)
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "exact_then_long.txt"), []byte(content), 0o644))
		tsV2, err := NewToolSetV2(WithBaseDir(tempDir), WithMaxFileSize(64))
		require.NoError(t, err)
		rsp, err := tsV2.(*fileToolSet).readFile(ctx, &readFileRequest{
			FileName:  "exact_then_long.txt",
			StartLine: intPtr(1),
			NumLines:  intPtr(1),
		})
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat("a", 64), rsp.Contents)
		assert.Contains(t, rsp.Message, "total lines: 2")
	})
}

func intPtr(i int) *int { return &i }

func TestV2_MaxMatchesAllContentPaths(t *testing.T) {
	newStoredCtx := func(t *testing.T, entryName string, matchCount int) context.Context {
		t.Helper()
		inv := agent.NewInvocation()
		var b strings.Builder
		for i := 1; i <= matchCount; i++ {
			fmt.Fprintf(&b, "needle %d\n", i)
		}
		toolcache.StoreSkillRunOutputFiles(inv, []codeexecutor.File{
			{Name: ".", Content: "ignored", MIMEType: "text/plain"},
			{Name: entryName, Content: b.String(), MIMEType: "text/plain"},
		})
		return agent.NewInvocationContext(context.Background(), inv)
	}
	req := &searchContentRequest{
		FilePattern:          "workspace://report.txt",
		ContentPattern:       "needle",
		FileCaseSensitive:    true,
		ContentCaseSensitive: true,
	}

	t.Run("workspace single-path search is capped", func(t *testing.T) {
		tsV2, err := NewToolSetV2(WithBaseDir(t.TempDir()), WithMaxMatchesPerFile(2))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		sc, err := fV2.searchContent(newStoredCtx(t, "report.txt", 6), req)
		require.NoError(t, err)
		require.Len(t, sc.FileMatches, 1)
		assert.Len(t, sc.FileMatches[0].Matches, 2)
		assert.Contains(t, sc.FileMatches[0].Message, "Found 6 matches")
		assert.Contains(t, sc.FileMatches[0].Message, "showing first 2")
	})

	t.Run("skill-cache search is capped", func(t *testing.T) {
		// Store reports/report.txt without an entry named "reports", and pass a
		// local Path + FilePattern so fileref.TryRead and searchSinglePath miss
		// and execution reaches searchSkillCache.
		cacheCtx := newStoredCtx(t, "reports/report.txt", 6)
		cacheReq := &searchContentRequest{
			Path:                 "reports",
			FilePattern:          "report.txt",
			ContentPattern:       "needle",
			FileCaseSensitive:    true,
			ContentCaseSensitive: true,
		}
		for _, v2 := range []bool{false, true} {
			ts, err := NewToolSet(WithBaseDir(t.TempDir()), WithEngineV2(v2), WithMaxMatchesPerFile(2))
			require.NoError(t, err)
			sc, err := ts.(*fileToolSet).searchContent(cacheCtx, cacheReq)
			require.NoError(t, err)
			require.Len(t, sc.FileMatches, 1)
			assert.Len(t, sc.FileMatches[0].Matches, 2)
			assert.Contains(t, sc.FileMatches[0].Message, "Found 6 matches")
			assert.Contains(t, sc.FileMatches[0].Message, "showing first 2")
		}
	})

	t.Run("workspace content listing is capped", func(t *testing.T) {
		tsV1, err := NewToolSet(WithBaseDir(t.TempDir()), WithMaxMatchesPerFile(2))
		require.NoError(t, err)
		fV1 := tsV1.(*fileToolSet)
		listReq := &searchContentRequest{
			Path:                 "workspace://",
			FilePattern:          "*.txt",
			ContentPattern:       "needle",
			FileCaseSensitive:    true,
			ContentCaseSensitive: true,
		}
		sc, err := fV1.searchContent(newStoredCtx(t, "report.txt", 6), listReq)
		require.NoError(t, err)
		require.Len(t, sc.FileMatches, 1)
		assert.Equal(t, "workspace://report.txt", sc.FileMatches[0].FilePath)
		assert.Len(t, sc.FileMatches[0].Matches, 2)
		assert.Contains(t, sc.FileMatches[0].Message, "Found 6 matches")
		assert.Contains(t, sc.FileMatches[0].Message, "showing first 2")
	})

	t.Run("zero cap leaves >40 matches unbounded while default caps at 40", func(t *testing.T) {
		ctx50 := newStoredCtx(t, "report.txt", 50)

		tsDefault, err := NewToolSetV2(WithBaseDir(t.TempDir()))
		require.NoError(t, err)
		scDefault, err := tsDefault.(*fileToolSet).searchContent(ctx50, req)
		require.NoError(t, err)
		require.Len(t, scDefault.FileMatches, 1)
		assert.Len(t, scDefault.FileMatches[0].Matches, 40)
		assert.Contains(t, scDefault.FileMatches[0].Message, "Found 50 matches")
		assert.Contains(t, scDefault.FileMatches[0].Message, "showing first 40")

		tsZero, err := NewToolSetV2(WithBaseDir(t.TempDir()), WithMaxMatchesPerFile(0))
		require.NoError(t, err)
		scZero, err := tsZero.(*fileToolSet).searchContent(ctx50, req)
		require.NoError(t, err)
		require.Len(t, scZero.FileMatches, 1)
		assert.Len(t, scZero.FileMatches[0].Matches, 50)
		assert.Contains(t, scZero.FileMatches[0].Message, "Found 50 matches")
		assert.NotContains(t, scZero.FileMatches[0].Message, "showing first")
	})
}

func TestV2_EdgeCasesAndErrorContracts(t *testing.T) {
	ctx := context.Background()
	tempDir := t.TempDir()

	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "empty.txt"), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "utf8bad.txt"), []byte("ok\xffline\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "big.txt"), []byte(strings.Repeat("z", 200)), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(tempDir, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "subdir", "target.txt"), []byte("needle\n"), 0o644))
	require.NoError(t, os.Symlink(filepath.Join(tempDir, "subdir", "target.txt"), filepath.Join(tempDir, "file_link.txt")))
	require.NoError(t, os.Symlink(filepath.Join(tempDir, "subdir"), filepath.Join(tempDir, "subdir", "cycle")))

	tsV2, err := NewToolSetV2(WithBaseDir(tempDir), WithMaxFileSize(100))
	require.NoError(t, err)
	fV2 := tsV2.(*fileToolSet)

	// Empty file read and empty file content search.
	emptyRsp, err := fV2.readFile(ctx, &readFileRequest{FileName: "empty.txt"})
	require.NoError(t, err)
	assert.Empty(t, emptyRsp.Contents)
	assert.Contains(t, emptyRsp.Message, "empty")

	emptySearch, err := fV2.searchContent(ctx, &searchContentRequest{
		FilePattern:    "empty.txt",
		ContentPattern: "^$",
	})
	require.NoError(t, err)
	require.Len(t, emptySearch.FileMatches, 1)
	require.Len(t, emptySearch.FileMatches[0].Matches, 1)

	// Directory, missing file, cache fallback, unranged oversize, invalid UTF-8, and start_line out of range.
	_, err = fV2.readFile(ctx, &readFileRequest{FileName: "subdir"})
	require.Error(t, err)

	_, err = fV2.readFile(ctx, &readFileRequest{FileName: "missing.txt"})
	require.Error(t, err)

	inv := agent.NewInvocation()
	toolcache.StoreSkillRunOutputFiles(inv, []codeexecutor.File{
		{Name: "cached_only.txt", Content: "from cache\n", MIMEType: "text/plain"},
	})
	invCtx := agent.NewInvocationContext(ctx, inv)
	cacheRsp, err := fV2.readFile(invCtx, &readFileRequest{FileName: "cached_only.txt"})
	require.NoError(t, err)
	assert.Equal(t, "from cache\n", cacheRsp.Contents)

	_, err = fV2.readFile(ctx, &readFileRequest{FileName: "big.txt"})
	require.Error(t, err)

	utf8Rsp, err := fV2.readFile(ctx, &readFileRequest{FileName: "utf8bad.txt"})
	require.NoError(t, err)
	assert.Contains(t, utf8Rsp.Message, "invalid UTF-8")

	_, err = fV2.readFile(ctx, &readFileRequest{
		FileName:  "utf8bad.txt",
		StartLine: intPtr(99),
		NumLines:  intPtr(1),
	})
	require.Error(t, err)

	// readMultipleFiles exercises matchFilesV2; symlinks and cycles terminate cleanly.
	multiRsp, err := fV2.readMultipleFiles(ctx, &readMultipleFilesRequest{
		Patterns: []string{"**/*.txt"},
	})
	require.NoError(t, err)
	assert.NotEmpty(t, multiRsp.Files)

	// Single local file path in searchContent and symlink cycle in content search.
	singleSearch, err := fV2.searchContent(ctx, &searchContentRequest{
		Path:           filepath.Join("subdir", "target.txt"),
		FilePattern:    "*.txt",
		ContentPattern: "needle",
	})
	require.NoError(t, err)
	require.Len(t, singleSearch.FileMatches, 1)

	cycleSearch, err := fV2.searchContent(ctx, &searchContentRequest{
		FilePattern:    "**/*.txt",
		ContentPattern: "needle",
	})
	require.NoError(t, err)
	assert.NotEmpty(t, cycleSearch.FileMatches)

	// Invalid glob patterns return errors in both searchFile and searchContent.
	_, err = fV2.searchFile(ctx, &searchFileRequest{Pattern: "[unclosed"})
	require.Error(t, err)
	_, err = fV2.searchContent(ctx, &searchContentRequest{
		FilePattern:    "[unclosed",
		ContentPattern: "needle",
	})
	require.Error(t, err)

	// Binary PNG prefix in readFile, path escape errors, missing path, broken symlink,
	// >64KiB streaming content lines (clean and NUL), disk match cap truncation, and
	// nested/escaped/char-class brace globs.
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "img.png"), []byte("\x89PNG\r\n\x1a\nbody"), 0o644))
	_, err = fV2.readFile(ctx, &readFileRequest{FileName: "img.png"})
	require.Error(t, err)
	_, err = fV2.readFile(ctx, &readFileRequest{FileName: "../escape.txt"})
	require.Error(t, err)

	require.NoError(t, os.Symlink(filepath.Join(tempDir, "missing_target"), filepath.Join(tempDir, "broken_search.txt")))
	_, err = fV2.searchContent(ctx, &searchContentRequest{Path: "missing_dir", FilePattern: "*.txt", ContentPattern: "needle"})
	require.Error(t, err)
	_, err = fV2.searchContent(ctx, &searchContentRequest{Path: "../escape", FilePattern: "*.txt", ContentPattern: "needle"})
	require.Error(t, err)
	_, err = fV2.matchFilesV2(tempDir, "", true)
	require.Error(t, err)

	tsLarge, err := NewToolSetV2(WithBaseDir(tempDir), WithMaxFileSize(512*1024), WithMaxMatchesPerFile(2))
	require.NoError(t, err)
	fLarge := tsLarge.(*fileToolSet)
	require.NoError(t, os.WriteFile(
		filepath.Join(tempDir, "long_search.log"),
		[]byte(strings.Repeat("k", 70*1024)+"needle\nneedle 2\nneedle 3\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(tempDir, "long_nul.log"),
		[]byte(strings.Repeat("m", 70*1024)+"\x00\n"),
		0o644,
	))
	cappedDisk, err := fLarge.searchContent(ctx, &searchContentRequest{
		FilePattern:    "*.log",
		ContentPattern: "needle",
	})
	require.NoError(t, err)
	require.Len(t, cappedDisk.FileMatches, 1)
	assert.Len(t, cappedDisk.FileMatches[0].Matches, 2)
	assert.Contains(t, cappedDisk.FileMatches[0].Message, "showing first 2")

	assert.Equal(t, []string{"a.go", "b.go", "c.go"}, v2ExpandBraces("{a,{b,c}}.go"))
	assert.Equal(t, []string{`\{literal\}.go`}, v2ExpandBraces(`\{literal\}.go`))
	assert.Equal(t, []string{"[{,]x.go", "[{,]y.go"}, v2ExpandBraces("[{,]{x,y}.go"))
	assert.Equal(t, []string{`[a\]b]c\,d.go`, `[a\]b]e.go`}, v2ExpandBraces(`[a\]b]{c\,d,e}.go`))
	assert.False(t, v2MatchGlob("/**", "file.txt", false))
	assert.False(t, v2MatchGlob("///", "subdir", true))
}
