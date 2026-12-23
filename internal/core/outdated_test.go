package core

import (
	"fmt"
	"slices"
	"testing"
)

func TestOutdatedCitations(t *testing.T) {
	f, doc, finding := twoProjects(t)
	ctx := f.ctx
	create := func(p Principal, project string, d Draft) Object {
		t.Helper()
		return must(f.svc.CreateObject(ctx, p, project, "", d))
	}
	cite := func(ids ...string) (refs []RefInput) {
		for _, id := range ids {
			refs = append(refs, RefInput{ObjectID: id})
		}
		return refs
	}
	local := create(f.a, "tides", Draft{Type: TypeDocument, Title: "Gauge", Body: "# Drift\n4 mm"})
	gone := create(f.a, "tides", Draft{Type: TypeDocument, Title: "Removed"})
	purged := create(f.a, "tides", Draft{Type: TypeDocument, Title: "Purged"})
	f.project(t, "doomed")
	doomed := create(f.a, "doomed", Draft{Type: TypeDocument, Title: "Doomed"})
	secret := create(f.owner, "tides", Draft{Type: TypeNote, Title: "Secret"})

	twice := create(f.a, "tides", Draft{Type: TypeDecision, Title: "Dredge", References: []RefInput{
		{ObjectID: local.ID, Section: "Drift"}, {ObjectID: local.ID}, {ObjectID: local.ID}, {ObjectID: gone.ID}, {ObjectID: purged.ID}, {ObjectID: doomed.ID}}})
	note := create(f.owner, "tides", Draft{Type: TypeNote, Title: "Mine", References: cite(local.ID)})
	overNote := create(f.owner, "tides", Draft{Type: TypeNote, Title: "Over a note", References: cite(secret.ID)})
	create(f.a, "tides", Draft{Type: TypeDecision, Title: "Old", Fields: mark(""), References: cite(local.ID)})
	create(f.a, "tides", Draft{Type: TypeHandoff, Title: "Done", Fields: map[string]string{"next_action": "x", FieldStatus: StatusDone}, References: cite(local.ID)})
	open := create(f.a, "tides", Draft{Type: TypeHandoff, Title: "Open", Fields: map[string]string{"next_action": "x"}, References: cite(local.ID)})
	trashed := create(f.a, "tides", Draft{Type: TypeFinding, Title: "Trashed", References: cite(local.ID)})
	must(f.svc.DeleteObject(ctx, f.owner, "tides", trashed.ID, "", 1))

	list := func(p Principal, after string, limit int) []OutdatedCitation {
		t.Helper()
		return must(f.svc.OutdatedCitations(ctx, p, "tides", after, limit))
	}
	rows := func(p Principal) (out []string) {
		for _, c := range list(p, "", 50) {
			out = append(out, fmt.Sprintf("%s>%s r%d/%d %s %v", c.Title, c.Target.Title, c.Target.CitedRevision, c.Target.CurrentRevision, c.Target.Section, c.Target.SectionMissing))
		}
		return out
	}
	if got := rows(f.owner); len(got) != 0 {
		t.Fatalf("nothing changed yet: %q", got)
	}

	must(f.svc.UpdateObject(ctx, f.a, "tides", local.ID, "", 1, Draft{Title: "Gauge G-7", Body: "# Rate\n9 mm"}))
	must(f.svc.UpdateObject(ctx, f.owner, "atlas", doc.ID, "", 1, Draft{Title: "Survey", Body: "# Depth\nsonar again"}))
	must(f.svc.UpdateObject(ctx, f.owner, "tides", secret.ID, "", 1, Draft{Title: "Secret", Body: "x"}))
	for _, x := range []struct{ project, id string }{{"tides", gone.ID}, {"tides", purged.ID}, {"doomed", doomed.ID}} {
		must(f.svc.UpdateObject(ctx, f.a, x.project, x.id, "", 1, Draft{Title: "New", Body: "x"}))
	}
	must(f.svc.DeleteObject(ctx, f.owner, "tides", gone.ID, "", 2))
	must(f.svc.DeleteObject(ctx, f.owner, "tides", purged.ID, "", 2))
	noErr(t, f.svc.Purge(ctx, f.owner, purged.ID))
	noErr(t, f.svc.DeleteProject(ctx, f.owner, "doomed"))

	want := []string{
		"Shallow>Survey r1/2 Depth false",
		"Dredge>Gauge G-7 r1/2 Drift true",
		"Dredge>Gauge G-7 r1/2  false",
		"Mine>Gauge G-7 r1/2  false",
		"Over a note>Secret r1/2  false",
		"Open>Gauge G-7 r1/2  false",
	}
	if got := rows(f.owner); !slices.Equal(got, want) {
		t.Fatalf("owner %q", got)
	}
	if got := rows(f.a); !slices.Equal(got, []string{want[0], want[1], want[2], want[5]}) {
		t.Fatalf("client %q", got)
	}

	all := list(f.owner, "", 50)
	first, second := all[0], all[1]
	if first.ObjectID != finding.ID || first.Revision != 1 || first.Format != FormatMarkdown || first.Target.ProjectSlug != "atlas" ||
		second.ObjectID != twice.ID || second.Target.ForeignProject != (ForeignProject{}) || all[3].ObjectID != note.ID ||
		all[4].ObjectID != overNote.ID || all[5].ObjectID != open.ID {
		t.Fatalf("items %+v", all)
	}
	var paged []OutdatedCitation
	for after := ""; ; {
		page := list(f.owner, after, 1)
		if len(page) == 0 {
			break
		}
		paged, after = append(paged, page...), page[0].Cursor()
	}
	if !slices.Equal(paged, all) {
		t.Fatalf("paged %+v", paged)
	}
	for _, bad := range []string{"x", "x_y"} {
		_, err := f.svc.OutdatedCitations(ctx, f.a, "tides", bad, 1)
		wantErr(t, err, ErrInvalid)
	}
}
