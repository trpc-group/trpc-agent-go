//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package envdfs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/codeexecutor/e2b/internal/envdfs/spec/filesystemconnect"
)

func TestMoveDoesNotReplayAfterLostResponse(t *testing.T) {
	for _, key := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
		t.Run(key, func(t *testing.T) {
			h := &filesystemHandler{files: map[string][]byte{"/src": []byte("data")}}
			_, rpc := filesystemconnect.NewFilesystemHandler(h)
			var attempts atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == filesystemconnect.FilesystemStatProcedure {
					assert.Equal(t, "token", r.Header.Get(key))
					rpc.ServeHTTP(w, r)
					return
				}
				assert.Equal(t, filesystemconnect.FilesystemMoveProcedure, r.URL.Path)
				if attempts.Add(1) == 1 {
					// Complete the rename but lose the response on a reused connection.
					recorder := httptest.NewRecorder()
					rpc.ServeHTTP(recorder, r)
					assert.Equal(t, http.StatusOK, recorder.Code)
					panic(http.ErrAbortHandler)
				}
				rpc.ServeHTTP(w, r)
			}))
			defer server.Close()
			c, err := NewClient(server.URL, server.Client(), http.Header{key: {"token"}})
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err = c.Stat(ctx, "/src")
			require.NoError(t, err)
			require.Error(t, c.Move(ctx, "/src", "/dst"))
			require.Equal(t, int32(1), attempts.Load())
			_, err = c.Stat(ctx, "/dst")
			require.NoError(t, err)
		})
	}
}
