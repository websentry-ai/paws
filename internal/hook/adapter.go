package hook

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/rule"
)

// Agent identifies this adapter in audit records.
const Agent = "claude-code"

// RegisteredEvents are the Claude Code hook events `paws init` subscribes to.
var RegisteredEvents = []string{"PreToolUse", "SessionStart", "UserPromptSubmit", "PostToolUse", "Stop"}

// ToEvent normalizes a Claude Code hook event into the engine's terms.
func ToEvent(in *Input) gate.Event {
	ev := gate.Event{
		Agent:      Agent,
		Tool:       in.ToolName,
		Target:     in.MatchTarget(),
		Session:    in.SessionID,
		Transcript: in.TranscriptPath,
		Own:        subagentLog(in),
		Cwd:        in.CWD,
		AgentID:    in.AgentID,
		AgentType:  in.AgentType,
	}
	ev.Log = gate.TranscriptLog(ev.Transcript, ev.Own, in.CWD)
	ev.Harness = Claude{}
	switch in.HookEventName {
	case "PreToolUse":
		ev.Kind = rule.KindTool
		ev.SkillLoad, ev.SkillWhole = skillLoad(in, ev.Target)
		ev.SkillLoads = skillLoads(in, ev.Target)
	case "PostToolUse":
		ev.SkillLoad, ev.SkillWhole = skillLoad(in, ev.Target)
		ev.SkillLoads = skillLoads(in, ev.Target)
	case "SessionStart":
		ev.Kind = rule.KindSession
	}
	return ev
}

// skillLoad names the skill a call loads: the Skill tool's skill, or the one whose SKILL.md it reads.
func skillLoad(in *Input, target string) (skill string, whole bool) {
	if in.ToolName == "Skill" {
		s, _ := in.ToolInput["skill"].(string)
		return s, s != ""
	}
	skills, whole := gate.SkillLoadOf(in.ToolName, target, in.ToolInput, in.CWD)
	if len(skills) == 0 {
		return "", false
	}
	return skills[0], whole
}

// skillLoads is every skill a call loads (see skillLoad).
func skillLoads(in *Input, target string) []string {
	if in.ToolName == "Skill" {
		if s, _ := in.ToolInput["skill"].(string); s != "" {
			return []string{s}
		}
		return nil
	}
	skills, _ := gate.SkillLoadOf(in.ToolName, target, in.ToolInput, in.CWD)
	return skills
}

// agentIDRe is what Claude Code's agent ids look like; anything else (a "/" or "..") could name a file
// outside <session>/subagents/, so it is not used to find one.
var agentIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// subagentLog is a subagent's own log, or "" for the main thread. A subagent's hook gets the main
// session's transcript_path plus its agent_id, while its Skill loads go to
// <session>/subagents/agent-<id>.jsonl.
func subagentLog(in *Input) string {
	if !agentIDRe.MatchString(in.AgentID) || in.TranscriptPath == "" {
		return ""
	}
	sub := filepath.Join(strings.TrimSuffix(in.TranscriptPath, ".jsonl"), "subagents", "agent-"+in.AgentID+".jsonl")
	if _, err := os.Stat(sub); err != nil {
		return ""
	}
	return sub
}

// Render turns an engine decision into Claude Code's wire format for eventName.
func Render(eventName string, d gate.Decision) Output {
	switch {
	case d.Verdict == gate.Deny:
		return Output{SpecificOutput: &SpecificOutput{
			HookEventName:            eventName,
			PermissionDecision:       "deny",
			PermissionDecisionReason: d.Reason,
			AdditionalContext:        d.Context,
		}}
	case d.Context != "":
		return Output{SpecificOutput: &SpecificOutput{HookEventName: eventName, AdditionalContext: d.Context}}
	}
	return Output{}
}

// EventName maps a paws rule event to its Claude Code hook event; anything else passes through unchanged.
func EventName(e string) string {
	switch e {
	case "pre-tool", "pre-commit", "pre-push":
		return "PreToolUse"
	case "session-start":
		return "SessionStart"
	}
	return e
}

// SettingsEntry is the hooks-array element `paws init` writes; Claude Code timeouts are seconds, matcher is tool-events-only.
func SettingsEntry(event, command string) map[string]any {
	inner := []any{map[string]any{"type": "command", "command": command, "timeout": 15}}
	if event == "UserPromptSubmit" || event == "PostToolUse" {
		// Telemetry and the portal round: nothing waits on the answer, so the agent never pays for it. Stop is not
		// async: `claude -p` exits without waiting for async hooks, and the Stop grades the turn. It stays fast, since
		// its portal round runs in a process of its own.
		inner[0].(map[string]any)["async"] = true
	}
	if event == "PreToolUse" || event == "PostToolUse" {
		return map[string]any{"matcher": "*", "hooks": inner}
	}
	return map[string]any{"hooks": inner}
}

// RawEntry is SettingsEntry marshaled, for splicing into a settings document.
func RawEntry(event, command string) json.RawMessage {
	// Not json.Marshal: it would write the guard command's > and & as \u003e and \u0026.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.Encode(SettingsEntry(event, command))
	return bytes.TrimRight(buf.Bytes(), "\n")
}
