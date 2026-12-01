package hook

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/harness"
	"github.com/websentry-ai/paws/internal/outcome"
)

// sessionID is a session id that is a safe file name: no glob or path characters.
var sessionID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// interruptPrefix opens the user record Claude Code writes when the user stops a turn ("[Request interrupted by
// user]", or "... for tool use]"). It reads as a prompt, so it is where the stopped turn ends.
const interruptPrefix = "[Request interrupted by user"

// PastTurns reads a finished session by its id: Claude Code keeps its log at <config>/projects/<project>/<id>.jsonl
// until its cleanupPeriodDays pass (30 by default).
func (Claude) PastTurns(session string) ([]harness.PastTurn, error) {
	if !sessionID.MatchString(session) {
		return nil, nil
	}
	logs, _ := filepath.Glob(filepath.Join(ConfigDir(), "projects", "*", session+".jsonl"))
	if len(logs) == 0 {
		return nil, nil
	}
	return pastTurns(logs[0])
}

// pastTurns splits the main log at each prompt, as TurnCalls does, and reads each turn's calls only when asked.
func pastTurns(path string) ([]harness.PastTurn, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var turns []harness.PastTurn
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && (bytes.Contains(line, []byte(`"type":"user"`)) || bytes.Contains(line, []byte(`"type":"assistant"`))) {
			var rec turnLine
			if json.Unmarshal(line, &rec) == nil && !rec.Sidechain && !rec.Timestamp.IsZero() {
				n := len(turns)
				switch {
				case rec.Type == "user" && gate.IsUserPromptLine(line):
					if n > 0 {
						turns[n-1].End, turns[n-1].Interrupted = rec.Timestamp.Add(-time.Nanosecond), interrupt(rec.Message.Content)
					}
					turns = append(turns, harness.PastTurn{Start: rec.Timestamp, End: rec.Timestamp, Cwd: rec.Cwd})
				case n > 0:
					turns[n-1].End = rec.Timestamp
					if rec.Cwd != "" {
						turns[n-1].Cwd = rec.Cwd
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	for i := range turns {
		end := turns[i].End
		turns[i].Calls = func() ([]outcome.Call, error) {
			calls, _, err := TurnCalls(path, end)
			return calls, err
		}
	}
	return turns, nil
}

// interrupt reports whether a prompt record is the note Claude Code writes when the user stops a turn.
func interrupt(content json.RawMessage) bool {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return strings.HasPrefix(strings.TrimSpace(text), interruptPrefix)
	}
	for _, b := range contentBlocks(content) {
		if b.Type == "text" && strings.HasPrefix(strings.TrimSpace(b.Text), interruptPrefix) {
			return true
		}
	}
	return false
}
