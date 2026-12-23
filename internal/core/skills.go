package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// FieldDescription says when to use a skill. A skill holds instructions for one kind of
// task: agents see its name and description, and read its body only when a task matches.
const FieldDescription = "description"

const maxDescriptionRunes = 1000

// Where a skill applies: every project, or the one that holds it.
const (
	ScopeGlobal  = "global"
	ScopeProject = "project"
)

// Skill names a skill at its current revision.
type Skill struct {
	ID          string    `json:"id"`
	Scope       string    `json:"scope"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Revision    int       `json:"revision"`
	Author      Author    `json:"author"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// SkillContent is what a reader gets of a skill: its instructions, or one page of it. Pages
// names the reference pages, each opened by a level 1 heading after the start of the body.
type SkillContent struct {
	Skill
	Pages   []string `json:"pages,omitempty"`
	Page    string   `json:"page,omitempty"`
	Content string   `json:"content"`
}

func validDescription(d string) error {
	if strings.TrimSpace(d) == "" || utf8.RuneCountInString(d) > maxDescriptionRunes || !utf8.ValidString(d) {
		return fmt.Errorf("%w: a skill needs a description of when to use it, at most %d characters", ErrInvalid, maxDescriptionRunes)
	}
	return nil
}

// Skills lists the skills of a project, if one is given, and then those of Global, each by
// name. Global ones are left out for a client without access to it.
func (s *Service) Skills(ctx context.Context, actor Principal, projectRef string) ([]Skill, error) {
	own := []Skill{}
	if projectRef != "" {
		objs, err := s.ListObjects(ctx, actor, projectRef, TypeSkill, false)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			own = append(own, Skill{o.ObjectID, ScopeProject, o.Title, o.Description, o.Revision, o.Author, o.CreatedAt})
		}
	}
	entries, err := s.ListGlobal(ctx, actor, GlobalSkill, false, "", 0)
	if err != nil && !errors.Is(err, ErrNoGlobalAccess) {
		return nil, err
	}
	var global []Skill
	for _, e := range entries {
		global = append(global, Skill{e.EntryID, ScopeGlobal, e.Title, e.Description, e.Revision, e.Author, e.CreatedAt})
	}
	byName := func(a, b Skill) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) }
	slices.SortStableFunc(own, byName)
	slices.SortStableFunc(global, byName)
	return append(own, global...), nil
}

// ReadSkill returns the instructions of the skill that ref names, by name or ID, or only the
// text under the heading page. A project's skill comes before a Global one of the same name.
func (s *Service) ReadSkill(ctx context.Context, actor Principal, projectRef, ref, page string) (SkillContent, error) {
	all, err := s.Skills(ctx, actor, projectRef)
	if err != nil {
		return SkillContent{}, err
	}
	ref = strings.TrimSpace(ref)
	i := slices.IndexFunc(all, func(k Skill) bool { return k.ID == ref })
	if i < 0 {
		same := func(k Skill) bool { return strings.EqualFold(k.Name, ref) }
		if i = slices.IndexFunc(all, same); i < 0 {
			return SkillContent{}, fmt.Errorf("%w: skill %q; see skills.list", ErrNotFound, ref)
		}
		if slices.ContainsFunc(all[i+1:], func(k Skill) bool { return same(k) && k.Scope == all[i].Scope }) {
			return SkillContent{}, fmt.Errorf("%w: several skills are named %q, read one by ID", ErrInvalid, ref)
		}
	}
	out := SkillContent{Skill: all[i]}
	var body string
	if out.Scope == ScopeGlobal {
		e, err := s.GetGlobal(ctx, actor, out.ID, out.Revision)
		if err != nil {
			return SkillContent{}, err
		}
		body = e.Body
	} else {
		o, err := s.GetObject(ctx, actor, projectRef, out.ID, out.Revision)
		if err != nil {
			return SkillContent{}, err
		}
		body = o.Body
	}
	out.Content, out.Pages = skillPages(body)
	if page != "" {
		content, ok := section(body, page)
		if !ok {
			return SkillContent{}, fmt.Errorf("%w: page %q in skill %q", ErrNotFound, page, out.Name)
		}
		out.Page, out.Content = page, content
	}
	return out, nil
}

// skillPages splits a body into the instructions and the names of the pages after them. A
// level 1 heading opens a page, unless it is the first thing in the body: that one is a title.
func skillPages(body string) (string, []string) {
	var pages []string
	main, fence, started := len(body), "", false
	at := 0
	for line := range strings.Lines(body) {
		t := strings.TrimSpace(line)
		switch {
		case fence != "":
			if strings.HasPrefix(t, fence) {
				fence = ""
			}
		case strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~"):
			fence = t[:3]
		default:
			if l, text := heading(t); l == 1 && started {
				if len(pages) == 0 {
					main = at
				}
				pages = append(pages, text)
			}
		}
		started = started || t != ""
		at += len(line)
	}
	return strings.TrimSpace(body[:main]), pages
}
