package harness

import (
	"strings"
	"testing"
)

func TestSwarmSkillIsBuiltInAndNamesTheTools(t *testing.T) {
	s, _ := LoadSkills()
	sk := s.byName["swarm"]
	if sk == nil || !sk.Builtin {
		t.Fatalf("swarm skill missing: %v", s.Names())
	}
	for _, must := range []string{"agent_spawn", "agent_wait", "agent_stop", "synthesize", "BORDO_MAX_PARALLEL"} {
		if !strings.Contains(sk.Body, must) {
			t.Errorf("swarm skill lost %q", must)
		}
	}
	if !strings.Contains(s.Catalogue(), "swarm") {
		t.Error("the prompt's skill catalogue does not list swarm")
	}
}
