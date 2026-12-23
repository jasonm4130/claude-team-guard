package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// sessionDir is the lead session's directory, which holds subagents/. The
// payload's transcript_path may point at the lead's transcript
// (<dir>.jsonl) or at a teammate's own (<dir>/subagents/agent-*.jsonl).
func sessionDir(transcriptPath string) string {
	if transcriptPath == "" {
		return ""
	}
	if d := filepath.Dir(transcriptPath); filepath.Base(d) == "subagents" {
		return filepath.Dir(d)
	}
	return strings.TrimSuffix(transcriptPath, ".jsonl")
}

// teammateTranscript finds the idling teammate's own transcript.
func teammateTranscript(p Payload) string {
	if filepath.Base(filepath.Dir(p.TranscriptPath)) == "subagents" {
		return p.TranscriptPath
	}
	sub := filepath.Join(sessionDir(p.TranscriptPath), "subagents")
	if p.AgentID != "" {
		id, _, _ := strings.Cut(p.AgentID, "@")
		if f := filepath.Join(sub, "agent-"+id+".jsonl"); exists(f) {
			return f
		}
	}
	if p.TeammateName == "" {
		return ""
	}
	metas, _ := filepath.Glob(filepath.Join(sub, "*.meta.json"))
	for _, m := range metas {
		var meta struct {
			Name     string `json:"name"`
			TaskKind string `json:"taskKind"`
		}
		b, err := os.ReadFile(m)
		if err != nil || json.Unmarshal(b, &meta) != nil {
			continue
		}
		if meta.TaskKind == "in_process_teammate" && meta.Name == p.TeammateName {
			return strings.TrimSuffix(m, ".meta.json") + ".jsonl"
		}
	}
	return ""
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// eachLine calls fn for every line of a JSONL file. Lines can be megabytes
// (tool results), so it reads with no line-length limit.
func eachLine(path string, fn func([]byte)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			fn(line)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// entry is the subset of a transcript record this tool reads.
type entry struct {
	Type    string `json:"type"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	// ToolUseResult is Claude Code's own structured record of a tool call,
	// beside the text the model sees. Its shape differs per tool.
	ToolUseResult json.RawMessage `json:"toolUseResult"`
	Origin        struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	// Attachment is set on a message handed over mid-turn.
	Attachment struct {
		Origin struct {
			Kind string `json:"kind"`
		} `json:"origin"`
	} `json:"attachment"`
	IsMeta           bool `json:"isMeta"`
	IsCompactSummary bool `json:"isCompactSummary"`
}

type block struct {
	Type  string          `json:"type"`
	Name  string          `json:"name"`
	Text  string          `json:"text"`
	Input json.RawMessage `json:"input"`
}

func (e entry) blocks() []block {
	var bs []block
	_ = json.Unmarshal(e.Message.Content, &bs) // string content leaves bs empty
	return bs
}

// Task is a background task the teammate launched.
type Task struct {
	ID     string
	Output string // output file, when the launch result names one
}

var (
	reNotified = regexp.MustCompile(`(?:<|\\u003c)task-id(?:>|\\u003e)(\w+)`)
)

var (
	mOutput  = []byte("Output is being written to: ")
	mBash    = []byte(`"backgroundTaskId"`)
	mMonitor = []byte("Monitor started (task ")
	mTaskID  = []byte("task-id")
	mStop    = []byte(`"name":"TaskStop"`)
	mKill    = []byte(`"name":"KillShell"`)
)

// launchedTask returns the background task a tool result started, or "". It
// trusts only the structured result: any command can print launch wording from
// docs, a fixture or another transcript, and such a task never reports back.
func launchedTask(e entry, line []byte) (id, output string) {
	var r struct {
		BackgroundTaskID string `json:"backgroundTaskId"` // Bash, asked for or moved there on timeout
		OutputPath       string `json:"backgroundOutputPath"`
		TaskID           string `json:"taskId"` // Monitor, and the to-do tools
	}
	if json.Unmarshal(e.ToolUseResult, &r) != nil {
		return "", ""
	}
	if r.BackgroundTaskID != "" {
		if r.OutputPath != "" {
			return r.BackgroundTaskID, r.OutputPath
		}
		// Not every record has the path; the launch text names a file after the task.
		for rest := line; ; {
			_, after, ok := bytes.Cut(rest, mOutput)
			if !ok {
				return r.BackgroundTaskID, output
			}
			name := "/" + r.BackgroundTaskID + ".output"
			if p, _, ok := bytes.Cut(after[:min(len(after), 1024)], []byte(name)); ok && !bytes.ContainsAny(p, " \t\\\"") {
				output = string(p) + name
			}
			rest = after
		}
	}
	if r.TaskID != "" && bytes.Contains(line, append(bytes.Clone(mMonitor), r.TaskID...)) {
		return r.TaskID, ""
	}
	return "", ""
}

// pendingTasks lists background Bash and Monitor tasks the transcript
// launched whose completion notice never reached it and that it did not stop
// itself. A task that finished but whose notice is still queued counts as
// pending: the teammate has not seen its result.
func pendingTasks(path string) ([]Task, error) {
	var order []string
	launched := map[string]string{}
	seen := map[string]bool{}
	err := eachLine(path, func(line []byte) {
		launch := bytes.Contains(line, mBash) || bytes.Contains(line, mMonitor)
		notice := bytes.Contains(line, mTaskID)
		stop := bytes.Contains(line, mStop) || bytes.Contains(line, mKill)
		if !launch && !notice && !stop {
			return
		}
		var e entry
		if json.Unmarshal(line, &e) != nil {
			return
		}
		switch e.Type {
		case "user":
			if !launch {
				return
			}
			if id, output := launchedTask(e, line); id != "" {
				add(launched, &order, id, output)
			}
		case "attachment", "queue-operation":
			for _, m := range reNotified.FindAllSubmatch(line, -1) {
				seen[string(m[1])] = true
			}
		case "assistant":
			for _, b := range e.blocks() {
				if b.Type != "tool_use" || (b.Name != "TaskStop" && b.Name != "KillShell") {
					continue
				}
				var in struct {
					TaskID  string `json:"task_id"`
					ShellID string `json:"shell_id"`
				}
				_ = json.Unmarshal(b.Input, &in)
				seen[in.TaskID] = true
				seen[in.ShellID] = true
			}
		}
	})
	if err != nil {
		return nil, err
	}
	var out []Task
	for _, id := range order {
		if !seen[id] {
			out = append(out, Task{ID: id, Output: launched[id]})
		}
	}
	return out, nil
}

func add(m map[string]string, order *[]string, id, output string) {
	if _, ok := m[id]; !ok {
		*order = append(*order, id)
	}
	if output != "" || m[id] == "" {
		m[id] = output
	}
}

// text joins the text a user record carries, leaving out tool results.
func (e entry) text() string {
	var s string
	if json.Unmarshal(e.Message.Content, &s) == nil {
		return s
	}
	var b strings.Builder
	for _, c := range e.blocks() {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// newRequest reports whether a record may give the subagent new work: a user
// record, or a message attached mid-turn.
// Anything that isn't known to be Claude Code's own prompting counts, so an
// unfamiliar record means "last attempt only", never a stale report.
func (e entry) newRequest() bool {
	if e.Type == "attachment" {
		k := e.Attachment.Origin.Kind
		return k != "" && k != "task-notification"
	}
	if e.Type != "user" {
		return false
	}
	t := strings.TrimSpace(e.text())
	switch {
	case t == "", e.IsCompactSummary, e.Origin.Kind == "task-notification":
		return false
	case e.IsMeta && e.Origin.Kind == "":
		return !strings.HasPrefix(t, "[handback-send-enforce]") && !strings.HasPrefix(t, "<system-reminder>")
	}
	return true
}

// lastReport returns a subagent's report from its transcript: the message of
// its last SubagentHandback call, or failing that its last text reply. fuller
// is the longest earlier attempt at the same report, when the last one is
// much shorter: a refused helper often retries with less each time.
func lastReport(path string) (report, fuller string, err error) {
	var handback, longest, text string
	err = eachLine(path, func(line []byte) {
		var e entry
		if json.Unmarshal(line, &e) != nil {
			return
		}
		if e.newRequest() {
			longest = "" // earlier handbacks answered an earlier request
			return
		}
		if e.Type != "assistant" {
			return
		}
		for _, b := range e.blocks() {
			switch {
			case b.Type == "tool_use" && b.Name == "SubagentHandback":
				var in struct {
					Message string `json:"message"`
				}
				if json.Unmarshal(b.Input, &in) == nil && strings.TrimSpace(in.Message) != "" {
					handback = in.Message
					if len(handback) > len(longest) {
						longest = handback
					}
				}
			case b.Type == "text" && strings.TrimSpace(b.Text) != "":
				text = b.Text
			}
		}
	})
	if handback == "" {
		return text, "", err
	}
	if len(handback)*5 < len(longest)*4 {
		fuller = longest
	}
	return handback, fuller, err
}
