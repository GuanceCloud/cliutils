// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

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
