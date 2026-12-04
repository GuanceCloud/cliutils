// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

var browserTemplateAction = regexp.MustCompile(`(?s)\{\{.*?\}\}`)

// Parse the script structure before inserting values. A URL containing YAML
// punctuation or a newline must remain a single scalar in the recorded script.
func (t *BrowserTask) renderBrowserConfig(raw string, fm template.FuncMap) (string, error) {
	if len(t.globalVars) == 0 {
		return t.GetParsedString(raw, fm)
	}
	prefix := "DKTEMPLATE"
	for strings.Contains(raw, prefix) {
		prefix += "X"
	}
	var replacements []string
	masked := browserTemplateAction.ReplaceAllStringFunc(raw, func(action string) string {
		key := prefix + strconv.Itoa(len(replacements)/2) + "END"
		replacements = append(replacements, key, action)
		return key
	})
	if len(replacements) == 0 {
		return raw, nil
	}
	restore := strings.NewReplacer(replacements...)
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(masked), &doc); err != nil {
		return "", errors.New("invalid browser configuration")
	}
	var walk func(*yaml.Node) error
	walk = func(n *yaml.Node) error {
		if n.Kind == yaml.ScalarNode && strings.Contains(n.Value, prefix) {
			value, err := t.GetParsedString(restore.Replace(n.Value), fm)
			if err != nil {
				return err
			}
			n.Value = value
			n.Tag = "!!str"
		}
		for _, child := range n.Content {
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(&doc); err != nil {
		return "", err
	}
	body, err := yaml.Marshal(&doc)
	return string(body), err
}
