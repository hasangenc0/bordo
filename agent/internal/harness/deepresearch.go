package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/hasangenc0/bordo/agent/internal/tools"
)

const (
	maxSubQuestions   = 8
	researchWorkers   = 4
	maxFindingsBytes  = 60 << 10
	deepResearchLimit = "a few minutes"
)

const planPrompt = `You plan web research. Given a question, break it into independent sub-questions that together settle it: 2 or 3 for a simple comparison or lookup, 4 to 6 for a typical question, up to 8 only for a broad survey. Each must be answerable by searching the web on its own, with no reference to the others. Return ONLY a JSON array of strings.`

const workerBrief = `Research this sub-question using web_search and http_fetch. Read the best sources, not just snippets.

Sub-question: %s

Overall question (for context only): %s

Reply in this exact format and nothing else:
FINDING: <one fact, one sentence>
SOURCE: <url>
QUOTE: <short verbatim passage from the page that supports it>

Repeat for each fact (at most 10). Finish with "GAPS: <what you could not find>". Never invent a URL or a quote; if you did not read it, do not list it.`

const writePrompt = `You write a research report from findings gathered by other agents. Rules:
- Use ONLY the findings below. Every factual sentence ends with a citation like [3] that points to the numbered source list.
- Lead with the answer, then the evidence, then a "Gaps" section: what the findings do not cover and where sources disagree. If the findings cannot answer the question, say "Insufficient evidence" and what is missing, instead of guessing.
- Do not add facts from memory. If the findings do not cover something, say so.
- Do not write the source list; it is appended for you.`

const verifyPrompt = `You check a research report against its evidence. For each sentence, confirm the cited source's quote supports it. Remove or soften any claim the quotes do not support, fix wrong citations, and keep everything else unchanged. Return the corrected report only, then on a new line "CHECKED: <n claims removed or changed>".`

// DeepResearchTool is deep_research: plan, search in parallel, write from recorded sources only,
// then check the draft against the quotes. The stages are fixed in code, so a model that skips
// steps in a prompt-driven workflow cannot skip them here.
func (s *SubAgents) DeepResearchTool() *tools.Tool {
	return &tools.Tool{
		Name: "deep_research",
		Description: "Thorough, sourced web research on a question that needs many sources (comparisons, state of a field, due diligence, market or technical surveys). " +
			"It plans sub-questions, researches them in parallel with sub-agents, writes a report that cites only sources actually read, and verifies each claim against the quoted passage. " +
			"Takes " + deepResearchLimit + "; use plain web_search for a quick fact. Returns the final report with a numbered source list. Read-only.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"question": map[string]any{"type": "string", "description": "The full question, with the user's constraints and what the answer is for"},
			},
			"required": []string{"question"},
		},
		CallFn: s.deepResearch,
	}
}

type finding struct{ Fact, URL, Quote string }

func (s *SubAgents) deepResearch(ctx context.Context, p map[string]any) (any, error) {
	q, _ := p["question"].(string)
	if strings.TrimSpace(q) == "" {
		return nil, errors.New("question is required")
	}
	if Depth(ctx) >= MaxDepth {
		return nil, errors.New("deep_research cannot run inside a sub-agent")
	}
	prov := s.Provider()
	progress := func(stage string) {
		if ev := EventsFrom(ctx); ev.ToolCall != nil {
			ev.ToolCall(ToolCall{Name: "↳ deep_research: " + stage})
		}
	}

	progress("planning")
	subs, err := planQuestions(ctx, prov, q)
	if err != nil {
		return nil, err
	}

	progress(fmt.Sprintf("searching %d sub-questions", len(subs)))
	results := make([]string, len(subs))
	sem := make(chan struct{}, researchWorkers)
	var wg sync.WaitGroup
	for i, sq := range subs {
		wg.Add(1)
		go func(i int, sq string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			out, err := s.run(ctx, map[string]any{
				"description": clip(sq, 40),
				"agent":       ProfileResearch,
				"prompt":      fmt.Sprintf(workerBrief, sq, q),
			})
			if err != nil {
				results[i] = "GAPS: sub-agent failed: " + err.Error()
				return
			}
			results[i], _ = out.(string)
		}(i, sq)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	found, gaps := collectFindings(results)
	if s.CheckURL != nil && len(found) > 0 {
		progress("checking links")
		var dropped []string
		found, dropped = s.dropDeadLinks(ctx, found)
		for _, u := range dropped {
			gaps = append(gaps, "a source that could not be opened was left out: "+u)
		}
	}
	if len(found) == 0 {
		return "No usable sources were found. Gaps reported:\n" + strings.Join(gaps, "\n"), nil
	}
	sources, evidence := numberSources(found)

	progress(fmt.Sprintf("writing from %d sources", len(sources)))
	draft, err := complete(ctx, prov, writePrompt, "Question: "+q+"\n\nFindings:\n"+evidence+"\n\nGaps reported:\n"+strings.Join(gaps, "\n"), 6000)
	if err != nil {
		return nil, err
	}

	progress("verifying claims")
	final := draft
	if v, err := complete(ctx, prov, verifyPrompt, "Report:\n"+draft+"\n\nEvidence:\n"+evidence, 6000); err == nil && strings.TrimSpace(v) != "" {
		final = v
	}

	var b strings.Builder
	b.WriteString(strings.TrimSpace(final))
	b.WriteString("\n\nSources\n")
	for i, u := range sources {
		fmt.Fprintf(&b, "[%d] %s\n", i+1, u)
	}
	report := b.String()
	if s.SaveReport != nil {
		if path, err := s.SaveReport(ctx, "research/"+reportName(q), report); err == nil {
			report += "\nSaved in the workspace as " + path + "\n"
		}
	}
	return report, nil
}

// reportName is a short file name for a question: date-free, lower case, dashes.
func reportName(q string) string {
	var b strings.Builder
	dash := true
	for _, r := range strings.ToLower(q) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash:
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		name = "report"
	}
	return name + ".md"
}

func complete(ctx context.Context, p Provider, system, user string, max int) (string, error) {
	r, err := p.Complete(ctx, Request{System: system, Messages: []Message{{Role: "user", Text: user}}, MaxTokens: max})
	if err != nil {
		return "", err
	}
	return r.Text, nil
}

func planQuestions(ctx context.Context, p Provider, q string) ([]string, error) {
	text, err := complete(ctx, p, planPrompt, q, 1000)
	if err != nil {
		return nil, err
	}
	if i, j := strings.Index(text, "["), strings.LastIndex(text, "]"); i >= 0 && j > i {
		text = text[i : j+1]
	}
	var subs []string
	if json.Unmarshal([]byte(text), &subs) != nil || len(subs) == 0 {
		return []string{q}, nil // planning failed: research the question as asked
	}
	if len(subs) > maxSubQuestions {
		subs = subs[:maxSubQuestions]
	}
	return subs, nil
}

// collectFindings parses the workers' FINDING/SOURCE/QUOTE blocks. A finding without a URL is
// dropped: it cannot be cited.
func collectFindings(results []string) (found []finding, gaps []string) {
	for _, r := range results {
		var cur finding
		flush := func() {
			if cur.Fact != "" && strings.HasPrefix(cur.URL, "http") {
				found = append(found, cur)
			}
			cur = finding{}
		}
		for _, line := range strings.Split(r, "\n") {
			line = strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(line, "FINDING:"):
				flush()
				cur.Fact = strings.TrimSpace(line[len("FINDING:"):])
			case strings.HasPrefix(line, "SOURCE:"):
				cur.URL = strings.TrimSpace(line[len("SOURCE:"):])
			case strings.HasPrefix(line, "QUOTE:"):
				cur.Quote = strings.TrimSpace(line[len("QUOTE:"):])
			case strings.HasPrefix(line, "GAPS:"):
				flush()
				gaps = append(gaps, strings.TrimSpace(line[len("GAPS:"):]))
			}
		}
		flush()
	}
	return
}

func numberSources(found []finding) (sources []string, evidence string) {
	idx := map[string]int{}
	var b strings.Builder
	for _, f := range found {
		n, ok := idx[f.URL]
		if !ok {
			sources = append(sources, f.URL)
			n = len(sources)
			idx[f.URL] = n
		}
		fmt.Fprintf(&b, "[%d] %s\n    quote: %q\n", n, f.Fact, f.Quote)
		if b.Len() > maxFindingsBytes {
			break
		}
	}
	return sources, b.String()
}

// dropDeadLinks removes findings whose URL no longer resolves, so the report never cites a page that
// does not exist. Links that are merely blocked or rate-limited stay: that proves nothing about them.
func (s *SubAgents) dropDeadLinks(ctx context.Context, found []finding) ([]finding, []string) {
	state := map[string]URLState{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for _, f := range found {
		mu.Lock()
		_, seen := state[f.URL]
		if !seen {
			state[f.URL] = URLUnsure
		}
		mu.Unlock()
		if seen {
			continue
		}
		wg.Add(1)
		go func(u string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			st := s.CheckURL(ctx, u)
			mu.Lock()
			state[u] = st
			mu.Unlock()
		}(f.URL)
	}
	wg.Wait()
	var kept []finding
	var dropped []string
	seenDrop := map[string]bool{}
	for _, f := range found {
		if state[f.URL] == URLDead {
			if !seenDrop[f.URL] {
				seenDrop[f.URL] = true
				dropped = append(dropped, f.URL)
			}
			continue
		}
		kept = append(kept, f)
	}
	return kept, dropped
}
