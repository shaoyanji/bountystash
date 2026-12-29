package decision

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaoyanji/bountystash/internal/decision/pgfake"
)

func TestParseTierSpecAndSplitList(t *testing.T) {
	got, err := ParseTierSpec(" a=desk, b.c=enterprise ,")
	if err != nil || got["a"] != TierDesk || got["b.c"] != TierEnterprise || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if m, err := ParseTierSpec(""); err != nil || len(m) != 0 {
		t.Fatal("empty spec")
	}
	for _, bad := range []string{"a", "a=gold", "bad id=desk", "=desk"} {
		if _, err := ParseTierSpec(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if l := SplitList(" x, ,y,, "); len(l) != 2 || l[0] != "x" || l[1] != "y" {
		t.Fatalf("%q", l)
	}
	if SplitList("") != nil {
		t.Fatal("empty list")
	}
}

func TestNewPlaneVariants(t *testing.T) {
	// Stdio style: no tokens, no HTTP handler.
	p, err := NewPlane(PlaneConfig{})
	if err != nil || p.HTTP != nil || p.Handler() != nil || p.Server == nil {
		t.Fatalf("%+v %v", p, err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	// RequireTokens without tokens fails and names the variable.
	if _, err := NewPlane(PlaneConfig{RequireTokens: true}); err == nil || !strings.Contains(err.Error(), EnvTokens) {
		t.Fatalf("%v", err)
	}
	// Mutually exclusive stores.
	db := pgfake.New().Open()
	if _, err := NewPlane(PlaneConfig{DB: db, DataFile: "x"}); err == nil {
		t.Fatal("DB + data file accepted")
	}
	if _, err := NewPlane(PlaneConfig{DB: db, UsageFile: "x"}); err == nil {
		t.Fatal("DB + usage file accepted")
	}
	// PostgreSQL plane builds without touching the database.
	if p, err := NewPlane(PlaneConfig{DB: db, Tokens: "a:" + tokA}); err != nil || p.Handler() == nil {
		t.Fatalf("%v", err)
	}
	// A failed second open closes the first file: reuse of the data path works afterwards.
	dir := t.TempDir()
	if _, err := NewPlane(PlaneConfig{DataFile: filepath.Join(dir, "l.jsonl"), UsageFile: dir}); err == nil {
		t.Fatal("directory as usage file accepted")
	}
	p, err = NewPlane(PlaneConfig{DataFile: filepath.Join(dir, "l.jsonl"), Tokens: "a:" + tokA})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.Handler() == nil {
		t.Fatal("no handler")
	}
	if _, err := NewPlane(PlaneConfig{Tokens: "a:" + tokA, DefaultTier: "gold"}); err == nil {
		t.Fatal("bad tier accepted")
	}
	if _, err := NewPlane(PlaneConfig{Tokens: "a:" + tokA, TierSpec: "x=gold"}); err == nil || !strings.Contains(err.Error(), EnvTiers) {
		t.Fatalf("%v", err)
	}
}
