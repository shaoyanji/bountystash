package main

import (
	"testing"

	mcp "github.com/shaoyanji/bountystash/internal/mcp/decision"
)

func TestParseTiers(t *testing.T) {
	got, err := parseTiers(" acme=desk, big=enterprise ,")
	if err != nil || got["acme"] != mcp.TierDesk || got["big"] != mcp.TierEnterprise || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if m, err := parseTiers(""); err != nil || len(m) != 0 {
		t.Fatalf("empty: %v %v", m, err)
	}
	for _, bad := range []string{"acme", "acme=gold", "bad id=desk", "=desk"} {
		if _, err := parseTiers(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
