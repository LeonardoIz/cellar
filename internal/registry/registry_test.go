package registry_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/registry"
)

type echoIn struct {
	Text  string `json:"text"`
	Count int    `json:"count,omitempty"`
}

type echoOut struct {
	Text  string `json:"text"`
	Actor string `json:"actor"`
}

func spec(id string) registry.Operation {
	return registry.Operation{ID: id, Version: "1.0.0", Description: "Echo the text back.", Effects: registry.EffectRead,
		Permissions: []string{registry.PermObjectsRead}, Timeout: time.Second, MaxOutputBytes: 1024}
}

func echo(op registry.Operation) registry.Operation {
	return registry.New(op, func(_ context.Context, p core.Principal, in echoIn) (echoOut, error) {
		return echoOut{Text: strings.Repeat(in.Text, max(in.Count, 1)), Actor: p.ID}, nil
	})
}

func TestRegisterRejectsInvalidDeclarations(t *testing.T) {
	cases := map[string]func(*registry.Operation){
		"no namespace":        func(o *registry.Operation) { o.ID = "echo" },
		"uppercase ID":        func(o *registry.Operation) { o.ID = "Test.echo" },
		"empty segment":       func(o *registry.Operation) { o.ID = "test..echo" },
		"bad version":         func(o *registry.Operation) { o.Version = "1.0" },
		"leading zero":        func(o *registry.Operation) { o.Version = "1.01.0" },
		"empty description":   func(o *registry.Operation) { o.Description = " " },
		"long description":    func(o *registry.Operation) { o.Description = strings.Repeat("x", registry.MaxDescription+1) },
		"unknown effects":     func(o *registry.Operation) { o.Effects = "delete" },
		"no timeout":          func(o *registry.Operation) { o.Timeout = 0 },
		"long timeout":        func(o *registry.Operation) { o.Timeout = registry.MaxTimeout + 1 },
		"no output limit":     func(o *registry.Operation) { o.MaxOutputBytes = 0 },
		"huge output limit":   func(o *registry.Operation) { o.MaxOutputBytes = registry.MaxOutputBytes + 1 },
		"no permissions":      func(o *registry.Operation) { o.Permissions = nil },
		"unknown permission":  func(o *registry.Operation) { o.Permissions = []string{"clients:admin"} },
		"duplicate perm":      func(o *registry.Operation) { o.Permissions = []string{"objects:read", "objects:read"} },
		"read asks for write": func(o *registry.Operation) { o.Permissions = []string{registry.PermObjectsWrite} },
		"write without write": func(o *registry.Operation) { o.Effects = registry.EffectWrite },
		"no handler":          func(o *registry.Operation) { *o = spec("test.echo") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			op := echo(spec("test.echo"))
			mutate(&op)
			r := registry.NewRegistry()
			if err := r.Register(op); err == nil {
				t.Fatal("registered")
			}
			if len(r.Discover("")) != 0 {
				t.Fatal("invalid operation is discoverable")
			}
		})
	}
	scalar := registry.New(spec("test.scalar"), func(context.Context, core.Principal, string) (string, error) { return "", nil })
	if err := registry.NewRegistry().Register(scalar); err == nil {
		t.Fatal("registered an operation whose input is not an object")
	}
}

func TestRegisterRejectsCollisionsAtomically(t *testing.T) {
	r := registry.NewRegistry()
	if err := r.Register(echo(spec("test.echo"))); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(echo(spec("test.other")), echo(spec("test.echo"))); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("collision with registry: %v", err)
	}
	if err := r.Register(echo(spec("test.twin")), echo(spec("test.twin"))); err == nil {
		t.Fatal("collision within a batch")
	}
	if got := r.Discover(""); len(got) != 1 || got[0].Name != "test.echo" {
		t.Fatalf("a rejected batch left operations behind: %+v", got)
	}
}

func TestDescribeAndDiscover(t *testing.T) {
	r := registry.NewRegistry()
	var ops []registry.Operation
	for i := range registry.DiscoverLimit {
		ops = append(ops, echo(spec(fmt.Sprintf("bulk.op%02d", i))))
	}
	exp := spec("diagrams.export")
	exp.Description = "Export a diagram as SVG."
	ops = append(ops, echo(exp))
	if err := r.Register(ops...); err != nil {
		t.Fatal(err)
	}
	if got := r.Discover("export diagram"); got[0].Name != "diagrams.export" {
		t.Fatalf("discover %+v", got[0])
	}
	if got := r.Discover(""); len(got) != registry.DiscoverLimit || got[0].Name != "bulk.op00" {
		t.Fatalf("discover returned %d, first %+v", len(got), got[0])
	}
	if got := r.Discover("nothing matches this"); got == nil || len(got) != 0 {
		t.Fatalf("discover %+v", got)
	}
	d, err := r.Describe("diagrams.export")
	if err != nil {
		t.Fatal(err)
	}
	if d.Version != "1.0.0" || d.TimeoutMS != 1000 || d.MaxOutputBytes != 1024 || d.Permissions[0] != registry.PermObjectsRead ||
		d.InputSchema.Properties["text"] == nil || d.OutputSchema.Properties["actor"] == nil {
		t.Fatalf("describe %+v", d)
	}
	if _, err := r.Describe("diagrams.missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("describe missing: %v", err)
	}
}

func TestExecuteValidatesInput(t *testing.T) {
	calls := 0
	r := registry.NewRegistry()
	err := r.Register(registry.New(spec("test.echo"), func(_ context.Context, _ core.Principal, in echoIn) (echoOut, error) {
		calls++
		return echoOut{Text: in.Text}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	p := core.Principal{ID: "c1", Kind: core.KindClient}
	for _, args := range []any{nil, map[string]any{}, map[string]any{"text": 3}, map[string]any{"text": "a", "extra": 1}, []any{"a"}, "text"} {
		if _, err := r.Execute(context.Background(), p, "test.echo", args); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if calls != 0 {
		t.Fatal("handler ran with invalid input")
	}
	if _, err := r.Execute(context.Background(), p, "test.missing", nil); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	out, err := r.Execute(context.Background(), p, "test.echo", map[string]any{"text": "hi"})
	if err != nil || string(out) != `{"text":"hi","actor":""}` || calls != 1 {
		t.Fatalf("%s, %v", out, err)
	}
}

func TestExecuteBounds(t *testing.T) {
	r := registry.NewRegistry()
	slow := func(id, effects string, finish bool) registry.Operation {
		op := spec(id)
		op.Effects, op.Timeout = effects, 20*time.Millisecond
		if effects == registry.EffectWrite {
			op.Permissions = []string{registry.PermObjectsWrite}
		}
		return registry.New(op, func(ctx context.Context, p core.Principal, _ struct{}) (echoOut, error) {
			<-ctx.Done()
			if finish { // a write that committed just before its deadline
				return echoOut{Text: "stored", Actor: p.ID}, nil
			}
			return echoOut{}, ctx.Err()
		})
	}
	write := echo(spec("test.big_write"))
	write.Effects, write.Permissions = registry.EffectWrite, []string{registry.PermObjectsWrite}
	failing := registry.New(spec("test.fail"), func(context.Context, core.Principal, struct{}) (echoOut, error) {
		return echoOut{}, core.ErrForbidden
	})
	err := r.Register(echo(spec("test.echo")), write, failing, slow("test.slow_read", registry.EffectRead, false),
		slow("test.slow_write", registry.EffectWrite, false), slow("test.late_write", registry.EffectWrite, true))
	if err != nil {
		t.Fatal(err)
	}
	ctx, p := context.Background(), core.Principal{ID: "c1"}
	run := func(id string, args any) ([]byte, error) { return r.Execute(ctx, p, id, args) }

	if _, err := run("test.slow_read", nil); !errors.Is(err, registry.ErrTimeout) {
		t.Fatalf("slow read: %v", err)
	}
	if _, err := run("test.slow_write", nil); !errors.Is(err, registry.ErrTimeout) || !strings.Contains(err.Error(), "may have taken effect") {
		t.Fatalf("slow write: %v", err)
	}
	if out, err := run("test.late_write", nil); err != nil || !strings.Contains(string(out), "stored") {
		t.Fatalf("a successful write past its deadline was reported as %s, %v", out, err)
	}
	if _, err := run("test.fail", nil); !errors.Is(err, core.ErrForbidden) {
		t.Fatalf("handler error: %v", err)
	}
	if out, err := run("test.echo", map[string]any{"text": "x", "count": 990}); err != nil || len(out) > 1024 {
		t.Fatalf("within limit: %d bytes, %v", len(out), err)
	}
	if _, err := run("test.echo", map[string]any{"text": "x", "count": 1100}); !errors.Is(err, registry.ErrTooLarge) || !strings.Contains(err.Error(), "narrow") {
		t.Fatalf("large read: %v", err)
	}
	if _, err := run("test.big_write", map[string]any{"text": "x", "count": 1100}); !errors.Is(err, registry.ErrTooLarge) || !strings.Contains(err.Error(), "took effect") {
		t.Fatalf("large write: %v", err)
	}
}
