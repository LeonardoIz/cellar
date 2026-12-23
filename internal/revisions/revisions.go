// Package revisions is an internal module that lists an object's revision history
// and undoes its last change through the operation registry. It works through core, so the
// caller's access and note visibility apply on every call.
package revisions

import (
	"context"
	"fmt"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/registry"
)

const (
	DefaultLimit = 10
	MaxLimit     = 20
)

type listIn struct {
	Project        string `json:"project" jsonschema:"project slug or ID"`
	ObjectID       string `json:"object_id" jsonschema:"object ID"`
	BeforeRevision int    `json:"before_revision,omitempty" jsonschema:"return only revisions numbered below this one; 0 or absent starts at the newest. Pass next_before_revision to continue"`
	Limit          int    `json:"limit,omitempty" jsonschema:"1 to 20, default 10"`
}

type listOut struct {
	Revisions []core.Change `json:"revisions"`
	// NextBeforeRevision is set when older revisions remain.
	NextBeforeRevision int `json:"next_before_revision,omitempty"`
}

type undoIn struct {
	Project          string `json:"project" jsonschema:"project slug or ID"`
	ObjectID         string `json:"object_id" jsonschema:"object ID"`
	ExpectedRevision int    `json:"expected_revision" jsonschema:"the current revision, which is the one undone; fails if it changed since"`
	IdempotencyKey   string `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of undoing twice"`
}

// Operations returns the module's operations for registry.Register.
func Operations(svc *core.Service) []registry.Operation {
	return []registry.Operation{
		registry.New(registry.Operation{ID: "revisions.list", Version: "1.0.0", Effects: registry.EffectRead,
			Description: "List one object's revision history newest first: revision, action, author, title and time, without bodies. Pages of at most 20; pass next_before_revision as before_revision for older ones.",
			Permissions: []string{registry.PermObjectsRead}, Timeout: 10 * time.Second, MaxOutputBytes: 64 << 10},
			func(ctx context.Context, p core.Principal, in listIn) (listOut, error) {
				return list(ctx, svc, p, in)
			}),
		registry.New(registry.Operation{ID: "revisions.undo", Version: "1.0.0", Effects: registry.EffectWrite,
			Description: "Undo an object's current revision by adding one with the content before it. To delete an object use objects.delete; undoing a deletion restores it. Needs full access.",
			Permissions: []string{registry.PermObjectsWrite}, Timeout: 10 * time.Second, MaxOutputBytes: registry.MaxOutputBytes},
			func(ctx context.Context, p core.Principal, in undoIn) (core.Object, error) {
				return svc.UndoObject(ctx, p, in.Project, in.ObjectID, in.IdempotencyKey, in.ExpectedRevision)
			}),
	}
}

func list(ctx context.Context, svc *core.Service, p core.Principal, in listIn) (listOut, error) {
	if in.Limit == 0 {
		in.Limit = DefaultLimit
	}
	switch {
	case in.ObjectID == "":
		return listOut{}, fmt.Errorf("%w: object_id is required", core.ErrInvalid)
	case in.Limit < 1 || in.Limit > MaxLimit:
		return listOut{}, fmt.Errorf("%w: limit must be 1 to %d", core.ErrInvalid, MaxLimit)
	case in.BeforeRevision < 0:
		return listOut{}, fmt.Errorf("%w: before_revision must not be negative", core.ErrInvalid)
	}
	// One extra row tells whether an older page exists.
	revs, err := svc.RevisionsBefore(ctx, p, in.Project, in.ObjectID, in.BeforeRevision, in.Limit+1)
	if err != nil {
		return listOut{}, err
	}
	out := listOut{Revisions: revs}
	if len(revs) > in.Limit {
		out.Revisions = revs[:in.Limit]
		out.NextBeforeRevision = out.Revisions[in.Limit-1].Revision
	}
	return out, nil
}
