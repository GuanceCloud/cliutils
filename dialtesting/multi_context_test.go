// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHTTPTaskSetRunContextCancelsSlowRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(5 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	rawTask, err := json.Marshal(map[string]interface{}{
		"name":   "slow-http",
		"method": "GET",
		"url":    srv.URL,
		"advance_options": map[string]interface{}{
			"request_timeout": "60s",
		},
		"success_when": []map[string]interface{}{
			{"status_code": []map[string]interface{}{{"is": "200"}}},
		},
	})
	require.NoError(t, err)

	httpTask := &HTTPTask{}
	task, err := NewTask(string(rawTask), httpTask)
	require.NoError(t, err)
	require.NoError(t, task.RenderTemplateAndInit(nil))
	defer task.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	httpTask.SetRunContext(ctx)

	start := time.Now()
	_ = task.Run()
	elapsed := time.Since(start)
	require.Less(t, elapsed, time.Second)
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
}

func TestMultiTaskSetRunContextCancelsWaitRetryAndChildHTTP(t *testing.T) {
	t.Run("cancels long wait step on deadline", func(t *testing.T) {
		rawTask, err := json.Marshal(map[string]interface{}{
			"name": "multi-wait",
			"steps": []map[string]interface{}{
				{"type": "wait", "value": 180},
			},
		})
		require.NoError(t, err)

		multiTask := &MultiTask{}
		task, err := NewTask(string(rawTask), multiTask)
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		defer task.Stop()

		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		multiTask.SetRunContext(ctx)

		start := time.Now()
		err = task.Run()
		elapsed := time.Since(start)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Less(t, elapsed, time.Second)
	})

	t.Run("cancels retry interval on early cancel", func(t *testing.T) {
		failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer failSrv.Close()

		stepJSON, err := json.Marshal(map[string]interface{}{
			"name":   "fail-step",
			"method": "GET",
			"url":    failSrv.URL,
			"success_when": []map[string]interface{}{
				{"status_code": []map[string]interface{}{{"is": "200"}}},
			},
		})
		require.NoError(t, err)

		rawTask, err := json.Marshal(map[string]interface{}{
			"name": "multi-retry-cancel",
			"steps": []map[string]interface{}{
				{
					"type":  "http",
					"task":  string(stepJSON),
					"retry": map[string]interface{}{"retry": 3, "interval": 4000},
				},
			},
		})
		require.NoError(t, err)

		multiTask := &MultiTask{}
		task, err := NewTask(string(rawTask), multiTask)
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		defer task.Stop()

		ctx, cancel := context.WithCancel(context.Background())
		multiTask.SetRunContext(ctx)
		go func() {
			time.Sleep(150 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		err = task.Run()
		elapsed := time.Since(start)
		require.ErrorIs(t, err, context.Canceled)
		require.Less(t, elapsed, time.Second)
	})

	t.Run("cancels slow child HTTP step on deadline", func(t *testing.T) {
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(5 * time.Second):
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
			}
		}))
		defer slowSrv.Close()

		stepJSON, err := json.Marshal(map[string]interface{}{
			"name":   "slow-child-step",
			"method": "GET",
			"url":    slowSrv.URL,
			"advance_options": map[string]interface{}{
				"request_timeout": "60s",
			},
			"success_when": []map[string]interface{}{
				{"status_code": []map[string]interface{}{{"is": "200"}}},
			},
		})
		require.NoError(t, err)

		rawTask, err := json.Marshal(map[string]interface{}{
			"name": "multi-slow-child",
			"steps": []map[string]interface{}{
				{"type": "http", "task": string(stepJSON)},
			},
		})
		require.NoError(t, err)

		multiTask := &MultiTask{}
		task, err := NewTask(string(rawTask), multiTask)
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		defer task.Stop()

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		multiTask.SetRunContext(ctx)

		start := time.Now()
		err = task.Run()
		elapsed := time.Since(start)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Less(t, elapsed, time.Second)
	})

	t.Run("canceled wait after successful HTTP step reports FAIL and preserves context sentinel with secure shared var", func(t *testing.T) {
		okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer okSrv.Close()

		stepJSON, err := json.Marshal(map[string]interface{}{
			"name":   "ok-step",
			"method": "GET",
			"url":    okSrv.URL,
			"advance_options": map[string]interface{}{
				"request_options": map[string]interface{}{
					"headers": map[string]string{
						"X-Token": "{{secret_tok}}",
					},
				},
			},
			"success_when": []map[string]interface{}{
				{"status_code": []map[string]interface{}{{"is": "200"}}},
			},
		})
		require.NoError(t, err)

		rawTask, err := json.Marshal(map[string]interface{}{
			"name": "multi-cancel-after-ok",
			"config_vars": []map[string]interface{}{
				{
					"name":   "secret_tok",
					"id":     "var_secret_1",
					"type":   "global",
					"secure": true,
				},
			},
			"steps": []map[string]interface{}{
				{"type": "http", "task": string(stepJSON)},
				{"type": "wait", "value": 10},
				{"type": "http", "task": string(stepJSON)},
			},
		})
		require.NoError(t, err)

		multiTask := &MultiTask{}
		task, err := NewTask(string(rawTask), multiTask)
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(map[string]Variable{
			"var_secret_1": {
				UUID:   "var_secret_1",
				Value:  "super-secret-token",
				Secure: true,
			},
		}))
		defer task.Stop()

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		multiTask.SetRunContext(ctx)

		err = task.Run()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		tags, fields := task.GetResults()
		require.Equal(t, "FAIL", tags["status"])
		require.Equal(t, -1, fields["success"])
		require.NotEmpty(t, fields["fail_reason"])
	})
}
