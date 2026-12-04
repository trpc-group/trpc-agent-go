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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
