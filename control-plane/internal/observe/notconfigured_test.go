package observe

import (
	"strings"
	"testing"
)

func TestNotConfiguredIsPlainEnglish(t *testing.T) {
	m := notConfigured("logs")
	if m["status"] != "backends_not_configured" {
		t.Fatalf("status = %q", m["status"])
	}
	if !strings.HasPrefix(m["message"], "Logs are not switched on") || strings.Contains(m["message"], "BORDO_") {
		t.Fatalf("message should be plain: %q", m["message"])
	}
}
