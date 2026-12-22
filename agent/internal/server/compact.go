package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/hasangenc0/bordo/agent/internal/chatstore"
	"github.com/hasangenc0/bordo/agent/internal/harness"
	"github.com/hasangenc0/bordo/agent/internal/tools"
)

// A long chat makes the model worse before it makes it fail: it loses track of earlier decisions
// and fills the gaps with guesses. Compaction replaces the older part of the conversation, for the
// model only, with a summary. The messages stay stored and shown. It happens on request (/compact)
// and by itself when a chat grows past autoCompactTokens.

const defaultAutoCompactTokens = 80_000

// autoCompactTokens is the history size, estimated, at which a turn compacts first. 0 turns it off.
func autoCompactTokens() int {
	if n, err := strconv.Atoi(os.Getenv("BORDO_AUTO_COMPACT_TOKENS")); err == nil && n >= 0 {
		return n
	}
	return defaultAutoCompactTokens
}

// SlashCommand is a command the chat understands when a message starts with "/". The apps list
// these as the user types a slash, so they offer only what this agent supports.
type SlashCommand struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Hint        string `json:"hint,omitempty"` // what may follow the name, shown after it
}

var slashCommands = []SlashCommand{
	{Name: "compact", Description: "Summarise the conversation so far to free up context", Hint: "[what to keep]"},
	{Name: "context", Description: "Show what fills the model's context window"},
}

func (s *Server) handleCommands(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"commands": slashCommands})
}

// slashCommand parses "/compact keep the deploy details" into ("compact", "keep the deploy details").
func slashCommand(text string) (cmd, arg string, ok bool) {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "/") || len(t) < 2 {
		return "", "", false
	}
	name, rest, _ := strings.Cut(t[1:], " ")
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, "/\n\t") {
		return "", "", false
	}
	return strings.ToLower(name), strings.TrimSpace(rest), true
}

// splitCompaction separates a chat's stored messages into the latest compaction's summary, the
// ordinary messages, and how many of those the summary replaces.
func splitCompaction(turns []chatstore.Turn) (summary string, content []chatstore.Turn, covers int) {
	for _, t := range turns {
		if t.Summary != "" {
			summary, covers = t.Summary, t.Covers
			continue
		}
		content = append(content, t)
	}
	if covers > len(content) {
		covers = len(content)
	}
	return summary, content, covers
}

type compactResult struct {
	Before, After int // estimated tokens of what the model saw, before and after
	Summarised    int // messages replaced by the summary
}

// compact summarises the chat's older messages and stores the result. With tailTokens > 0 the most
// recent messages, up to about that many tokens, are left as they are; with 0 everything is
// summarised.
func (s *Server) compact(ctx context.Context, chatID, runKey string, prov harness.Provider, tailTokens int, focus string) (*compactResult, error) {
	if chatID == "" || s.chats == nil {
		return nil, fmt.Errorf("this conversation is not saved, so there is nothing to compact")
	}
	turns, err := s.chats.GetTurns(ctx, chatID)
	if err != nil {
		return nil, err
	}
	prevSummary, rows, prevCovers := splitCompaction(turns)
	msgs := make([][]harness.Message, len(rows))
	for i, t := range rows {
		msgs[i] = turnMessages(t)
	}
	cut := len(rows) // rows[cut:] stay as they are
	if tailTokens > 0 {
		acc := 0
		for cut > prevCovers {
			if acc += harness.EstimateTokens(msgs[cut-1]); acc > tailTokens {
				break
			}
			cut--
		}
		// The kept part starts at a user message, and always includes the latest message.
		for cut < len(rows) && cut > prevCovers && rows[cut].Role != "user" {
			cut--
		}
		if cut >= len(rows) {
			cut = len(rows) - 1
		}
	}
	if cut-prevCovers < 2 {
		return nil, fmt.Errorf("there is not enough conversation to compact yet")
	}

	var toSummarise, before, after []harness.Message
	if prevSummary != "" {
		toSummarise = append(toSummarise, harness.SummaryMessage(prevSummary))
		before = append(before, harness.SummaryMessage(prevSummary))
	}
	for i := prevCovers; i < len(rows); i++ {
		before = append(before, msgs[i]...)
		if i < cut {
			toSummarise = append(toSummarise, msgs[i]...)
		} else {
			after = append(after, msgs[i]...)
		}
	}
	toSummarise = harness.Repair(toSummarise)
	summary, err := harness.Summarise(ctx, prov, toSummarise, focus)
	if err != nil {
		return nil, fmt.Errorf("could not summarise the conversation: %w", err)
	}
	if strings.TrimSpace(summary) == "" {
		return nil, fmt.Errorf("the model returned an empty summary, so nothing was changed")
	}
	// Keep the full text reachable, so a detail the summary dropped can still be found.
	if p, err := s.archiveToWorkspace(tools.ContextWithSession(ctx, workspaceID(chatID, runKey)), "transcripts", harness.TranscriptText(toSummarise)); err == nil && p != "" {
		summary += "\n\n(The full earlier conversation is saved in the workspace at " + p + "; search it with grep if a detail is missing.)"
	}
	res := &compactResult{
		Before:     harness.EstimateTokens(before),
		After:      harness.EstimateTokens(append([]harness.Message{harness.SummaryMessage(summary)}, after...)),
		Summarised: cut - prevCovers,
	}
	if err := s.chats.AppendCompaction(ctx, chatID, res.note(), summary, cut); err != nil {
		return nil, err
	}
	return res, nil
}

func compactCount(n int) string {
	if n >= 10_000 {
		return fmt.Sprintf("%dk", (n+500)/1000)
	}
	return strconv.Itoa(n)
}

func (r *compactResult) note() string {
	return fmt.Sprintf("Compacted the conversation: %d earlier messages are now a summary (about %s → %s tokens).", r.Summarised, compactCount(r.Before), compactCount(r.After))
}

// runCompact answers the /compact command: it summarises everything so far, then the next message
// starts from the summary.
func (s *Server) runCompact(ctx context.Context, r *run, chatID, runKey, focus string) {
	defer s.runs.end(r)
	finish := func() {
		r.mu.Lock()
		r.persisted = true
		r.mu.Unlock()
		r.emit(WSFrame{Type: "done"})
	}
	say := func(text string) { r.emit(WSFrame{Type: "message", Role: "assistant", Content: text}) }

	prov, why := s.newProvider("")
	if prov == nil {
		say("I can't compact without a model: " + strings.Trim(why, "()"))
		finish()
		return
	}
	// The "/compact" message itself is in the chat now; it is covered by the summary too.
	res, err := s.compact(ctx, chatID, runKey, prov, 0, focus)
	switch {
	case err != nil:
		say("Nothing was compacted: " + err.Error() + ".")
	default:
		say(res.note())
	}
	finish()
}

// maybeAutoCompact compacts a chat that has grown past the threshold before its next turn runs, and
// returns the history to use. It never fails the turn: if compaction does not work the turn goes
// on with the long history, as before.
func (s *Server) maybeAutoCompact(ctx context.Context, r *run, chatID, runKey string, prov harness.Provider, session *Session, history []harness.Message, userContent string) []harness.Message {
	limit := autoCompactTokens()
	if limit <= 0 || chatID == "" || s.chats == nil || harness.EstimateTokens(history) <= limit {
		return history
	}
	res, err := s.compact(ctx, chatID, runKey, prov, limit/4, "")
	if err != nil {
		s.logger.Warn("auto compact skipped", "chat", chatID, "error", err)
		return history
	}
	s.logger.Info("auto compacted", "chat", chatID, "before", res.Before, "after", res.After, "messages", res.Summarised)
	r.emit(WSFrame{Type: "message", Role: "assistant", Content: res.note() + " (The chat was getting long, which makes answers less reliable.)"})
	return s.history(ctx, chatID, session, userContent, nil)
}
