package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rian/antitimely/internal/domain"
	"github.com/rian/antitimely/internal/store"
)

// humanInput is one turn the person typed, as found in a transcript chunk.
type humanInput struct {
	ts  int64
	cwd string
}

// claudeHumanInputs returns the person's own turns in a chunk of a Claude Code
// transcript: "user" entries that are not meta, not sub-agent (sidechain)
// traffic, not tool results, and whose text domain.IsHumanPrompt accepts.
func claudeHumanInputs(data []byte) []humanInput {
	var out []humanInput
	for _, line := range bytes.Split(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || !bytes.Contains(line, []byte(`"user"`)) {
			continue
		}
		var e struct {
			Type        string `json:"type"`
			IsMeta      bool   `json:"isMeta"`
			IsSidechain bool   `json:"isSidechain"`
			Cwd         string `json:"cwd"`
			Timestamp   string `json:"timestamp"`
			Message     struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "user" || e.IsMeta || e.IsSidechain {
			continue
		}
		text, ok := claudeUserText(e.Message.Content)
		if !ok || !domain.IsHumanPrompt(text) {
			continue
		}
		t, err := time.Parse(time.RFC3339, e.Timestamp)
		if err != nil {
			continue
		}
		out = append(out, humanInput{ts: t.Unix(), cwd: e.Cwd})
	}
	return out
}

// claudeUserText returns a user turn's text. ok is false for tool results.
func claudeUserText(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return "", false
	}
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "tool_result":
			return "", false
		case "text":
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, " "), true
}

// codexHumanInputs returns the timestamps of the person's turns in a chunk of
// a Codex rollout: response_item messages with role=user. *subagent carries
// across chunks of one file: once its session_meta names a parent thread, the
// rollout is another agent's sub-agent and none of its turns are human.
func codexHumanInputs(data []byte, subagent *bool) []int64 {
	var out []int64
	for _, line := range bytes.Split(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var e struct {
			Timestamp string `json:"timestamp"`
			Type      string `json:"type"`
			Payload   struct {
				Type           string          `json:"type"`
				Role           string          `json:"role"`
				ParentThreadID string          `json:"parent_thread_id"`
				Source         json.RawMessage `json:"source"`
				Content        []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if e.Type == "session_meta" {
			if e.Payload.ParentThreadID != "" || bytes.Contains(e.Payload.Source, []byte(`"subagent"`)) {
				*subagent = true
			}
			continue
		}
		if *subagent || e.Type != "response_item" || e.Payload.Type != "message" || e.Payload.Role != "user" {
			continue
		}
		var parts []string
		for _, c := range e.Payload.Content {
			parts = append(parts, c.Text)
		}
		if !domain.IsHumanPrompt(strings.Join(parts, " ")) {
			continue
		}
		if t, err := time.Parse(time.RFC3339, e.Timestamp); err == nil {
			out = append(out, t.Unix())
		}
	}
	return out
}

// recordHumanInputs stores inputs best-effort: a failed insert costs one
// night's cut precision, never a tick, so it is logged and dropped.
func (p *Pipeline) recordHumanInputs(ctx context.Context, sessionID string, inputs []humanInput) {
	if p.q == nil {
		return
	}
	for _, in := range inputs {
		if err := p.q.InsertHumanInput(ctx, store.InsertHumanInputParams{
			Ts: in.ts, SessionID: sessionID, Cwd: in.cwd,
		}); err != nil {
			log.Printf("record human input: %v", err)
			return
		}
	}
}

// importHumanInputs records the human inputs in [from, to) found in every
// Claude projects root and in Codex's day folders. Only files modified at or
// after from are read. It never writes ticks. Returns the number of inputs
// found (already-recorded ones are ignored by the insert).
func importHumanInputs(q *store.Queries, claudeRoots []string, codexRoot string, from, to int64) (int, error) {
	ctx := context.Background()
	n := 0
	record := func(session string, ins []humanInput) error {
		for _, in := range ins {
			if in.ts < from || in.ts >= to {
				continue
			}
			if err := q.InsertHumanInput(ctx, store.InsertHumanInputParams{Ts: in.ts, SessionID: session, Cwd: in.cwd}); err != nil {
				return err
			}
			n++
		}
		return nil
	}
	recent := func(path string) bool {
		fi, err := os.Stat(path)
		return err == nil && fi.ModTime().Unix() >= from
	}
	for _, root := range claudeRoots {
		dirs, _ := os.ReadDir(root)
		for _, d := range dirs {
			if !d.IsDir() {
				continue
			}
			files, _ := os.ReadDir(filepath.Join(root, d.Name()))
			for _, f := range files {
				path := filepath.Join(root, d.Name(), f.Name())
				if f.IsDir() || filepath.Ext(f.Name()) != ".jsonl" || !recent(path) {
					continue
				}
				data, err := os.ReadFile(path)
				if err != nil {
					continue
				}
				if err := record(strings.TrimSuffix(f.Name(), ".jsonl"), claudeHumanInputs(data)); err != nil {
					return n, err
				}
			}
		}
	}
	if codexRoot == "" {
		return n, nil
	}
	for day := time.Unix(from, 0).AddDate(0, 0, -codexScanDays); !day.After(time.Unix(to, 0)); day = day.AddDate(0, 0, 1) {
		dir := filepath.Join(codexRoot, day.Format("2006"), day.Format("01"), day.Format("02"))
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			path := filepath.Join(dir, f.Name())
			if f.IsDir() || !strings.HasPrefix(f.Name(), "rollout-") || !recent(path) {
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			tail, _ := parseCodexTail(data, "")
			cwd := tail.commandCwd
			if cwd == "" {
				cwd = tail.sessionCwd
			}
			sub := false
			ts := codexHumanInputs(data, &sub)
			ins := make([]humanInput, len(ts))
			for i, t := range ts {
				ins[i] = humanInput{ts: t, cwd: cwd}
			}
			if err := record(codexSessionID(f.Name()), ins); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}
