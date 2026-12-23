package bundle

import (
	"path/filepath"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
)

func TestSkillSurvivesExportAndImport(t *testing.T) {
	f := setup(t)
	k := must(f.svc.CreateObject(f.ctx, f.a, f.alpha.ID, "", core.Draft{Type: core.TypeSkill, Title: "Release",
		Body: "Tag it.", Fields: map[string]string{core.FieldDescription: "Publish a version"}}))
	out := filepath.Join(t.TempDir(), "b")
	if _, err := f.export(t, out, false); err != nil {
		t.Fatal(err)
	}
	g := newTarget(t)
	if _, err := g.importDir(t, out, "copy", false); err != nil {
		t.Fatal(err)
	}
	got := must(g.svc.GetObject(f.ctx, g.owner, "copy", g.localID(t, "object", k.ID), 0))
	if got.Type != core.TypeSkill || got.Title != "Release" || got.Fields[core.FieldDescription] != "Publish a version" {
		t.Fatalf("imported skill %+v", got)
	}
}
