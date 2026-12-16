// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestWebsocketTaskSetRunContextCancelsSilentPeer(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
	}
	peerDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// Read the client message, then stay silent until client disconnects.
		_, _, _ = conn.ReadMessage()
		<-peerDone
	}))
	defer func() {
		close(peerDone)
		srv.Close()
	}()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	rawTask, err := json.Marshal(map[string]interface{}{
		"name":    "ws-silent",
		"url":     wsURL,
		"message": "ping",
		"advance_options": map[string]interface{}{
			"request_options": map[string]interface{}{
				"timeout": "30s",
			},
		},
		"success_when": []map[string]interface{}{
			{"response_message": []map[string]interface{}{{"is": "pong"}}},
		},
	})
	require.NoError(t, err)

	wsTask := &WebsocketTask{}
	task, err := NewTask(string(rawTask), wsTask)
	require.NoError(t, err)
	require.NoError(t, task.RenderTemplateAndInit(nil))
	defer task.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	wsTask.SetRunContext(ctx)

	start := time.Now()
	_ = task.Run()
	require.Less(t, time.Since(start), time.Second)
	<-ctx.Done()
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
}

func TestTCPTaskSetRunContextCancelsSilentMessagePeer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	stopPeer := make(chan struct{})
	defer close(stopPeer)
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 64)
				_, _ = c.Read(buf)
				<-stopPeer
			}(conn)
		}
	}()

	host, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	rawTask, err := json.Marshal(map[string]interface{}{
		"name":    "tcp-silent-msg",
		"host":    host,
		"port":    port,
		"timeout": "10s",
		"message": "hello",
		"success_when": []map[string]interface{}{
			{"response_message": []map[string]interface{}{{"is": "world"}}},
		},
	})
	require.NoError(t, err)

	tcpTask := &TCPTask{}
	task, err := NewTask(string(rawTask), tcpTask)
	require.NoError(t, err)
	require.NoError(t, task.RenderTemplateAndInit(nil))
	defer task.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	tcpTask.SetRunContext(ctx)

	start := time.Now()
	_ = task.Run()
	require.Less(t, time.Since(start), time.Second)
	<-ctx.Done()
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
}

func TestGRPCTaskAndSSLTaskSetRunContextRespectDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	stopPeer := make(chan struct{})
	defer close(stopPeer)
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				<-stopPeer
			}(conn)
		}
	}()

	t.Run("gRPC dial respects parent context deadline", func(t *testing.T) {
		rawTask, err := json.Marshal(map[string]interface{}{
			"name":   "grpc-slow",
			"server": ln.Addr().String(),
			"advance_options": map[string]interface{}{
				"request_options": map[string]interface{}{
					"request_timeout": "30s",
					"health_check": map[string]interface{}{
						"service": "",
					},
				},
			},
			"success_when": []map[string]interface{}{
				{"response_time": "5s"},
			},
		})
		require.NoError(t, err)

		grpcTask := &GRPCTask{}
		task, err := NewTask(string(rawTask), grpcTask)
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		defer task.Stop()

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		grpcTask.SetRunContext(ctx)

		start := time.Now()
		_ = task.Run()
		require.Less(t, time.Since(start), time.Second)
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	})

	t.Run("SSL handshake respects parent context deadline", func(t *testing.T) {
		host, port, err := net.SplitHostPort(ln.Addr().String())
		require.NoError(t, err)

		rawTask, err := json.Marshal(map[string]interface{}{
			"name":    "ssl-slow",
			"host":    host,
			"port":    port,
			"timeout": "10s",
			"success_when": []map[string]interface{}{
				{"response_time": "5s"},
			},
		})
		require.NoError(t, err)

		sslTask := &SSLTask{}
		task, err := NewTask(string(rawTask), sslTask)
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		defer task.Stop()

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		sslTask.SetRunContext(ctx)

		start := time.Now()
		_ = task.Run()
		require.Less(t, time.Since(start), time.Second)
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	})
}

func TestICMPTaskSetRunContextCancelsSemaphoreWait(t *testing.T) {
	prevCh := ICMPConcurrentCh
	ICMPConcurrentCh = make(chan struct{}, 1)
	ICMPConcurrentCh <- struct{}{}
	t.Cleanup(func() {
		ICMPConcurrentCh = prevCh
	})

	rawTask, err := json.Marshal(map[string]interface{}{
		"name":         "icmp-sem-wait",
		"host":         "127.0.0.1",
		"packet_count": 1,
		"timeout":      "10s",
		"success_when": []map[string]interface{}{
			{"packet_loss_percent": []map[string]interface{}{{"is": 0}}},
		},
	})
	require.NoError(t, err)

	icmpTask := &ICMPTask{}
	task, err := NewTask(string(rawTask), icmpTask)
	require.NoError(t, err)
	require.NoError(t, task.RenderTemplateAndInit(nil))
	defer task.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	icmpTask.SetRunContext(ctx)

	start := time.Now()
	_ = task.Run()
	require.Less(t, time.Since(start), time.Second)
	<-ctx.Done()
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
}

func TestTracerouteContextHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := TracerouteIPContext(ctx, "127.0.0.1", &TracerouteOption{Hops: 2, Retry: 1, Timeout: "1s"})
	require.ErrorIs(t, err, context.Canceled)

	_, err = lookupIPContext(ctx, "localhost")
	require.ErrorIs(t, err, context.Canceled)
}
