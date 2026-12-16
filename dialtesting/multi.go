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
	"net"
	"strings"
	"text/template"
	"time"
)

var (
	_ TaskChild = (*MultiTask)(nil)
	_ ITask     = (*MultiTask)(nil)
)

type MultiStepRetry struct {
	Retry    int `json:"retry"`    // retry times
	Interval int `json:"interval"` // ms
}

type MultiExtractedVar struct {
	Name   string `json:"name"`
	Field  string `json:"field"`
	Secure bool   `json:"secure"`
	Value  string `json:"value,omitempty"`
}

const (
	stepTypeHTTP = "http"
	stepTypeWait = "wait"
)

type MultiStep struct {
	Type          string              `json:"type"` // http or wait
	Name          string              `json:"name"` // name
	AllowFailure  bool                `json:"allow_failure"`
	Retry         *MultiStepRetry     `json:"retry"`
	TaskString    string              `json:"task,omitempty"`
	Value         int                 `json:"value,omitempty"` // wait seconds for wait task
	ExtractedVars []MultiExtractedVar `json:"extracted_vars,omitempty"`

	result            map[string]interface{}
	postScriptResult  *ScriptResult
	postScriptVars    Vars
	postScriptVarsSet bool
}

type MultiTask struct {
	*Task
	Steps []*MultiStep `json:"steps"`

	postScriptResult  *ScriptResult
	postScriptVars    Vars
	postScriptVarsSet bool
	duration          time.Duration
	extractedVars     []MultiExtractedVar
	lastStep          int
	lastHTTPStep      int
	runCanceledErr    error
	runtimePolicy     *httpRuntimePolicy
}

func (t *MultiTask) ensureRuntimePolicy() *httpRuntimePolicy {
	httpPolicyInitMu.Lock()
	defer httpPolicyInitMu.Unlock()
	if t.runtimePolicy == nil {
		t.runtimePolicy = &httpRuntimePolicy{}
	}
	return t.runtimePolicy
}

func (t *MultiTask) loadRuntimePolicy() *httpRuntimePolicy {
	httpPolicyInitMu.Lock()
	p := t.runtimePolicy
	httpPolicyInitMu.Unlock()
	return p
}

// SetResolvedIPValidator installs a runtime callback propagated to every HTTP
// step and retry executed by this MultiTask.
func (t *MultiTask) SetResolvedIPValidator(validator func(context.Context, net.IP) error) {
	p := t.ensureRuntimePolicy()
	p.mu.Lock()
	p.resolvedIPValidator = validator
	p.mu.Unlock()
}

// SetDisableRedirect forces every HTTP step executed by this MultiTask to stop
// at the first 3xx response at runtime.
func (t *MultiTask) SetDisableRedirect(disabled bool) {
	p := t.ensureRuntimePolicy()
	p.mu.Lock()
	p.disableRedirect = disabled
	p.mu.Unlock()
}

// SetRunContext binds an optional parent context to constrain MultiTask wait
// steps, retry backoff intervals, and child HTTP step execution.
func (t *MultiTask) SetRunContext(ctx context.Context) {
	p := t.ensureRuntimePolicy()
	p.mu.Lock()
	p.parentRunCtx = ctx
	p.mu.Unlock()
}

func (t *MultiTask) getParentRunContext() context.Context {
	p := t.loadRuntimePolicy()
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.parentRunCtx
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		if ctx != nil {
			return ctx.Err()
		}
		return nil
	}
	if ctx == nil {
		time.Sleep(d)
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *MultiTask) applyRuntimePolicyToStep(httpTask *HTTPTask, runCtx context.Context) {
	if httpTask == nil {
		return
	}
	p := t.loadRuntimePolicy()
	if p != nil {
		p.mu.RLock()
		validator := p.resolvedIPValidator
		disableRedirect := p.disableRedirect
		p.mu.RUnlock()

		if validator != nil {
			httpTask.SetResolvedIPValidator(validator)
		}
		if disableRedirect {
			httpTask.SetDisableRedirect(true)
		}
	}
	if runCtx != nil {
		httpTask.SetRunContext(runCtx)
	}
}

func (t *MultiTask) clear() {
	t.duration = 0
	t.extractedVars = nil
	t.postScriptResult = nil
	t.postScriptVars = nil
	t.postScriptVarsSet = false
	t.lastStep = -1
	t.lastHTTPStep = -1
	t.runCanceledErr = nil

	for _, step := range t.Steps {
		step.result = nil
		step.postScriptResult = nil
		step.postScriptVars = nil
		step.postScriptVarsSet = false
		for i := range step.ExtractedVars {
			step.ExtractedVars[i].Value = ""
		}
	}
}

func (t *MultiTask) stepSecureInlineVars() []*ConfigVar {
	if t == nil {
		return nil
	}
	var vars []*ConfigVar
	for _, step := range t.Steps {
		if step == nil || step.Type != stepTypeHTTP || step.TaskString == "" {
			continue
		}
		var payload struct {
			ConfigVars []*ConfigVar `json:"config_vars"`
		}
		if json.Unmarshal([]byte(step.TaskString), &payload) != nil {
			continue
		}
		for _, v := range payload.ConfigVars {
			if v != nil && !(v.Type == TypeVariableGlobal && v.ID != "") && v.Secure && v.Value != "" {
				vars = append(vars, v)
			}
		}
	}
	return vars
}

func (t *MultiTask) stop() {}

func (t *MultiTask) class() string {
	return ClassMulti
}

func (t *MultiTask) metricName() string {
	return `multi_dial_testing`
}

func (t *MultiTask) getResults() (tags map[string]string, fields map[string]interface{}) {
	fields = map[string]interface{}{
		"success":       -1,
		"response_time": int64(t.duration) / 1000,
		"last_step":     t.lastStep,
	}

	tags = map[string]string{
		"status": "FAIL",
		"name":   t.Name,
	}
	for k, v := range t.Tags {
		tags[k] = v
	}

	if t.runCanceledErr != nil {
		tags["status"] = "FAIL"
		fields["success"] = -1
		fields["fail_reason"] = t.runCanceledErr.Error()
	} else if t.lastHTTPStep > -1 {
		step := t.Steps[t.lastHTTPStep]
		if step.result != nil {
			if step.result["status"] == "OK" {
				tags["status"] = "OK"
				fields["success"] = 1
			} else if step.result["fail_reason"] != nil {
				fields["fail_reason"] = step.result["fail_reason"]
			}
			fields["message"] = step.result["message"]
		}
	}

	steps := []map[string]interface{}{}
	var scrub *strings.Replacer
	if t.hasSecureValue() {
		scrub = t.sharedRedactor()
	}

	for _, s := range t.Steps {
		// extraced vars
		extractedVars := []MultiExtractedVar{}
		for _, v := range s.ExtractedVars {
			ev := MultiExtractedVar{
				Name:   v.Name,
				Field:  v.Field,
				Secure: v.Secure,
			}

			if !v.Secure {
				ev.Value = v.Value
				if scrub != nil {
					ev.Value = scrub.Replace(ev.Value)
				}
			}

			extractedVars = append(extractedVars, ev)
		}
		result := map[string]interface{}{}
		if s.result != nil {
			for k, v := range s.result {
				result[k] = v
			}
		}
		result["extracted_vars"] = extractedVars
		if scrub != nil {
			if reason, failed := result["fail_reason"].(string); failed {
				if t.hasSecureSharedValue() {
					result["fail_reason"] = safeSharedFailure(reason)
				} else {
					result["fail_reason"] = scrub.Replace(reason)
				}
			}
			// Skipped steps and initialization failures never call GetResults.
			if _, executed := result["config_vars"]; !executed {
				sanitizeSharedConfig(result, scrub)
			}
		}
		steps = append(steps, result)
	}

	bytes, _ := json.Marshal(steps)
	fields["steps"] = string(bytes)

	return tags, fields
}

func (t *MultiTask) runHTTPStep(step *MultiStep, runCtx context.Context) (map[string]interface{}, error) {
	var err error
	var task ITask
	runCount := 0
	maxCount := 1
	interval := time.Millisecond

	var result map[string]any
	if step == nil {
		return nil, errors.New("step should not be nil")
	}

	if step.Retry != nil {
		if step.Retry.Retry > 0 {
			maxCount = step.Retry.Retry + 1
		}
		interval = time.Duration(step.Retry.Interval) * time.Millisecond
	}

	for runCount < maxCount {
		if runCtx != nil {
			if ctxErr := runCtx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
		}
		result = map[string]any{}
		httpTask := &HTTPTask{}
		task, err = NewTask(step.TaskString, httpTask)
		if err != nil {
			return nil, fmt.Errorf("new task failed: %w", err)
		}

		if t.beforeRun != nil {
			task.SetBeforeRun(t.beforeRun)
		}
		t.applyRuntimePolicyToStep(httpTask, runCtx)
		task.SetOption(t.GetOption())
		for _, v := range t.extractedVars {
			task.AddExtractedVar(&ConfigVar{
				Name:   v.Name,
				Secure: v.Secure,
				Value:  v.Value,
			})
		}
		// inject custom vars
		task.SetCustomVars(t.ConfigVars)
		err = task.RenderTemplateAndInit(t.globalVars)
		var inheritedScrub *strings.Replacer
		if err != nil {
			err = fmt.Errorf("init http step task failed: %w", err)
		} else {
			err = task.Run()
			if err != nil {
				err = fmt.Errorf("run http step task failed: %w", err)
			}
			if httpTask.hasSecureValue() {
				inheritedScrub = httpTask.sharedRedactor()
			}
			// Protect the producing step's own results when it extracts secure values.
			if httpTask.postScriptResult != nil {
				for _, v := range step.ExtractedVars {
					if !v.Secure {
						continue
					}
					if value, ok := httpTask.postScriptResult.Vars[v.Field]; ok && value != nil {
						if secretVal := formatExtractedSecret(value); secretVal != "" {
							httpTask.addRunExtractedVar(&ConfigVar{
								Name:   v.Name,
								Secure: true,
								Value:  secretVal,
							})
						}
						if formatted := fmt.Sprintf("%v", value); formatted != "" && formatted != formatExtractedSecret(value) {
							httpTask.addRunExtractedVar(&ConfigVar{
								Name:   v.Name,
								Secure: true,
								Value:  formatted,
							})
						}
					}
				}
			}
			tags, fields := task.GetResults()
			for k, v := range tags {
				result[k] = v
			}
			for k, v := range fields {
				result[k] = v
			}
		}

		// Only the final attempt contributes values to downstream steps.
		done := err == nil && result["status"] == "OK" || runCount+1 == maxCount
		if done && httpTask.postScriptResult != nil {
			step.postScriptResult = httpTask.postScriptResult
			step.postScriptVars = task.GetPostScriptVars()
			step.postScriptVarsSet = true
			for i, v := range step.ExtractedVars {
				value, ok := httpTask.postScriptResult.Vars[v.Field]
				varValue := ""
				if value != nil {
					varValue = fmt.Sprintf("%v", value)
				}
				if ok && !v.Secure && value != nil {
					displayValue := varValue
					if inheritedScrub != nil {
						displayValue = inheritedScrub.Replace(displayValue)
					}
					step.ExtractedVars[i].Value = displayValue
				}

				// set extracted vars, which can be used in next step
				t.extractedVars = append(t.extractedVars,
					MultiExtractedVar{
						Name:   v.Name,
						Value:  varValue,
						Secure: v.Secure,
						Field:  v.Field,
					})
			}
		}
		task.Stop()

		if done {
			break
		}

		runCount++
		if sleepErr := sleepWithContext(runCtx, interval); sleepErr != nil {
			return result, sleepErr
		}
	}

	if err == nil {
		if len(result) > 0 && result["status"] != "OK" {
			err = fmt.Errorf("run HTTP step task failed: %s", result["fail_reason"])
		}
	}

	return result, err
}

func (t *MultiTask) run() error {
	if len(t.Steps) == 0 {
		return errors.New("no steps found")
	}
	now := time.Now()
	lastStep := -1     // last step which is run
	lastHTTPStep := -1 // last step which is not wait
	runCtx := t.getParentRunContext()

	isLastStepFailed := false
	for i, step := range t.Steps {
		if runCtx != nil {
			if ctxErr := runCtx.Err(); ctxErr != nil {
				t.duration = time.Since(now)
				t.lastStep = lastStep
				t.lastHTTPStep = lastHTTPStep
				t.runCanceledErr = ctxErr
				return ctxErr
			}
		}
		step.result = map[string]interface{}{
			"type":          step.Type,
			"allow_failure": step.AllowFailure,
			"task":          step.TaskString,
		}

		if !isLastStepFailed {
			step.result["task_start_time"] = time.Now().UnixMilli()
			lastStep = i
		}

		// run step
		switch step.Type {
		case stepTypeHTTP:
			if isLastStepFailed {
				httpTask := &HTTPTask{}
				_, err := NewTask(step.TaskString, httpTask)
				if err == nil {
					step.result["name"] = httpTask.Name
					step.result["method"] = httpTask.Method
					step.result["url"] = httpTask.URL
				}
			} else {
				if i > lastHTTPStep {
					lastHTTPStep = i
				}

				result, err := t.runHTTPStep(step, runCtx)

				for k, v := range result {
					step.result[k] = v
				}
				if runCtx != nil && runCtx.Err() != nil {
					t.duration = time.Since(now)
					t.lastStep = lastStep
					t.lastHTTPStep = lastHTTPStep
					t.runCanceledErr = runCtx.Err()
					return runCtx.Err()
				}
				if err != nil {
					if reason, _ := result["fail_reason"].(string); !isDestinationFailure(reason) || len(t.globalVars) == 0 {
						step.result["fail_reason"] = fmt.Sprintf("run task failed: %s", err.Error())
					}
					if !step.AllowFailure {
						isLastStepFailed = true
					}
				}
				// set post script result
				if i == len(t.Steps)-1 {
					t.postScriptResult = step.postScriptResult
					t.postScriptVars = step.postScriptVars
					t.postScriptVarsSet = step.postScriptVarsSet
				}
			}

		case stepTypeWait:
			step.result["value"] = step.Value
			if !isLastStepFailed {
				if sleepErr := sleepWithContext(runCtx, time.Duration(step.Value)*time.Second); sleepErr != nil {
					t.duration = time.Since(now)
					t.lastStep = lastStep
					t.lastHTTPStep = lastHTTPStep
					t.runCanceledErr = sleepErr
					return sleepErr
				}
			}
		default:
			return errors.New("step type should be wait or http")
		}
	}

	t.duration = time.Since(now)
	t.lastStep = lastStep
	t.lastHTTPStep = lastHTTPStep

	return nil
}

func (t *MultiTask) checkVariableNames() error {
	shared := make(map[string]bool)
	for _, v := range t.ConfigVars {
		if v != nil && v.Type == TypeVariableGlobal && v.ID != "" {
			shared[v.Name] = true
		}
	}
	for i, step := range t.Steps {
		if step == nil {
			return fmt.Errorf("invalid null step %d", i+1)
		}
		for _, v := range step.ExtractedVars {
			if shared[v.Name] {
				return fmt.Errorf("step %d: duplicate variable %s", i+1, v.Name)
			}
		}
	}
	return nil
}

func (t *MultiTask) check() error {
	if err := t.checkVariableNames(); err != nil {
		return err
	}
	for i, step := range t.Steps {
		if step.Retry != nil {
			if step.Retry.Retry < 0 || step.Retry.Retry > 5 {
				return errors.New("retry should be in 0 ~ 5")
			}

			if step.Retry.Interval < 0 || step.Retry.Interval > 5000 {
				return errors.New("retry interval should be in 0 ~ 5000")
			}
		}
		switch step.Type {
		case "wait":
			if step.Value <= 0 || step.Value > 180 {
				return errors.New("wait step value should be in 1 ~ 180")
			}

		case "http":
			if step.TaskString == "" {
				return errors.New("http step task should not be empty")
			}

			task, err := NewTask(step.TaskString, &HTTPTask{})
			if err != nil {
				return fmt.Errorf("new task failed: %w", err)
			}

			// Validate with the same parent bindings used by runHTTPStep.
			task.SetCustomVars(t.ConfigVars)
			if err := task.CheckTask(); err != nil {
				return fmt.Errorf("step %d: check task failed: %w", i+1, err)
			}

			for _, v := range step.ExtractedVars {
				if !isValidVariableName(v.Name) {
					return fmt.Errorf("invalid variable name %s", v.Name)
				}
			}

		default:
			return errors.New("step type should be wait or http")
		}
	}

	return nil
}

func (t *MultiTask) checkResult() (reasons []string, succFlag bool) {
	return nil, false
}

func (t *MultiTask) init() error {
	return nil
}

// TODO.
func (t *MultiTask) getHostName() ([]string, error) {
	hostNames := []string{}
	for _, step := range t.Steps {
		if step.Type == "http" {
			ct := &HTTPTask{}
			task, err := NewTask(step.TaskString, ct)
			if err != nil {
				return nil, fmt.Errorf("new task failed: %w", err)
			}

			if v, err := task.GetHostName(); err != nil {
				return nil, fmt.Errorf("get host name failed: %w", err)
			} else {
				hostNames = append(hostNames, v...)
			}
		}
	}

	return hostNames, nil
}

// TODO.
func (t *MultiTask) getVariableValue(variable Variable) (string, error) {
	return "", fmt.Errorf("not support")
}

func (t *MultiTask) renderTemplate(fm template.FuncMap) error {
	return nil
}

func (t *MultiTask) getRawTask(taskString string) (string, error) {
	task := MultiTask{}

	if err := json.Unmarshal([]byte(taskString), &task); err != nil {
		return "", fmt.Errorf("unmarshal multi task failed: %w", err)
	}

	task.Task = nil

	bytes, _ := json.Marshal(task)
	return string(bytes), nil
}

func (t *MultiTask) initTask() {
	if t.Task == nil {
		t.Task = &Task{}
	}
	t.ensureRuntimePolicy()
}

func (t *MultiTask) setReqError(err string) {
	// do nothing
}
