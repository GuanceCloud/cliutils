// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"fmt"
	"regexp"
	"strings"
)

type DialResult struct {
	Success bool
	Reasons []string
}

type SuccessOption struct {
	Is    string `json:"is,omitempty"`
	IsNot string `json:"is_not,omitempty"`

	MatchRegex          string `json:"match_regex,omitempty"`
	NotMatchRegex       string `json:"not_match_regex,omitempty"`
	matchRe, notMatchRe *regexp.Regexp

	Contains    string `json:"contains,omitempty"`
	NotContains string `json:"not_contains,omitempty"`

	rawIs, rawIsNot              string
	rawMatchRegex, rawNotMatchRe string
	rawContains, rawNotContains  string
}

func (s *SuccessOption) check(val, prompt string) error {
	return s.checkWithOptions(val, prompt, false, false)
}

func (s *SuccessOption) checkWithRedact(val, prompt string, redactActual bool) error {
	return s.checkWithOptions(val, prompt, redactActual, redactActual)
}

func (s *SuccessOption) checkWithOptions(val, prompt string, redactExpected, redactActual bool) error {
	displayVal := val
	if redactActual {
		displayVal = "[redacted]"
	}
	if s.Is != "" {
		if s.Is != val {
			return fmt.Errorf("%s: expect to be `%s', got `%s'", prompt, displayExpectedOperand(s.Is, s.rawIs, redactExpected), displayVal)
		}
		return nil
	}

	if s.IsNot != "" {
		if s.IsNot == val {
			expected := displayExpectedOperand(s.IsNot, s.rawIsNot, redactExpected)
			if redactActual && (s.rawIsNot == "" || s.rawIsNot == s.IsNot) {
				expected = "[redacted]"
			}
			return fmt.Errorf("%s: shoud not be %s", prompt, expected)
		}
		return nil
	}

	if s.matchRe != nil {
		if !s.matchRe.MatchString(val) {
			return fmt.Errorf("%s: regex `%s` match `%s' failed", prompt, displayExpectedOperand(s.MatchRegex, s.rawMatchRegex, redactExpected), displayVal)
		}
	}

	if s.notMatchRe != nil {
		if s.notMatchRe.MatchString(val) {
			return fmt.Errorf("%s: regex `%s' should not match `%s'", prompt, displayExpectedOperand(s.NotMatchRegex, s.rawNotMatchRe, redactExpected), displayVal)
		}
	}

	if s.Contains != "" {
		if !strings.Contains(val, s.Contains) {
			return fmt.Errorf("%s: do not contains `%s', got `%s'", prompt, displayExpectedOperand(s.Contains, s.rawContains, redactExpected), displayVal)
		}
	}

	if s.NotContains != "" {
		if strings.Contains(val, s.NotContains) {
			return fmt.Errorf("%s: should not contains `%s', got `%s'", prompt, displayExpectedOperand(s.NotContains, s.rawNotContains, redactExpected), displayVal)
		}
	}
	return nil
}

func displayExpectedOperand(rendered, raw string, redact bool) string {
	if redact && raw != "" && raw != rendered {
		return raw
	}
	return rendered
}

type ValueSuccess struct {
	Op     string  `json:"op,omitempty"`
	Target float64 `json:"target,omitempty"`
}

func (v *ValueSuccess) check(val float64) error {
	switch v.Op {
	case "eq":
		if val != v.Target {
			return fmt.Errorf("%v is not equal to target %v", val, v.Target)
		}
	case "lt":
		if val >= v.Target {
			return fmt.Errorf("%v is greater equal than target %v", val, v.Target)
		}
	case "leq":
		if val > v.Target {
			return fmt.Errorf("%v is greater than target %v", val, v.Target)
		}
	case "gt":
		if val <= v.Target {
			return fmt.Errorf("%v is less than target %v", val, v.Target)
		}
	case "geq":
		if val < v.Target {
			return fmt.Errorf("%v is less equal than target %v", val, v.Target)
		}
	}

	return nil
}

func genReg(v *SuccessOption) error {
	if v.MatchRegex != "" {
		if re, err := regexp.Compile(v.MatchRegex); err != nil {
			return err
		} else {
			v.matchRe = re
		}
	}

	if v.NotMatchRegex != "" {
		if re, err := regexp.Compile(v.NotMatchRegex); err != nil {
			return err
		} else {
			v.notMatchRe = re
		}
	}

	return nil
}
