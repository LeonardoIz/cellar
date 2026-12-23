package core

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestRestoreRevision(t *testing.T) {
	f, _, _ := twoProjects(t)
	ctx := f.ctx
	create := func(p Principal, project string, d Draft) Object {
		t.Helper()
		return must(f.svc.CreateObject(ctx, p, project, "", d))
	}
	gone := create(f.a, "tides", Draft{Type: TypeDocument, Title: "Removed", Body: "# Drift\n4 mm"})
	purged := create(f.a, "tides", Draft{Type: TypeDocument, Title: "Purged"})
	f.project(t, "doomed")
	doomed := create(f.a, "doomed", Draft{Type: TypeDocument, Title: "Doomed"})
	first := create(f.a, "tides", Draft{Type: TypeHandoff, Title: "First", Body: "old text",
		Fields:     map[string]string{"next_action": "dredge", FieldStatus: StatusDone},
		References: []RefInput{{ObjectID: gone.ID, Section: "Drift"}, {ObjectID: purged.ID}, {ObjectID: doomed.ID}}})
	second := must(f.svc.UpdateObject(ctx, f.a, "tides", first.ID, "", 1,
		Draft{Title: "Second", Body: "new text", Fields: map[string]string{"next_action": "wait"}}))

	must(f.svc.DeleteObject(ctx, f.owner, "tides", gone.ID, "", 1))
	must(f.svc.DeleteObject(ctx, f.owner, "tides", purged.ID, "", 1))
	noErr(t, f.svc.Purge(ctx, f.owner, purged.ID))
	noErr(t, f.svc.DeleteProject(ctx, f.owner, "doomed"))

	refused := func(p Principal, expected, revision int, want error, message string) {
		t.Helper()
		_, err := f.svc.RestoreRevision(ctx, p, "tides", first.ID, "", expected, revision)
		if !errors.Is(err, want) || !strings.Contains(err.Error(), message) {
			t.Fatalf("restore r%d over r%d: %v", revision, expected, err)
		}
	}
	refused(f.a, 0, 1, ErrInvalid, "expected_revision is required")
	refused(f.a, 1, 1, ErrConflict, "the object is at revision 2")
	refused(f.a, 2, 2, ErrInvalid, "nothing to restore")
	refused(f.a, 2, 3, ErrInvalid, "does not exist")
	refused(f.a, 2, 0, ErrInvalid, "does not exist")

	restored := must(f.svc.RestoreRevision(ctx, f.a, "tides", first.ID, "key", second.Revision, 1))
	old := must(f.svc.GetObject(ctx, f.a, "tides", first.ID, 1))
	if restored.Revision != 3 || restored.Title != old.Title || restored.Body != old.Body ||
		!maps.Equal(restored.Fields, old.Fields) || !slices.Equal(restored.References, old.References) || len(restored.References) != 3 {
		t.Fatalf("restored %+v, want the content of %+v", restored, old)
	}
	if history := must(f.svc.ListRevisions(ctx, f.a, "tides", first.ID)); history[2].Action != "update" || history[2].Undoes != 0 {
		t.Fatalf("history %+v", history)
	}
	if again := must(f.svc.RestoreRevision(ctx, f.a, "tides", first.ID, "key", 2, 1)); again.Revision != 3 {
		t.Fatalf("replay wrote r%d", again.Revision)
	}
	if _, err := f.svc.RestoreRevision(ctx, f.a, "tides", first.ID, "key", 2, 2); !errors.Is(err, ErrConflict) {
		t.Fatalf("reused key: %v", err)
	}
	// The restored references can still be saved by an ordinary update.
	refs := make([]RefInput, len(restored.References))
	for i, r := range restored.References {
		refs[i] = RefInput{ObjectID: r.ObjectID, Revision: r.CitedRevision, Section: r.Section}
	}
	must(f.svc.UpdateObject(ctx, f.a, "tides", first.ID, "", 3,
		Draft{Title: "Fourth", Fields: map[string]string{"next_action": "x"}, References: refs}))

	must(f.svc.DeleteObject(ctx, f.owner, "tides", first.ID, "", 4))
	refused(f.a, 5, 1, ErrConflict, "in the trash")
	must(f.svc.UndoObject(ctx, f.owner, "tides", first.ID, "", 5))
	refused(f.a, 6, 5, ErrInvalid, "is a removal")

	note := create(f.owner, "tides", Draft{Type: TypeNote, Title: "Mine"})
	must(f.svc.UpdateObject(ctx, f.owner, "tides", note.ID, "", 1, Draft{Title: "Mine now"}))
	if _, err := f.svc.RestoreRevision(ctx, f.a, "tides", note.ID, "", 2, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a client restored a note: %v", err)
	}
}

func TestRestoreCanvasWithoutArtifact(t *testing.T) {
	f := setupArtifacts(t)
	ctx := f.ctx
	art := must(f.art.Create(ctx, f.a, "alpha", "", ArtifactInput{Filename: "gauge.png"}, strings.NewReader("png")))
	image := CanvasElement{ID: "i", Kind: KindImage, ArtifactID: art.ID, Width: 10, Height: 10}
	canvas := must(f.svc.CreateCanvas(ctx, f.a, "alpha", "", "", "Board", Canvas{Version: CanvasVersion, Elements: []CanvasElement{image}}))
	must(f.svc.ApplyCanvas(ctx, f.a, "alpha", canvas.ID, "", 1, CanvasChange{Delete: []string{"i"}}))
	noErr(t, f.art.Delete(ctx, f.owner, "alpha", art.ID))

	must(f.svc.RestoreRevision(ctx, f.a, "alpha", canvas.ID, "", 2, 1))
	got := must(f.svc.GetCanvas(ctx, f.a, "alpha", canvas.ID, 0))
	if got.Revision != 3 || len(got.Canvas.Elements) != 1 || got.Canvas.Elements[0].ArtifactID != art.ID || got.Canvas.Elements[0].Revision != 1 {
		t.Fatalf("restored canvas %+v", got)
	}
}

func TestRestoreGlobalRevision(t *testing.T) {
	f := setup(t)
	ctx := f.ctx
	e := must(f.svc.CreateGlobal(ctx, f.owner, "", GlobalDraft{Kind: GlobalSkill, Title: "release", Body: "old", Description: "When releasing"}))
	must(f.svc.UpdateGlobal(ctx, f.owner, e.ID, "", 1, GlobalDraft{Title: "ship", Body: "new", Description: "When shipping"}))
	restore := func(p Principal, expected, revision int) (GlobalEntry, error) {
		return f.svc.RestoreGlobalRevision(ctx, p, e.ID, "", expected, revision)
	}
	for _, x := range []struct {
		expected, revision int
		want               error
	}{{1, 1, ErrConflict}, {2, 2, ErrInvalid}, {2, 7, ErrInvalid}, {0, 1, ErrInvalid}} {
		if _, err := restore(f.owner, x.expected, x.revision); !errors.Is(err, x.want) {
			t.Fatalf("restore r%d over r%d: %v", x.revision, x.expected, err)
		}
	}
	if _, err := restore(f.a, 2, 1); !errors.Is(err, ErrForbidden) {
		t.Fatalf("client without access: %v", err)
	}
	got := must(restore(f.owner, 2, 1))
	if got.Revision != 3 || got.Title != "release" || got.Body != "old" || got.Description != "When releasing" {
		t.Fatalf("restored %+v", got)
	}
	must(f.svc.RemoveGlobal(ctx, f.owner, e.ID, "", 3))
	if _, err := restore(f.owner, 4, 2); !errors.Is(err, ErrConflict) {
		t.Fatalf("removed entry: %v", err)
	}
	must(f.svc.RestoreGlobal(ctx, f.owner, e.ID, "", 4))
	if _, err := restore(f.owner, 5, 4); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a removal: %v", err)
	}
}
