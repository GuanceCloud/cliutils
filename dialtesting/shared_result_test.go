// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestSharedMultiResultTemplates(t *testing.T) {
	const secret = "synthetic+value/42"
	for _, tc := range []struct {
		name   string
		status int
		used   bool
	}{
		{"success", 200, true},
		{"failure with skipped step", 500, true},
		{"unused binding", 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.used && r.Header.Get("X-Check") != "prefix-"+secret {
					t.Error("missing rendered header")
				}
				w.Header().Set("X-Echo", secret)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(url.QueryEscape(secret)))
			}))
			defer server.Close()
			header, body := "constant", "plain"
			if tc.used {
				header, body = "prefix-{{TOKEN}}", "body={{TOKEN}}"
			}
			request := &HTTPTask{
				Task: &Task{AK: "internal-access-key"}, URL: server.URL + "/{{REGION}}", Method: "POST",
				SuccessWhen: []*HTTPSuccess{{StatusCode: []*SuccessOption{{Is: "200"}}}},
				AdvanceOptions: &HTTPAdvanceOption{
					RequestOptions: &HTTPOptRequest{Headers: map[string]string{"X-Check": header}},
					RequestBody:    &HTTPOptBody{BodyType: "text/plain", Body: body},
				},
			}
			step := resultJSON(request)
			multi := &MultiTask{
				Task: &Task{ConfigVars: []*ConfigVar{
					{ID: "id", Type: "global", Name: "TOKEN", Value: "stale-value"},
					{Name: "REGION", Value: "east"},
				}},
				Steps: []*MultiStep{
					{Type: "http", TaskString: step},
					{Type: "http", TaskString: step, ExtractedVars: []MultiExtractedVar{{Name: "hidden", Secure: true, Value: "stale-extract"}}},
				},
			}
			task, err := NewTask("", multi)
			require.NoError(t, err)
			require.NoError(t, task.RenderTemplateAndInit(map[string]Variable{"id": {Secure: true, Value: secret}}))
			require.NoError(t, task.Run())
			tags, fields := task.GetResults()
			wire := resultJSON([]any{tags, fields})
			for _, hidden := range []string{secret, url.QueryEscape(secret), "stale-value", "internal-access-key", "stale-extract"} {
				require.NotContains(t, wire, hidden)
			}
			require.JSONEq(t, `[{"name":"TOKEN","secure":true},{"name":"REGION","secure":false,"value":"east"}]`, fields["config_vars"].(string))
			var steps []map[string]any
			require.NoError(t, json.Unmarshal([]byte(fields["steps"].(string)), &steps))
			require.Len(t, steps, 2)
			require.Equal(t, request.URL, steps[0]["url"])
			require.EqualValues(t, tc.status, steps[0]["status_code"])
			require.Contains(t, steps[0], "response_time")
			require.Contains(t, fields["task"], header)
			var message map[string]any
			require.NoError(t, json.Unmarshal([]byte(steps[0]["message"].(string)), &message))
			require.Equal(t, header, message["request_header"].(map[string]any)["X-Check"])
			require.Equal(t, body, message["request_body"].(map[string]any)["body"])
			last := 1
			if tc.status != 200 {
				last = 0
				require.NotContains(t, steps[1], "status_code")
				require.Contains(t, steps[0], "fail_reason")
			}
			require.Equal(t, steps[last]["message"], fields["message"])
			_, again := task.GetResults()
			require.Equal(t, fields, again)
		})
	}
}

func TestSharedProtocolResultTemplates(t *testing.T) {
	for _, tc := range []struct {
		class, config, key, want string
	}{
		{ClassWebsocket, `"url":"ws://{{V}}","message":"hello {{V}}"`, "url", "ws://{{V}}"},
		{ClassTCP, `"host":"{{V}}","port":"443"`, "dest_host", "{{V}}"},
		{ClassSSL, `"host":"{{V}}","port":"443","server_name":"{{V}}"`, "server_name", "{{V}}"},
		{ClassICMP, `"host":"{{V}}"`, "dest_host", "{{V}}"},
		{ClassHeadless, `"url":"https://{{V}}","browser_config":"name: test\ntarget: https://{{V}}\nsteps:\n  - action: goto\n"`, "url", "https://{{V}}"},
	} {
		t.Run(tc.class, func(t *testing.T) {
			child, err := CreateTaskChild(tc.class)
			require.NoError(t, err)
			task, err := NewTask(`{"config_vars":[{"name":"V","id":"id","type":"global","secure":true}],"success_when":[{}],`+tc.config+`}`, child)
			require.NoError(t, err)
			const secret = "private.example.test"
			require.NoError(t, task.RenderTemplateAndInit(map[string]Variable{"id": {Value: secret}}))
			if b, ok := child.(*BrowserTask); ok {
				b.result.Steps = []browserDialStep{{Seq: 1, URL: secret, Screenshot: "hidden-image", Error: &browserDialError{Message: secret}}}
			}
			tags, fields := task.GetResults()
			require.Equal(t, tc.want, tags[tc.key])
			require.NotContains(t, resultJSON([]any{tags, fields}), secret)
			require.Contains(t, fields["task"], "{{V}}")
			switch tc.class {
			case ClassWebsocket:
				require.Equal(t, "hello {{V}}", fields["sent_message"])
			case ClassTCP:
				require.Contains(t, fields, "connection_status")
			case ClassHeadless:
				require.Contains(t, fields, "viewport_width")
				require.Contains(t, fields, "viewport_height")
				require.NotContains(t, fields["steps"], "hidden-image")
			}
		})
	}
}

func TestSharedResultKeepsMeasurements(t *testing.T) {
	task := &Task{
		ConfigVars: []*ConfigVar{{Name: "PORT", Type: TypeVariableGlobal, ID: "port"}},
		globalVars: map[string]Variable{"port": {Secure: true, Value: "80"}},
	}
	trace := `[{"port":80,"duration":80,"start":1700000000000000011,"name":"host:80"}]`
	require.JSONEq(t, `[{"duration":80,"start":1700000000000000011,"name":"host:[redacted]"}]`,
		scrubResultJSON(trace, task.sharedRedactor()))
}

func TestInlineSecureHTTPAssertionFailureRedactsEcho(t *testing.T) {
	const (
		secret   = "inline-secret-value+42/abc"
		fragment = "inline-secret-val"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Echo", string(body))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("echo=" + string(body) + " err=upstream_timeout"))
	}))
	defer server.Close()

	raw := `{
		"name": "inline-http",
		"url": "` + server.URL + `",
		"method": "POST",
		"config_vars": [{"name": "QA_MARK", "value": "` + secret + `", "secure": true}],
		"advance_options": {
			"request_options": {"headers": {"X-Token": "{{QA_MARK}}"}},
			"request_body": {"body_type": "text/plain", "body": "{{QA_MARK}}"}
		},
		"success_when": [{
			"body": [{"contains": "expected-not-found"}],
			"header": {"X-Echo": [{"is": "expected-header"}]}
		}]
	}`
	task, err := NewTask(raw, &HTTPTask{})
	require.NoError(t, err)
	require.NoError(t, task.RenderTemplateAndInit(nil))
	require.NoError(t, task.Run())

	tags, fields := task.GetResults()
	require.Equal(t, "FAIL", tags["status"])
	require.JSONEq(t, `[{"name":"QA_MARK","secure":true}]`, fields["config_vars"].(string))
	failReason, _ := fields["fail_reason"].(string)
	require.Contains(t, failReason, "response body: do not contains `expected-not-found', got `[redacted]'")
	require.Contains(t, failReason, "HTTP header `X-Echo': expect to be `expected-header', got `[redacted]'")
	require.NotContains(t, failReason, fragment)

	wire := resultJSON([]any{tags, fields})
	for _, hidden := range []string{secret, url.QueryEscape(secret), base64.StdEncoding.EncodeToString([]byte(secret))} {
		require.NotContains(t, wire, hidden)
	}
	var message map[string]any
	require.NoError(t, json.Unmarshal([]byte(fields["message"].(string)), &message))
	require.Equal(t, failReason, message["fail_reason"])
	require.Equal(t, "{{QA_MARK}}", message["request_body"].(map[string]any)["body"])
	require.Equal(t, "{{QA_MARK}}", message["request_header"].(map[string]any)["X-Token"])
	// Inline secure tasks keep scrubbed response details so non-secret diagnostics remain readable.
	require.Equal(t, "echo=[redacted] err=upstream_timeout", message["response_body"])

	reasons, _ := task.CheckResult()
	require.NotEmpty(t, reasons)
	require.NotContains(t, strings.Join(reasons, ";"), secret)
	require.NotContains(t, strings.Join(reasons, ";"), fragment)
}

func TestInlineSecureHTTPExpectedSecretAndPostScriptRedacted(t *testing.T) {
	const secret = "inline-secret-script-99"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"echo":"` + secret + `","ok":"visible"}`))
	}))
	defer server.Close()

	raw := `{
		"name": "inline-http-script",
		"url": "` + server.URL + `",
		"method": "GET",
		"config_vars": [{"name": "SEC", "value": "` + secret + `", "secure": true}],
		"post_script": "d = load_json(response[\"body\"])\nvars[\"leaked\"] = d[\"echo\"]\nvars[\"safe\"] = d[\"ok\"]\nresult[\"is_failed\"] = true\nresult[\"error_message\"] = \"script failed: \" + d[\"echo\"]",
		"success_when": [{
			"status_code": [{"is": "200"}],
			"body": [{"is": "{{SEC}}"}, {"is_not": "{\"echo\":\"{{SEC}}\",\"ok\":\"visible\"}"}]
		}]
	}`
	task, err := NewTask(raw, &HTTPTask{})
	require.NoError(t, err)
	require.NoError(t, task.RenderTemplateAndInit(nil))
	require.NoError(t, task.Run())

	tags, fields := task.GetResults()
	require.Equal(t, "FAIL", tags["status"])
	failReason, _ := fields["fail_reason"].(string)
	require.Contains(t, failReason, "HTTP status: expect to be `200', got `500'")
	require.Contains(t, failReason, "response body: expect to be `{{SEC}}', got `[redacted]'")
	require.Contains(t, failReason, `response body: shoud not be {"echo":"{{SEC}}","ok":"visible"}`)
	require.Contains(t, failReason, "script failed: [redacted]")
	require.NotContains(t, resultJSON([]any{tags, fields}), secret)

	vars := task.GetPostScriptVars()
	require.NotNil(t, vars)
	require.Equal(t, "[redacted]", vars["leaked"])
	require.Equal(t, "visible", vars["safe"])
}

func TestInlineSecureWebsocketAssertionFailureRedactsEcho(t *testing.T) {
	const (
		secret   = "ws-inline-secret-token-77"
		fragment = "ws-inline-sec"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		mt, msg, err := conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteMessage(mt, append(msg, []byte("|status=err")...)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	wsURL := strings.Replace(server.URL, "http:", "ws:", 1)
	raw := `{
		"name": "inline-ws",
		"url": "` + wsURL + `",
		"message": "{{QA_MARK}}",
		"config_vars": [{"name": "QA_MARK", "value": "` + secret + `", "secure": true}],
		"success_when": [{
			"response_message": [{"is": "expected-not-found"}]
		}]
	}`
	task, err := NewTask(raw, &WebsocketTask{})
	require.NoError(t, err)
	require.NoError(t, task.RenderTemplateAndInit(nil))
	require.NoError(t, task.Run())

	tags, fields := task.GetResults()
	require.Equal(t, "FAIL", tags["status"])
	require.JSONEq(t, `[{"name":"QA_MARK","secure":true}]`, fields["config_vars"].(string))
	require.Equal(t, "{{QA_MARK}}", fields["sent_message"])
	require.Equal(t, "[redacted]|status=err", fields["response_message"])
	require.Equal(t, "response message: expect to be `expected-not-found', got `[redacted]'", fields["fail_reason"])

	wire := resultJSON([]any{tags, fields})
	require.NotContains(t, wire, secret)
	require.NotContains(t, fields["fail_reason"], fragment)

	var message map[string]any
	require.NoError(t, json.Unmarshal([]byte(fields["message"].(string)), &message))
	require.Equal(t, fields["fail_reason"], message["fail_reason"])
}

func TestInlineSecureMultiAndNonSecureControl(t *testing.T) {
	const secret = "multi-inline-secret-55"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("echo:" + string(body)))
	}))
	defer server.Close()

	step := resultJSON(&HTTPTask{
		URL:    server.URL,
		Method: "POST",
		AdvanceOptions: &HTTPAdvanceOption{
			RequestBody: &HTTPOptBody{BodyType: "text/plain", Body: "{{SEC}}"},
		},
		SuccessWhen: []*HTTPSuccess{{Body: []*SuccessOption{{Contains: "never-matches"}}}},
	})

	multi := &MultiTask{
		Task: &Task{ConfigVars: []*ConfigVar{{Name: "SEC", Value: secret, Secure: true}}},
		Steps: []*MultiStep{
			{Type: stepTypeHTTP, TaskString: step},
		},
	}
	task, err := NewTask("", multi)
	require.NoError(t, err)
	require.NoError(t, task.RenderTemplateAndInit(nil))
	require.NoError(t, task.Run())
	tags, fields := task.GetResults()
	require.Equal(t, "FAIL", tags["status"])
	require.Contains(t, fields["fail_reason"], "response body: do not contains `never-matches', got `[redacted]'")
	require.NotContains(t, resultJSON([]any{tags, fields}), secret)

	// Multi-step task: step 1 extracts a secure variable used by step 2 whose assertion fails.
	const extractedSecret = "step1-extracted-secret-88"
	step1Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"token":"` + extractedSecret + `"}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("echo:" + string(body)))
	}))
	defer step1Server.Close()

	loginStep := resultJSON(&HTTPTask{
		URL:        step1Server.URL + "/login",
		Method:     "GET",
		PostScript: `d = load_json(response["body"]); vars["tok"] = d["token"]; result["is_failed"] = false`,
	})
	useStep := resultJSON(&HTTPTask{
		URL:    step1Server.URL + "/echo",
		Method: "POST",
		AdvanceOptions: &HTTPAdvanceOption{
			RequestBody: &HTTPOptBody{BodyType: "text/plain", Body: "{{TOK}}"},
		},
		SuccessWhen: []*HTTPSuccess{{Body: []*SuccessOption{{Contains: "never-matches"}}}},
	})
	multiExtracted := &MultiTask{
		Task: &Task{},
		Steps: []*MultiStep{
			{Type: stepTypeHTTP, TaskString: loginStep, ExtractedVars: []MultiExtractedVar{{Name: "TOK", Field: "tok", Secure: true}}},
			{Type: stepTypeHTTP, TaskString: useStep},
		},
	}
	extTask, err := NewTask("", multiExtracted)
	require.NoError(t, err)
	require.NoError(t, extTask.RenderTemplateAndInit(nil))
	require.NoError(t, extTask.Run())
	extTags, extFields := extTask.GetResults()
	require.Equal(t, "FAIL", extTags["status"])
	require.Contains(t, extFields["fail_reason"], "response body: do not contains `never-matches', got `[redacted]'")
	require.NotContains(t, resultJSON([]any{extTags, extFields}), extractedSecret)

	// Non-secure inline variable keeps full response echo in fail_reason.
	plainTask, err := NewTask(`{
		"name": "plain-http",
		"url": "`+server.URL+`",
		"method": "POST",
		"config_vars": [{"name": "PLAIN", "value": "visible-marker", "secure": false}],
		"advance_options": {"request_body": {"body_type": "text/plain", "body": "{{PLAIN}}"}},
		"success_when": [{"body": [{"contains": "never-matches"}]}]
	}`, &HTTPTask{})
	require.NoError(t, err)
	require.NoError(t, plainTask.RenderTemplateAndInit(nil))
	require.NoError(t, plainTask.Run())
	_, plainFields := plainTask.GetResults()
	require.Equal(t, "response body: do not contains `never-matches', got `echo:visible-marker'", plainFields["fail_reason"])
}

func TestInlineSecureTCPAndGRPCAssertionFailureRedactsEcho(t *testing.T) {
	const secret = "proto-inline-secret-33"
	tcpTask := &TCPTask{
		Task:            &Task{ConfigVars: []*ConfigVar{{Name: "SEC", Value: secret, Secure: true}}},
		Host:            "example.test",
		Port:            "443",
		SuccessWhen:     []*TCPSuccess{{ResponseMessage: []*SuccessOption{{Is: "pong"}}}},
		responseMessage: "echo-" + secret,
	}
	task, err := NewTask("", tcpTask)
	require.NoError(t, err)
	tags, fields := task.GetResults()
	require.Equal(t, "FAIL", tags["status"])
	require.Equal(t, "response message: expect to be `pong', got `[redacted]'", fields["fail_reason"])
	require.Equal(t, "echo-[redacted]", fields["response_message"])
	require.NotContains(t, resultJSON([]any{tags, fields}), secret)

	grpcTask := &GRPCTask{
		Task:        &Task{ConfigVars: []*ConfigVar{{Name: "SEC", Value: secret, Secure: true}}},
		Server:      "example.test:443",
		SuccessWhen: []*GRPCSuccess{{Body: []*SuccessOption{{Contains: "expected"}}}},
		result:      []byte(`{"echo":"` + secret + `"}`),
	}
	gTask, err := NewTask("", grpcTask)
	require.NoError(t, err)
	gTags, gFields := gTask.GetResults()
	require.Equal(t, "FAIL", gTags["status"])
	require.Equal(t, "response body: do not contains `expected', got `[redacted]'", gFields["fail_reason"])
	require.NotContains(t, resultJSON([]any{gTags, gFields}), secret)
}

func TestInlineSecureReviewRegressions(t *testing.T) {
	t.Run("computed template assertion operand hides transformed secret", func(t *testing.T) {
		const secret = "hex-secret-42"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("mismatch"))
		}))
		defer server.Close()

		task, err := NewTask(`{
			"name": "computed-operand",
			"url": "`+server.URL+`",
			"method": "GET",
			"config_vars": [{"name": "SEC", "value": "`+secret+`", "secure": true}],
			"success_when": [{"body": [{"is": "{{printf \"%x\" SEC}}"}]}]
		}`, &HTTPTask{})
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		require.NoError(t, task.Run())

		_, fields := task.GetResults()
		require.Contains(t, fields["fail_reason"], "{{printf \"%x\" SEC}}")
		require.NotContains(t, resultJSON(fields), "6865782d7365637265742d3432")
		reasons, _ := task.CheckResult()
		require.NotContains(t, strings.Join(reasons, ";"), "6865782d7365637265742d3432")
	})

	t.Run("netpath inline secret redacted in init error", func(t *testing.T) {
		const secret = "netpath-proto-secret"
		task, err := NewTask(`{
			"external_id": "np-1",
			"frequency": "1m",
			"host": "example.test",
			"protocol": "{{SEC}}",
			"config_vars": [{"name": "SEC", "value": "`+secret+`", "secure": true}],
			"success_when": [{"e2e_status": [{"op": "eq", "target": "reached"}]}]
		}`, &NetPathTask{})
		require.NoError(t, err)
		err = task.RenderTemplateAndInit(nil)
		require.Error(t, err)
		require.NotContains(t, err.Error(), secret)
		require.Contains(t, err.Error(), "[redacted]")
	})

	t.Run("multi step-local secret, producing-step failure, and final step postScriptVars", func(t *testing.T) {
		const (
			stepSecret      = "step-local-secret-11"
			extractedSecret = "123456"
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/fail-login" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"token":"` + extractedSecret + `"}`))
				return
			}
			if r.URL.Path == "/login" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"token":` + extractedSecret + `}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"num":` + extractedSecret + `,"ok":200}`))
		}))
		defer server.Close()

		// Case 1: step-local config_var + producing step fails status assertion.
		failStep := resultJSON(&HTTPTask{
			Task:       &Task{ConfigVars: []*ConfigVar{{Name: "LOCAL", Value: stepSecret, Secure: true}}},
			URL:        server.URL + "/fail-login",
			Method:     "GET",
			PostScript: `d = load_json(response["body"]); vars["tok"] = d["token"]; result["is_failed"] = false`,
			SuccessWhen: []*HTTPSuccess{
				{StatusCode: []*SuccessOption{{Is: "200"}}},
			},
		})
		skippedStep := resultJSON(&HTTPTask{
			Task:   &Task{ConfigVars: []*ConfigVar{{Name: "SKIP_SEC", Value: "skipped-secret-22", Secure: true}}},
			URL:    server.URL + "/echo",
			Method: "GET",
		})
		multiFail := &MultiTask{
			Task: &Task{},
			Steps: []*MultiStep{
				{Type: stepTypeHTTP, TaskString: failStep, ExtractedVars: []MultiExtractedVar{{Name: "TOK", Field: "tok", Secure: true}}},
				{Type: stepTypeHTTP, TaskString: skippedStep},
			},
		}
		task, err := NewTask("", multiFail)
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		require.NoError(t, task.Run())
		tags, fields := task.GetResults()
		wire := resultJSON([]any{tags, fields})
		require.NotContains(t, wire, stepSecret)
		require.NotContains(t, wire, "skipped-secret-22")
		require.NotContains(t, wire, extractedSecret)

		// Case 2: final step returns numeric secret in postScriptVars.
		okLogin := resultJSON(&HTTPTask{
			URL:        server.URL + "/login",
			Method:     "GET",
			PostScript: `d = load_json(response["body"]); vars["tok"] = d["token"]; result["is_failed"] = false`,
		})
		finalStep := resultJSON(&HTTPTask{
			URL:        server.URL + "/echo",
			Method:     "GET",
			PostScript: `d = load_json(response["body"]); vars["num"] = d["num"]; vars["ok"] = d["ok"]; result["is_failed"] = false`,
		})
		multiVars := &MultiTask{
			Task: &Task{},
			Steps: []*MultiStep{
				{Type: stepTypeHTTP, TaskString: okLogin, ExtractedVars: []MultiExtractedVar{{Name: "TOK", Field: "tok", Secure: true}}},
				{Type: stepTypeHTTP, TaskString: finalStep},
			},
		}
		vTask, err := NewTask("", multiVars)
		require.NoError(t, err)
		require.NoError(t, vTask.RenderTemplateAndInit(nil))
		require.NoError(t, vTask.Run())
		vars := vTask.GetPostScriptVars()
		require.NotNil(t, vars)
		require.Equal(t, "[redacted]", vars["num"])
		require.EqualValues(t, 200, vars["ok"])
	})

	t.Run("task Clear isolates ExtractedVars across executions", func(t *testing.T) {
		task, err := NewTask(`{"url":"http://example.test/{{EXT}}","method":"GET","success_when":[{}]}`, &HTTPTask{})
		require.NoError(t, err)
		task.AddExtractedVar(&ConfigVar{Name: "EXT", Value: "first-secret", Secure: true})
		require.NoError(t, task.RenderTemplateAndInit(nil))
		task.Clear()
		require.Empty(t, task.(*HTTPTask).ExtractedVars)
		err = task.RenderTemplateAndInit(nil)
		require.Error(t, err)
	})

	t.Run("numeric secret exact-match does not corrupt unrelated numbers", func(t *testing.T) {
		task := &Task{ConfigVars: []*ConfigVar{{Name: "PIN", Value: "2", Secure: true}}}
		vars := scrubVars(Vars{"pin": float64(2), "status": float64(200), "secret_2": "val"}, task.sharedRedactor(), task.secureScalarSet())
		require.Equal(t, "[redacted]", vars["pin"])
		require.EqualValues(t, 200, vars["status"])
		require.Equal(t, "val", vars["secret_[redacted]"])
	})

	t.Run("script error redacted before truncation boundary", func(t *testing.T) {
		const secret = "boundary-secret-token-xyz"
		padding := strings.Repeat("a", MaxErrorMessageSize-5)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(padding + secret))
		}))
		defer server.Close()

		task, err := NewTask(`{
			"name": "script-truncate",
			"url": "`+server.URL+`",
			"method": "GET",
			"config_vars": [{"name": "SEC", "value": "`+secret+`", "secure": true}],
			"post_script": "result[\"is_failed\"] = true\nresult[\"error_message\"] = response[\"body\"]"
		}`, &HTTPTask{})
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		require.NoError(t, task.Run())

		_, fields := task.GetResults()
		require.NotContains(t, fields["fail_reason"], "bound")
		require.NotContains(t, resultJSON(fields), secret)
	})

	t.Run("deterministic idempotent redaction for secret substring of placeholder and MaxMsgSize bound", func(t *testing.T) {
		longExpected := strings.Repeat("x", MaxMsgSize+256)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("red-echo"))
		}))
		defer server.Close()

		task, err := NewTask(`{
			"name": "red task",
			"url": "`+server.URL+`",
			"method": "GET",
			"config_vars": [{"name": "SEC", "value": "red", "secure": true}],
			"success_when": [{"body": [{"contains": "`+longExpected+`"}]}]
		}`, &HTTPTask{})
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		require.NoError(t, task.Run())

		tags1, fields1 := task.GetResults()
		tags2, fields2 := task.GetResults()
		require.Equal(t, tags1, tags2)
		require.Equal(t, fields1, fields2)
		require.Equal(t, "[redacted] task", tags1["name"])
		require.NotContains(t, fields1["fail_reason"], "[[redacted]")
		msg, _ := fields1["message"].(string)
		require.LessOrEqual(t, len(msg), MaxMsgSize)
		require.True(t, json.Valid([]byte(msg)))
	})

	t.Run("DNS inline secret preserves redacted name and fixed OK status", func(t *testing.T) {
		port := dnsFixturePlain(t, dnsFixtureReply, false)
		task := dnsFixtureTask(t, "udp", port)
		task.Name = "check example.com"
		task.ConfigVars = []*ConfigVar{
			{Name: "status_secret", Value: "OK", Secure: true},
			{Name: "domain_secret", Value: "example.com", Secure: true},
		}
		_, err := NewTask("", task)
		require.NoError(t, err)
		fields := dnsAssertRun(t, task, true)
		tags, _ := task.GetResults()
		require.Equal(t, "OK", tags["status"])
		require.NotContains(t, tags["name"], "example.com")
		var msg map[string]any
		require.NoError(t, json.Unmarshal([]byte(fields["message"].(string)), &msg))
		require.Equal(t, "OK", msg["status"])
	})

	t.Run("HTTP response_body redacts boundary secret and Basic Auth echo", func(t *testing.T) {
		const pass = "boundary-secret-password-99"
		expectedAuth := base64.StdEncoding.EncodeToString([]byte("alice:" + pass))
		prefix := "auth=Basic " + expectedAuth + " "
		padding := strings.Repeat("b", MaxBodySize-len(prefix)-6)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Auth-Echo", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("auth=" + r.Header.Get("Authorization") + " " + padding + pass))
		}))
		defer server.Close()

		task, err := NewTask(`{
			"name": "auth-inline",
			"url": "`+server.URL+`",
			"method": "GET",
			"config_vars": [{"name": "PASS", "value": "`+pass+`", "secure": true}],
			"advance_options": {
				"request_options": {"auth": {"username": "alice", "password": "{{PASS}}"}}
			},
			"success_when": [{"status_code": [{"is": "200"}]}]
		}`, &HTTPTask{})
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		require.NoError(t, task.Run())

		tags, fields := task.GetResults()
		wire := resultJSON([]any{tags, fields})
		require.NotContains(t, wire, pass)
		require.NotContains(t, wire, expectedAuth)
		require.NotContains(t, wire, "boundary-")
	})

	t.Run("multi downstream non-secure extraction scrubs inherited secret without altering array format", func(t *testing.T) {
		const secret = "inherited-tok-42"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			switch r.URL.Path {
			case "/s1":
				_, _ = w.Write([]byte(`{"tok":"` + secret + `","items":["a","b"]}`))
			default:
				_, _ = w.Write([]byte(`{"echo":"seen:` + r.Header.Get("X-Tok") + `","got_items":"` + r.Header.Get("X-Items") + `"}`))
			}
		}))
		defer server.Close()

		s1 := resultJSON(&HTTPTask{
			URL:        server.URL + "/s1",
			Method:     "GET",
			PostScript: `d = load_json(response["body"]); vars["tok"] = d["tok"]; vars["items"] = d["items"]; result["is_failed"] = false`,
		})
		s2 := resultJSON(&HTTPTask{
			URL:    server.URL + "/s2",
			Method: "GET",
			AdvanceOptions: &HTTPAdvanceOption{
				RequestOptions: &HTTPOptRequest{Headers: map[string]string{"X-Tok": "{{TOK}}", "X-Items": "{{ITEMS}}"}},
			},
			PostScript: `d = load_json(response["body"]); vars["echo"] = d["echo"]; vars["got_items"] = d["got_items"]; result["is_failed"] = false`,
		})
		multi := &MultiTask{
			Task: &Task{},
			Steps: []*MultiStep{
				{
					Type:       stepTypeHTTP,
					TaskString: s1,
					ExtractedVars: []MultiExtractedVar{
						{Name: "TOK", Field: "tok", Secure: true},
						{Name: "ITEMS", Field: "items"},
					},
				},
				{
					Type:       stepTypeHTTP,
					TaskString: s2,
					ExtractedVars: []MultiExtractedVar{
						{Name: "ECHO", Field: "echo"},
						{Name: "GOT_ITEMS", Field: "got_items"},
					},
				},
			},
		}
		task, err := NewTask("", multi)
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		require.NoError(t, task.Run())

		_, fields := task.GetResults()
		require.NotContains(t, fields["steps"], secret)
		var steps []MultiStep
		require.NoError(t, json.Unmarshal([]byte(fields["steps"].(string)), &steps))
		require.Len(t, steps, 2)
		require.Equal(t, "seen:[redacted]", steps[1].ExtractedVars[0].Value)
		require.Equal(t, "[a b]", steps[1].ExtractedVars[1].Value)
	})

	t.Run("http url error masks literal userinfo password alongside inline secret", func(t *testing.T) {
		require.Equal(t, "http://user:xxxxx@host:8080/{{SEC}}", redactURLUserinfoPassword("http://user:literalpass@host:8080/{{SEC}}"))
		require.Equal(t, "http://user:xxxxx@{{HOST}}:{{PORT}}/path", redactURLUserinfoPassword("http://user:p@ss@{{HOST}}:{{PORT}}/path"))
		require.Equal(t, `http://{{urlencode "team/user"}}:xxxxx@host/{{SEC}}`, redactURLUserinfoPassword(`http://{{urlencode "team/user"}}:literalpass@host/{{SEC}}`))
		require.Equal(t, `http://{{printf "%s:%s" "a" "b"}}:xxxxx@host/{{SEC}}`, redactURLUserinfoPassword(`http://{{printf "%s:%s" "a" "b"}}:literalpass@host/{{SEC}}`))
		require.Equal(t, "http://user@host/path", redactURLUserinfoPassword("http://user@host/path"))
		require.Equal(t, "http://host/path?email=a:b@c.com", redactURLUserinfoPassword("http://host/path?email=a:b@c.com"))

		const literalPass = "literal-userinfo-pass-99"
		const secret = "inline-path-secret-88"
		// Bind and close a local listener to get an immediately refused port.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := ln.Addr().String()
		require.NoError(t, ln.Close())

		task, err := NewTask(`{
			"name": "http-userinfo-err",
			"method": "GET",
			"url": "http://alice:`+literalPass+`@`+addr+`/{{SEC}}",
			"config_vars": [
				{"name": "SEC", "value": "`+secret+`", "secure": true}
			],
			"success_when": [{"status_code": [{"is": "200"}]}]
		}`, &HTTPTask{})
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		require.NoError(t, task.Run())

		tags, fields := task.GetResults()
		wire := resultJSON([]any{tags, fields})
		require.NotContains(t, wire, secret)
		require.NotContains(t, fields["fail_reason"], literalPass)
		require.NotContains(t, fields["message"], literalPass)
		require.Contains(t, fields["fail_reason"], "alice:xxxxx@")
		require.Contains(t, fields["fail_reason"], "{{SEC}}")
	})

	t.Run("http large response body scrub stays bounded and redacts boundary secrets", func(t *testing.T) {
		// 1. Expanding case: 1 MiB of "0" with short secret "0".
		task, err := NewTask(`{
			"name": "http-large-body",
			"method": "GET",
			"url": "http://example.invalid",
			"config_vars": [
				{"name": "ZERO", "value": "0", "secure": true}
			],
			"success_when": [{"status_code": [{"is": "200"}]}]
		}`, &HTTPTask{})
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))

		httpTask := task.(*HTTPTask)
		httpTask.resp = &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}}
		httpTask.respBody = bytes.Repeat([]byte("0"), 1<<20)

		scrub, maxFormLen := httpTask.sharedRedactorWithMaxLen()
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		truncated := scrubTruncateBytes(scrub, maxFormLen, httpTask.respBody, MaxBodySize)
		runtime.ReadMemStats(&after)
		require.LessOrEqual(t, len(truncated), MaxBodySize+3)
		require.True(t, strings.HasSuffix(truncated, "..."))
		require.NotContains(t, truncated, "0")
		// Only a bounded window around MaxBodySize is copied and scrubbed.
		require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(512<<10))

		_, fields := task.GetResults()
		var msg map[string]any
		require.NoError(t, json.Unmarshal([]byte(fields["message"].(string)), &msg))
		respBody, _ := msg["response_body"].(string)
		require.LessOrEqual(t, len(respBody), MaxBodySize+3)
		require.NotContains(t, respBody, "0")

		// 2. Large non-matching 8 MiB response avoids copying/scanning the full body.
		largeCleanBody := bytes.Repeat([]byte("x"), 8<<20)
		cleanTask := &Task{ConfigVars: []*ConfigVar{{Name: "S", Value: "super-secret-value-12345", Secure: true}}}
		cleanScrub, cleanMax := cleanTask.sharedRedactorWithMaxLen()
		runtime.GC()
		runtime.ReadMemStats(&before)
		cleanOut := scrubTruncateBytes(cleanScrub, cleanMax, largeCleanBody, MaxBodySize)
		runtime.ReadMemStats(&after)
		require.Equal(t, strings.Repeat("x", MaxBodySize)+"...", cleanOut)
		require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(512<<10))

		// 3. Boundary-straddling secret across MaxBodySize (check 5-byte exposed prefix).
		const boundarySecret = "BOUNDARY_SECRET_TOKEN_XYZ"
		straddleBody := append(bytes.Repeat([]byte("a"), MaxBodySize-5), []byte(boundarySecret+"tail")...)
		straddleTask := &Task{ConfigVars: []*ConfigVar{{Name: "S", Value: boundarySecret, Secure: true}}}
		straddleScrub, straddleMax := straddleTask.sharedRedactorWithMaxLen()
		straddleOut := scrubTruncateBytes(straddleScrub, straddleMax, straddleBody, MaxBodySize)
		require.NotContains(t, straddleOut, boundarySecret[:5])
		require.NotContains(t, straddleOut, boundarySecret)
		require.Equal(t, strings.Repeat("a", MaxBodySize-5)+"[reda...", straddleOut)

		// 4. Shrinking case: repeated long secret beyond MaxBodySize leaves no partial leak.
		longSecret := strings.Repeat("S", 100)
		shrinkBody := bytes.Repeat([]byte(longSecret), 200)
		shrinkTask := &Task{ConfigVars: []*ConfigVar{{Name: "L", Value: longSecret, Secure: true}}}
		shrinkScrub, shrinkMax := shrinkTask.sharedRedactorWithMaxLen()
		shrinkOut := scrubTruncateBytes(shrinkScrub, shrinkMax, shrinkBody, MaxBodySize)
		require.NotContains(t, shrinkOut, "SSS")
		require.Equal(t, strings.Repeat("[redacted]", 200), shrinkOut)
	})

	t.Run("browser inline short secret preserves browser_run_id and screenshot metadata", func(t *testing.T) {
		task := &BrowserTask{
			Task: &Task{
				Name: "browser-inline-short",
				ConfigVars: []*ConfigVar{
					{Name: "DIGIT", Value: "1", Secure: true},
				},
			},
			result: browserDialRun{
				RunID:      "run-12345",
				Status:     "fail",
				FailReason: "expected 1 to match",
				Steps: []browserDialStep{
					{
						Seq:        1,
						Name:       "login-1",
						Status:     "fail",
						StartedAt:  "2026-12-16T01:02:03Z",
						EndedAt:    "2026-12-16T01:02:04Z",
						Screenshot: "/tmp/run-12345/step-1.png",
						Error:      &browserDialError{Message: "token 1 rejected"},
					},
				},
				RetryRecords: []browserRetryRecord{
					{
						Attempt:      1,
						BrowserRunID: "run-12345",
						Status:       "fail",
						StartedAt:    "2026-12-16T01:02:03Z",
						EndedAt:      "2026-12-16T01:02:04Z",
						FailReason:   "token 1 rejected",
					},
				},
			},
		}
		task.child = task

		_, fields := task.GetResults()
		require.Equal(t, "run-12345", fields["browser_run_id"])
		require.NotContains(t, fields["fail_reason"], "1")

		var steps []map[string]any
		require.NoError(t, json.Unmarshal([]byte(fields["steps"].(string)), &steps))
		require.Len(t, steps, 1)
		require.Equal(t, "/tmp/run-12345/step-1.png", steps[0]["screenshot"])
		require.Equal(t, "2026-12-16T01:02:03Z", steps[0]["started_at"])
		require.Equal(t, "2026-12-16T01:02:04Z", steps[0]["ended_at"])
		stepErr, _ := steps[0]["error"].(map[string]any)
		require.NotContains(t, stepErr["message"], "1")

		var retries []map[string]any
		require.NoError(t, json.Unmarshal([]byte(fields["retry_records"].(string)), &retries))
		require.Len(t, retries, 1)
		require.Equal(t, "run-12345", retries[0]["browser_run_id"])
		require.Equal(t, "2026-12-16T01:02:03Z", retries[0]["started_at"])
		require.Equal(t, "2026-12-16T01:02:04Z", retries[0]["ended_at"])
		require.NotContains(t, retries[0]["fail_reason"], "1")
	})

	t.Run("browser strict shared secret preserves retry browser_run_id while deleting screenshot", func(t *testing.T) {
		task := &BrowserTask{
			Task: &Task{
				Name: "browser-shared-short",
				ConfigVars: []*ConfigVar{
					{ID: "v-4", Name: "DIGIT", Type: TypeVariableGlobal, Secure: true},
				},
				globalVars: map[string]Variable{
					"v-4": {Value: "4", Secure: true},
				},
			},
			result: browserDialRun{
				RunID:      "550e8400-e29b-41d4-a716-446655440000",
				Status:     "fail",
				FailReason: "failed 4",
				Steps: []browserDialStep{
					{
						Seq:        1,
						Name:       "step-1",
						Status:     "fail",
						Screenshot: "/tmp/550e8400/step-1.png",
					},
				},
				RetryRecords: []browserRetryRecord{
					{
						Attempt:      1,
						BrowserRunID: "550e8400-e29b-41d4-a716-446655440000",
						Status:       "fail",
						FailReason:   "failed 4",
					},
				},
			},
		}
		task.child = task

		_, fields := task.GetResults()
		require.Equal(t, "550e8400-e29b-41d4-a716-446655440000", fields["browser_run_id"])
		var steps []map[string]any
		require.NoError(t, json.Unmarshal([]byte(fields["steps"].(string)), &steps))
		_, hasScreenshot := steps[0]["screenshot"]
		require.False(t, hasScreenshot)

		var retries []map[string]any
		require.NoError(t, json.Unmarshal([]byte(fields["retry_records"].(string)), &retries))
		require.Equal(t, fields["browser_run_id"], retries[0]["browser_run_id"])
		require.Equal(t, sharedFailure, retries[0]["fail_reason"])
	})

	t.Run("multi step runExtractedVars are protected on cross-origin redirect", func(t *testing.T) {
		const secret = "step-extracted-redirect-secret"
		var leakedHeader, leakedBody string
		targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leakedHeader = r.Header.Get("X-Step-Secret")
			body, _ := io.ReadAll(r.Body)
			leakedBody = string(body)
			w.WriteHeader(http.StatusOK)
		}))
		defer targetServer.Close()

		originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/s1":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"tok":"` + secret + `"}`))
			default:
				http.Redirect(w, r, targetServer.URL+"/dest", http.StatusTemporaryRedirect)
			}
		}))
		defer originServer.Close()

		s1 := resultJSON(&HTTPTask{
			URL:        originServer.URL + "/s1",
			Method:     "GET",
			PostScript: `d = load_json(response["body"]); vars["tok"] = d["tok"]; result["is_failed"] = false`,
		})
		s2 := resultJSON(&HTTPTask{
			URL:    originServer.URL + "/s2",
			Method: "POST",
			AdvanceOptions: &HTTPAdvanceOption{
				RequestOptions: &HTTPOptRequest{
					FollowRedirect: true,
					Headers:        map[string]string{"X-Step-Secret": "{{TOK}}"},
				},
				RequestBody: &HTTPOptBody{
					BodyType: "text/plain",
					Body:     "token={{TOK}}",
				},
			},
			SuccessWhen: []*HTTPSuccess{{StatusCode: []*SuccessOption{{Is: "200"}}}},
		})
		multi := &MultiTask{
			Task: &Task{},
			Steps: []*MultiStep{
				{
					Type:          stepTypeHTTP,
					TaskString:    s1,
					ExtractedVars: []MultiExtractedVar{{Name: "TOK", Field: "tok", Secure: true}},
				},
				{
					Type:       stepTypeHTTP,
					TaskString: s2,
				},
			},
		}
		task, err := NewTask("", multi)
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		require.NoError(t, task.Run())

		require.Empty(t, leakedHeader)
		require.Empty(t, leakedBody)
		tags, fields := task.GetResults()
		require.Equal(t, "FAIL", tags["status"])
		require.NotContains(t, resultJSON([]any{tags, fields}), secret)
	})

	t.Run("is_not preserves raw template while redacting non-template literals", func(t *testing.T) {
		const secret = "is-not-inline-secret-42"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			if r.URL.Path == "/tmpl" {
				_, _ = w.Write([]byte("echo-" + secret))
				return
			}
			_, _ = w.Write([]byte("literal-resp"))
		}))
		defer server.Close()

		// 1. Template operand preserves raw template without leaking secret.
		tmplTask, err := NewTask(`{
			"name": "is-not-template",
			"method": "GET",
			"url": "`+server.URL+`/tmpl",
			"config_vars": [{"name": "SEC", "value": "`+secret+`", "secure": true}],
			"success_when": [{"body": [{"is_not": "echo-{{SEC}}"}]}]
		}`, &HTTPTask{})
		require.NoError(t, err)
		require.NoError(t, tmplTask.RenderTemplateAndInit(nil))
		require.NoError(t, tmplTask.Run())
		tags, fields := tmplTask.GetResults()
		require.Equal(t, "FAIL", tags["status"])
		require.Equal(t, "response body: shoud not be echo-{{SEC}}", fields["fail_reason"])
		require.NotContains(t, resultJSON([]any{tags, fields}), secret)

		// 2. Non-template literal operand stays redacted when task has secure variable.
		litTask, err := NewTask(`{
			"name": "is-not-literal-secure",
			"method": "GET",
			"url": "`+server.URL+`/lit",
			"config_vars": [{"name": "SEC", "value": "`+secret+`", "secure": true}],
			"success_when": [{"body": [{"is_not": "literal-resp"}]}]
		}`, &HTTPTask{})
		require.NoError(t, err)
		require.NoError(t, litTask.RenderTemplateAndInit(nil))
		require.NoError(t, litTask.Run())
		tags, fields = litTask.GetResults()
		require.Equal(t, "FAIL", tags["status"])
		require.Equal(t, "response body: shoud not be [redacted]", fields["fail_reason"])
		require.NotContains(t, resultJSON([]any{tags, fields}), secret)

		// 3. Non-secure control keeps literal operand unchanged.
		plainTask, err := NewTask(`{
			"name": "is-not-literal-plain",
			"method": "GET",
			"url": "`+server.URL+`/lit",
			"success_when": [{"body": [{"is_not": "literal-resp"}]}]
		}`, &HTTPTask{})
		require.NoError(t, err)
		require.NoError(t, plainTask.RenderTemplateAndInit(nil))
		require.NoError(t, plainTask.Run())
		tags, fields = plainTask.GetResults()
		require.Equal(t, "FAIL", tags["status"])
		require.Equal(t, "response body: shoud not be literal-resp", fields["fail_reason"])
	})
}
