//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package openai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/coder/websocket"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	defaultOpenAIRealtimeURL = "wss://api.openai.com/v1/realtime"
	defaultOpenAIGPTLiveURL  = "wss://api.openai.com/v1/live/sessions"
	defaultOpenAIHTTPBaseURL = "https://api.openai.com/v1"
	defaultHunyuanTaijiURL   = "ws://api.taiji.woa.com/ws/openapi/v1/openai/realtime"

	defaultPingInterval   = 20 * time.Second
	defaultReadLimitBytes = 16 * 1024 * 1024 // 16 MiB
	defaultSendQueueSize  = 128
	defaultRecvQueueSize  = 256
	defaultWriteTimeout   = 15 * time.Second
)

// Location holds optional geographic metadata injected on Hunyuan Taiji handshakes.
type Location struct {
	Country  string
	Region   string
	City     string
	District string
}

type options struct {
	apiKey              string
	baseURL             string
	httpBaseURL         string
	dialect             Dialect
	httpClient          *http.Client
	headers             http.Header
	pingInterval        time.Duration
	readLimit           int64
	sendQueueSize       int
	recvQueueSize       int
	writeTimeout        time.Duration
	speculationOff      bool
	memoryInitThreshold *int
	location            *Location
	tokenInQuery        bool
}

// Option configures a real-time Model instance.
type Option func(*options)

// WithAPIKey sets the API key or Taiji token used to authenticate the session.
func WithAPIKey(key string) Option {
	return func(o *options) { o.apiKey = key }
}

// WithBaseURL overrides the WebSocket base URL.
func WithBaseURL(u string) Option {
	return func(o *options) { o.baseURL = u }
}

// WithHTTPBaseURL overrides the REST control-plane base URL (used for WebRTC client_secrets and SDP exchange).
func WithHTTPBaseURL(u string) Option {
	return func(o *options) { o.httpBaseURL = u }
}

// WithDialect plugs a custom OpenAI-compatible Dialect into the shared WebSocket kernel.
func WithDialect(d Dialect) Option {
	return func(o *options) { o.dialect = d }
}

// WithHTTPClient sets a custom HTTP client for WebSocket dialing and WebRTC control-plane calls.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) { o.httpClient = c }
}

// WithHeaders appends extra HTTP headers to WebSocket handshakes and REST control-plane calls.
func WithHeaders(h http.Header) Option {
	return func(o *options) {
		if o.headers == nil {
			o.headers = make(http.Header)
		}
		for k, vals := range h {
			for _, v := range vals {
				o.headers.Add(k, v)
			}
		}
	}
}

// WithPingInterval sets the WebSocket keepalive ping interval (0 disables pings).
func WithPingInterval(d time.Duration) Option {
	return func(o *options) { o.pingInterval = d }
}

// WithReadLimit sets the maximum WebSocket message payload size in bytes.
func WithReadLimit(limit int64) Option {
	return func(o *options) { o.readLimit = limit }
}

// WithSpeculationDisabled disables pause speculation on Hunyuan hy-realtime (speculation=off).
func WithSpeculationDisabled(disabled bool) Option {
	return func(o *options) { o.speculationOff = disabled }
}

// WithMemoryInitThreshold configures context summary compression threshold on Hunyuan hy-realtime (0 disables).
func WithMemoryInitThreshold(tokens int) Option {
	return func(o *options) {
		v := tokens
		o.memoryInitThreshold = &v
	}
}

// WithLocation configures geographic context parameters for Hunyuan hy-realtime handshakes.
func WithLocation(loc Location) Option {
	return func(o *options) {
		cp := loc
		o.location = &cp
	}
}

// WithTokenInQuery places the authentication token in the URL query parameter (?token=...)
// as required by gateways such as Taiji.
func WithTokenInQuery(enabled bool) Option {
	return func(o *options) { o.tokenInQuery = enabled }
}

// Model implements live.Model (and live.WebRTCNegotiator where supported) over
// the shared OpenAI-compatible WebSocket kernel.
type Model struct {
	name string
	opts options
}

// New creates a real-time Model using the provided modelName and options.
// If no Dialect is configured via WithDialect, OpenAIRealtimeDialect is used.
func New(modelName string, opts ...Option) (*Model, error) {
	o := options{
		httpBaseURL:   defaultOpenAIHTTPBaseURL,
		pingInterval:  defaultPingInterval,
		readLimit:     defaultReadLimitBytes,
		sendQueueSize: defaultSendQueueSize,
		recvQueueSize: defaultRecvQueueSize,
		writeTimeout:  defaultWriteTimeout,
	}
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	if o.dialect == nil {
		o.dialect = NewOpenAIRealtimeDialect()
	}
	if o.baseURL == "" {
		o.baseURL = defaultBaseURLForDialect(o.dialect)
	}
	if o.apiKey == "" {
		o.apiKey = defaultAPIKeyForDialect(o.dialect)
	}
	if modelName == "" {
		return nil, errors.New("openai realtime: model name is required")
	}
	return &Model{name: modelName, opts: o}, nil
}

// NewOpenAIRealtime creates a Model targeting OpenAI Realtime API (/v1/realtime).
func NewOpenAIRealtime(modelName string, opts ...Option) (*Model, error) {
	if modelName == "" {
		modelName = "gpt-realtime-2.1"
	}
	all := append([]Option{WithDialect(NewOpenAIRealtimeDialect()), WithBaseURL(defaultOpenAIRealtimeURL)}, opts...)
	return New(modelName, all...)
}

// NewGPTLive creates a Model targeting OpenAI GPT-Live API (/v1/live/sessions).
func NewGPTLive(modelName string, opts ...Option) (*Model, error) {
	if modelName == "" {
		modelName = "gpt-live-1.2"
	}
	all := append([]Option{WithDialect(NewGPTLiveDialect()), WithBaseURL(defaultOpenAIGPTLiveURL)}, opts...)
	return New(modelName, all...)
}

// NewHunyuanRealtime creates a Model targeting Tencent Hunyuan hy-realtime via Taiji gateway.
func NewHunyuanRealtime(opts ...Option) (*Model, error) {
	all := append([]Option{
		WithDialect(NewHunyuanDialect()),
		WithBaseURL(defaultHunyuanTaijiURL),
		WithTokenInQuery(true),
	}, opts...)
	return New("hy-realtime", all...)
}

func defaultBaseURLForDialect(d Dialect) string {
	switch d.Name() {
	case "openai-gpt-live":
		return defaultOpenAIGPTLiveURL
	case "hunyuan-realtime":
		return defaultHunyuanTaijiURL
	default:
		return defaultOpenAIRealtimeURL
	}
}

func defaultAPIKeyForDialect(d Dialect) string {
	if d.Name() == "hunyuan-realtime" {
		if k := os.Getenv("HUNYUAN_TAIJI_TOKEN"); k != "" {
			return k
		}
		if k := os.Getenv("API_KEY"); k != "" {
			return k
		}
	}
	return os.Getenv("OPENAI_API_KEY")
}

// Info implements live.Model.
func (m *Model) Info() model.Info {
	return model.Info{Name: m.name}
}

// Capabilities implements live.Model.
func (m *Model) Capabilities() live.Capabilities {
	return m.opts.dialect.Capabilities()
}

// Connect implements live.Model.
func (m *Model) Connect(ctx context.Context, cfg *live.SessionConfig) (live.Session, error) {
	if cfg == nil {
		cfg = &live.SessionConfig{}
	}
	modelName := cfg.Model
	if modelName == "" {
		modelName = m.name
	}
	target, err := m.opts.dialect.BuildHandshake(m.opts.baseURL, m.opts.apiKey, modelName, cfg, &m.opts)
	if err != nil {
		return nil, err
	}
	if target.Headers == nil {
		target.Headers = make(http.Header)
	}
	for k, vals := range m.opts.headers {
		for _, v := range vals {
			if target.Headers.Get(k) == "" {
				target.Headers.Add(k, v)
			}
		}
	}
	for k, v := range cfg.Headers {
		target.Headers.Set(k, v)
	}

	dialOpts := &websocket.DialOptions{
		HTTPClient: m.opts.httpClient,
		HTTPHeader: target.Headers,
	}
	conn, resp, err := websocket.Dial(ctx, target.URL, dialOpts)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("realtime dial %s: %w", m.opts.dialect.Name(), err)
	}
	conn.SetReadLimit(m.opts.readLimit)

	sendSync := func(sctx context.Context, payload []byte) error {
		return conn.Write(sctx, websocket.MessageText, payload)
	}
	recvSync := func(rctx context.Context) ([]byte, error) {
		_, data, rerr := conn.Read(rctx)
		return data, rerr
	}

	readyEv, err := m.opts.dialect.InitSession(ctx, modelName, cfg, sendSync, recvSync)
	if err != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "init failed")
		return nil, err
	}

	sessCtx, cancel := context.WithCancel(context.Background())
	s := &wsSession{
		conn:         conn,
		dialect:      m.opts.dialect,
		ctx:          sessCtx,
		cancel:       cancel,
		sendCh:       make(chan []byte, m.opts.sendQueueSize),
		recvCh:       make(chan *live.Event, m.opts.recvQueueSize),
		pingInterval: m.opts.pingInterval,
		writeTimeout: m.opts.writeTimeout,
	}
	if readyEv != nil {
		s.recvCh <- readyEv
	}
	s.start()
	return s, nil
}

type wsSession struct {
	conn         *websocket.Conn
	dialect      Dialect
	ctx          context.Context
	cancel       context.CancelFunc
	sendCh       chan []byte
	recvCh       chan *live.Event
	pingInterval time.Duration
	writeTimeout time.Duration

	errMu    sync.Mutex
	fatalErr error

	wg        sync.WaitGroup
	closeOnce sync.Once
}

func (s *wsSession) start() {
	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		s.writePump()
	}()
	go func() {
		defer s.wg.Done()
		s.readPump()
	}()
}

func (s *wsSession) Send(ctx context.Context, in live.Input) error {
	if !in.HasPayload() {
		return live.ErrEmptyInput
	}
	frames, err := s.dialect.EncodeInput(in)
	if err != nil {
		return err
	}
	for _, frame := range frames {
		if err := s.enqueue(ctx, frame); err != nil {
			return err
		}
	}
	return nil
}

func (s *wsSession) UpdateSession(ctx context.Context, patch live.SessionPatch) error {
	frame, err := s.dialect.EncodeSessionPatch(patch)
	if err != nil {
		return err
	}
	if len(frame) == 0 {
		return nil
	}
	return s.enqueue(ctx, frame)
}

func (s *wsSession) enqueue(ctx context.Context, payload []byte) error {
	select {
	case <-s.ctx.Done():
		return live.ErrSessionClosed
	case <-ctx.Done():
		return ctx.Err()
	case s.sendCh <- payload:
		return nil
	}
}

func (s *wsSession) Recv(ctx context.Context) (*live.Event, error) {
	select {
	case ev, ok := <-s.recvCh:
		if !ok {
			if err := s.getFatalErr(); err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		return ev, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *wsSession) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.cancel()
		closeErr = s.conn.Close(websocket.StatusNormalClosure, "client closed")
		s.wg.Wait()
	})
	return closeErr
}

func (s *wsSession) setFatalErr(err error) {
	if err == nil {
		return
	}
	s.errMu.Lock()
	if s.fatalErr == nil {
		s.fatalErr = err
	}
	s.errMu.Unlock()
}

func (s *wsSession) getFatalErr() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.fatalErr
}

func (s *wsSession) writePump() {
	var pingTicker *time.Ticker
	var pingC <-chan time.Time
	if s.pingInterval > 0 {
		pingTicker = time.NewTicker(s.pingInterval)
		pingC = pingTicker.C
		defer pingTicker.Stop()
	}

	for {
		select {
		case <-s.ctx.Done():
			return
		case payload := <-s.sendCh:
			wctx, cancel := context.WithTimeout(s.ctx, s.writeTimeout)
			err := s.conn.Write(wctx, websocket.MessageText, payload)
			cancel()
			if err != nil {
				if s.ctx.Err() == nil {
					s.setFatalErr(fmt.Errorf("realtime write: %w", err))
					s.cancel()
				}
				return
			}
		case <-pingC:
			pctx, cancel := context.WithTimeout(s.ctx, s.writeTimeout)
			err := s.conn.Ping(pctx)
			cancel()
			if err != nil {
				if s.ctx.Err() == nil {
					s.setFatalErr(fmt.Errorf("realtime ping: %w", err))
					s.cancel()
				}
				return
			}
		}
	}
}

func (s *wsSession) readPump() {
	defer close(s.recvCh)
	for {
		_, data, err := s.conn.Read(s.ctx)
		if err != nil {
			if s.ctx.Err() == nil && !isNormalClose(err) {
				s.setFatalErr(err)
			}
			s.cancel()
			return
		}
		events, derr := s.dialect.DecodeServerEvent(data)
		if derr != nil {
			s.pushEvent(&live.Event{
				Type:      live.EventError,
				Timestamp: time.Now(),
				Error:     &live.ErrorDetail{Type: "decode_error", Message: derr.Error()},
			})
			continue
		}
		for _, ev := range events {
			if !s.pushEvent(ev) {
				return
			}
		}
	}
}

func (s *wsSession) pushEvent(ev *live.Event) bool {
	if ev == nil {
		return true
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	select {
	case s.recvCh <- ev:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func isNormalClose(err error) bool {
	if errors.Is(err, io.EOF) {
		return true
	}
	status := websocket.CloseStatus(err)
	return status == websocket.StatusNormalClosure || status == websocket.StatusGoingAway
}
