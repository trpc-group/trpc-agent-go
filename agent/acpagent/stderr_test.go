//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acpagent

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProcessStderrLogsCompleteLinesAndFlushesPartialLine(t *testing.T) {
	var lines []string
	writer := newProcessStderr(
		"test-agent",
		testStderrLineSink{lines: &lines},
	)

	n, err := writer.Write([]byte("first\r\nsecond"))
	require.NoError(t, err)
	require.Equal(t, len("first\r\nsecond"), n)
	require.Equal(t, []string{"acpagent: test-agent stderr: first"}, lines)

	writer.Flush()
	require.Equal(t, []string{
		"acpagent: test-agent stderr: first",
		"acpagent: test-agent stderr: second",
	}, lines)
	require.Equal(t, "first\r\nsecond", writer.Tail())
}

func TestProcessStderrForwardsRawChunksWithoutLogging(t *testing.T) {
	var destination bytes.Buffer
	writer := newProcessStderr("test-agent", &destination)

	n, err := writer.Write([]byte("first\n"))
	require.NoError(t, err)
	require.Equal(t, len("first\n"), n)
	_, err = writer.Write([]byte("second"))
	require.NoError(t, err)
	writer.Flush()

	require.Equal(t, "first\nsecond", destination.String())
	require.Equal(t, "first\nsecond", writer.Tail())
}

func TestProcessStderrBoundsTailAndLongPendingLines(t *testing.T) {
	var lines []string
	writer := newProcessStderr(
		"test-agent",
		testStderrLineSink{lines: &lines},
	)
	writer.tail.max = 8

	line := strings.Repeat("x", maxPendingStderrLineBytes+3)
	_, err := writer.Write([]byte(line))
	require.NoError(t, err)
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "[line truncated]")
	require.Len(t, writer.tail.buf, 8)

	writer.Flush()
	require.Len(t, lines, 2)
}

func TestProcessFailureErrorIncludesStderrTail(t *testing.T) {
	process := &processConnection{
		waitErr: fmt.Errorf("exit status 7"),
		stderr: &processStderr{
			tail: stderrTail{max: 64, buf: []byte("fatal: startup failed")},
		},
	}

	err := process.failureError()
	require.Error(t, err)
	require.Contains(t, err.Error(), "process exited")
	require.Contains(t, err.Error(), "fatal: startup failed")
}

func TestPlatformStderrWriterAcceptsArbitraryChunks(t *testing.T) {
	t.Parallel()

	writer := platformStderrWriter{}
	payload := []byte("fallback stderr")
	n, err := writer.Write(payload)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	n, err = writer.Write(nil)
	require.NoError(t, err)
	require.Zero(t, n)
	writer.writeStderrLine("test-agent", "fallback stderr")
}

func TestProcessStderrHandlesNilDestinationAndShortWrites(t *testing.T) {
	t.Parallel()

	var nilWriter *processStderr
	n, err := nilWriter.Write([]byte("ignored"))
	require.NoError(t, err)
	require.Equal(t, len("ignored"), n)
	nilWriter.Flush()
	require.Empty(t, nilWriter.Tail())

	writer := newProcessStderr("test-agent", nil)
	n, err = writer.Write([]byte("retained"))
	require.NoError(t, err)
	require.Equal(t, len("retained"), n)
	require.Equal(t, "retained", writer.Tail())

	short := newProcessStderr("test-agent", shortStderrWriter{})
	n, err = short.Write([]byte("short"))
	require.Equal(t, len("short")-1, n)
	require.ErrorIs(t, err, io.ErrShortWrite)
}

func TestStderrTailHandlesEmptyAndOverflowWrites(t *testing.T) {
	t.Parallel()

	tail := stderrTail{}
	tail.write([]byte("ignored"))
	require.Empty(t, tail.buf)

	tail.max = 4
	tail.write(nil)
	tail.write([]byte("abcdef"))
	require.Equal(t, "cdef", string(tail.buf))
	tail.write([]byte("12"))
	require.Equal(t, "ef12", string(tail.buf))
}

type testStderrLineSink struct {
	lines *[]string
}

func (testStderrLineSink) Write(p []byte) (int, error) {
	return len(p), nil
}

func (w testStderrLineSink) writeStderrLine(name string, line string) {
	*w.lines = append(*w.lines, fmt.Sprintf("acpagent: %s stderr: %s", name, line))
}

type shortStderrWriter struct{}

func (shortStderrWriter) Write(p []byte) (int, error) {
	return len(p) - 1, nil
}
