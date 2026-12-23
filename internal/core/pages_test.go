package core

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestArtifactPages(t *testing.T) {
	e := setupArtifacts(t)
	ctx := context.Background()
	x := must(e.art.Create(ctx, e.owner, "alpha", "", ArtifactInput{Filename: "map.html"}, strings.NewReader("<p>map")))
	y := must(e.art.Create(ctx, e.owner, "alpha", "", ArtifactInput{Filename: "other.txt"}, strings.NewReader("other")))
	key := must(e.art.Page(ctx, e.owner, "alpha", x.ID)).Key
	if len(key) != 12 || key == must(e.art.Page(ctx, e.owner, "alpha", y.ID)).Key {
		t.Fatalf("key %q", key)
	}
	visitor := Principal{}

	if p, err := e.art.Page(ctx, e.owner, "alpha", x.ID); err != nil || p != (ArtifactPage{Key: key, Visibility: PagePrivate}) {
		t.Fatalf("default page %+v %v", p, err)
	}
	for _, who := range []Principal{visitor, e.a} {
		if _, _, err := e.art.OpenPage(ctx, who, key); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a private page opened for %q: %v", who.Kind, err)
		}
		if list, err := e.art.Pages(ctx, who); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%q listed every artifact: %+v %v", who.Kind, list, err)
		}
	}
	if p, err := e.art.SetPage(ctx, e.a, "alpha", x.ID, ArtifactPage{Visibility: PageUnlisted}); err != nil || p.Key != key {
		t.Fatalf("a writing client could not share: %+v %v", p, err)
	}
	must(e.art.SetPage(ctx, e.a, "alpha", x.ID, ArtifactPage{Visibility: PagePrivate}))
	if err := e.svc.SetClientAccess(ctx, e.owner, e.a.ID, AccessRead); err != nil {
		t.Fatal(err)
	}
	if _, err := e.art.SetPage(ctx, e.a, "alpha", x.ID, ArtifactPage{Visibility: PageUnlisted}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("a reading client published: %v", err)
	}
	if _, err := e.art.Page(ctx, e.a, "alpha", x.ID); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("a reading client saw a page address: %v", err)
	}
	for _, bad := range []ArtifactPage{{}, {Visibility: "open"}, {Visibility: PageUnlisted, Title: "a\nb"}, {Visibility: PageUnlisted, Description: "a\nb"}} {
		if _, err := e.art.SetPage(ctx, e.owner, "alpha", x.ID, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	for _, step := range []struct {
		visibility string
		opens      bool
	}{{PageUnlisted, true}, {"public", true}, {PagePrivate, false}} {
		p, err := e.art.SetPage(ctx, e.owner, "alpha", x.ID, ArtifactPage{Visibility: step.visibility, Title: " Map ", Description: "Where"})
		if err != nil || p.Title != "Map" || p.Key != key || p.Visibility == "public" {
			t.Fatalf("set %+v %v", p, err)
		}
		got, rc, err := e.art.OpenPage(ctx, visitor, key)
		if (err == nil) != step.opens {
			t.Fatalf("%s: open %v", step.visibility, err)
		}
		if err == nil {
			b, _ := io.ReadAll(rc)
			rc.Close()
			if int64(len(b)) != x.Size || got.Page != p {
				t.Fatalf("content %q page %+v", b, got.Page)
			}
		}
		if list, err := e.art.Pages(ctx, e.owner); err != nil || len(list) != 2 || list[1].Page != p || list[1].Project != e.p.Name || list[1].Artifact.Author.ID == "" {
			t.Fatalf("%s: owner listing %+v %v", step.visibility, list, err)
		}
	}
}
