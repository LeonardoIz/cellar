package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/registry"
)

const (
	// Some clients cut a server's instructions at 2 KiB, so the skills offered there fit in it.
	maxInstructions = 2000
	maxOfferedRunes = 200
)

// offerSkills adds the names of the Global skills this client can read, and when to use each,
// to the instructions it receives on connecting.
func (s *server) offerSkills(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if err != nil {
			return res, err
		}
		var text *string
		switch r := res.(type) {
		case *mcp.InitializeResult:
			text = &r.Instructions
		case *mcp.DiscoverResult:
			text = &r.Instructions
		default:
			return res, nil
		}
		p, err := principal(req)
		if err != nil {
			return res, nil
		}
		skills, err := s.svc.Skills(ctx, p, "")
		if err != nil {
			s.log.Error("mcp skills unavailable", "err", err)
			return res, nil
		}
		*text = withSkills(instructions, skills)
		return res, nil
	}
}

func withSkills(text string, skills []core.Skill) string {
	if len(skills) == 0 {
		return text
	}
	text += "\nWhen a task matches one of these skills, read it first and follow it:"
	for i, k := range skills {
		desc := strings.Join(strings.Fields(k.Description), " ")
		if r := []rune(desc); len(r) > maxOfferedRunes {
			desc = strings.TrimSpace(string(r[:maxOfferedRunes])) + "…"
		}
		line := fmt.Sprintf("\n- %s: %s", k.Name, desc)
		rest := fmt.Sprintf("\n- %d more in skills.list", len(skills)-i)
		if utf8.RuneCountInString(text+line+rest) > maxInstructions {
			return text + rest
		}
		text += line
	}
	return text
}

type skillsIn struct {
	Project string `json:"project,omitempty" jsonschema:"project slug or ID, to include that project's own skills; empty lists only the Global ones"`
}

type skillsOut struct {
	Skills []core.Skill `json:"skills"`
}

type skillReadIn struct {
	Skill   string `json:"skill" jsonschema:"skill name or ID"`
	Project string `json:"project,omitempty" jsonschema:"project slug or ID; needed for a project's own skill"`
	Page    string `json:"page,omitempty" jsonschema:"one of the pages the skill names, or any exact heading in it; returns only that part"`
}

type skillRecordIn struct {
	Project        string `json:"project,omitempty" jsonschema:"project slug or ID for a skill of that project; empty records it in Global, which needs full access"`
	Name           string `json:"name" jsonschema:"short name agents call it by, 1 to 200 characters"`
	Description    string `json:"description" jsonschema:"what it does and when to use it, at most 1000 characters; agents choose by this text"`
	Body           string `json:"body" jsonschema:"Markdown instructions, at most 256 KiB. A level 1 heading after the start opens a reference page, which agents see by name and read only when needed"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice"`
}

type skillUpdateIn struct {
	ID               string  `json:"id" jsonschema:"skill ID from skills.list"`
	Project          string  `json:"project,omitempty" jsonschema:"project slug or ID when the skill belongs to a project"`
	ExpectedRevision int     `json:"expected_revision" jsonschema:"the current revision you read; the update fails if it changed since"`
	Name             *string `json:"name,omitempty" jsonschema:"new name; absent keeps it"`
	Description      *string `json:"description,omitempty" jsonschema:"new description; absent keeps it"`
	Body             *string `json:"body,omitempty" jsonschema:"the whole new Markdown body, pages included; absent keeps it. Read the whole current one with read or global.read"`
	IdempotencyKey   string  `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice"`
}

type skillWriteOut struct {
	ID       string `json:"id"`
	Scope    string `json:"scope"`
	Name     string `json:"name"`
	Revision int    `json:"revision"`
}

// skillOperations lets clients list, read and write skills, in Global or in a project. Core
// applies the client's access to each.
func skillOperations(svc *core.Service) []registry.Operation {
	op := func(id, desc, effects, perm string) registry.Operation {
		return registry.Operation{ID: id, Version: "1.0.0", Description: desc, Effects: effects,
			Permissions: []string{perm}, Timeout: 10 * time.Second, MaxOutputBytes: registry.MaxOutputBytes}
	}
	global := func(e core.GlobalEntry, err error) (skillWriteOut, error) {
		return skillWriteOut{e.ID, core.ScopeGlobal, e.Title, e.Revision}, err
	}
	project := func(o core.Object, err error) (skillWriteOut, error) {
		return skillWriteOut{o.ID, core.ScopeProject, o.Title, o.Revision}, err
	}
	return []registry.Operation{
		registry.New(op("skills.list", "List skills, instructions for one kind of task: name, description of when to use each, scope, ID, revision, author. Global ones, plus a project's own.", registry.EffectRead, registry.PermObjectsRead),
			func(ctx context.Context, p core.Principal, in skillsIn) (skillsOut, error) {
				list, err := svc.Skills(ctx, p, in.Project)
				return skillsOut{list}, err
			}),
		registry.New(op("skills.read", "Read a skill by name before a task that matches it: its instructions and the names of its reference pages, or one page.", registry.EffectRead, registry.PermObjectsRead),
			func(ctx context.Context, p core.Principal, in skillReadIn) (core.SkillContent, error) {
				return svc.ReadSkill(ctx, p, in.Project, in.Skill, in.Page)
			}),
		registry.New(op("skills.record", "Record a skill in a project or in Global: name, when to use it and Markdown instructions. Global needs full access. Returns {id, scope, name, revision}.", registry.EffectWrite, registry.PermObjectsWrite),
			func(ctx context.Context, p core.Principal, in skillRecordIn) (skillWriteOut, error) {
				if in.Project == "" {
					return global(svc.CreateGlobal(ctx, p, in.IdempotencyKey,
						core.GlobalDraft{Kind: core.GlobalSkill, Title: in.Name, Description: in.Description, Body: in.Body}))
				}
				return project(svc.CreateObject(ctx, p, in.Project, in.IdempotencyKey, core.Draft{Type: core.TypeSkill,
					Title: in.Name, Body: in.Body, Fields: map[string]string{core.FieldDescription: in.Description}}))
			}),
		registry.New(op("skills.update", "Revise a skill at expected_revision; attributes left out are kept. Remove a Global one with global.remove. Returns {id, scope, name, revision}.", registry.EffectWrite, registry.PermObjectsWrite),
			func(ctx context.Context, p core.Principal, in skillUpdateIn) (skillWriteOut, error) {
				if in.ExpectedRevision < 1 {
					return skillWriteOut{}, fmt.Errorf("%w: expected_revision is required", core.ErrInvalid)
				}
				set := func(dst, v *string) {
					if v != nil {
						*dst = *v
					}
				}
				if in.Project == "" {
					cur, err := atRevision(in.ExpectedRevision, func(rev int) (core.GlobalEntry, int, string, error) {
						e, err := svc.GetGlobal(ctx, p, in.ID, rev)
						return e, e.Revision, e.Author.Name, err
					})
					if err != nil {
						return skillWriteOut{}, err
					}
					if cur.Kind != core.GlobalSkill {
						return skillWriteOut{}, fmt.Errorf("%w: this entry is a %s, not a skill", core.ErrInvalid, cur.Kind)
					}
					d := core.GlobalDraft{Title: cur.Title, Description: cur.Description, Body: cur.Body}
					set(&d.Title, in.Name)
					set(&d.Description, in.Description)
					set(&d.Body, in.Body)
					return global(svc.UpdateGlobal(ctx, p, in.ID, in.IdempotencyKey, in.ExpectedRevision, d))
				}
				cur, err := atRevision(in.ExpectedRevision, func(rev int) (core.Object, int, string, error) {
					o, err := svc.GetObject(ctx, p, in.Project, in.ID, rev)
					return o, o.Revision, o.Author.Name, err
				})
				if err != nil {
					return skillWriteOut{}, err
				}
				if cur.Type != core.TypeSkill {
					return skillWriteOut{}, fmt.Errorf("%w: this object is a %s, not a skill", core.ErrInvalid, cur.Type)
				}
				desc := cur.Fields[core.FieldDescription]
				d := core.Draft{Title: cur.Title, Body: cur.Body}
				set(&d.Title, in.Name)
				set(&desc, in.Description)
				set(&d.Body, in.Body)
				d.Fields = map[string]string{core.FieldDescription: desc}
				for _, r := range cur.References {
					d.References = append(d.References, core.RefInput{ObjectID: r.ObjectID, Revision: r.CitedRevision, Section: r.Section})
				}
				for _, a := range cur.Artifacts {
					d.Artifacts = append(d.Artifacts, core.ArtifactRefInput{ArtifactID: a.ArtifactID, Revision: a.CitedRevision})
				}
				return project(svc.UpdateObject(ctx, p, in.Project, in.ID, in.IdempotencyKey, in.ExpectedRevision, d))
			}),
	}
}

// atRevision reads revision expected, so that a retry builds the draft it built the first time,
// or reports a conflict when there is no such revision yet.
func atRevision[T any](expected int, get func(rev int) (T, int, string, error)) (T, error) {
	cur, rev, author, err := get(0)
	if err == nil && rev < expected {
		return cur, core.RevisionConflict(expected, rev, author)
	}
	if err == nil && rev > expected {
		cur, _, _, err = get(expected)
	}
	return cur, err
}
