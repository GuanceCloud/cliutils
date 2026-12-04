// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestSharedRequestHeaderNames(t *testing.T) {
	for _, class := range []string{ClassHTTP, ClassWebsocket} {
		t.Run(class, func(t *testing.T) {
			received := make(chan http.Header, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received <- r.Header.Clone()
				if class == ClassWebsocket {
					upgrader := websocket.Upgrader{}
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					if _, _, err := conn.ReadMessage(); err != nil {
						t.Error(err)
						return
					}
					if err := conn.WriteMessage(websocket.TextMessage, []byte("ok")); err != nil {
						t.Error(err)
					}
				}
			}))
			defer server.Close()
			url := server.URL
			if class == ClassWebsocket {
				url = strings.Replace(url, "http:", "ws:", 1)
			}
			child, err := CreateTaskChild(class)
			require.NoError(t, err)
			task, err := NewTask(`{
				"url":"`+url+`", "method":"GET", "message":"hello", "success_when":[{"response_message":[{"is":"ok"}]}],
				"config_vars":[{"type":"global","id":"key","name":"KEY"},{"name":"VAL","value":"sample"}],
				"advance_options":{"request_options":{"headers":{"{{KEY}}":"prefix-{{VAL}}","X-{{VAL}}":"fixed"}}}
			}`, child)
			require.NoError(t, err)
			require.NoError(t, task.CheckTask())
			require.ErrorContains(t, task.RenderTemplateAndInit(nil), "request_options.headers")
			for _, name := range []string{"", "bad name", "bad\r\nname", "x-SAMPLE"} {
				require.Error(t, task.RenderTemplateAndInit(map[string]Variable{"key": {Value: name}}))
			}
			for _, name := range []string{"X-First", "X-Second"} {
				require.NoError(t, task.RenderTemplateAndInit(map[string]Variable{"key": {Value: name, Secure: true}}))
				require.NoError(t, task.Run())
				tags, fields := task.GetResults()
				require.Equal(t, "OK", tags["status"])
				require.Len(t, received, 1)
				h := <-received
				require.Equal(t, "prefix-sample", h.Get(name))
				require.Equal(t, "fixed", h.Get("X-Sample"))
				if name == "X-Second" {
					require.Empty(t, h.Values("X-First"))
				}
				data, err := json.Marshal([]any{tags, fields})
				require.NoError(t, err)
				require.NotContains(t, string(data), name)
			}
		})
	}
}

func TestSharedRequestValues(t *testing.T) {
	var calls atomic.Int32
	var observed []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		observed = append(observed, r.URL.RequestURI()+" "+r.Header.Get("Authorization")+" "+string(body))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	binding := &ConfigVar{ID: "id-a", Type: "global", Name: "TOKEN", Value: "stale"}
	child := &HTTPTask{Task: &Task{ConfigVars: []*ConfigVar{binding}}, URL: server.URL + "/team/a?q={{TOKEN}}", Method: "POST", SuccessWhen: []*HTTPSuccess{{}},
		AdvanceOptions: &HTTPAdvanceOption{RequestOptions: &HTTPOptRequest{Headers: map[string]string{"Authorization": "Bearer {{TOKEN}}"}}, RequestBody: &HTTPOptBody{BodyType: "application/json", Body: `{"token":"{{TOKEN}}"}`}}}
	task, err := NewTask("", child)
	require.NoError(t, err)
	require.ErrorContains(t, task.RenderTemplateAndInit(nil), "missing shared variable TOKEN")
	snapshot := map[string]Variable{"id-a": {Value: "A&B", Secure: true}}
	require.NoError(t, task.RenderTemplateAndInit(snapshot))
	snapshot["id-a"] = Variable{Value: "new"}
	require.NoError(t, task.Run())
	require.Equal(t, []string{`/team/a?q=A&B Bearer A&B {"token":"A&B"}`}, observed)
	tags, fields := task.GetResults()
	data, err := json.Marshal([]any{tags, fields})
	require.NoError(t, err)
	require.NotContains(t, string(data), "A&B")
	require.NotContains(t, string(data), "A\\u0026B")
	require.Equal(t, "stale", binding.Value)
	require.ErrorContains(t, task.RenderTemplateAndInit(map[string]Variable{"id-a": {Value: `bad"json`}}), "invalid JSON")
	require.EqualValues(t, 1, calls.Load())
}

func TestSharedProtocolFields(t *testing.T) {
	binding := `"config_vars":[{"name":"V","type":"global","id":"test-id"}]`
	for _, tc := range []struct {
		class, body, value string
		verify             func(ITask) bool
	}{
		{ClassTCP, `"host":"example.test","port":"8{{V}}","success_when":[{}]`, "080", func(v ITask) bool { return v.(*TCPTask).Port == "8080" }},
		{ClassSSL, `"host":"example.test","port":"8{{V}}","success_when":[{}]`, "080", func(v ITask) bool { return v.(*SSLTask).Port == "8080" }},
		{ClassICMP, `"host":"{{V}}","success_when":[{}]`, "example.test", func(v ITask) bool { return v.(*ICMPTask).Host == "example.test" }},
		{ClassWebsocket, `"url":"ws://{{V}}","message":"{{V}}","success_when":[{}]`, "example.test", func(v ITask) bool {
			return v.(*WebsocketTask).URL == "ws://example.test" && v.(*WebsocketTask).Message == "example.test"
		}},
		{ClassHeadless, `"url":"https://{{V}}","browser_config":"name: test\ntarget: https://{{V}}\nsteps:\n  - action: goto\n"`, "example.test", func(v ITask) bool { return strings.Contains(v.(*BrowserTask).BrowserConfig, "https://example.test") }},
	} {
		t.Run(tc.class, func(t *testing.T) {
			child, err := CreateTaskChild(tc.class)
			require.NoError(t, err)
			task, err := NewTask("{"+binding+","+tc.body+"}", child)
			require.NoError(t, err)
			require.NoError(t, task.CheckTask())
			require.NoError(t, task.RenderTemplateAndInit(map[string]Variable{"test-id": {Value: tc.value}}))
			require.True(t, tc.verify(task))
			require.ErrorContains(t, task.RenderTemplateAndInit(nil), "missing shared variable V")
		})
	}
}

func TestSharedDNSAndNetPath(t *testing.T) {
	t.Run("DNS", func(t *testing.T) {
		port := dnsFixturePlain(t, dnsFixtureReply, false)
		task := dnsFixtureTask(t, "tcp", port)
		task.Domain = "{{DOMAIN}}"
		task.DNSServer = "{{SERVER}}"
		task.ConfigVars = []*ConfigVar{{ID: "d", Name: "DOMAIN", Type: "global"}, {ID: "s", Name: "SERVER", Type: "global"}}
		_, err := NewTask("", task)
		require.NoError(t, err)
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.RenderTemplateAndInit(map[string]Variable{"d": {Value: "www.example.test", Secure: true}, "s": {Value: "127.0.0.1"}}))
		fields := dnsAssertRun(t, task, true)
		tags, _ := task.GetResults()
		require.Equal(t, "{{DOMAIN}}", tags["domain"])
		require.NotContains(t, resultJSON([]any{tags, fields}), "www.example.test")
	})
	t.Run("NETPATH", func(t *testing.T) {
		raw := strings.Replace(validNetPathTaskJSON(), `"host": "example.com"`, `"host": "{{host}}"`, 1)
		raw = strings.Replace(raw, `"port": "443"`, `"port": "8{{port}}"`, 1)
		child := &NetPathTask{}
		task, err := NewTask(raw, child)
		require.NoError(t, err)
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.RenderTemplateAndInit(map[string]Variable{
			"host-id": {Value: "example.test", Secure: true},
			"port-id": {Value: "080", Secure: true},
		}))
		require.Equal(t, "example.test", child.Host)
		require.Equal(t, "8080", child.Port)
		child.SetExecutor(&testNetPathExecutor{
			tags:   map[string]string{"dest_host": child.Host, "dest_port": child.Port},
			fields: map[string]any{"traceroute": `[{"host":"example.test","ttl":1}]`, "dst_port": 8080, "hops": 1},
		})
		tags, fields := task.GetResults()
		require.Equal(t, "{{host}}", tags["dest_host"])
		require.Equal(t, "8{{port}}", tags["dest_port"])
		require.Equal(t, 1, fields["hops"])
		require.JSONEq(t, `[{"host":"[redacted]","ttl":1}]`, fields["traceroute"].(string))
		require.NotContains(t, fields, "dst_port")
	})
}

func TestSharedMultiLegacyExtractionNames(t *testing.T) {
	step := &MultiStep{Type: "http", TaskString: `{"method":"GET","url":"https://example.test","success_when":[{}]}`,
		ExtractedVars: []MultiExtractedVar{{Name: "result", Field: "result"}}}
	child := &MultiTask{Task: &Task{}, Steps: []*MultiStep{step, step}}
	task, err := NewTask("", child)
	require.NoError(t, err)
	require.NoError(t, task.CheckTask())
	require.NoError(t, task.RenderTemplateAndInit(nil))
	child.ConfigVars = []*ConfigVar{{ID: "s", Type: TypeVariableGlobal, Name: "result"}}
	require.ErrorContains(t, task.CheckTask(), "duplicate variable result")
}

func TestSharedMultiExecutionSnapshot(t *testing.T) {
	values := map[string]Variable{"id": {Value: "first"}}
	headers := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Get("X-Value")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	step := &HTTPTask{Task: &Task{}, Method: "GET", URL: server.URL, SuccessWhen: []*HTTPSuccess{{}},
		AdvanceOptions: &HTTPAdvanceOption{RequestOptions: &HTTPOptRequest{Headers: map[string]string{"X-Value": "{{V}}"}}}}
	data, err := json.Marshal(step)
	require.NoError(t, err)
	child := &MultiTask{Task: &Task{ConfigVars: []*ConfigVar{{ID: "id", Name: "V", Type: "global"}}},
		Steps: []*MultiStep{{Type: "http", TaskString: string(data)}, {Type: "http", TaskString: string(data)}}}
	task, err := NewTask("", child)
	require.NoError(t, err)
	require.NoError(t, task.RenderTemplateAndInit(values))
	values["id"] = Variable{Value: "second"}
	require.NoError(t, task.Run())
	require.Len(t, headers, 2)
	require.Equal(t, "first", <-headers)
	require.Equal(t, "first", <-headers)
}

func TestSharedBrowserTarget(t *testing.T) {
	binary := os.Getenv("DIALTEST_TEST_LIGHTPANDA")
	if binary == "" {
		t.Skip("set DIALTEST_TEST_LIGHTPANDA to exercise the real browser")
	}
	requests := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requests <- r.URL.Path:
		default:
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html><title>Shared test</title></html>")
	}))
	defer server.Close()
	child := &BrowserTask{Task: &Task{Name: "test", ConfigVars: []*ConfigVar{{Name: "START", ID: "s", Type: "global"}}},
		URL: "https://display.example.test", AdvanceOptions: &BrowserAdvanceOption{Engine: "lightpanda"},
		BrowserConfig: "name: test\ntarget: {{START}}\nsteps:\n  - action: goto\n"}
	task, err := NewTask("", child)
	require.NoError(t, err)
	task.SetOption(map[string]string{optionLightpandaPath: binary})
	require.NoError(t, task.CheckTask())
	require.NoError(t, task.RenderTemplateAndInit(map[string]Variable{"s": {Value: server.URL + "/from-binding"}}))
	require.NoError(t, task.Run())
	reasons, ok := task.CheckResult()
	require.True(t, ok, "%v", reasons)
	select {
	case path := <-requests:
		require.Equal(t, "/from-binding", path)
	default:
		t.Fatal("browser did not visit the resolved target")
	}
}
