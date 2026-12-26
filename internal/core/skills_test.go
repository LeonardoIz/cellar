package core

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestSkills(t *testing.T) {
	f := setup(t)
	ctx := f.ctx
	must(f.svc.CreateProject(ctx, f.owner, "hs", "Harbor"))
	body := "# Deploy\n\nRun it.\n\n```sh\n# not a page\n```\n\n## Steps\n\n1. Build\n\n# Bindings\n\nKV and SQL.\n\n## Limits\n\n10 MB\n\n# Operate\n\nLogs."
	g := must(f.svc.CreateGlobal(ctx, f.owner, "", GlobalDraft{Kind: GlobalSkill, Title: "Deploy", Description: "Publish a site", Body: body}))
	own := must(f.svc.CreateObject(ctx, f.a, "hs", "", Draft{Type: TypeSkill, Title: "survey", Body: "Measure twice.",
		Fields: map[string]string{FieldDescription: "Take a **reading**"}}))

	// A project's own come first; each says when to use it. Without access to Global, only those.
	all := must(f.svc.Skills(ctx, f.owner, "hs"))
	if len(all) != 2 || all[0].ID != own.ID || all[0].Scope != ScopeProject || all[1].ID != g.ID || all[1].Description != "Publish a site" {
		t.Fatalf("skills %+v", all)
	}
	if got := must(f.svc.Skills(ctx, f.a, "hs")); len(got) != 1 || got[0].ID != own.ID {
		t.Fatalf("without global access %+v", got)
	}
	if got := must(f.svc.Skills(ctx, f.owner, "")); len(got) != 1 || got[0].ID != g.ID {
		t.Fatalf("global only %+v", got)
	}

	// The instructions come alone, naming the pages; a page or any heading comes on request.
	k := must(f.svc.ReadSkill(ctx, f.owner, "", "deploy", ""))
	if !reflect.DeepEqual(k.Pages, []string{"Bindings", "Operate"}) || !strings.HasPrefix(k.Content, "# Deploy") ||
		!strings.HasSuffix(k.Content, "1. Build") || k.Revision != 1 {
		t.Fatalf("instructions %+v", k)
	}
	if k = must(f.svc.ReadSkill(ctx, f.owner, "", g.ID, "Bindings")); k.Content != "KV and SQL.\n\n## Limits\n\n10 MB" || k.Page != "Bindings" {
		t.Fatalf("page %+v", k)
	}
	for _, c := range []struct {
		actor              Principal
		project, ref, page string
		want               error
	}{
		{f.owner, "", "survey", "", ErrNotFound}, {f.owner, "", "deploy", "Nope", ErrNotFound},
		{f.a, "hs", "deploy", "", ErrNotFound}, {f.a, "hs", g.ID, "", ErrNotFound}, {f.a, "nope", "survey", "", ErrNotFound},
	} {
		if _, err := f.svc.ReadSkill(ctx, c.actor, c.project, c.ref, c.page); !errors.Is(err, c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	// A project's skill comes before a Global one of its name; two in one place need an ID.
	mine := must(f.svc.CreateObject(ctx, f.a, "hs", "", Draft{Type: TypeSkill, Title: "Deploy", Fields: map[string]string{FieldDescription: "Here"}}))
	if k = must(f.svc.ReadSkill(ctx, f.owner, "hs", "Deploy", "")); k.ID != mine.ID {
		t.Fatalf("shadowed %+v", k)
	}
	must(f.svc.CreateObject(ctx, f.a, "hs", "", Draft{Type: TypeSkill, Title: "DEPLOY", Fields: map[string]string{FieldDescription: "Here too"}}))
	if _, err := f.svc.ReadSkill(ctx, f.owner, "hs", "deploy", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ambiguous: %v", err)
	}

	// The description survives a removal and its return, and stands in for the excerpt.
	must(f.svc.RemoveGlobal(ctx, f.owner, g.ID, "", 1))
	if got := must(f.svc.Skills(ctx, f.owner, "")); len(got) != 0 {
		t.Fatalf("removed %+v", got)
	}
	if e := must(f.svc.RestoreGlobal(ctx, f.owner, g.ID, "", 2)); e.Description != "Publish a site" || e.Body != body {
		t.Fatalf("restored %+v", e)
	}
	list := must(f.svc.ListObjectsPage(ctx, f.owner, "hs", ListOptions{Type: TypeSkill, Excerpts: true}))
	i := slices.IndexFunc(list, func(c Change) bool { return c.ObjectID == own.ID })
	if len(list) != 3 || list[i].Excerpt != "Take a reading" || list[i].Description != "Take a **reading**" {
		t.Fatalf("listed %+v", list)
	}
	entries := must(f.svc.ListGlobal(ctx, f.owner, GlobalSkill, false, "", 0))
	if err := f.svc.ExcerptGlobal(ctx, entries); err != nil || len(entries) != 1 || entries[0].Excerpt != "Publish a site" {
		t.Fatalf("listed %+v %v", entries, err)
	}
}

func TestSkillNeedsDescription(t *testing.T) {
	f := setup(t)
	must(f.svc.CreateProject(f.ctx, f.owner, "hs", "Harbor"))
	for _, d := range []string{"", " \n", strings.Repeat("a", maxDescriptionRunes+1), "\xff"} {
		_, err := f.svc.CreateGlobal(f.ctx, f.owner, "", GlobalDraft{Kind: GlobalSkill, Title: "x", Description: d})
		_, err2 := f.svc.CreateObject(f.ctx, f.owner, "hs", "", Draft{Type: TypeSkill, Title: "x", Fields: map[string]string{FieldDescription: d}})
		if !errors.Is(err, ErrInvalid) || !errors.Is(err2, ErrInvalid) {
			t.Errorf("%.10q: %v, %v", d, err, err2)
		}
	}
	if _, err := f.svc.CreateGlobal(f.ctx, f.owner, "", GlobalDraft{Kind: GlobalFinding, Title: "x", Description: "y"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a finding took a description: %v", err)
	}
}

// Context names the project's skills within the budget, without their text.
func TestContextNamesSkills(t *testing.T) {
	f := setup(t)
	must(f.svc.CreateProject(f.ctx, f.owner, "harbor-survey", "Harbor"))
	for i := range 40 {
		must(f.svc.CreateObject(f.ctx, f.owner, "harbor-survey", "", Draft{Type: TypeSkill, Title: "Skill " + string(rune('A'+i)), Body: "secret steps",
			Fields: map[string]string{FieldDescription: strings.Repeat("when the tide gauge drifts ", 5)}}))
	}
	must(f.svc.CreateObject(f.ctx, f.owner, "harbor-survey", "", Draft{Type: TypeHandoff, Title: "Go on", Fields: map[string]string{"next_action": "Call"}}))
	res, _ := getContext(t, f, f.a, "tide gauge", 1000)
	n := res.Tokens
	if len(res.Skills) == 0 || len(res.Skills) == 40 || !res.Truncated || len(res.Handoffs) != 1 || len(res.More) == 0 {
		t.Fatalf("%d tokens, %+v", n, res)
	}
	for budget := 100; budget < 400; budget += 7 { // whatever the budget, it holds
		getContext(t, f, f.a, "", budget)
	}
}
