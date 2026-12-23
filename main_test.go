package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Transcript records in the shape Claude Code 2.1.325 to 2.1.356 writes them.

func toolResult(text string) map[string]any {
	return map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": "toolu_x", "content": []any{map[string]any{"type": "text", "text": text}}},
	}}}
}

// launch adds the structured result Claude Code records beside the text.
func launch(text string, structured map[string]any) map[string]any {
	r := toolResult(text)
	r["toolUseResult"] = structured
	return r
}

func bashLaunch(id string) map[string]any {
	return launch("Command running in background with ID: "+id+". Output is being written to: /tmp/s/tasks/"+id+".output. You will be notified when it completes",
		map[string]any{"backgroundTaskId": id, "stdout": "", "stderr": ""})
}

// timedOut is a foreground command that Claude Code moved to the background.
func timedOut(id string) map[string]any {
	return launch("partial output\nCommand did not complete within its 600s timeout and was moved to the background (ID: "+id+"). Output is being written to: /tmp/s/tasks/"+id+".output. You will be notified when it completes.",
		map[string]any{"backgroundTaskId": id, "stdout": "partial output", "timedOutAfterMs": 600000})
}

func monitorLaunch(id string) map[string]any {
	return launch("Monitor started (task "+id+", expires in 10m unless the source ends first)",
		map[string]any{"taskId": id, "timeoutMs": 600000, "persistent": false})
}

func notice(id string) map[string]any {
	return map[string]any{"type": "attachment", "attachment": map[string]any{"type": "queued_command",
		"prompt": "<task-notification>\n<task-id>" + id + "</task-id>\n<status>completed</status>\n</task-notification>"}}
}

func toolUse(name string, input map[string]any) map[string]any {
	return map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "stop_reason": "tool_use",
		"content": []any{map[string]any{"type": "tool_use", "id": "toolu_y", "name": name, "input": input}}}}
}

func say(text string) map[string]any {
	return map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "stop_reason": "end_turn",
		"content": []any{map[string]any{"type": "text", "text": text}}}}
}

func writeJSONL(t *testing.T, path string, recs ...map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// Claude Code writes < and > unescaped; match it.
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	for _, r := range recs {
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// session builds <tmp>/sess.jsonl plus one named teammate under subagents/.
func session(t *testing.T, name string, recs ...map[string]any) (lead string) {
	t.Helper()
	dir := t.TempDir()
	lead = filepath.Join(dir, "sess.jsonl")
	writeJSONL(t, lead)
	writeJSONL(t, filepath.Join(dir, "sess", "subagents", "agent-a"+name+"-123.jsonl"), recs...)
	meta, _ := json.Marshal(map[string]any{"name": name, "taskKind": "in_process_teammate"})
	if err := os.WriteFile(filepath.Join(dir, "sess", "subagents", "agent-a"+name+"-123.meta.json"), meta, 0o644); err != nil {
		t.Fatal(err)
	}
	return lead
}

func runHook(t *testing.T, env Env, payload map[string]any) (int, string, string) {
	t.Helper()
	in, _ := json.Marshal(payload)
	var out, errb bytes.Buffer
	code := run(bytes.NewReader(in), &out, &errb, env)
	return code, out.String(), errb.String()
}

func idlePayload(lead, name string) map[string]any {
	return map[string]any{"hook_event_name": "TeammateIdle", "transcript_path": lead, "teammate_name": name}
}

func TestIdleBlocksOnUnseenBackgroundTask(t *testing.T) {
	lead := session(t, "ci-watch", say("starting"), bashLaunch("bdone"), notice("bdone"), monitorLaunch("bmon"), bashLaunch("bwait"), say("Waiting for CI."))
	env := Env{StateDir: t.TempDir()}
	code, _, msg := runHook(t, env, idlePayload(lead, "ci-watch"))
	if code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	for _, want := range []string{"bmon", "bwait (output: /tmp/s/tasks/bwait.output)", "#77300"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "bdone") {
		t.Errorf("message lists a task whose notice was delivered:\n%s", msg)
	}
}

func TestIdleBlocksOnCommandMovedToBackground(t *testing.T) {
	moved := timedOut("bslow")
	early := launch("Command was moved to the background (ID: bearly) after running for 180s. Output is being written to: /tmp/s/tasks/bearly.output.",
		map[string]any{"backgroundTaskId": "bearly", "timedOutAfterMs": 180000})
	yielded := launch("Command was moved to the background (ID: bmsg) so that a message that arrived while it was running can reach you; it was not interrupted. Output is being written to: /tmp/s/tasks/bmsg.output.",
		map[string]any{"backgroundTaskId": "bmsg"})
	structured := launch("reworded", map[string]any{"backgroundTaskId": "bpath", "backgroundOutputPath": "/tmp/s/tasks/bpath.output"})
	lead := session(t, "slow", moved, early, yielded, structured, say("Still waiting."))
	code, _, msg := runHook(t, Env{StateDir: t.TempDir()}, idlePayload(lead, "slow"))
	if code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	for _, want := range []string{"bslow (output: /tmp/s/tasks/bslow.output)", "bearly (output: /tmp/s/tasks/bearly.output)",
		"bmsg (output: /tmp/s/tasks/bmsg.output)", "bpath (output: /tmp/s/tasks/bpath.output)", "TaskStop"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
}

// Launch wording that a command only printed is not a launch.
func TestIdleIgnoresQuotedLaunches(t *testing.T) {
	bash := "docs: Command running in background with ID: bfake. Output is being written to: /tmp/bfake.output"
	mon := "docs: Monitor started (task mfake, expires in 10m)"
	record := `{"toolUseResult":{"backgroundTaskId":"bfake"}} ` + bash
	cases := map[string]map[string]any{
		"printed by a command":   launch(bash+"\n"+mon, map[string]any{"stdout": bash, "stderr": ""}),
		"printed transcript":     launch(record, map[string]any{"stdout": record}),
		"no structured result":   toolResult(bash),
		"string result":          {"type": "user", "toolUseResult": "Error: " + bash, "message": map[string]any{"content": bash}},
		"message from the lead":  {"type": "user", "message": map[string]any{"role": "user", "content": bash + " " + mon}},
		"to-do task beside text": launch(mon, map[string]any{"success": true, "taskId": "1"}),
	}
	for name, rec := range cases {
		t.Run(name, func(t *testing.T) {
			lead := session(t, "tm", rec, say("done"))
			if code, _, msg := runHook(t, Env{StateDir: t.TempDir()}, idlePayload(lead, "tm")); code != 0 || msg != "" {
				t.Fatalf("exit = %d, stderr = %q; want 0 and nothing", code, msg)
			}
		})
	}
}

func TestIdleAllowsWhenNothingPending(t *testing.T) {
	cases := map[string][]map[string]any{
		"no background work": {say("done")},
		"notice delivered":   {bashLaunch("b1"), notice("b1"), say("done")},
		"stopped itself":     {monitorLaunch("m1"), toolUse("TaskStop", map[string]any{"task_id": "m1"}), say("done")},
		"killed shell":       {bashLaunch("b2"), toolUse("KillShell", map[string]any{"shell_id": "b2"}), say("done")},
	}
	for name, recs := range cases {
		t.Run(name, func(t *testing.T) {
			lead := session(t, "tm", recs...)
			if code, _, msg := runHook(t, Env{StateDir: t.TempDir()}, idlePayload(lead, "tm")); code != 0 || msg != "" {
				t.Fatalf("exit = %d, stderr = %q; want 0 and nothing", code, msg)
			}
		})
	}
}

func TestIdleLoopGuard(t *testing.T) {
	lead := session(t, "stuck", bashLaunch("bx"), say("Waiting."))
	env := Env{StateDir: t.TempDir()}
	var codes []int
	for range maxBlocks + 2 {
		c, _, _ := runHook(t, env, idlePayload(lead, "stuck"))
		codes = append(codes, c)
	}
	want := []int{2, 2, 0, 0}
	for i := range want {
		if codes[i] != want[i] {
			t.Fatalf("exit codes = %v, want %v", codes, want)
		}
	}
	// A new task set starts a fresh count.
	writeJSONL(t, teammateTranscript(Payload{TranscriptPath: lead, TeammateName: "stuck"}), bashLaunch("bx"), bashLaunch("by"))
	if c, _, _ := runHook(t, env, idlePayload(lead, "stuck")); c != 2 {
		t.Fatalf("new task set: exit = %d, want 2", c)
	}
}

func TestIdleFindsTranscriptByAgentIDOrDirectPath(t *testing.T) {
	lead := session(t, "named", bashLaunch("b1"))
	direct := teammateTranscript(Payload{TranscriptPath: lead, TeammateName: "named"})
	for name, p := range map[string]map[string]any{
		"agent_id":    {"hook_event_name": "TeammateIdle", "transcript_path": lead, "agent_id": "anamed-123@sess"},
		"direct path": {"hook_event_name": "TeammateIdle", "transcript_path": direct, "teammate_name": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			if c, _, _ := runHook(t, Env{StateDir: t.TempDir()}, p); c != 2 {
				t.Fatalf("exit = %d, want 2", c)
			}
		})
	}
}

func TestFailsOpen(t *testing.T) {
	env := Env{StateDir: t.TempDir()}
	for name, in := range map[string]string{
		"not json":         "{",
		"unknown event":    `{"hook_event_name":"Stop"}`,
		"missing teammate": `{"hook_event_name":"TeammateIdle","transcript_path":"/nonexistent/x.jsonl","teammate_name":"nobody"}`,
		"empty payload":    `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			var out, errb bytes.Buffer
			if c := run(strings.NewReader(in), &out, &errb, env); c != 0 || out.Len() != 0 || errb.Len() != 0 {
				t.Fatalf("exit=%d stdout=%q stderr=%q; want silent 0", c, out.String(), errb.String())
			}
		})
	}
}

const lostResult = "  The subagent ended without delivering a report through SubagentHandback, so no report was delivered. Its unsent text is not shown.\n\nagentId: ahelper99 (use SendMessage with to: 'ahelper99' to continue this agent)\n<usage>subagent_tokens: 1</usage>"

func TestRecoverReport(t *testing.T) {
	dir := t.TempDir()
	lead := filepath.Join(dir, "sess.jsonl")
	writeJSONL(t, filepath.Join(dir, "sess", "subagents", "agent-ahelper99.jsonl"),
		say("working"),
		toolUse("SubagentHandback", map[string]any{"message": "PR #12 is open; tests pass."}),
		toolResult(`{"success":false,"message":"Nothing was sent: the agent that spawned you is no longer running."}`),
		say("I couldn't hand this back."),
	)
	teammate := filepath.Join(dir, "sess", "subagents", "agent-ateam-1.jsonl")
	for name, tp := range map[string]string{"lead path": lead, "teammate path": teammate} {
		t.Run(name, func(t *testing.T) {
			code, out, _ := runHook(t, Env{}, map[string]any{
				"hook_event_name": "PostToolUse", "tool_name": "Agent", "transcript_path": tp,
				"tool_response": map[string]any{"content": []any{map[string]any{"type": "text", "text": lostResult}}},
			})
			var got struct {
				HookSpecificOutput struct {
					HookEventName     string `json:"hookEventName"`
					AdditionalContext string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}
			if code != 0 || json.Unmarshal([]byte(out), &got) != nil {
				t.Fatalf("exit=%d out=%q", code, out)
			}
			if got.HookSpecificOutput.HookEventName != "PostToolUse" || !strings.Contains(got.HookSpecificOutput.AdditionalContext, "PR #12 is open; tests pass.") {
				t.Fatalf("unexpected output: %s", out)
			}
		})
	}
}

func TestRecoverKeepsTheFullerAttempt(t *testing.T) {
	handback := func(m string) map[string]any { return toolUse("SubagentHandback", map[string]any{"message": m}) }
	user := func(text string, extra map[string]any) map[string]any {
		r := map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}}
		for k, v := range extra {
			r[k] = v
		}
		return r
	}
	nudge := user("[handback-send-enforce] Your report has not been delivered.", map[string]any{"isMeta": true})
	summary := user("This session is being continued from a previous conversation", map[string]any{"isCompactSummary": true})
	reminder := user("<system-reminder>\ntools\n</system-reminder>", map[string]any{"isMeta": true})
	task := user("[SYSTEM NOTIFICATION - NOT USER INPUT]", map[string]any{"isMeta": true, "origin": map[string]any{"kind": "task-notification"}})
	coordinator := user("Now do B", map[string]any{"isMeta": true, "origin": map[string]any{"kind": "coordinator"}})
	unknown := user("Now do B", map[string]any{"isMeta": true, "origin": map[string]any{"kind": "something-new"}})
	peer := user("Another Claude session sent a message while you were working: now do B", map[string]any{"isMeta": true, "origin": map[string]any{"kind": "peer"}})
	full := "FULL " + strings.Repeat("detail ", 50)
	cases := map[string]struct {
		recs       []map[string]any
		want, lack string
	}{
		"shortened retry":           {[]map[string]any{user("do A", nil), handback(full), nudge, handback("SHORT")}, "FULL", ""},
		"across a compaction":       {[]map[string]any{handback(full), summary, handback("SHORT")}, "FULL", ""},
		"across other notices":      {[]map[string]any{handback(full), reminder, task, handback("SHORT")}, "FULL", ""},
		"follow-up from the caller": {[]map[string]any{handback(full), coordinator, handback("SHORT")}, "SHORT", "FULL"},
		"follow-up mid-turn": {[]map[string]any{handback(full), {"type": "attachment", "attachment": map[string]any{"type": "queued_command",
			"prompt": "Now do B", "origin": map[string]any{"kind": "coordinator"}}}, handback("SHORT")}, "SHORT", "FULL"},
		"unknown origin":            {[]map[string]any{handback(full), unknown, handback("SHORT")}, "SHORT", "FULL"},
		"unknown meta prompt":       {[]map[string]any{handback(full), user("B", map[string]any{"isMeta": true}), handback("SHORT")}, "SHORT", "FULL"},
		"last is the fullest":       {[]map[string]any{handback("stub"), nudge, handback("SHORT " + full)}, "SHORT", "stub"},
		"near-identical retry":      {[]map[string]any{handback(full + "OLDTAIL"), nudge, handback("SHORT " + full)}, "SHORT", "OLDTAIL"},
		"new message, new report":   {[]map[string]any{handback(full), peer, handback("SHORT")}, "SHORT", "FULL"},
		"plain prompt, new report":  {[]map[string]any{handback(full), user("do B", nil), handback("SHORT")}, "SHORT", "FULL"},
		"text blocks count as well": {[]map[string]any{handback(full), {"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "do B"}}}}, handback("SHORT")}, "SHORT", "FULL"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeJSONL(t, filepath.Join(dir, "sess", "subagents", "agent-ahelper99.jsonl"), c.recs...)
			_, out, _ := runHook(t, Env{}, map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Agent",
				"transcript_path": filepath.Join(dir, "sess.jsonl"), "tool_response": lostResult})
			if !strings.Contains(out, "SHORT") || !strings.Contains(out, c.want) {
				t.Errorf("lacks SHORT or %q: %s", c.want, out)
			}
			if c.lack != "" && strings.Contains(out, c.lack) {
				t.Errorf("contains %q: %s", c.lack, out)
			}
			if i, j := strings.Index(out, "SHORT"), strings.Index(out, "FULL"); c.want == "FULL" && i > j {
				t.Errorf("the last attempt should come first: %s", out)
			}
		})
	}
}

func TestRecoverReadsStructuredAgentID(t *testing.T) {
	dir := t.TempDir()
	writeJSONL(t, filepath.Join(dir, "sess", "subagents", "agent-a516.jsonl"), say("Fetched: version 2.3."))
	_, out, _ := runHook(t, Env{}, map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Agent",
		"transcript_path": filepath.Join(dir, "sess.jsonl"),
		"tool_response": map[string]any{"agentId": "a516", "handback": "withheld", "content": []any{
			map[string]any{"type": "text", "text": "The subagent ended without delivering a report through SubagentHandback."}}}})
	if !strings.Contains(out, "Fetched: version 2.3.") {
		t.Fatalf("out = %q", out)
	}
}

func TestRecoverOnSendMessageResume(t *testing.T) {
	dir := t.TempDir()
	writeJSONL(t, filepath.Join(dir, "sess", "subagents", "agent-a67fef9abc.jsonl"), say("Review: no blocking defects."))
	_, out, _ := runHook(t, Env{}, map[string]any{"hook_event_name": "PostToolUse", "tool_name": "SendMessage",
		"transcript_path": filepath.Join(dir, "sess.jsonl"), "tool_input": map[string]any{"to": "a67fef9abc", "message": "deliver it"},
		"tool_response": map[string]any{"success": true, "message": "Resumed agent. Its final report is not in this message.",
			"inlineHandback": map[string]any{"displayName": "a67fef9", "content": []any{
				map[string]any{"type": "text", "text": "The subagent ended without delivering a report through SubagentHandback."}}}}})
	if !strings.Contains(out, "Review: no blocking defects.") {
		t.Fatalf("out = %q", out)
	}
}

func TestRecoverFallsBackToLastText(t *testing.T) {
	dir := t.TempDir()
	writeJSONL(t, filepath.Join(dir, "sess", "subagents", "agent-ahelper99.jsonl"), say("first"), say("Final: all green."))
	_, out, _ := runHook(t, Env{}, map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Agent",
		"transcript_path": filepath.Join(dir, "sess.jsonl"), "tool_response": lostResult})
	if !strings.Contains(out, "Final: all green.") {
		t.Fatalf("out = %q", out)
	}
}

func TestRecoverIgnoresNormalResults(t *testing.T) {
	for name, p := range map[string]map[string]any{
		"delivered report": {"hook_event_name": "PostToolUse", "tool_name": "Agent", "transcript_path": "/x/s.jsonl", "tool_response": "Here is the report. agentId: a1"},
		"other tool":       {"hook_event_name": "PostToolUse", "tool_name": "Bash", "transcript_path": "/x/s.jsonl", "tool_response": lostResult},
		"helper missing":   {"hook_event_name": "PostToolUse", "tool_name": "Agent", "transcript_path": "/x/s.jsonl", "tool_response": lostResult},
	} {
		t.Run(name, func(t *testing.T) {
			if code, out, _ := runHook(t, Env{}, p); code != 0 || out != "" {
				t.Fatalf("exit=%d out=%q; want silent 0", code, out)
			}
		})
	}
}

func TestLongLines(t *testing.T) {
	big := strings.Repeat("x", 3<<20)
	lead := session(t, "big", toolResult(big), bashLaunch("b1"), toolResult(big))
	if c, _, _ := runHook(t, Env{StateDir: t.TempDir()}, idlePayload(lead, "big")); c != 2 {
		t.Fatalf("exit = %d, want 2", c)
	}
}

// realSession lays out a session the way Claude Code does:
// <config>/projects/<proj>/<sid>.jsonl, with the team inbox under <config>/teams.
func realSession(t *testing.T, name, inbox string, recs ...map[string]any) (lead string) {
	t.Helper()
	config := t.TempDir()
	sid := "0123abcd-0000-0000-0000-000000000000"
	lead = filepath.Join(config, "projects", "proj", sid+".jsonl")
	writeJSONL(t, lead)
	sub := filepath.Join(config, "projects", "proj", sid, "subagents")
	writeJSONL(t, filepath.Join(sub, "agent-a"+name+"-123.jsonl"), recs...)
	meta, _ := json.Marshal(map[string]any{"name": name, "taskKind": "in_process_teammate"})
	if err := os.WriteFile(filepath.Join(sub, "agent-a"+name+"-123.meta.json"), meta, 0o644); err != nil {
		t.Fatal(err)
	}
	if inbox != "" {
		dir := filepath.Join(config, "teams", "session-0123abcd", "inboxes")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(inbox), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return lead
}

func TestIdleYieldsToPendingMessage(t *testing.T) {
	recs := []map[string]any{bashLaunch("bwait"), say("Waiting for CI.")}
	pending := `[{"from":"team-lead","text":"rescope","summary":"Rescope"}]`
	cases := map[string]struct {
		inbox string
		want  int
	}{
		"message waiting":     {pending, 0},
		"message marked read": {`[{"from":"team-lead","text":"x","read":true}]`, 2},
		"empty inbox":         {`[]`, 2},
		"no inbox file":       {"", 2},
		"corrupt inbox":       {`{nope`, 2},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			lead := realSession(t, "tm", c.inbox, recs...)
			env := Env{StateDir: t.TempDir()}
			if code, _, _ := runHook(t, env, idlePayload(lead, "tm")); code != c.want {
				t.Fatalf("exit = %d, want %d", code, c.want)
			}
		})
	}
	t.Run("yield does not use up a block", func(t *testing.T) {
		lead := realSession(t, "tm", pending, recs...)
		env := Env{StateDir: t.TempDir()}
		for i := 0; i < 3; i++ {
			runHook(t, env, idlePayload(lead, "tm"))
		}
		inbox := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(lead))), "teams", "session-0123abcd", "inboxes", "tm.json")
		if err := os.WriteFile(inbox, []byte(`[]`), 0o644); err != nil {
			t.Fatal(err)
		}
		if code, _, _ := runHook(t, env, idlePayload(lead, "tm")); code != 2 {
			t.Fatalf("exit after delivery = %d, want 2", code)
		}
	})
	t.Run("team_name from payload", func(t *testing.T) {
		lead := realSession(t, "tm", "", recs...)
		dir := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(lead))), "teams", "my-team", "inboxes")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tm.json"), []byte(pending), 0o644); err != nil {
			t.Fatal(err)
		}
		p := idlePayload(lead, "tm")
		p["team_name"] = "my-team"
		if code, _, _ := runHook(t, Env{StateDir: t.TempDir()}, p); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})
}

func writeInbox(t *testing.T, lead, team, name, body string) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(lead))), "teams", team, "inboxes")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIdleYieldFindsTheRightInbox(t *testing.T) {
	recs := []map[string]any{bashLaunch("bwait"), say("Waiting for CI.")}
	unread := `[{"from":"team-lead","text":"stop","read":false}]`
	t.Run("resumed session: team read from the lead's spawn result", func(t *testing.T) {
		lead := realSession(t, "tm", "", recs...)
		// The resumed lead keeps its original team, not session-<new id>.
		writeJSONL(t, lead, map[string]any{"type": "user", "toolUseResult": map[string]any{
			"name": "tm", "tmux_pane_id": "in-process", "team_name": "session-0ld0ld00"}})
		writeInbox(t, lead, "session-0ld0ld00", "tm", unread)
		env := Env{StateDir: t.TempDir()}
		if code, _, msg := runHook(t, env, idlePayload(lead, "tm")); code != 0 || msg != "" {
			t.Fatalf("exit = %d, stderr = %q; want 0 and nothing", code, msg)
		}
		// Cached: still found once the transcript no longer holds it.
		writeJSONL(t, lead)
		if code, _, _ := runHook(t, env, idlePayload(lead, "tm")); code != 0 {
			t.Fatalf("cached lookup: exit = %d, want 0", code)
		}
	})
	t.Run("resumed session without the spawn record falls back and blocks", func(t *testing.T) {
		lead := realSession(t, "tm", "", recs...)
		writeInbox(t, lead, "session-0ld0ld00", "tm", unread)
		if code, _, _ := runHook(t, Env{StateDir: t.TempDir()}, idlePayload(lead, "tm")); code != 2 {
			t.Fatalf("exit = %d, want 2", code)
		}
	})
	t.Run("names are sanitised like Claude Code", func(t *testing.T) {
		lead := realSession(t, "tm", "", recs...)
		writeInbox(t, lead, "my-team", "tm", unread)
		p := idlePayload(lead, "tm")
		p["team_name"] = "my team"
		if code, _, _ := runHook(t, Env{StateDir: t.TempDir()}, p); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})
	t.Run("dot-dot team stays inside teams/", func(t *testing.T) {
		lead := realSession(t, "tm", "", recs...)
		config := filepath.Dir(filepath.Dir(filepath.Dir(lead)))
		if err := os.MkdirAll(filepath.Join(config, "inboxes"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(config, "inboxes", "tm.json"), []byte(unread), 0o644); err != nil {
			t.Fatal(err)
		}
		p := idlePayload(lead, "tm")
		p["team_name"] = ".."
		if code, _, _ := runHook(t, Env{StateDir: t.TempDir()}, p); code != 2 {
			t.Fatalf("exit = %d, want 2", code)
		}
	})
	t.Run("teammate's own transcript path", func(t *testing.T) {
		lead := realSession(t, "tm", unread, recs...)
		p := idlePayload(filepath.Join(strings.TrimSuffix(lead, ".jsonl"), "subagents", "agent-atm-123.jsonl"), "tm")
		if code, _, _ := runHook(t, Env{StateDir: t.TempDir()}, p); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})
}

func postPayload(lead string, extra map[string]any) map[string]any {
	p := map[string]any{"hook_event_name": "PostToolUse", "transcript_path": lead, "tool_name": "Bash",
		"tool_input": map[string]any{"command": "ls"}, "tool_response": map[string]any{"stdout": "x"}}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

func teammateFile(lead, name string) string {
	return filepath.Join(strings.TrimSuffix(lead, ".jsonl"), "subagents", "agent-a"+name+"-123.jsonl")
}

func TestEarlyMessages(t *testing.T) {
	inbox := `[{"from":"team-lead","text":"Rescope: only drop the secondary route.","summary":"Rescope","msg_id":"m1","read":false},
		{"from":"team-lead","text":"{\"type\":\"shutdown_request\",\"request_id\":\"r\"}","msg_id":"m2"},
		{"from":"team-lead","text":"old news","msg_id":"m3","read":true}]`
	identify := map[string]func(lead string) map[string]any{
		"own transcript path": func(lead string) map[string]any { return map[string]any{"transcript_path": teammateFile(lead, "tm")} },
		"agent_id":            func(string) map[string]any { return map[string]any{"agent_id": "atm-123"} },
		"teammate_name":       func(string) map[string]any { return map[string]any{"teammate_name": "tm"} },
	}
	for how, extra := range identify {
		t.Run(how, func(t *testing.T) {
			lead := realSession(t, "tm", inbox, say("working"))
			env := Env{StateDir: t.TempDir()}
			code, out, _ := runHook(t, env, postPayload(lead, extra(lead)))
			if code != 0 || !strings.Contains(out, "Rescope: only drop the secondary route.") || !strings.Contains(out, "additionalContext") {
				t.Fatalf("exit %d, out %q", code, out)
			}
			if strings.Contains(out, "shutdown_request") || strings.Contains(out, "old news") {
				t.Errorf("injected a protocol or read message: %s", out)
			}
			if _, out2, _ := runHook(t, env, postPayload(lead, extra(lead))); out2 != "" {
				t.Errorf("same message shown twice: %s", out2)
			}
		})
	}
	t.Run("lead and plain subagents get nothing", func(t *testing.T) {
		lead := realSession(t, "tm", inbox, say("working"))
		env := Env{StateDir: t.TempDir()}
		if _, out, _ := runHook(t, env, postPayload(lead, nil)); out != "" {
			t.Errorf("lead got %s", out)
		}
		plain := filepath.Join(strings.TrimSuffix(lead, ".jsonl"), "subagents", "agent-aplain.jsonl")
		writeJSONL(t, plain, say("x"))
		if _, out, _ := runHook(t, env, postPayload(lead, map[string]any{"transcript_path": plain})); out != "" {
			t.Errorf("plain subagent got %s", out)
		}
	})
	t.Run("unsafe agent_id ignored", func(t *testing.T) {
		lead := realSession(t, "tm", inbox, say("working"))
		if _, out, _ := runHook(t, Env{StateDir: t.TempDir()}, postPayload(lead, map[string]any{"agent_id": "../../x"})); out != "" {
			t.Errorf("got %s", out)
		}
	})
	t.Run("a later message is shown", func(t *testing.T) {
		lead := realSession(t, "tm", inbox, say("working"))
		env := Env{StateDir: t.TempDir()}
		p := postPayload(lead, map[string]any{"teammate_name": "tm"})
		runHook(t, env, p)
		file := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(lead))), "teams", "session-0123abcd", "inboxes", "tm.json")
		if err := os.WriteFile(file, []byte(`[{"from":"team-lead","text":"second","msg_id":"m9"}]`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, out, _ := runHook(t, env, p); !strings.Contains(out, "second") || strings.Contains(out, "Rescope") {
			t.Errorf("got %s", out)
		}
	})
}

func setMeta(t *testing.T, lead, file string, meta map[string]any) {
	t.Helper()
	b, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(strings.TrimSuffix(lead, ".jsonl"), "subagents", file), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEarlyMessagesIdentity(t *testing.T) {
	msg := `[{"from":"team-lead","text":"hello tm","msg_id":"m1"}]`
	t.Run("resumed session: team from meta", func(t *testing.T) {
		lead := realSession(t, "tm", "", say("x"))
		setMeta(t, lead, "agent-atm-123.meta.json", map[string]any{"name": "tm", "taskKind": "in_process_teammate", "teamName": "session-0ld0ld00"})
		writeInbox(t, lead, "session-0ld0ld00", "tm", msg)
		if _, out, _ := runHook(t, Env{StateDir: t.TempDir()}, postPayload(lead, map[string]any{"agent_id": "atm-123"})); !strings.Contains(out, "hello tm") {
			t.Fatalf("got %q", out)
		}
	})
	t.Run("name@team agent_id", func(t *testing.T) {
		lead := realSession(t, "tm", msg, say("x"))
		if _, out, _ := runHook(t, Env{StateDir: t.TempDir()}, postPayload(lead, map[string]any{"agent_id": "tm@session-0123abcd"})); !strings.Contains(out, "hello tm") {
			t.Fatalf("got %q", out)
		}
	})
	t.Run("plain subagent by agent_id gets nothing, even with teammate_name", func(t *testing.T) {
		lead := realSession(t, "tm", msg, say("x"))
		writeJSONL(t, filepath.Join(strings.TrimSuffix(lead, ".jsonl"), "subagents", "agent-ahelp-1.jsonl"), say("x"))
		setMeta(t, lead, "agent-ahelp-1.meta.json", map[string]any{"name": "helper", "agentType": "Explore"})
		for _, extra := range []map[string]any{{"agent_id": "ahelp-1"}, {"agent_id": "ahelp-1", "teammate_name": "tm"}} {
			if _, out, _ := runHook(t, Env{StateDir: t.TempDir()}, postPayload(lead, extra)); out != "" {
				t.Errorf("%v got %q", extra, out)
			}
		}
	})
	t.Run("spawn-record miss is cached", func(t *testing.T) {
		lead := realSession(t, "tm", "", say("x"))
		env := Env{StateDir: t.TempDir()}
		p := postPayload(lead, map[string]any{"agent_id": "atm-123"})
		runHook(t, env, p)
		// Now a record naming another team appears; the cached fallback stands.
		writeJSONL(t, lead, map[string]any{"type": "user", "toolUseResult": map[string]any{"name": "tm", "team_name": "other"}})
		writeInbox(t, lead, "session-0123abcd", "tm", msg)
		if _, out, _ := runHook(t, env, p); !strings.Contains(out, "hello tm") {
			t.Fatalf("got %q", out)
		}
	})
}

func TestEarlyMessagesDelivery(t *testing.T) {
	t.Run("unwritable state shows nothing", func(t *testing.T) {
		lead := realSession(t, "tm", `[{"from":"team-lead","text":"hi","msg_id":"m1"}]`, say("x"))
		state := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(state, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			if _, out, _ := runHook(t, Env{StateDir: state}, postPayload(lead, map[string]any{"agent_id": "atm-123"})); out != "" {
				t.Fatalf("call %d got %q", i, out)
			}
		}
	})
	t.Run("concurrent calls show a message once", func(t *testing.T) {
		for trial := 0; trial < 10; trial++ {
			lead := realSession(t, "tm", `[{"from":"team-lead","text":"once only","msg_id":"m1"}]`, say("x"))
			env := Env{StateDir: t.TempDir()}
			outs := make(chan string, 8)
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					in, _ := json.Marshal(postPayload(lead, map[string]any{"agent_id": "atm-123"}))
					var out, errb bytes.Buffer
					run(bytes.NewReader(in), &out, &errb, env)
					outs <- out.String()
				}()
			}
			wg.Wait()
			close(outs)
			n := 0
			for o := range outs {
				n += strings.Count(o, "once only")
			}
			if n != 1 {
				t.Fatalf("trial %d: shown %d times", trial, n)
			}
		}
	})
	t.Run("messages that don't fit wait for the next call", func(t *testing.T) {
		big := strings.Repeat("b", maxInjected)
		inbox, _ := json.Marshal([]map[string]any{{"from": "team-lead", "text": "small", "msg_id": "s"}, {"from": "team-lead", "text": big, "msg_id": "b"}})
		lead := realSession(t, "tm", string(inbox), say("x"))
		env := Env{StateDir: t.TempDir()}
		p := postPayload(lead, map[string]any{"agent_id": "atm-123"})
		_, out1, _ := runHook(t, env, p)
		if !strings.Contains(out1, "small") || strings.Contains(out1, "bbbb") {
			t.Fatalf("first call: %.200q", out1)
		}
		_, out2, _ := runHook(t, env, p)
		if !strings.Contains(out2, "bbbb") || !strings.Contains(out2, "truncated by claude-team-guard") || strings.Contains(out2, "small") {
			t.Fatalf("second call: %.200q", out2)
		}
	})
	t.Run("message without msg_id shown once", func(t *testing.T) {
		lead := realSession(t, "tm", `[{"from":"team-lead","text":"no id","timestamp":"t1"}]`, say("x"))
		env := Env{StateDir: t.TempDir()}
		p := postPayload(lead, map[string]any{"agent_id": "atm-123"})
		if _, out, _ := runHook(t, env, p); !strings.Contains(out, "no id") {
			t.Fatalf("got %q", out)
		}
		if _, out, _ := runHook(t, env, p); out != "" {
			t.Fatalf("shown twice: %q", out)
		}
	})
	t.Run("recovered report and message share one output", func(t *testing.T) {
		lead := realSession(t, "tm", `[{"from":"team-lead","text":"lead says hi","msg_id":"m1"}]`, say("x"))
		writeJSONL(t, filepath.Join(strings.TrimSuffix(lead, ".jsonl"), "subagents", "agent-ahelper99.jsonl"),
			toolUse("SubagentHandback", map[string]any{"message": "helper report"}))
		_, out, _ := runHook(t, Env{StateDir: t.TempDir()}, map[string]any{
			"hook_event_name": "PostToolUse", "tool_name": "Agent", "transcript_path": lead, "agent_id": "atm-123",
			"tool_response": map[string]any{"content": []any{map[string]any{"type": "text", "text": lostResult}}},
		})
		if strings.Count(out, "\n") != 1 || !strings.Contains(out, "helper report") || !strings.Contains(out, "lead says hi") {
			t.Fatalf("got %q", out)
		}
	})
}
