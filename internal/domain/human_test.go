package domain

import "testing"

// Real messages from the ES-0015 transcripts (2026-11-16..12-01): Rian's own
// turns must count; agent-to-agent traffic that also arrives as a "user" turn
// must not, or one orchestrator update at 05:00 would push the overnight cut
// past the night it belongs to.
func TestIsHumanPrompt(t *testing.T) {
	human := []string{
		"lets stop for today, we continue tomorrow",
		"Let’s considere the day done, we continue tomorrow",
		"1. yes 2. yes",
		"ah and Murilo said that we are deleting po instead of upserting can you check",
		"Rian here: the VPN is back",
	}
	for _, s := range human {
		if !IsHumanPrompt(s) {
			t.Errorf("IsHumanPrompt(%q) = false, want true", s)
		}
	}
	agent := []string{
		"",
		"   ",
		"<task-notification>\n<task-id>b1</task-id>",
		"[T3 Code: the agent in T3 thread \"81aead98\" sent this message, not the user.]\n\nAct as the implementation sub-agent",
		"Act as the review sub-agent for this task.  You are reviewing a teammate's PR",
		"Delegated task node:delegated-task:command%3Amcp",
		"Context handoff (full_thread_summary): Provider context handoff.",
		"This session is being continued from a previous conversation that ran out of context.",
		"<command-name>/compact</command-name>",
		"Continue where you left off.",
		"Note: the T3 server restarted, and this background work was cancelled",
		"Update on pull request #574 (https://github.com/PRDCLOUD/daas-front-end/pull/574)",
		"Update from Rian: you may now push your fixes and merge.",
		"Orchestrator here, with one more item on PR #587 before I merge it.",
		"FYI from the orchestrator: I stopped your \"before\" baseline",
		"Rian is stopping for the day. Wrap up now and don't start the next item.",
		"\"Final fix wave FE\" finished, and the wake-up ended empty again",
		"<artifact-content-authored-by-others/> The summarized conversation",
		"Background command completed (exit 0): /bin/zsh -lc",
		"[User attached one or more files without additional text. Respond using the files]",
		"<environment_context>\n  <cwd>/x</cwd>",
		"# AGENTS.md instructions for /Users/rian/x",
	}
	for _, s := range agent {
		if IsHumanPrompt(s) {
			t.Errorf("IsHumanPrompt(%q) = true, want false", s)
		}
	}
}
