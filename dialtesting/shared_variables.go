// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

func validSharedPort(s string) bool {
	port, err := strconv.ParseUint(s, 10, 16)
	return err == nil && port != 0
}

// bindingField inspects the original config only on error. Multi-step HTTP
// stores each child request as an encoded JSON string.
func (t *Task) bindingField(name string) string {
	var root map[string]any
	if json.Unmarshal([]byte(t.GetTaskJSONString()), &root) == nil {
		pattern := regexp.MustCompile(`(?s)\{\{[^{}]*\b` + regexp.QuoteMeta(name) + `\b[^{}]*\}\}`)
		if field := findBinding(root, "", pattern); field != "" {
			return strings.TrimPrefix(field, ".")
		}
	}
	return "config_vars"
}

func findBinding(value any, path string, pattern *regexp.Regexp) string {
	switch v := value.(type) {
	case string:
		if strings.HasSuffix(path, ".task") {
			var step map[string]any
			if json.Unmarshal([]byte(v), &step) == nil {
				return findBinding(step, path, pattern)
			}
		}
		if pattern.MatchString(v) {
			return path
		}
	case []any:
		for i, child := range v {
			if field := findBinding(child, fmt.Sprintf("%s[%d]", path, i), pattern); field != "" {
				return field
			}
		}
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			if key != "config_vars" {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			if strings.HasSuffix(path, ".request_options.headers") && pattern.MatchString(key) {
				return path
			}
			if field := findBinding(v[key], path+"."+key, pattern); field != "" {
				return field
			}
		}
	}
	return ""
}

func (t *Task) hasSecureSharedValue() bool {
	if t == nil {
		return false
	}
	for _, vars := range [][]*ConfigVar{t.ConfigVars, t.CustomVars} {
		for _, binding := range vars {
			if binding != nil && binding.Type == TypeVariableGlobal && binding.ID != "" && (binding.Secure || t.globalVars[binding.ID].Secure) {
				return true
			}
		}
	}
	return false
}

// Free-form diagnostics may include a remote echo, an encoded credential or a
// screenshot. Keep numeric measurements and task identity for secure runs.
func (t *Task) protectSharedResult(tags map[string]string, fields map[string]interface{}) {
	for key := range tags {
		switch key {
		case "status", "name", "method", "proto", "browser_engine":
		default:
			delete(tags, key)
		}
	}
	for key, value := range fields {
		switch value.(type) {
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, bool:
			if strings.Contains(key, "port") {
				delete(fields, key)
			}
		default:
			switch key {
			case "traceroute":
				if trace, ok := value.(string); ok {
					fields[key] = t.redactSharedTrace(trace)
				} else {
					delete(fields, key)
				}
			case "fail_reason":
				if reason, ok := value.(string); !ok || reason != "" {
					fields[key] = "dialtesting request failed"
				}
			case "config_vars": // Contains only binding names, flags and non-secret values.
			default:
				delete(fields, key)
			}
		}
	}
}

// Traceroute contains the actual network path. Scrub endpoint literals in
// both the plain-text and JSON forms used by the protocol executors.
func (t *Task) redactSharedTrace(trace string) string {
	structured := json.Valid([]byte(trace))
	for _, gv := range t.globalVars {
		if !gv.Secure || gv.Value == "" {
			continue
		}
		encoded, _ := json.Marshal(gv.Value)
		trace = strings.NewReplacer(string(encoded[1:len(encoded)-1]), "[redacted]", url.QueryEscape(gv.Value), "[redacted]", url.PathEscape(gv.Value), "[redacted]", gv.Value, "[redacted]").Replace(trace)
	}
	if structured && !json.Valid([]byte(trace)) {
		return "[]"
	}
	return trace
}

func (t *Task) safeSharedError(err error) error {
	if err == nil || !t.hasSecureSharedValue() {
		return err
	}
	message := err.Error()
	for _, safe := range []string{"rendered request body is invalid JSON", "rendered port must be a decimal integer from 1 to 65535", "invalid rendered HTTP URL", "invalid rendered WebSocket URL", "invalid rendered host", "invalid browser target URL"} {
		if strings.HasSuffix(message, safe) {
			return errors.New(safe)
		}
	}
	// Template and protocol errors may contain a rendered URI or request.
	return fmt.Errorf("invalid %s configuration or execution failed with a secure shared variable", t.Class())
}

// MissingSharedVariableError contains binding metadata only and may be reported to the caller.
type MissingSharedVariableError struct{ Protocol, Field, Name string }

func (e *MissingSharedVariableError) Error() string {
	return fmt.Sprintf("%s: %s: missing shared variable %s", e.Protocol, e.Field, e.Name)
}

func validSharedHost(host string) bool {
	if host != strings.TrimSpace(host) {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	_, err := dnsName(host)
	return err == nil
}
