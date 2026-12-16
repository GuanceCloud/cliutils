// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

const sharedFailure = "dialtesting request failed"

// Use the saved task for configuration, including computed templates that
// cannot be reconstructed by replacing the final variable value.
func (t *Task) protectResult(tags map[string]string, fields map[string]any, strictShared bool) {
	scrub, maxFormLen := t.sharedRedactorWithMaxLen()
	var raw map[string]any
	if json.Unmarshal([]byte(t.getRawTask()), &raw) != nil || raw == nil {
		raw = map[string]any{}
	}
	sanitizeSharedConfig(raw, scrub)
	fields["task"] = resultJSON(raw)
	for key, value := range tags {
		switch key {
		case "status", "proto", "browser_engine", "dns_protocol", "status_code_class", "viewport":
			continue
		case "method":
			if t.Class() == ClassGRPC {
				tags[key] = scrub.Replace(value)
			}
		case "status_code_string":
			if code, ok := fields["status_code"].(int); ok {
				tags[key] = strings.TrimSpace(strconv.Itoa(code) + " " + http.StatusText(code))
			}
		default:
			tags[key] = scrub.Replace(value)
		}
	}
	if strictShared {
		tags["name"] = t.Name
	} else if _, isDNS := t.child.(*DNSTask); !isDNS && t.Name != "" {
		tags["name"] = scrub.Replace(t.Name)
	}
	restoreSharedTargets(raw, tags)

	// Compute the sanitized failure reason once before iterating fields so
	// fields["fail_reason"] and fields["message"] stay deterministic.
	var sanitizedReason string
	if reason, ok := fields["fail_reason"].(string); ok && reason != "" {
		if strictShared {
			sanitizedReason = safeSharedFailure(reason)
		} else {
			sanitizedReason = scrub.Replace(reason)
		}
	}

	for key, value := range fields {
		text, ok := value.(string)
		if !ok {
			if (key == "dest_port" || key == "dst_port" || key == "e2e_dest_port") && hasTemplateTags(tags["dest_port"]) {
				delete(fields, key)
			}
			continue
		}
		switch key {
		case "task", "config_vars", "connection_status", "tls_version", "error_code", "failure_type", "browser_run_id":
			continue
		case "fail_reason":
			if sanitizedReason != "" {
				fields[key] = sanitizedReason
			}
		case "message":
			fields[key] = t.sharedMessage(raw, tags, fields, text, sanitizedReason, strictShared, scrub, maxFormLen)
		case "sent_message":
			fields[key], _ = raw["message"].(string)
		case "response_message":
			if text != "" {
				if strictShared {
					fields[key] = "[redacted]"
				} else {
					fields[key] = scrub.Replace(text)
				}
			}
		case "steps":
			if t.Class() != ClassMulti {
				fields[key] = scrubResultJSONWithMode(text, scrub, strictShared, false)
			}
		case "dns_queries", "assertion_results":
			fields[key] = scrubResultJSONWithMode(text, scrub, strictShared, true)
		case "retry_records", "browser_config_vars", "traceroute":
			fields[key] = scrubResultJSONWithMode(text, scrub, strictShared, false)
		default:
			fields[key] = scrub.Replace(text)
		}
	}
}

func restoreSharedTargets(raw map[string]any, tags map[string]string) {
	for key, source := range map[string]string{
		"url": "url", "server": "server", "dest_host": "host", "dst_domain": "host", "dest_port": "port", "dst_port": "port",
		"domain": "domain", "dns_server": "dns_server", "server_name": "server_name",
	} {
		if _, exists := tags[key]; !exists {
			continue
		}
		if value, _ := raw[source].(string); hasTemplateTags(value) {
			tags[key] = value
		}
	}
	if server, _ := raw["dns_server"].(string); hasTemplateTags(server) {
		tags["dest_host"] = server
	}
	if options, ok := raw["advance_options"].(map[string]any); ok {
		for _, key := range []string{"source_name", "target_name"} {
			if value, _ := options[key].(string); hasTemplateTags(value) {
				tags[key] = value
			}
		}
	}
}

// A remote response or transport error can echo an arbitrarily transformed
// request. Only reconstruct the request side of the diagnostic message.
func (t *Task) sharedMessage(
	raw map[string]any,
	tags map[string]string,
	fields map[string]any,
	original string,
	sanitizedReason string,
	strictShared bool,
	scrub *strings.Replacer,
	maxFormLen int,
) string {
	message := map[string]any{"status": tags["status"]}
	switch t.child.(type) {
	case *MultiTask:
		// The last HTTP step already produced a safe display message.
		return original
	case *DNSTask:
		if !strictShared {
			dnsMessage := map[string]any{
				"status":      tags["status"],
				"error_code":  fields["error_code"],
				"fail_reason": sanitizedReason,
			}
			return boundJSONMessage(dnsMessage, MaxMsgSize)
		}
	case *HTTPTask:
		httpTask := t.child.(*HTTPTask)
		options, _ := raw["advance_options"].(map[string]any)
		request, _ := options["request_options"].(map[string]any)
		headers, _ := request["headers"].(map[string]any)
		if headers == nil {
			headers = map[string]any{}
		}
		body, _ := options["request_body"].(map[string]any)
		if contentType, ok := body["body_type"].(string); ok {
			headers["Content-Type"] = contentType
		}
		message["request_header"] = headers
		message["request_body"] = body
		notSave := httpTask.AdvanceOptions != nil && httpTask.AdvanceOptions.Secret != nil && httpTask.AdvanceOptions.Secret.NoSaveResponseBody
		if !strictShared && tags["status"] == "FAIL" && !notSave && httpTask.resp != nil {
			// Scrub bounded prefix of respBody up to MaxBodySize so credentials
			// cannot straddle the cut boundary and large bodies avoid full copy/scan.
			message["response_body"] = scrubTruncateBytes(scrub, maxFormLen, httpTask.respBody, MaxBodySize)
			respHeader := make(map[string][]string, len(httpTask.resp.Header))
			for k, vals := range httpTask.resp.Header {
				scrubbedVals := make([]string, len(vals))
				for i, val := range vals {
					scrubbedVals[i] = scrub.Replace(val)
				}
				respHeader[scrub.Replace(k)] = scrubbedVals
			}
			message["response_header"] = respHeader
		}
	case *WebsocketTask:
		if !strictShared && tags["status"] == "FAIL" {
			var orig map[string]any
			if json.Unmarshal([]byte(original), &orig) == nil {
				if respHeader, ok := orig["response_header"]; ok {
					message["response_header"] = scrubAnyValue(respHeader, scrub, nil)
				}
			}
		}
	case *GRPCTask:
		if !strictShared {
			var orig map[string]any
			if json.Unmarshal([]byte(original), &orig) == nil {
				if resp, ok := orig["response"].(string); ok {
					message["response"] = scrub.Replace(resp)
				}
			}
		}
	case *BrowserTask, *NetPathTask:
		if !strictShared {
			out := scrub.Replace(original)
			if len(out) > MaxMsgSize {
				return strings.ToValidUTF8(out[:MaxMsgSize], "")
			}
			return out
		}
		if tags["status"] == "FAIL" {
			return sharedFailure
		}
		return original
	}
	if tags["status"] == "FAIL" {
		message["fail_reason"] = sanitizedReason
	} else if duration, ok := fields["response_time"]; ok {
		message["response_time"] = duration
	}
	return boundJSONMessage(message, MaxMsgSize)
}

func boundJSONMessage(message map[string]any, limit int) string {
	if limit <= 0 {
		return ""
	}
	if data := resultJSON(message); len(data) <= limit {
		return data
	}
	for _, key := range []string{"response_body", "response_header", "response", "request_body", "request_header"} {
		delete(message, key)
		if data := resultJSON(message); len(data) <= limit {
			return data
		}
	}
	if reason, ok := message["fail_reason"].(string); ok && reason != "" {
		// Binary search the longest valid UTF-8 prefix whose JSON encoding fits within limit.
		low, high := 0, len(reason)
		best := ""
		for low <= high {
			mid := (low + high) / 2
			candidate := strings.ToValidUTF8(reason[:mid], "") + "..."
			message["fail_reason"] = candidate
			encoded := resultJSON(message)
			if len(encoded) <= limit {
				best = encoded
				low = mid + 1
			} else {
				high = mid - 1
			}
		}
		if best != "" {
			return best
		}
	}
	if data := resultJSON(map[string]any{"status": message["status"]}); len(data) <= limit {
		return data
	}
	if limit >= 2 {
		return "{}"
	}
	return ""
}

func resultJSON(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// Nested multi-step tasks are JSON strings. Strip their common Task metadata
// just as getRawTask does for a standalone request, including skipped steps.
func sanitizeSharedConfig(obj map[string]any, scrub *strings.Replacer) {
	if obj["secure"] == true {
		delete(obj, "value")
		delete(obj, "example")
	}
	for key, item := range obj {
		switch strings.ToLower(key) {
		case "task":
			raw, _ := item.(string)
			step, err := (&HTTPTask{}).getRawTask(raw)
			var config map[string]any
			if err != nil || json.Unmarshal([]byte(step), &config) != nil {
				delete(obj, key)
				continue
			}
			sanitizeSharedConfig(config, scrub)
			obj[key] = resultJSON(config)
		case "password", "cookies":
			if text, _ := item.(string); !hasTemplateTags(text) {
				delete(obj, key)
			}
		case "private_key", "certificate", "access_key", "post_url", "files":
			delete(obj, key)
		case "headers", "metadata":
			headers, _ := item.(map[string]any)
			for name, value := range headers {
				text, ok := value.(string)
				if !ok || hasTemplateTags(text) {
					continue
				}
				switch strings.ToLower(name) {
				case "authorization", "proxy-authorization", "cookie", "x-api-key":
					headers[name] = "[redacted]"
				default:
					headers[name] = scrub.Replace(text)
				}
			}
		default:
			switch v := item.(type) {
			case string:
				if !hasTemplateTags(v) {
					obj[key] = scrub.Replace(v)
				}
			case map[string]any:
				sanitizeSharedConfig(v, scrub)
			case []any:
				for _, child := range v {
					if config, ok := child.(map[string]any); ok {
						sanitizeSharedConfig(config, scrub)
					}
				}
			}
		}
	}
}

func (t *Task) secureValues() []string {
	var values []string
	varGroups := t.configVarGroups()
	if multi, ok := t.child.(*MultiTask); ok {
		varGroups = append(varGroups, multi.stepSecureInlineVars())
	}
	for _, vars := range varGroups {
		for _, v := range vars {
			if v == nil {
				continue
			}
			if v.Secure && v.Value != "" {
				values = append(values, v.Value)
			}
			if gv := t.globalVars[v.ID]; v.Type == TypeVariableGlobal && (v.Secure || gv.Secure) && gv.Value != "" {
				values = append(values, gv.Value)
			}
		}
	}
	if len(values) > 0 {
		switch child := t.child.(type) {
		case *HTTPTask:
			if child.AdvanceOptions != nil && child.AdvanceOptions.RequestOptions != nil && child.AdvanceOptions.RequestOptions.Auth != nil {
				auth := child.AdvanceOptions.RequestOptions.Auth
				if auth.Username != "" || auth.Password != "" {
					values = append(values, auth.Username+":"+auth.Password)
				}
			}
		case *WebsocketTask:
			if child.AdvanceOptions != nil && child.AdvanceOptions.Auth != nil {
				auth := child.AdvanceOptions.Auth
				if auth.Username != "" || auth.Password != "" {
					values = append(values, auth.Username+":"+auth.Password)
				}
			}
		}
	}
	return values
}

func (t *Task) secureScalarSet() map[string]struct{} {
	values := t.secureValues()
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		set[value] = struct{}{}
	}
	return set
}

func (t *Task) sharedRedactor() *strings.Replacer {
	scrub, _ := t.sharedRedactorWithMaxLen()
	return scrub
}

func (t *Task) sharedRedactorWithMaxLen() (*strings.Replacer, int) {
	values := t.secureValues()
	const placeholder = "[redacted]"
	seen := map[string]struct{}{placeholder: {}}
	forms := []string{placeholder}
	for _, value := range values {
		encoded := resultJSON(value)
		for _, form := range []string{
			value,
			encoded[1 : len(encoded)-1],
			url.QueryEscape(value),
			url.PathEscape(value),
			base64.StdEncoding.EncodeToString([]byte(value)),
			base64.RawStdEncoding.EncodeToString([]byte(value)),
			base64.URLEncoding.EncodeToString([]byte(value)),
			base64.RawURLEncoding.EncodeToString([]byte(value)),
		} {
			if form == "" {
				continue
			}
			if _, exists := seen[form]; exists {
				continue
			}
			seen[form] = struct{}{}
			forms = append(forms, form)
		}
	}
	sort.Slice(forms, func(i, j int) bool {
		if len(forms[i]) != len(forms[j]) {
			return len(forms[i]) > len(forms[j])
		}
		return forms[i] < forms[j]
	})
	pairs := make([]string, 0, len(forms)*2)
	for _, form := range forms {
		pairs = append(pairs, form, placeholder)
	}
	return strings.NewReplacer(pairs...), len(forms[0])
}

var errScrubLimit = errors.New("scrub limit reached")

type limitedScrubWriter struct {
	buf       bytes.Buffer
	limit     int
	stopAt    int
	total     int
	truncated bool
}

func (w *limitedScrubWriter) appendChunk(n int, write func(int)) (int, error) {
	if n == 0 {
		return 0, nil
	}
	if w.buf.Len() < w.limit {
		take := min(n, w.limit-w.buf.Len())
		write(take)
		if take < n {
			w.truncated = true
		}
	} else {
		w.truncated = true
	}
	w.total += n
	if w.total >= w.stopAt {
		return n, errScrubLimit
	}
	return n, nil
}

func (w *limitedScrubWriter) Write(p []byte) (int, error) {
	return w.appendChunk(len(p), func(take int) {
		w.buf.Write(p[:take])
	})
}

func (w *limitedScrubWriter) WriteString(s string) (int, error) {
	return w.appendChunk(len(s), func(take int) {
		w.buf.WriteString(s[:take])
	})
}

func scrubTruncateBytes(scrub *strings.Replacer, maxFormLen int, raw []byte, limit int) string {
	if limit <= 0 || len(raw) == 0 {
		return ""
	}
	const placeholderLen = len("[redacted]")
	if maxFormLen < placeholderLen {
		maxFormLen = placeholderLen
	}
	tailMargin := 0
	if maxFormLen > placeholderLen {
		tailMargin = (maxFormLen - 1) * placeholderLen
	}
	windowLen := limit + maxFormLen + tailMargin
	if windowLen <= 0 || windowLen > len(raw) {
		windowLen = len(raw)
	}
	for {
		cut := windowLen < len(raw)
		stopAt := limit + 1
		if cut && tailMargin > 0 {
			stopAt = limit + tailMargin + 1
		}
		w := &limitedScrubWriter{limit: limit, stopAt: stopAt}
		w.buf.Grow(min(windowLen, limit))
		_, _ = scrub.WriteString(w, string(raw[:windowLen]))
		if !cut || w.total >= stopAt || (w.truncated && w.buf.Len() == limit && bytes.Equal(w.buf.Bytes(), raw[:limit])) {
			out := w.buf.String()
			if w.truncated {
				return strings.ToValidUTF8(out, "") + "..."
			}
			return out
		}
		next := windowLen * 2
		if next <= windowLen || next > len(raw) {
			next = len(raw)
		}
		windowLen = next
	}
}

func formatExtractedSecret(value any) string {
	if s, ok := formatScalarNumber(value); ok {
		return s
	}
	if s, ok := value.(string); ok {
		return s
	}
	return resultJSON(value)
}

func formatScalarNumber(value any) (string, bool) {
	switch v := value.(type) {
	case json.Number:
		return v.String(), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32), true
	case int:
		return strconv.Itoa(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case int32:
		return strconv.FormatInt(int64(v), 10), true
	case uint:
		return strconv.FormatUint(uint64(v), 10), true
	case uint64:
		return strconv.FormatUint(v, 10), true
	case uint32:
		return strconv.FormatUint(uint64(v), 10), true
	default:
		return "", false
	}
}

func scrubVars(vars Vars, scrub *strings.Replacer, scalarSecrets map[string]struct{}) Vars {
	if vars == nil {
		return nil
	}
	out := make(Vars, len(vars))
	for key, value := range vars {
		out[scrub.Replace(key)] = scrubAnyValue(value, scrub, scalarSecrets)
	}
	return out
}

func scrubAnyValue(value any, scrub *strings.Replacer, scalarSecrets map[string]struct{}) any {
	if s, ok := formatScalarNumber(value); ok {
		if _, match := scalarSecrets[s]; match {
			return "[redacted]"
		}
		return value
	}
	switch v := value.(type) {
	case string:
		return scrub.Replace(v)
	case []any:
		if _, match := scalarSecrets[resultJSON(v)]; match {
			return "[redacted]"
		}
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = scrubAnyValue(item, scrub, scalarSecrets)
		}
		return out
	case []string:
		if _, match := scalarSecrets[resultJSON(v)]; match {
			return "[redacted]"
		}
		out := make([]string, len(v))
		for i, item := range v {
			out[i] = scrub.Replace(item)
		}
		return out
	case map[string]any:
		if _, match := scalarSecrets[resultJSON(v)]; match {
			return "[redacted]"
		}
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[scrub.Replace(key)] = scrubAnyValue(item, scrub, scalarSecrets)
		}
		return out
	default:
		return value
	}
}

// Decode structured fields before redaction to preserve numeric measurements,
// JSON keys, and the precision of timestamps.
func scrubResultJSON(text string, scrub *strings.Replacer) string {
	return scrubResultJSONWithMode(text, scrub, true, false)
}

func scrubResultJSONWithMode(text string, scrub *strings.Replacer, strictShared, preserveDNSEnums bool) string {
	if !json.Valid([]byte(text)) {
		return scrub.Replace(text)
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var data any
	if decoder.Decode(&data) != nil {
		return "[]"
	}
	return resultJSON(scrubResultValueWithMode(data, scrub, strictShared, preserveDNSEnums))
}

func scrubResultValueWithMode(value any, scrub *strings.Replacer, strictShared, preserveDNSEnums bool) any {
	switch v := value.(type) {
	case string:
		return scrub.Replace(v)
	case []any:
		for i, item := range v {
			v[i] = scrubResultValueWithMode(item, scrub, strictShared, preserveDNSEnums)
		}
	case map[string]any:
		if strictShared {
			delete(v, "screenshot")
		}
		if v["secure"] == true {
			delete(v, "value")
		}
		for key, item := range v {
			if key == "browser_run_id" {
				continue
			}
			if !strictShared {
				switch key {
				case "screenshot", "started_at", "ended_at":
					continue
				}
			}
			if preserveDNSEnums {
				switch key {
				case "status", "error_code", "rcode", "type", "operator", "query_type", "record_type":
					continue
				}
			}
			switch key {
			case "fail_reason", "message":
				if strictShared {
					v[key] = sharedFailure
				} else {
					v[key] = scrubResultValueWithMode(item, scrub, false, preserveDNSEnums)
				}
			case "dest_port", "dst_port", "port":
				if number, ok := item.(json.Number); ok && scrub.Replace(number.String()) != number.String() {
					delete(v, key)
					continue
				}
				v[key] = scrubResultValueWithMode(item, scrub, strictShared, preserveDNSEnums)
			default:
				v[key] = scrubResultValueWithMode(item, scrub, strictShared, preserveDNSEnums)
			}
		}
	}
	return value
}
