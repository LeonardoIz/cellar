package mcpserver_test

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/LeonardoIz/cellar/internal/core"
)

func TestSkillsOverMCP(t *testing.T) {
	e := setup(t)
	must(e.svc.CreateProject(e.ctx, e.owner, "hs", "Harbor"))
	if err := e.svc.SetClientAccess(e.ctx, e.owner, e.a.ID, core.AccessFull); err != nil {
		t.Fatal(err)
	}
	a, b := e.connect("Client A"), e.connect("Client B")
	if s := a.InitializeResult().Instructions; !strings.Contains(s, "skills.list") || strings.Contains(s, "matches one of these") {
		t.Fatalf("instructions without skills: %s", s)
	}

	// Full access writes Global skills; access to projects writes only theirs.
	type written struct {
		ID, Scope, Name string
		Revision        int
	}
	var g, own written
	rec := map[string]any{"name": "Zeroko", "description": "Deploy a small\nHTTP service", "body": "Do it.\n\n# Bindings\n\nKV"}
	fails(t, b, "execute", exec("skills.record", rec), "forbidden:")
	ok(t, a, "execute", exec("skills.record", rec), &g)
	ok(t, b, "execute", exec("skills.record", map[string]any{"project": "hs", "name": "Survey", "description": "Take a reading", "body": "Measure."}), &own)
	if g.Scope != "global" || own.Scope != "project" || g.Revision != 1 {
		t.Fatalf("recorded %+v %+v", g, own)
	}
	fails(t, a, "execute", exec("skills.record", map[string]any{"name": "x", "description": " ", "body": ""}), "invalid:")

	// On connecting, a client that reads Global learns its skills; another does not.
	if s := e.connect("Client A").InitializeResult().Instructions; !strings.HasSuffix(s, "\n- Zeroko: Deploy a small HTTP service") {
		t.Fatalf("instructions %s", s)
	}
	if s := e.connect("Client B").InitializeResult().Instructions; strings.Contains(s, "Zeroko") {
		t.Fatalf("instructions without access %s", s)
	}

	var list struct{ Skills []core.Skill }
	ok(t, a, "execute", exec("skills.list", map[string]any{"project": "hs"}), &list)
	if len(list.Skills) != 2 || list.Skills[0].Name != "Survey" || list.Skills[1].ID != g.ID {
		t.Fatalf("list %+v", list)
	}
	ok(t, b, "execute", exec("skills.list", nil), &list)
	if len(list.Skills) != 0 {
		t.Fatalf("list without access %+v", list)
	}
	var k core.SkillContent
	ok(t, a, "execute", exec("skills.read", map[string]any{"skill": "zeroko"}), &k)
	if k.Content != "Do it." || len(k.Pages) != 1 {
		t.Fatalf("read %+v", k)
	}
	ok(t, a, "execute", exec("skills.read", map[string]any{"skill": "zeroko", "page": "Bindings"}), &k)
	if k.Content != "KV" {
		t.Fatalf("page %+v", k)
	}
	fails(t, b, "execute", exec("skills.read", map[string]any{"skill": "zeroko"}), "not_found:")

	// An update keeps what it leaves out, and its retry is the same write.
	for _, c := range []struct {
		id, project string
		stored      func() (string, string, string)
	}{
		{g.ID, "", func() (string, string, string) {
			x := must(e.svc.GetGlobal(e.ctx, e.owner, g.ID, 0))
			return x.Title, x.Description, x.Body
		}},
		{own.ID, "hs", func() (string, string, string) {
			x := must(e.svc.GetObject(e.ctx, e.owner, "hs", own.ID, 0))
			return x.Title, x.Fields["description"], x.Body
		}},
	} {
		name, _, body := c.stored()
		up := map[string]any{"id": c.id, "expected_revision": 1, "description": "New use", "idempotency_key": "up" + c.project}
		if c.project != "" {
			up["project"] = c.project
		}
		var w written
		for range 2 {
			ok(t, a, "execute", exec("skills.update", up), &w)
		}
		n2, d2, b2 := c.stored()
		if w.Revision != 2 || n2 != name || d2 != "New use" || b2 != body {
			t.Fatalf("updated %+v: %q %q %q", w, n2, d2, b2)
		}
		up["idempotency_key"] = "other"
		fails(t, a, "execute", exec("skills.update", up), "conflict:")
		up["expected_revision"] = 9
		fails(t, a, "execute", exec("skills.update", up), "conflict:")
	}
	note := must(e.svc.CreateGlobal(e.ctx, e.owner, "", core.GlobalDraft{Kind: core.GlobalContext, Title: "Rules"}))
	fails(t, a, "execute", exec("skills.update", map[string]any{"id": note.ID, "expected_revision": 1}), "invalid:")
	fails(t, a, "execute", exec("documents.update", map[string]any{"project": "hs", "object_id": own.ID, "expected_revision": 2}), "invalid: invalid input: a skill is revised")

	// However many there are, the instructions stay short and say that more exist.
	for i := range 30 {
		must(e.svc.CreateGlobal(e.ctx, e.owner, "", core.GlobalDraft{Kind: core.GlobalSkill, Title: fmt.Sprintf("Skill %02d", i), Description: strings.Repeat("ñu ", 300)}))
	}
	s := e.connect("Client A").InitializeResult().Instructions
	if utf8.RuneCountInString(s) > 2000 || !strings.HasSuffix(s, "more in skills.list") {
		t.Fatalf("%d: %s", utf8.RuneCountInString(s), s)
	}
}
