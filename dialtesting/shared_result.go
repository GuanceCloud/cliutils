// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

const sharedFailure = "dialtesting request failed"

// Use the saved task for configuration, including computed templates that
// cannot be reconstructed by replacing the final variable value.
func (t *Task) protectSharedResult(tags map[string]string, fields map[string]any) {
	scrub := t.sharedRedactor()
	var raw map[string]any
	if json.Unmarshal([]byte(t.getRawTask()), &raw) != nil || raw == nil {
		raw = map[string]any{}
	}
	sanitizeSharedConfig(raw, scrub)
	fields["task"] = resultJSON(raw)
	for key, value := range tags {
		switch key {
		case "status", "method", "proto", "browser_engine", "dns_protocol", "status_code_class", "viewport":
			continue
		case "status_code_string":
			if code, ok := fields["status_code"].(int); ok {
				tags[key] = strings.TrimSpace(strconv.Itoa(code) + " " + http.StatusText(code))
			}
		default:
			tags[key] = scrub.Replace(value)
		}
	}
	tags["name"] = t.Name
	restoreSharedTargets(raw, tags)
	for key, value := range fields {
		text, ok := value.(string)
		if !ok {
			if (key == "dest_port" || key == "dst_port" || key == "e2e_dest_port") && hasTemplateTags(tags["dest_port"]) {
				delete(fields, key)
			}
			continue
		}
		switch key {
		case "task", "config_vars", "connection_status", "tls_version", "error_code", "failure_type":
			continue
		case "fail_reason":
			if text != "" {
				fields[key] = safeSharedFailure(text)
			}
		case "message":
			fields[key] = t.sharedMessage(raw, tags, fields, text)
		case "sent_message":
			fields[key], _ = raw["message"].(string)
		case "response_message":
			if text != "" {
				fields[key] = "[redacted]"
			}
		case "steps":
			if t.Class() != ClassMulti {
				fields[key] = scrubResultJSON(text, scrub)
			}
		case "retry_records", "browser_config_vars", "dns_queries", "assertion_results", "traceroute":
			fields[key] = scrubResultJSON(text, scrub)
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
func (t *Task) sharedMessage(raw map[string]any, tags map[string]string, fields map[string]any, original string) string {
	message := map[string]any{"status": tags["status"]}
	switch t.child.(type) {
	case *MultiTask:
		// The last HTTP step already produced a safe display message.
		return original
	case *HTTPTask:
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
	case *BrowserTask, *NetPathTask:
		if tags["status"] == "FAIL" {
			return sharedFailure
		}
		return original
	}
	if tags["status"] == "FAIL" {
		reason, _ := fields["fail_reason"].(string)
		message["fail_reason"] = safeSharedFailure(reason)
	} else if duration, ok := fields["response_time"]; ok {
		message["response_time"] = duration
	}
	if data := resultJSON(message); len(data) <= MaxMsgSize {
		return data
	}
	delete(message, "request_body")
	if data := resultJSON(message); len(data) <= MaxMsgSize {
		return data
	}
	delete(message, "request_header")
	return resultJSON(message)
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

func (t *Task) sharedRedactor() *strings.Replacer {
	var values []string
	for _, vars := range [][]*ConfigVar{t.ConfigVars, t.CustomVars, t.ExtractedVars} {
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
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	var pairs []string
	for _, value := range values {
		encoded := resultJSON(value)
		for _, form := range []string{value, encoded[1 : len(encoded)-1], url.QueryEscape(value), url.PathEscape(value),
			base64.StdEncoding.EncodeToString([]byte(value)), base64.RawURLEncoding.EncodeToString([]byte(value))} {
			pairs = append(pairs, form, "[redacted]")
		}
	}
	return strings.NewReplacer(pairs...)
}

// Decode structured fields before redaction to preserve numeric measurements,
// JSON keys, and the precision of timestamps.
func scrubResultJSON(text string, scrub *strings.Replacer) string {
	if !json.Valid([]byte(text)) {
		return scrub.Replace(text)
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var data any
	if decoder.Decode(&data) != nil {
		return "[]"
	}
	return resultJSON(scrubResultValue(data, scrub))
}

func scrubResultValue(value any, scrub *strings.Replacer) any {
	switch v := value.(type) {
	case string:
		return scrub.Replace(v)
	case []any:
		for i, item := range v {
			v[i] = scrubResultValue(item, scrub)
		}
	case map[string]any:
		delete(v, "screenshot")
		if v["secure"] == true {
			delete(v, "value")
		}
		for key, item := range v {
			switch key {
			case "fail_reason", "message":
				v[key] = sharedFailure
			case "dest_port", "dst_port", "port":
				if number, ok := item.(json.Number); ok && scrub.Replace(number.String()) != number.String() {
					delete(v, key)
					continue
				}
				v[key] = scrubResultValue(item, scrub)
			default:
				v[key] = scrubResultValue(item, scrub)
			}
		}
	}
	return value
}
