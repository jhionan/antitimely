package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/rian/antitimely/internal/store"
)

// Claude Code delivers tool results, harness notifications, compaction
// summaries and orchestrator relays as "user" turns too. Only what the person
// typed is a human input; the overnight discount cuts each night at the last.
func TestClaudeHumanInputs(t *testing.T) {
	data := []byte(`{"type":"user","cwd":"/w/daas","timestamp":"2026-11-19T00:06:00Z","message":{"role":"user","content":"lets stop for today, we continue tomorrow"}}
{"type":"user","cwd":"/w/daas","timestamp":"2026-11-19T00:07:00Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"ok"}]}}
{"type":"user","cwd":"/w/daas","timestamp":"2026-11-19T00:08:00Z","message":{"role":"user","content":"<task-notification>\n<task-id>b1</task-id>"}}
{"type":"user","isMeta":true,"cwd":"/w/daas","timestamp":"2026-11-19T00:09:00Z","message":{"role":"user","content":"Caveat: meta"}}
{"type":"user","isSidechain":true,"cwd":"/w/daas","timestamp":"2026-11-19T00:10:00Z","message":{"role":"user","content":"subagent brief"}}
{"type":"assistant","cwd":"/w/daas","timestamp":"2026-11-19T00:11:00Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}
{"type":"user","cwd":"/w/daas/sub","timestamp":"2026-11-19T00:12:00Z","message":{"role":"user","content":[{"type":"text","text":"1. yes 2. yes"},{"type":"image"}]}}
not json
`)
	got := claudeHumanInputs(data)
	if len(got) != 2 {
		t.Fatalf("got %d inputs %+v, want 2", len(got), got)
	}
	if got[0].ts != 1795046760 || got[0].cwd != "/w/daas" {
		t.Errorf("first = %+v, want ts 1795046760 cwd /w/daas", got[0])
	}
	if got[1].cwd != "/w/daas/sub" {
		t.Errorf("second cwd = %q, want /w/daas/sub", got[1].cwd)
	}
}

// Codex: a person's turn is a response_item message with role=user. Sub-agent
// rollouts (spawned by another thread) carry the parent's brief, not a human.
func TestCodexHumanInputs(t *testing.T) {
	main := []byte(`{"timestamp":"2026-11-24T22:08:00Z","type":"session_meta","payload":{"id":"a","cwd":"/w/bclouder"}}
{"timestamp":"2026-11-24T22:08:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\n<cwd>/w</cwd>"}]}}
{"timestamp":"2026-11-24T22:08:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"check how many PRs we delivered"}]}}
{"timestamp":"2026-11-24T22:08:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"42"}]}}
`)
	sub := false
	got := codexHumanInputs(main, &sub)
	if len(got) != 1 || got[0] != 1795558082 {
		t.Fatalf("got %v, want [1795558082]", got)
	}

	child := []byte(`{"timestamp":"2026-11-24T22:09:00Z","type":"session_meta","payload":{"id":"b","cwd":"/w","parent_thread_id":"a","source":{"subagent":{}}}}
{"timestamp":"2026-11-24T22:09:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"review this file"}]}}
`)
	sub = false
	if got := codexHumanInputs(child, &sub); len(got) != 0 || !sub {
		t.Errorf("sub-agent rollout: got %v (sub=%v), want none and sub=true", got, sub)
	}
	// Later chunks of a known sub-agent rollout stay excluded.
	more := []byte(`{"timestamp":"2026-11-24T22:10:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}}
`)
	if got := codexHumanInputs(more, &sub); len(got) != 0 {
		t.Errorf("later sub-agent chunk: got %v, want none", got)
	}
}

// The watcher stores the inputs it reads, keyed by session, so invoices can
// find each night's last one.
func TestCollectTranscript_RecordsHumanInputs(t *testing.T) {
	root := t.TempDir()
	body := `{"type":"user","cwd":"/work/daas","timestamp":"2026-06-24T02:30:00Z","message":{"role":"user","content":"go ahead"}}
{"type":"user","cwd":"/work/daas","timestamp":"2026-06-24T02:30:29Z","message":{"role":"user","content":[{"type":"tool_result","content":"x"}]}}
`
	writeSession(t, root, "-work-daas", "sess1", body)
	p, _, cache, db := newTestPipelineWithCfg(t, PipelineConfig{
		TranscriptTracking: true,
		ClaudeRoots:        []ClaudeRoot{{Projects: root}},
		TranscriptGraceSec: 600,
	})
	defer db.Close()
	cache.Store(&CacheSnapshot{CwdPatterns: []string{"/work/daas"}})

	p.collectTranscriptSignals(context.Background(), cache.Snapshot(), 1782268300)
	var ts int64
	var sid, cwd string
	if err := db.QueryRow(`SELECT ts, session_id, cwd FROM human_inputs`).Scan(&ts, &sid, &cwd); err != nil {
		t.Fatalf("human_inputs row: %v", err)
	}
	if ts != 1782268200 || sid != "sess1" || cwd != "/work/daas" {
		t.Errorf("row = (%d, %q, %q), want (1782268200, sess1, /work/daas)", ts, sid, cwd)
	}
}

// import-inputs backfills human inputs from transcripts the live watcher
// skipped (the daemon was down, or a session went idle before it was read).
// It records inputs only; it never adds ticks.
func TestImportHumanInputs(t *testing.T) {
	claudeRoot := t.TempDir()
	writeSession(t, claudeRoot, "-w-daas", "s1",
		`{"type":"user","cwd":"/w/daas","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"before the range"}}
{"type":"user","cwd":"/w/daas","timestamp":"2026-12-01T12:00:00Z","message":{"role":"user","content":"go ahead"}}
{"type":"user","cwd":"/w/daas","timestamp":"2026-12-01T12:01:00Z","message":{"role":"user","content":"<task-notification>x"}}
`)
	codexRoot := t.TempDir()
	dir := filepath.Join(codexRoot, "2026", "12", "01")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rollout := `{"timestamp":"2026-12-01T13:00:00Z","type":"session_meta","payload":{"id":"c","cwd":"/w/bc"}}
{"timestamp":"2026-12-01T13:00:05Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"check the PRs"}]}}
`
	if err := os.WriteFile(filepath.Join(dir, "rollout-2026-12-01T13-00-00-0198aaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee.jsonl"), []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, _, db := newTestPipelineWithCfg(t, PipelineConfig{})
	defer db.Close()

	from := int64(1796122800) // 2026-12-01T11:00:00Z
	n, err := importHumanInputs(store.New(db), []string{claudeRoot}, codexRoot, from, from+86400)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("imported %d inputs, want 2 (one Claude, one Codex)", n)
	}
	var ticks int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ticks`).Scan(&ticks); err != nil || ticks != 0 {
		t.Errorf("ticks = %d (%v), want 0", ticks, err)
	}
	var codexCwd string
	if err := db.QueryRow(`SELECT cwd FROM human_inputs WHERE session_id='0198aaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee'`).Scan(&codexCwd); err != nil || codexCwd != "/w/bc" {
		t.Errorf("codex input cwd = %q (%v), want /w/bc", codexCwd, err)
	}
}
