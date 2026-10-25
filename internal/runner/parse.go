package runner

import (
	"bufio"
	"encoding/json"
	"os"
	"regexp"
	"strings"
)

// InboxItem is a parsed ::inbox-item{title="…" summary="…"} directive.
type InboxItem struct {
	Title   string
	Summary string
}

var (
	inboxRe   = regexp.MustCompile(`(?m)^[ \t>*-]*` + "`?" + `::inbox-item\{([^}\n]*)\}`)
	archiveRe = regexp.MustCompile(`(?m)^[ \t]*::archive-thread(\{[^}\n]*\})?[ \t]*$`)
	attrRe    = regexp.MustCompile(`([A-Za-z_][\w-]*)\s*=\s*"((?:[^"\\]|\\.)*)"`)
	hbRe      = regexp.MustCompile(`(?s)<heartbeat>(.*?)</heartbeat>`)
	decRe     = regexp.MustCompile(`(?s)<decision>\s*(.*?)\s*</decision>`)
	msgRe     = regexp.MustCompile(`(?s)<message>\s*(.*?)\s*</message>`)
)

// ParseInboxItem returns the last inbox-item directive in text.
func ParseInboxItem(text string) (InboxItem, bool) {
	ms := inboxRe.FindAllStringSubmatch(text, -1)
	if len(ms) == 0 {
		return InboxItem{}, false
	}
	var it InboxItem
	for _, a := range attrRe.FindAllStringSubmatch(ms[len(ms)-1][1], -1) {
		v := strings.ReplaceAll(strings.ReplaceAll(a[2], `\"`, `"`), `\\`, `\`)
		switch a[1] {
		case "title":
			it.Title = v
		case "summary":
			it.Summary = v
		}
	}
	return it, it.Title != "" || it.Summary != ""
}

// HasArchiveDirective reports a ::archive-thread directive on its own line.
func HasArchiveDirective(text string) bool { return archiveRe.MatchString(text) }

// Heartbeat decisions.
const (
	Notify     = "NOTIFY"
	DontNotify = "DONT_NOTIFY"
)

// ParseHeartbeat extracts the decision and message from the last
// <heartbeat> block. A missing or empty block means DONT_NOTIFY.
func ParseHeartbeat(text string) (decision, message string) {
	ms := hbRe.FindAllStringSubmatch(text, -1)
	if len(ms) == 0 {
		return DontNotify, ""
	}
	body := ms[len(ms)-1][1]
	if m := decRe.FindStringSubmatch(body); m != nil {
		decision = strings.ToUpper(strings.TrimSpace(m[1]))
	}
	if m := msgRe.FindStringSubmatch(body); m != nil {
		message = strings.TrimSpace(m[1])
	}
	if decision != Notify {
		decision = DontNotify
	}
	return decision, message
}

// StripDirectives removes directive lines and heartbeat blocks for display.
func StripDirectives(text string) string {
	text = hbRe.ReplaceAllString(text, "")
	text = inboxRe.ReplaceAllString(text, "")
	text = archiveRe.ReplaceAllString(text, "")
	return strings.TrimSpace(text)
}

// Events summarizes a codex exec --json event stream.
type Events struct {
	ThreadID     string
	LastMessage  string
	TurnFailed   bool
	TurnComplete bool
	Error        string
	InputTokens  int64
	OutputTokens int64
}

type event struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Message  string `json:"message"`
	Item     *struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Message string `json:"message"`
	} `json:"item"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Usage *struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
	} `json:"usage"`
}

// ApplyEvent folds one JSONL line into e and returns the event type.
func (e *Events) ApplyEvent(line []byte) string {
	var ev event
	if json.Unmarshal(line, &ev) != nil {
		return ""
	}
	switch ev.Type {
	case "thread.started":
		if e.ThreadID == "" {
			e.ThreadID = ev.ThreadID
		}
	case "item.completed":
		if ev.Item != nil && ev.Item.Type == "agent_message" {
			e.LastMessage = ev.Item.Text
		}
	case "turn.completed":
		e.TurnComplete = true
		if ev.Usage != nil {
			e.InputTokens += ev.Usage.InputTokens
			e.OutputTokens += ev.Usage.OutputTokens
		}
	case "turn.failed":
		e.TurnFailed = true
		if ev.Error != nil {
			e.Error = ev.Error.Message
		}
	case "error":
		if ev.Message != "" {
			e.Error = ev.Message
		}
	}
	return ev.Type
}

// ReadEvents parses an events.jsonl file.
func ReadEvents(path string) (Events, error) {
	var e Events
	f, err := os.Open(path)
	if err != nil {
		return e, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		e.ApplyEvent(sc.Bytes())
	}
	return e, sc.Err()
}
