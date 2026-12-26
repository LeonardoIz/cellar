package download

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/LeonardoIz/cellar/internal/blobs"
	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestWrite(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db := must(store.Open(ctx, dir))
	defer db.Close()
	svc := core.New(db)
	token, err := svc.BootstrapOwner(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	owner := must(svc.Authenticate(ctx, token))
	arts := must(core.NewArtifacts(svc, must(blobs.Open(dir)), 1<<20))
	must(svc.CreateProject(ctx, owner, "tides", "Tides"))
	img := must(arts.Create(ctx, owner, "tides", "", core.ArtifactInput{Filename: "CON.tide chart.png", MediaType: "image/png"}, strings.NewReader("bytes")))
	body := "![a](attachments/" + img.Digest + "/x.png) ![b](attachments/CON.tide%20chart.png) ![c](attachments/none.png)"
	doc := must(svc.CreateObject(ctx, owner, "tides", "", core.Draft{Type: core.TypeDocument, Title: "Plan: A/B", Body: body}))
	must(svc.CreateObject(ctx, owner, "tides", "", core.Draft{Type: core.TypeDocument, Title: "plan- a-b"}))
	must(svc.CreateObject(ctx, owner, "tides", "", core.Draft{Type: core.TypeNote, Title: "Mine", Body: "secret"}))
	must(svc.CreateObject(ctx, owner, "tides", "", core.Draft{Type: core.TypeHandoff, Title: "Resume", Fields: map[string]string{"next_action": "Read \"it\"\nall"},
		References: []core.RefInput{{ObjectID: doc.ID}}, Artifacts: []core.ArtifactRefInput{{ArtifactID: img.ID}}}))
	gone := must(svc.CreateObject(ctx, owner, "tides", "", core.Draft{Type: core.TypeFinding, Title: "Gone"}))
	must(svc.CreateProject(ctx, owner, "atlas", "Atlas"))
	must(svc.CreateObject(ctx, owner, "atlas", "", core.Draft{Type: core.TypeFinding, Title: "Abroad", Fields: map[string]string{core.FieldStatus: core.StatusHistorical},
		References: []core.RefInput{{ObjectID: doc.ID}, {ObjectID: gone.ID}}}))
	must(svc.CreateCanvas(ctx, owner, "tides", "", core.TypeDocument, "Board", core.Canvas{Version: 1, Elements: []core.CanvasElement{
		{ID: "c", Kind: "card", Width: 10, Height: 10, ObjectID: doc.ID}, {ID: "d", Kind: "card", Width: 10, Height: 10, ObjectID: gone.ID},
		{ID: "i", Kind: "image", Width: 10, Height: 10.6, ArtifactID: img.ID}, {ID: "g", Kind: "group", Width: 100, Height: 100, Text: "All"},
		{ID: "s", Kind: "sticky", Width: 10, Height: 10},
		{ID: "a", Kind: "arrow", From: "c", To: "i", Text: "shows", Color: "red", FromSide: "right", ToEnd: "none"}}}))
	must(svc.DeleteObject(ctx, owner, "tides", gone.ID, "", 1))
	must(svc.CreateGlobal(ctx, owner, "", core.GlobalDraft{Kind: core.GlobalSkill, Title: "deploy", Description: "When deploying", Body: "Steps"}))

	var b bytes.Buffer
	if err := Write(ctx, &b, svc, arts, owner); err != nil {
		t.Fatal(err)
	}
	if err := Write(ctx, io.Discard, svc, arts, core.Principal{Kind: core.KindClient}); err == nil {
		t.Fatal("a client downloaded everything")
	}
	files, names := map[string]string{}, []string{}
	for _, f := range must(zip.NewReader(bytes.NewReader(b.Bytes()), int64(b.Len()))).File {
		files[f.Name] = string(must(io.ReadAll(must(f.Open()))))
		names = append(names, f.Name)
	}
	slices.Sort(names)
	want := []string{"global/skills/deploy.md", "projects/atlas/findings/Abroad.md", "projects/tides/artifacts/_CON.tide chart.png", "projects/tides/canvases/Board.canvas", "projects/tides/handoffs/Resume.md",
		"projects/tides/notes/Plan- A-B.md", "projects/tides/notes/plan- a-b (2).md", "projects/tides/private-notes/Mine.md"}
	if !slices.Equal(names, want) {
		t.Fatalf("files %q", names)
	}
	if s := files["projects/tides/notes/Plan- A-B.md"]; !strings.HasSuffix(s, "![a](../artifacts/_CON.tide%20chart.png) ![b](../artifacts/_CON.tide%20chart.png) ![c](attachments/none.png)\n") {
		t.Errorf("note:\n%s", s)
	}
	if s := files["projects/tides/handoffs/Resume.md"]; !strings.Contains(s, "next_action: \"Read \\\"it\\\"\\nall\"\n") || !strings.Contains(s, "  - \"projects/tides/notes/Plan- A-B.md (r1)\"\n") {
		t.Errorf("handoff:\n%s", s)
	}
	if s := files["projects/tides/handoffs/Resume.md"]; !strings.Contains(s, "artifacts:\n  - \"projects/tides/artifacts/_CON.tide chart.png (r1)\"\n") {
		t.Errorf("cited artifact:\n%s", s)
	}
	if s := files["projects/atlas/findings/Abroad.md"]; !strings.Contains(s, "  - \"projects/tides/notes/Plan- A-B.md (r1)\"\n  - \"Tides: Gone (deleted) (r1)\"\n") {
		t.Errorf("finding of another project:\n%s", s)
	}
	if s := files["projects/atlas/findings/Abroad.md"]; !strings.Contains(s, "status: \"historical\"\n") {
		t.Errorf("historical finding:\n%s", s)
	}
	var c struct {
		Nodes []struct {
			Type, File string
			Text       *string
			Height     int
		}
		Edges []edge
	}
	if err := json.Unmarshal([]byte(files["projects/tides/canvases/Board.canvas"]), &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Nodes) != 5 || c.Nodes[0].Type != "group" || c.Nodes[1].File != "projects/tides/notes/Plan- A-B.md" || c.Nodes[2].Text == nil || *c.Nodes[2].Text != "Gone" ||
		c.Nodes[0].Text != nil || c.Nodes[1].Text != nil || c.Nodes[4].Type != "text" || c.Nodes[4].Text == nil || *c.Nodes[4].Text != "" ||
		c.Nodes[3].File != "projects/tides/artifacts/_CON.tide chart.png" || c.Nodes[3].Height != 11 || len(c.Edges) != 1 || c.Edges[0].Color != "1" ||
		c.Edges[0].FromSide != "right" || c.Edges[0].ToSide != "" || c.Edges[0].ToEnd != "none" {
		t.Errorf("canvas %+v", c)
	}
}

func TestFileNames(t *testing.T) {
	d := writer{names: map[string]bool{}}
	title := "A" + strings.Repeat("🌊", 79)
	for _, suffix := range []string{"", " (2)"} {
		file := d.name("notes", title, ".canvas")
		if len(path.Base(file)) > 255 || !utf8.ValidString(file) || !strings.HasSuffix(file, suffix+".canvas") {
			t.Errorf("invalid file name %q", file)
		}
	}
	for _, name := range []string{"CON", "prn.txt", "AuX.tar.gz", "NUL", "lpt9", "com1.backup", "COM³", "CONOUT$"} {
		if file := d.name("notes", name, ".md"); file == "notes/"+name+".md" {
			t.Errorf("reserved name %q", file)
		}
	}
}

func TestHistoricalReplacement(t *testing.T) {
	o := core.Object{Fields: map[string]string{core.FieldStatus: core.StatusHistorical, core.FieldReplacedBy: "next", core.FieldCanvas: `{"version":1,"elements":[]}`}}
	for _, file := range []string{"", "projects/tides/notes/Next.md"} {
		files := map[string]string{"next": file}
		want := file
		if want == "" {
			want = "next"
		}
		if md := markdown(o, files, nil); !strings.Contains(md, "replaced_by: "+quote(want)+"\n") {
			t.Errorf("markdown: %s", md)
		}
		var board struct {
			Status     string `json:"status"`
			ReplacedBy string `json:"replaced_by"`
		}
		if err := json.Unmarshal([]byte(must(canvas(o, files))), &board); err != nil || board.Status != core.StatusHistorical || board.ReplacedBy != want {
			t.Errorf("canvas: %+v, %v", board, err)
		}
	}
}
