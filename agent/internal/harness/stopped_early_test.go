package harness

import (
	"strings"
	"testing"
	"time"
)

// A closing offer that depends on the user is not a stalled turn. Nudging it makes the model
// answer a "Continue" nobody sent ("you stopped me mid-thought"), seen on the live agent.
func TestStoppedEarlyIgnoresOffersThatWaitOnTheUser(t *testing.T) {
	waiting := []string{
		"I can research, code and operate Bordo. Ask me something concrete and I'll pick the right tools.",
		"That covers it. Just ask and I'll run it end to end.",
		"Point me at a repo and I'll look at the open issues.",
		"Which one do you want? Name it and I'll start.",
	}
	for _, w := range waiting {
		if stoppedEarly("end_turn", w) {
			t.Errorf("should not nudge: %q", w)
		}
	}
	stalled := []string{
		"The regions look fine. Now let me check the logs:",
		"Good, I have the project list. Next I'll fetch the latest deploy for each one.",
		"Let me look at the failing build.",
	}
	for _, s := range stalled {
		if !stoppedEarly("end_turn", s) {
			t.Errorf("should nudge: %q", s)
		}
	}
}

// A model that is not told the workspace and the repository are different directories retypes
// every file through code_write_file. Keep the instruction in the prompt.
func TestPromptSaysHowToPublishWorkspaceFiles(t *testing.T) {
	p := SystemPrompt(PromptInfo{Now: time.Now(), HasSandbox: true})
	for _, want := range []string{"import_from", "code_commit_push", "Never read files and pass their content to code_write_file", "push_files"} {
		if !strings.Contains(p, want) {
			t.Errorf("system prompt should mention %q", want)
		}
	}
}

// The agent should know the platform recipes without loading a skill first.
func TestPromptTellsTheAgentWhatItCanDoOnThePlatform(t *testing.T) {
	p := SystemPrompt(PromptInfo{Now: time.Now(), HasSandbox: true})
	for _, want := range []string{"project_create", "deploy_wait", "region_add_machine", "domain_publish", "connections_status", "service_provision", "service_connect"} {
		if !strings.Contains(p, want) {
			t.Errorf("system prompt does not mention %s", want)
		}
	}
}
