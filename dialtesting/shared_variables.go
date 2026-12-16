// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Only controlled diagnostics and binding names may cross the secure error boundary.
type sharedFieldError struct{ protocol, field, name, reason string }

func (e *sharedFieldError) Error() string {
	field := e.protocol + ": " + e.field
	if e.name != "" {
		field += " ({{" + e.name + "}})"
	}
	return field + ": " + e.reason
}

func (t *Task) validateSharedPort(raw, value string) error {
	if len(t.globalVars) == 0 || !hasTemplateTags(raw) {
		return nil
	}
	port, err := strconv.ParseUint(value, 10, 16)
	if err == nil && port != 0 {
		return nil
	}
	var reason string
	switch {
	case value == "":
		reason = "rendered port is empty"
	case strings.TrimSpace(value) != value:
		reason = "rendered port contains leading or trailing whitespace"
	case strings.Trim(value, "0123456789") != "":
		reason = "rendered port contains non-decimal characters"
	default:
		reason = "rendered port is out of range"
	}
	return t.sharedFieldError("port", raw, reason+". Expected a decimal integer from 1 to 65535")
}

func (t *Task) validateSharedHost(raw, value string) error {
	if len(t.globalVars) == 0 || !hasTemplateTags(raw) || validSharedHost(value) {
		return nil
	}
	reason := "expected a hostname or IP address without a scheme, port or path"
	switch {
	case value == "":
		reason = "rendered host is empty"
	case strings.TrimSpace(value) != value:
		reason = "rendered host contains leading or trailing whitespace"
	case strings.Contains(value, "://"):
		reason = "remove the URL scheme and enter only the hostname or IP address"
	case strings.ContainsAny(value, "/?#"):
		reason = "host must not contain a path, query or fragment"
	case strings.Count(value, ":") == 1:
		reason = "host must not include a port"
	}
	return t.sharedFieldError("host", raw, reason)
}

func (t *Task) sharedFieldError(field, raw, reason string) error {
	e := &sharedFieldError{protocol: t.Class(), field: field, reason: reason}
	// A composite template may contain sensitive literals or several inputs.
	name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(raw, "{{"), "}}"))
	if !isValidVariableName(name) {
		return e
	}
	for _, vars := range [][]*ConfigVar{t.ConfigVars, t.CustomVars, t.ExtractedVars} {
		for _, v := range vars {
			if v != nil && v.Type == TypeVariableGlobal && v.ID != "" && v.Name == name {
				e.name = v.Name
				return e
			}
		}
	}
	return e
}

// bindingField inspects the original config only on error. Multi-step HTTP
// stores each child request as an encoded JSON string.
func (t *Task) bindingField(name string) string {
	pattern := regexp.MustCompile(`(?s)\{\{[^{}]*\b` + regexp.QuoteMeta(name) + `\b[^{}]*\}\}`)
	if multi, ok := t.child.(*MultiTask); ok {
		for i, step := range multi.Steps {
			if step == nil || step.Type != stepTypeHTTP {
				continue
			}
			raw, err := (&HTTPTask{}).getRawTask(step.TaskString)
			if err != nil {
				continue
			}
			if field := findRequestBinding(raw, fmt.Sprintf("steps[%d].task", i), pattern); field != "" {
				return field
			}
		}
	} else if field := findRequestBinding(t.getRawTask(), "", pattern); field != "" {
		return strings.TrimPrefix(field, ".")
	}
	return "config_vars"
}

func findRequestBinding(raw, path string, pattern *regexp.Regexp) string {
	var root map[string]any
	if json.Unmarshal([]byte(raw), &root) != nil {
		return ""
	}
	return findBinding(root, path, pattern)
}

func findBinding(value any, path string, pattern *regexp.Regexp) string {
	switch v := value.(type) {
	case string:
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

func (t *Task) configVarGroups() [][]*ConfigVar {
	return [][]*ConfigVar{t.ConfigVars, t.CustomVars, t.ExtractedVars, t.runExtractedVars}
}

func (t *Task) hasSecureInlineValue() bool {
	if t == nil {
		return false
	}
	for _, vars := range t.configVarGroups() {
		for _, v := range vars {
			if v != nil && !(v.Type == TypeVariableGlobal && v.ID != "") && v.Secure && v.Value != "" {
				return true
			}
		}
	}
	if multi, ok := t.child.(*MultiTask); ok && len(multi.stepSecureInlineVars()) > 0 {
		return true
	}
	return false
}

func (t *Task) hasSecureValue() bool {
	return t.hasSecureSharedValue() || t.hasSecureInlineValue()
}

// HasSecureValue reports whether the task carries any secure shared or inline variable value.
func (t *Task) HasSecureValue() bool {
	return t.hasSecureValue()
}

func (t *Task) safeSharedError(err error) error {
	if err == nil {
		return nil
	}
	if err == context.Canceled || err == context.DeadlineExceeded {
		return err
	}
	if t.hasSecureSharedValue() {
		if safe := safeSharedFailure(err.Error()); safe != sharedFailure {
			return errors.New(safe)
		}
		// Template and protocol errors may contain a rendered URI or request.
		return fmt.Errorf("invalid %s configuration or execution failed with a secure shared variable", t.Class())
	}
	if t.hasSecureInlineValue() {
		if redacted := t.sharedRedactor().Replace(err.Error()); redacted != err.Error() {
			return errors.New(redacted)
		}
	}
	return err
}

func isDestinationFailure(message string) bool {
	switch message {
	case "DNS lookup timed out", "DNS found no address for this host", "temporary DNS lookup failure, retry later",
		"DNS lookup failed", "invalid step destination":
		return true
	}
	return false
}

// Return only fixed diagnostics, never the enclosing error or rendered input.
func safeSharedFailure(message string) string {
	if isDestinationFailure(message) {
		return message
	}
	for _, safe := range []string{
		"rendered request body is invalid JSON", "invalid rendered HTTP URL",
		"invalid rendered WebSocket URL", "invalid browser target URL",
		"invalid rendered header name", "duplicate rendered header name",
	} {
		if strings.HasSuffix(message, safe) {
			return safe
		}
	}
	return sharedFailure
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
