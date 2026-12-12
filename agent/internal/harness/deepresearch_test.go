package harness

import (
	"context"
	"testing"
)

func TestCollectFindingsDropsUncitable(t *testing.T) {
	in := []string{"FINDING: A is 1\nSOURCE: https://x.io/a\nQUOTE: A is 1\nFINDING: B is 2\nQUOTE: no url\nGAPS: C unknown"}
	f, g := collectFindings(in)
	if len(f) != 1 || f[0].URL != "https://x.io/a" || len(g) != 1 || g[0] != "C unknown" {
		t.Fatalf("got %+v %v", f, g)
	}
}

func TestNumberSourcesDedupes(t *testing.T) {
	s, ev := numberSources([]finding{{"a", "https://x/1", "q"}, {"b", "https://x/1", "q"}, {"c", "https://x/2", "q"}})
	if len(s) != 2 || ev == "" {
		t.Fatalf("got %v %q", s, ev)
	}
}

func TestReportName(t *testing.T) {
	if got := reportName("What's the state of  Go MCP SDKs?"); got != "what-s-the-state-of-go-mcp-sdks.md" {
		t.Fatal(got)
	}
	if reportName("???") != "report.md" {
		t.Fatal("empty fallback")
	}
}

func TestDropDeadLinksKeepsUnsure(t *testing.T) {
	s := &SubAgents{CheckURL: func(_ context.Context, u string) URLState {
		switch u {
		case "https://dead.example/a":
			return URLDead
		case "https://blocked.example/b":
			return URLUnsure
		}
		return URLAlive
	}}
	found := []finding{{"a", "https://dead.example/a", "q"}, {"b", "https://blocked.example/b", "q"}, {"c", "https://ok.example/c", "q"}, {"d", "https://dead.example/a", "q"}}
	kept, dropped := s.dropDeadLinks(context.Background(), found)
	if len(kept) != 2 || kept[0].URL != "https://blocked.example/b" || kept[1].URL != "https://ok.example/c" {
		t.Fatalf("kept %+v", kept)
	}
	if len(dropped) != 1 || dropped[0] != "https://dead.example/a" {
		t.Fatalf("dropped %v", dropped)
	}
}
