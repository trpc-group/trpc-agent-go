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
	"io"
	"strings"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/log"
)

const (
	defaultStderrTailBytes    = 8 << 10
	maxPendingStderrLineBytes = 16 << 10
)

type stderrLineSink interface {
	writeStderrLine(name string, line string)
}

type platformStderrWriter struct{}

func (platformStderrWriter) Write(p []byte) (int, error) {
	line := strings.TrimSpace(string(p))
	if line != "" {
		log.Infof("acpagent stderr: %s", line)
	}
	return len(p), nil
}

func (platformStderrWriter) writeStderrLine(name string, line string) {
	log.Infof("acpagent: %s stderr: %s", name, line)
}

type processStderr struct {
	name        string
	destination io.Writer
	lineSink    stderrLineSink
	writeMu     sync.Locker

	stateMu sync.Mutex
	pending []byte
	tail    stderrTail
}

func newProcessStderr(
	name string,
	destination io.Writer,
	writeMu sync.Locker,
) *processStderr {
	lineSink, _ := destination.(stderrLineSink)
	return &processStderr{
		name:        name,
		destination: destination,
		lineSink:    lineSink,
		writeMu:     writeMu,
		tail:        stderrTail{max: defaultStderrTailBytes},
	}
}

func (s *processStderr) Write(p []byte) (int, error) {
	if s == nil {
		return len(p), nil
	}

	s.stateMu.Lock()
	s.tail.write(p)
	if s.lineSink != nil {
		lines := s.writeLogLinesLocked(p)
		sink := s.lineSink
		name := s.name
		s.stateMu.Unlock()
		logStderrLines(sink, name, lines)
		return len(p), nil
	}
	destination := s.destination
	writeMu := s.writeMu
	s.stateMu.Unlock()
	if destination == nil {
		return len(p), nil
	}

	if writeMu != nil {
		writeMu.Lock()
		defer writeMu.Unlock()
	}
	n, err := destination.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

func (s *processStderr) Flush() {
	if s == nil {
		return
	}

	s.stateMu.Lock()
	pending := s.pending
	s.pending = nil
	sink := s.lineSink
	name := s.name
	s.stateMu.Unlock()
	if len(pending) == 0 {
		return
	}
	logStderrLines(sink, name, []string{string(pending)})
}

func (s *processStderr) Tail() string {
	if s == nil {
		return ""
	}

	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return strings.TrimSpace(string(s.tail.buf))
}

func (s *processStderr) writeLogLinesLocked(p []byte) []string {
	s.pending = append(s.pending, p...)
	var lines []string
	for {
		index := bytes.IndexByte(s.pending, '\n')
		if index < 0 {
			break
		}
		lines = append(lines, truncateStderrLine(string(s.pending[:index])))
		s.pending = s.pending[index+1:]
	}
	for len(s.pending) > maxPendingStderrLineBytes {
		line := string(s.pending[:maxPendingStderrLineBytes])
		s.pending = append([]byte(nil), s.pending[maxPendingStderrLineBytes:]...)
		lines = append(lines, line+" [line truncated]")
	}
	return lines
}

func truncateStderrLine(line string) string {
	if len(line) <= maxPendingStderrLineBytes {
		return line
	}
	return line[:maxPendingStderrLineBytes] + " [line truncated]"
}

func logStderrLines(sink stderrLineSink, name string, lines []string) {
	if sink == nil {
		return
	}
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		sink.writeStderrLine(name, line)
	}
}

type stderrTail struct {
	max int
	buf []byte
}

func (t *stderrTail) write(p []byte) {
	if t.max <= 0 || len(p) == 0 {
		return
	}
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return
	}

	overflow := len(t.buf) + len(p) - t.max
	if overflow > 0 {
		copy(t.buf, t.buf[overflow:])
		t.buf = t.buf[:len(t.buf)-overflow]
	}
	t.buf = append(t.buf, p...)
}
