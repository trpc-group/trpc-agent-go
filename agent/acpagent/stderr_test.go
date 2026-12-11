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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProcessStderrLogsCompleteLinesAndFlushesPartialLine(t *testing.T) {
	var lines []string
	writer := newProcessStderr(
		"test-agent",
		testStderrLineSink{lines: &lines},
		&sync.Mutex{},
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
	writer := newProcessStderr("test-agent", &destination, &sync.Mutex{})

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
		&sync.Mutex{},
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

	lines = nil
	_, err = writer.Write([]byte(line + "\n"))
	require.NoError(t, err)
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "[line truncated]")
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

	writer := newProcessStderr("test-agent", nil, &sync.Mutex{})
	n, err = writer.Write([]byte("retained"))
	require.NoError(t, err)
	require.Equal(t, len("retained"), n)
	require.Equal(t, "retained", writer.Tail())

	short := newProcessStderr("test-agent", shortStderrWriter{}, &sync.Mutex{})
	n, err = short.Write([]byte("short"))
	require.Equal(t, len("short")-1, n)
	require.ErrorIs(t, err, io.ErrShortWrite)
}

func TestProcessStderrDoesNotHoldStateLockDuringDestinationWrite(t *testing.T) {
	t.Parallel()

	destination := newBlockingTestWriter()
	t.Cleanup(destination.release)
	writer := newProcessStderr("test-agent", destination, &sync.Mutex{})
	writeResult := make(chan error, 1)
	go func() {
		_, err := writer.Write([]byte("blocked stderr"))
		writeResult <- err
	}()
	destination.waitStarted(t)

	tailResult := make(chan string, 1)
	go func() {
		tailResult <- writer.Tail()
	}()
	select {
	case tail := <-tailResult:
		require.Equal(t, "blocked stderr", tail)
	case <-time.After(time.Second):
		t.Fatal("Tail blocked behind destination writer")
	}

	flushResult := make(chan struct{}, 1)
	go func() {
		writer.Flush()
		flushResult <- struct{}{}
	}()
	select {
	case <-flushResult:
	case <-time.After(time.Second):
		t.Fatal("Flush blocked behind destination writer")
	}

	destination.release()
	select {
	case err := <-writeResult:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("destination write did not finish after release")
	}
}

func TestProcessStderrSerializesWritesAcrossGenerations(t *testing.T) {
	t.Parallel()

	writeMu := newObservedLocker()
	firstDestination := newBlockingTestWriter()
	secondDestination := newBlockingTestWriter()
	t.Cleanup(firstDestination.release)
	t.Cleanup(secondDestination.release)
	first := newProcessStderr("first", firstDestination, writeMu)
	second := newProcessStderr("second", secondDestination, writeMu)

	firstResult := make(chan error, 1)
	go func() {
		_, err := first.Write([]byte("first"))
		firstResult <- err
	}()
	firstDestination.waitStarted(t)

	secondResult := make(chan error, 1)
	go func() {
		_, err := second.Write([]byte("second"))
		secondResult <- err
	}()
	select {
	case <-writeMu.secondLockAttempt:
	case <-time.After(time.Second):
		t.Fatal("second process-generation write did not reach the shared write lock")
	}
	select {
	case <-secondDestination.started:
		t.Fatal("second process-generation write bypassed the shared write lock")
	default:
	}

	firstDestination.release()
	select {
	case err := <-firstResult:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("first destination write did not finish")
	}
	secondDestination.waitStarted(t)
	secondDestination.release()
	select {
	case err := <-secondResult:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("second destination write did not finish")
	}
}

func TestProcessStderrDoesNotHoldStateLockDuringLineSink(t *testing.T) {
	t.Parallel()

	sink := newBlockingTestLineSink()
	t.Cleanup(sink.release)
	writer := newProcessStderr("test-agent", sink, &sync.Mutex{})
	writeResult := make(chan error, 1)
	go func() {
		_, err := writer.Write([]byte("blocked line\n"))
		writeResult <- err
	}()
	sink.waitStarted(t)

	tailResult := make(chan string, 1)
	go func() {
		tailResult <- writer.Tail()
	}()
	select {
	case tail := <-tailResult:
		require.Equal(t, "blocked line", tail)
	case <-time.After(time.Second):
		t.Fatal("Tail blocked behind line sink")
	}

	flushResult := make(chan struct{}, 1)
	go func() {
		writer.Flush()
		flushResult <- struct{}{}
	}()
	select {
	case <-flushResult:
	case <-time.After(time.Second):
		t.Fatal("Flush blocked behind line sink")
	}

	sink.release()
	select {
	case err := <-writeResult:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("line sink write did not finish after release")
	}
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

type blockingTestWriter struct {
	started     chan struct{}
	releaseCh   chan struct{}
	startOnce   sync.Once
	releaseOnce sync.Once
}

type observedLocker struct {
	mu                sync.Mutex
	attempts          atomic.Int32
	secondLockAttempt chan struct{}
}

func newObservedLocker() *observedLocker {
	return &observedLocker{
		secondLockAttempt: make(chan struct{}),
	}
}

func (l *observedLocker) Lock() {
	if l.attempts.Add(1) == 2 {
		close(l.secondLockAttempt)
	}
	l.mu.Lock()
}

func (l *observedLocker) Unlock() {
	l.mu.Unlock()
}

func newBlockingTestWriter() *blockingTestWriter {
	return &blockingTestWriter{
		started:   make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
}

func (w *blockingTestWriter) Write(p []byte) (int, error) {
	w.startOnce.Do(func() {
		close(w.started)
	})
	<-w.releaseCh
	return len(p), nil
}

func (w *blockingTestWriter) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-w.started:
	case <-time.After(time.Second):
		t.Fatal("destination writer was not called")
	}
}

func (w *blockingTestWriter) release() {
	w.releaseOnce.Do(func() {
		close(w.releaseCh)
	})
}

type blockingTestLineSink struct {
	*blockingTestWriter
}

func newBlockingTestLineSink() *blockingTestLineSink {
	return &blockingTestLineSink{
		blockingTestWriter: newBlockingTestWriter(),
	}
}

func (s *blockingTestLineSink) writeStderrLine(string, string) {
	s.startOnce.Do(func() {
		close(s.started)
	})
	<-s.releaseCh
}
