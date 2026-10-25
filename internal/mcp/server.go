// Package mcp is a minimal stdio MCP server that gives `codex exec` runs the
// tools the Codex desktop app injects: automation_update and set_thread_archived.
package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jasonxu/codex-automation-daemon/internal/api"
	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/ops"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
	"github.com/jasonxu/codex-automation-daemon/internal/schedule"
)

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const automationUpdateDesc = `Create, view, update, or delete Codex automations run by cad.
Modes: view (omit id to list all), create, update, delete, suggested_create (created PAUSED for the user to review), suggested_update.
kind "cron" starts a fresh thread on each run; kind "heartbeat" resumes targetThreadId.
rrule is an RFC 5545 RRULE evaluated in local wall-clock time; never include DTSTART. Cron uses hourly-interval or weekly rules,
e.g. "RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=MO,TU,WE,TH,FR" or "RRULE:FREQ=HOURLY;INTERVAL=4". Heartbeats may use "FREQ=MINUTELY;INTERVAL=N".`

var tools = []map[string]any{
	{
		"name":        "automation_update",
		"description": automationUpdateDesc,
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"mode":                 map[string]any{"type": "string", "enum": []string{"view", "create", "update", "delete", "suggested_create", "suggested_update"}},
				"id":                   map[string]any{"type": "string", "description": "Automation id (required for update/delete; optional for view)."},
				"kind":                 map[string]any{"type": "string", "enum": []string{"cron", "heartbeat"}},
				"name":                 map[string]any{"type": "string"},
				"prompt":               map[string]any{"type": "string"},
				"rrule":                map[string]any{"type": "string"},
				"status":               map[string]any{"type": "string", "enum": []string{"ACTIVE", "PAUSED"}},
				"notificationPolicy":   map[string]any{"type": "string", "enum": []string{"all", "failed_runs_only"}},
				"model":                map[string]any{"type": "string"},
				"reasoningEffort":      map[string]any{"type": "string", "enum": []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}},
				"executionEnvironment": map[string]any{"type": "string", "enum": []string{"local", "worktree"}},
				"projectId":            map[string]any{"type": "string"},
				"cwds":                 map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Folders for cron runs; empty means projectless."},
				"targetThreadId":       map[string]any{"type": "string", "description": "Thread a heartbeat resumes."},
				"destination":          map[string]any{"type": "string", "enum": []string{"local", "thread"}, "description": "thread = heartbeat on the current thread."},
			},
			"required": []string{"mode"},
		},
	},
	{
		"name":        "set_thread_archived",
		"description": "Archive the current automation run so it does not appear in the inbox. Use when the run found nothing worth the user's attention.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"archived": map[string]any{"type": "boolean", "description": "true to archive (default), false to unarchive."},
			},
		},
	},
}

// Serve runs the MCP loop over stdin/stdout.
func Serve(in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req request
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
			continue
		}
		if len(req.ID) == 0 { // notification
			continue
		}
		res, rerr := handle(req)
		resp := response{JSONRPC: "2.0", ID: req.ID, Result: res, Error: rerr}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

func handle(req request) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "cad", "version": "1.0.0"},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{-32602, "invalid params"}
		}
		text, err := call(p.Name, p.Arguments)
		if err != nil {
			return map[string]any{"content": []map[string]any{{"type": "text", "text": "Error: " + err.Error()}}, "isError": true}, nil
		}
		return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}, nil
	}
	return nil, &rpcError{-32601, "method not found: " + req.Method}
}

type updateArgs struct {
	ops.Spec
	Mode        string `json:"mode"`
	ID          string `json:"id"`
	Destination string `json:"destination"`
}

func call(name string, raw json.RawMessage) (string, error) {
	switch name {
	case "automation_update":
		var a updateArgs
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &a); err != nil {
				return "", err
			}
		}
		return automationUpdate(a)
	case "set_thread_archived":
		var a struct {
			Archived *bool `json:"archived"`
		}
		_ = json.Unmarshal(raw, &a)
		return setArchived(a.Archived == nil || *a.Archived)
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

func automationUpdate(a updateArgs) (string, error) {
	store := automation.DefaultStore()
	if a.ID == "" && a.Mode != "create" && a.Mode != "suggested_create" && a.Mode != "view" {
		a.ID = os.Getenv("CAD_AUTOMATION_ID")
	}
	if a.Destination == "thread" && a.TargetThreadID == nil {
		if tid := currentThread(); tid != "" {
			a.TargetThreadID = &tid
			k := automation.KindHeartbeat
			a.Kind = &k
		} else {
			return "", fmt.Errorf("destination=thread needs targetThreadId (current thread unknown)")
		}
	}
	switch a.Mode {
	case "view":
		if a.ID == "" {
			list, _ := store.List()
			var b strings.Builder
			for _, x := range list {
				fmt.Fprintf(&b, "- %s (%s, %s): %s — %s\n", x.ID, x.Kind, x.Status, x.Name, schedule.Describe(x.RRule))
			}
			if b.Len() == 0 {
				return "No automations.", nil
			}
			return b.String(), nil
		}
		x, err := store.Get(a.ID)
		if err != nil {
			return "", err
		}
		b, _ := x.Encode()
		return string(b), nil
	case "create", "suggested_create":
		if a.Mode == "suggested_create" {
			a.Status = ops.Ptr(automation.StatusPaused)
		}
		x, err := ops.Create(store, a.Spec)
		if err != nil {
			return "", err
		}
		api.ReloadQuietly()
		msg := fmt.Sprintf("Created automation %s (%s, %s): %s.", x.ID, x.Kind, x.Status, schedule.Describe(x.RRule))
		if a.Mode == "suggested_create" {
			msg += " It is PAUSED until the user runs `cad resume " + x.ID + "`."
		}
		return msg, nil
	case "update", "suggested_update":
		x, err := ops.Update(store, a.ID, a.Spec)
		if err != nil {
			return "", err
		}
		api.ReloadQuietly()
		return fmt.Sprintf("Updated automation %s (%s): %s.", x.ID, x.Status, schedule.Describe(x.RRule)), nil
	case "delete":
		if err := store.Delete(a.ID); err != nil {
			return "", err
		}
		api.ReloadQuietly()
		return "Deleted automation " + a.ID + ".", nil
	}
	return "", fmt.Errorf("unknown mode %q", a.Mode)
}

func currentThread() string {
	runID := os.Getenv("CAD_RUN_ID")
	if runID == "" {
		return ""
	}
	d, err := db.Open(paths.DB())
	if err != nil {
		return ""
	}
	defer d.Close()
	r, err := d.FindRun(runID)
	if err != nil {
		return ""
	}
	return r.ThreadID
}

func setArchived(archived bool) (string, error) {
	runID := os.Getenv("CAD_RUN_ID")
	if runID == "" {
		return "", fmt.Errorf("not running inside a cad automation run")
	}
	d, err := db.Open(paths.DB())
	if err != nil {
		return "", err
	}
	defer d.Close()
	if archived {
		err = d.SetRunStatus(runID, db.RunArchived, "auto")
	} else {
		err = d.SetRunStatus(runID, db.RunPendingReview, "")
	}
	if err != nil {
		return "", err
	}
	if archived {
		return "This run is archived.", nil
	}
	return "This run is back in the inbox.", nil
}
