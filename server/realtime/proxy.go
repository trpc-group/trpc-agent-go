//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package realtime

import (
	"context"
	"net/http"
	"sync"

	"github.com/coder/websocket"
)

type proxyMessage struct {
	typ  websocket.MessageType
	data []byte
}

// serveProxy bridges a downstream WebSocket client directly to an upstream provider
// WebSocket while keeping credentials on the server. If the downstream client
// disconnects while the upstream DialContext is still in flight, the pending
// upstream dial is immediately canceled.
func (s *Server) serveProxy(ctx context.Context, downConn *websocket.Conn, r *http.Request) {
	proxyCtx, proxyCancel := context.WithCancel(ctx)
	defer proxyCancel()

	// Start reading from downstream immediately so a client disconnect cancels
	// any in-flight upstream target lookup or DialContext without delay.
	downCh := make(chan proxyMessage, 32)
	var downWg sync.WaitGroup
	downWg.Add(1)
	go func() {
		defer downWg.Done()
		defer close(downCh)
		defer proxyCancel()
		for {
			msgType, data, err := downConn.Read(proxyCtx)
			if err != nil {
				return
			}
			select {
			case downCh <- proxyMessage{typ: msgType, data: data}:
			case <-proxyCtx.Done():
				return
			}
		}
	}()

	dialCtx, dialCancel := context.WithTimeout(proxyCtx, s.opts.dialTimeout)
	defer dialCancel()

	wsURL, headers, err := s.opts.proxyTarget(dialCtx, r)
	if err != nil {
		if proxyCtx.Err() == nil {
			_ = writeWSJSON(proxyCtx, downConn, s.opts.writeTimeout, encodeBridgeError("proxy_target_error", err.Error()))
			_ = downConn.Close(websocket.StatusInternalError, "upstream target resolution failed")
		}
		proxyCancel()
		downWg.Wait()
		return
	}

	dialOpts := &websocket.DialOptions{
		HTTPHeader: headers,
		HTTPClient: s.opts.httpClient,
	}
	upConn, resp, err := websocket.Dial(dialCtx, wsURL, dialOpts)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if proxyCtx.Err() == nil {
			_ = writeWSJSON(proxyCtx, downConn, s.opts.writeTimeout, encodeBridgeError("upstream_dial_failed", err.Error()))
			_ = downConn.Close(websocket.StatusInternalError, "upstream dial failed")
		}
		proxyCancel()
		downWg.Wait()
		return
	}
	upConn.SetReadLimit(s.opts.maxMessageBytes)
	defer func() {
		_ = upConn.Close(websocket.StatusNormalClosure, "proxy closed")
	}()

	var pumpWg sync.WaitGroup
	pumpWg.Add(2)

	// Downstream -> Upstream pump.
	go func() {
		defer pumpWg.Done()
		defer proxyCancel()
		for msg := range downCh {
			wctx, cancel := context.WithTimeout(proxyCtx, s.opts.writeTimeout)
			werr := upConn.Write(wctx, msg.typ, msg.data)
			cancel()
			if werr != nil {
				return
			}
		}
	}()

	// Upstream -> Downstream pump (preserves message type and RFC 6455 message boundaries).
	go func() {
		defer pumpWg.Done()
		defer proxyCancel()
		for {
			msgType, data, rerr := upConn.Read(proxyCtx)
			if rerr != nil {
				return
			}
			wctx, cancel := context.WithTimeout(proxyCtx, s.opts.writeTimeout)
			werr := downConn.Write(wctx, msgType, data)
			cancel()
			if werr != nil {
				return
			}
		}
	}()

	<-proxyCtx.Done()
	_ = upConn.Close(websocket.StatusNormalClosure, "closing")
	_ = downConn.Close(websocket.StatusNormalClosure, "closing")
	pumpWg.Wait()
	downWg.Wait()
}
