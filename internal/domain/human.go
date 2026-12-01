package domain

import (
	"regexp"
	"strings"
)

// agentTurn matches "user" turns that a person did not type: harness
// notifications, compaction/handoff summaries, and agent-to-agent messages
// that T3 Code and the orchestrator deliver as user turns. Calibrated on the
// ES-0015 transcripts (2026-11-16..12-01).
var agentTurn = regexp.MustCompile(`^\s*(?:<task-notification>|\[T3 Code|Delegated task|Context handoff|` +
	`This session is being continued|<command-|<local-command|Base directory|Caveat|<system-reminder>|` +
	`<user_instructions>|<environment_context>|# AGENTS|\[Request interrupted|<turn_aborted>|<subagent|` +
	`Act as the |Continue where you left off|Note: the T3 server|<artifact-content|Background command completed|` +
	`\[User attached one or more files without additional text|Update on pull request|Update from |Orchestrator here|` +
	`Rian is stopping|"[^"]+" finished|Staging configuration task|One more screenshot|Roll out the |Implement and verify |` +
	`All \d+ production)`)

// agentTurnAnywhere catches orchestrator relays that open with a short preamble.
var agentTurnAnywhere = regexp.MustCompile(`[Ff]rom the orchestrator|wake-up ended empty|Rian approved`)

// IsHumanPrompt reports whether a transcript "user" turn is something the
// person typed, as opposed to agent or harness traffic. The overnight
// discount cuts each night at the last such turn, so a false positive here
// moves billable time; when in doubt it answers false.
func IsHumanPrompt(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	return !agentTurn.MatchString(text) && !agentTurnAnywhere.MatchString(text)
}
