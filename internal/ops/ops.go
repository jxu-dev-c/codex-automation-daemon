// Package ops implements automation create/update/delete with the Codex
// app's validation rules. It is shared by the CLI, the TUI and the MCP tool.
package ops

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/schedule"
)

// Spec holds optional fields; nil means "not provided".
type Spec struct {
	Kind                 *string   `json:"kind,omitempty"`
	Name                 *string   `json:"name,omitempty"`
	Prompt               *string   `json:"prompt,omitempty"`
	RRule                *string   `json:"rrule,omitempty"`
	Status               *string   `json:"status,omitempty"`
	NotificationPolicy   *string   `json:"notificationPolicy,omitempty"`
	Model                *string   `json:"model,omitempty"`
	ReasoningEffort      *string   `json:"reasoningEffort,omitempty"`
	ExecutionEnvironment *string   `json:"executionEnvironment,omitempty"`
	TargetThreadID       *string   `json:"targetThreadId,omitempty"`
	ProjectID            *string   `json:"projectId,omitempty"`
	Cwds                 *[]string `json:"cwds,omitempty"`
}

var dtstartRe = regexp.MustCompile(`(?i)DTSTART`)

var efforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}

// ValidateRRule rejects DTSTART (like the app) and unparsable rules.
func ValidateRRule(rule string) error {
	if dtstartRe.MatchString(rule) {
		return fmt.Errorf("rrule must not include DTSTART; schedules are evaluated in local wall-clock time")
	}
	_, err := schedule.Parse(rule)
	return err
}

func apply(a *automation.Automation, s Spec) error {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = strings.TrimSpace(*v)
		}
	}
	set(&a.Kind, s.Kind)
	set(&a.Name, s.Name)
	if s.Prompt != nil {
		a.Prompt = *s.Prompt
	}
	if s.RRule != nil {
		r := strings.TrimSpace(*s.RRule)
		if err := ValidateRRule(r); err != nil {
			return err
		}
		a.RRule = r
	}
	if s.Status != nil {
		st := strings.ToUpper(strings.TrimSpace(*s.Status))
		if st != automation.StatusActive && st != automation.StatusPaused {
			return fmt.Errorf("status must be ACTIVE or PAUSED")
		}
		a.Status = st
	}
	if s.NotificationPolicy != nil {
		switch p := strings.TrimSpace(*s.NotificationPolicy); p {
		case "", "all", "default":
			a.NotificationPolicy = ""
		case automation.PolicyFailedRunsOnly:
			a.NotificationPolicy = p
		default:
			return fmt.Errorf("notificationPolicy must be failed_runs_only or all")
		}
	}
	set(&a.Model, s.Model)
	if s.ReasoningEffort != nil {
		e := strings.TrimSpace(*s.ReasoningEffort)
		if e != "" && !contains(efforts, e) {
			return fmt.Errorf("reasoningEffort must be one of %v", efforts)
		}
		a.ReasoningEffort = e
	}
	if s.ExecutionEnvironment != nil {
		e := strings.TrimSpace(*s.ExecutionEnvironment)
		if e != "" && e != automation.EnvLocal && e != automation.EnvWorktree {
			return fmt.Errorf("executionEnvironment must be local or worktree")
		}
		a.ExecutionEnvironment = e
	}
	set(&a.TargetThreadID, s.TargetThreadID)
	if s.Cwds != nil {
		a.Cwds = *s.Cwds
		if len(a.Cwds) == 0 {
			a.Target = &automation.Target{Type: automation.TargetProjectless}
			a.Cwds = []string{"~"}
		} else if s.ProjectID == nil && (a.Target == nil || a.Target.Type == automation.TargetProjectless) {
			a.Target = nil // legacy: one run per folder
		}
	}
	if s.ProjectID != nil {
		if id := strings.TrimSpace(*s.ProjectID); id != "" {
			a.Target = &automation.Target{Type: automation.TargetProject, ProjectID: id}
		}
	}
	if a.Kind == automation.KindHeartbeat {
		a.Target, a.Cwds, a.ExecutionEnvironment = nil, nil, ""
		a.Model, a.ReasoningEffort = "", ""
	}
	if a.Kind == automation.KindCron && a.ExecutionEnvironment == "" {
		a.ExecutionEnvironment = automation.EnvLocal
	}
	if a.ExecutionEnvironment == automation.EnvWorktree && (a.Target == nil || a.Target.Type == automation.TargetProjectless) && len(a.Cwds) <= 1 && (len(a.Cwds) == 0 || a.Cwds[0] == "~") {
		return fmt.Errorf("worktree automations require a project with a folder")
	}
	return nil
}

func checkHeartbeat(store automation.Store, a *automation.Automation) error {
	if a.Kind != automation.KindHeartbeat || !a.Active() {
		return nil
	}
	list, _ := store.List()
	for _, o := range list {
		if o.ID != a.ID && o.IsHeartbeat() && o.Active() && o.TargetThreadID == a.TargetThreadID {
			return fmt.Errorf("that thread already has an active heartbeat (%s)", o.ID)
		}
	}
	return nil
}

// Create builds and saves a new automation from s.
func Create(store automation.Store, s Spec) (*automation.Automation, error) {
	a := &automation.Automation{Version: 1, Kind: automation.KindCron, Status: automation.StatusActive}
	if s.Kind == nil && s.TargetThreadID != nil {
		k := automation.KindHeartbeat
		s.Kind = &k
	}
	if s.Cwds == nil && s.ProjectID == nil {
		empty := []string{}
		s.Cwds = &empty // projectless
	}
	if s.Name == nil || strings.TrimSpace(*s.Name) == "" {
		return nil, fmt.Errorf("name is required")
	}
	if s.Prompt == nil || strings.TrimSpace(*s.Prompt) == "" {
		return nil, fmt.Errorf("prompt is required")
	}
	if s.RRule == nil {
		return nil, fmt.Errorf("rrule is required")
	}
	if err := apply(a, s); err != nil {
		return nil, err
	}
	a.ID = automation.UniqueID(a.Name, store.Exists)
	if err := checkHeartbeat(store, a); err != nil {
		return nil, err
	}
	if err := store.Save(a); err != nil {
		return nil, err
	}
	return a, nil
}

// Update applies s to an existing automation.
func Update(store automation.Store, id string, s Spec) (*automation.Automation, error) {
	a, err := store.Get(id)
	if err != nil {
		return nil, err
	}
	if err := apply(a, s); err != nil {
		return nil, err
	}
	if err := checkHeartbeat(store, a); err != nil {
		return nil, err
	}
	if err := store.Save(a); err != nil {
		return nil, err
	}
	return a, nil
}

// SetStatus pauses or resumes an automation.
func SetStatus(store automation.Store, id, status string) (*automation.Automation, error) {
	return Update(store, id, Spec{Status: &status})
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// Ptr is a helper for building Specs.
func Ptr[T any](v T) *T { return &v }
