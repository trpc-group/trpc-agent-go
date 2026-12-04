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
		start, end := v2ReadRange(&readFileRequest{
			StartLine: intPtr(2),
			NumLines:  intPtr(math.MaxInt),
		}, fV2)
		assert.True(t, end > start, "clamped end must stay positive")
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

	t.Run("NUL after early content-search matches discards the file", func(t *testing.T) {
		tempDir := t.TempDir()
		content := strings.Repeat("a", 600) + "\nneedle\nwith\x00nul\n"
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "lateNulNeedle.txt"), []byte(content), 0o644))
		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		sc, err := fV2.searchContent(ctx, &searchContentRequest{
			FilePattern:       "lateNulNeedle.txt",
			ContentPattern:    "needle",
			FileCaseSensitive: true,
		})
		require.NoError(t, err)
		for _, fm := range sc.FileMatches {
			assert.Empty(t, fm.Matches, "a NUL anywhere in the file must discard its matches")
		}
	})

	t.Run("directory-requiring patterns never match regular files", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "leaf"), []byte("x"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(tempDir, "branch"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "branch", "y.go"), []byte("y"), 0o644))

		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		sf, err := fV2.searchFile(ctx, &searchFileRequest{Pattern: "leaf/**"})
		require.NoError(t, err)
		assert.NotContains(t, sf.Files, "leaf", "leaf/** must not match a regular file")

		sfBranch, err := fV2.searchFile(ctx, &searchFileRequest{Pattern: "branch/**"})
		require.NoError(t, err)
		assert.Contains(t, sfBranch.Files, "branch/y.go", "branch/** still matches inside a directory")
	})

	t.Run("ranged read honours cancellation", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "cancel.txt"), []byte("one\ntwo\n"), 0o644))
		tsV2, err := NewToolSetV2(WithBaseDir(tempDir))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = fV2.readFile(ctx, &readFileRequest{
			FileName:  "cancel.txt",
			StartLine: intPtr(1),
			NumLines:  intPtr(1),
		})
		require.Error(t, err, "cancelled context must stop the ranged read")
	})

	t.Run("oversized selected line is rejected while accumulating", func(t *testing.T) {
		tempDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(tempDir, "huge.txt"), []byte(strings.Repeat("x", 300)), 0o644))
		tsV2, err := NewToolSetV2(WithBaseDir(tempDir), WithMaxFileSize(64))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		// A single unbroken 300-byte line exceeds the 64-byte cap mid-stream.
		_, err = fV2.readFile(ctx, &readFileRequest{FileName: "huge.txt", StartLine: intPtr(1), NumLines: intPtr(1)})
		require.Error(t, err, "accumulating a line beyond the cap must fail")
	})
}

func intPtr(i int) *int { return &i }

func TestV2_MaxMatchesAllContentPaths(t *testing.T) {
	// Six matching lines in one stored workspace file; the cap must apply to
	// the skill-run workspace search, the skill-cache single-path search, and
	// the workspace content listing, with the same truncation message as the
	// disk path, and a non-positive cap leaves results unbounded.
	newStoredCtx := func(t *testing.T) context.Context {
		inv := agent.NewInvocation()
		content := "needle 1\nplain\nneedle 2\nneedle 3\nneedle 4\nneedle 5\nneedle 6\n"
		toolcache.StoreSkillRunOutputFiles(inv, []codeexecutor.File{
			{Name: ".", Content: "ignored", MIMEType: "text/plain"},
			{Name: "report.txt", Content: content, MIMEType: "text/plain"},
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
		sc, err := fV2.searchContent(newStoredCtx(t), req)
		require.NoError(t, err)
		require.NotEmpty(t, sc.FileMatches)
		for _, fm := range sc.FileMatches {
			require.LessOrEqual(t, len(fm.Matches), 2, "workspace path result must be capped")
			assert.Contains(t, fm.Message, "showing first 2", "truncation message must match the disk path")
		}
	})

	t.Run("skill-cache search is capped", func(t *testing.T) {
		tsV1, err := NewToolSet(WithBaseDir(t.TempDir()), WithMaxMatchesPerFile(2))
		require.NoError(t, err)
		fV1 := tsV1.(*fileToolSet)
		sc, err := fV1.searchContent(newStoredCtx(t), req)
		require.NoError(t, err)
		require.NotEmpty(t, sc.FileMatches)
		for _, fm := range sc.FileMatches {
			require.LessOrEqual(t, len(fm.Matches), 2, "skill-cache path result must be capped")
			assert.Contains(t, fm.Message, "showing first 2", "truncation message must match the disk path")
		}
	})

	t.Run("workspace content listing is capped", func(t *testing.T) {
		tsV1, err := NewToolSet(WithBaseDir(t.TempDir()), WithMaxMatchesPerFile(2))
		require.NoError(t, err)
		fV1 := tsV1.(*fileToolSet)
		ctx := newStoredCtx(t)
		listReq := &searchContentRequest{
			FilePattern:          "*.txt",
			ContentPattern:       "needle",
			FileCaseSensitive:    true,
			ContentCaseSensitive: true,
		}
		matches := fV1.searchWorkspaceContent(ctx, "", listReq, regexp.MustCompile(`needle`))
		require.NotEmpty(t, matches)
		for _, fm := range matches {
			require.LessOrEqual(t, len(fm.Matches), 2, "workspace listing result must be capped")
			assert.Contains(t, fm.Message, "showing first 2", "truncation message must match the disk path")
		}
	})

	t.Run("zero cap leaves results unbounded", func(t *testing.T) {
		tsV2, err := NewToolSetV2(WithBaseDir(t.TempDir()))
		require.NoError(t, err)
		fV2 := tsV2.(*fileToolSet)
		sc, err := fV2.searchContent(newStoredCtx(t), req)
		require.NoError(t, err)
		require.NotEmpty(t, sc.FileMatches)
		for _, fm := range sc.FileMatches {
			assert.Len(t, fm.Matches, 6, "uncapped result keeps every match")
			assert.Contains(t, fm.Message, "Found 6 matches")
		}
	})
}
