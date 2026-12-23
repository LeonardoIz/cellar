package mcpserver

import (
	"context"
	"fmt"
	"time"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/documents"
	"github.com/LeonardoIz/cellar/internal/registry"
)

type projectIn struct {
	Project string `json:"project" jsonschema:"project slug or ID"`
}

type projectCreateIn struct {
	Slug string `json:"slug" jsonschema:"1 to 64 lowercase letters, digits and inner hyphens"`
	Name string `json:"name" jsonschema:"1 to 200 characters"`
}

type projectUpdateIn struct {
	Project string `json:"project" jsonschema:"project slug or ID"`
	Slug    string `json:"slug" jsonschema:"the whole new slug; pass the current one to keep it"`
	Name    string `json:"name" jsonschema:"the whole new name; pass the current one to keep it"`
}

type projectDeleteIn struct {
	Project string `json:"project" jsonschema:"project slug or ID"`
	Confirm string `json:"confirm" jsonschema:"the project's exact current slug, to confirm that everything in it goes to the trash"`
}

type deletedOut struct {
	DeletedID string `json:"deleted_id"`
}

type objectDeleteIn struct {
	Project          string `json:"project" jsonschema:"project slug or ID"`
	ObjectID         string `json:"object_id" jsonschema:"object ID"`
	ExpectedRevision int    `json:"expected_revision" jsonschema:"the current revision; fails if it changed since"`
	IdempotencyKey   string `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result"`
}

type restoreRevisionIn struct {
	Project          string `json:"project" jsonschema:"project slug or ID"`
	ObjectID         string `json:"object_id" jsonschema:"object ID"`
	ExpectedRevision int    `json:"expected_revision" jsonschema:"the current revision; fails if it changed since"`
	Revision         int    `json:"revision" jsonschema:"the earlier revision to bring back, from revisions.list"`
	IdempotencyKey   string `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result"`
}

type globalRestoreRevisionIn struct {
	EntryID          string `json:"entry_id" jsonschema:"global memory entry ID from global.list"`
	ExpectedRevision int    `json:"expected_revision" jsonschema:"the current revision you read; the change fails if it changed since"`
	Revision         int    `json:"revision" jsonschema:"the earlier revision to bring back, from global.revisions"`
	IdempotencyKey   string `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice"`
}

type objectDeletedOut struct {
	ObjectID string `json:"object_id"`
	Revision int    `json:"revision"` // the one that removes it
	CitedBy  int    `json:"cited_by"` // entries that still cite it
}

type trashOut struct {
	Items []core.TrashItem `json:"items"`
}

type trashIn struct {
	ID string `json:"id" jsonschema:"ID of the project or artifact, from trash.list"`
}

type restoredOut struct {
	RestoredID string `json:"restored_id"`
}

type logIn struct {
	Project string `json:"project,omitempty" jsonschema:"project slug or ID; empty lists every project, deleted ones included"`
	Before  int64  `json:"before,omitempty" jsonschema:"only changes with a lower ID; pass the last ID of the previous page"`
	Limit   int    `json:"limit,omitempty" jsonschema:"1 to 50, default 20"`
}

type logOut struct {
	Changes []core.LogEntry `json:"changes"`
}

type revertIn struct {
	ID int64 `json:"id" jsonschema:"change ID from log.list with revertible true"`
}

type revertedOut struct {
	RevertedID int64 `json:"reverted_id"`
}

type listObjectsIn struct {
	Project string `json:"project" jsonschema:"project slug or ID"`
	Type    string `json:"type,omitempty" jsonschema:"document, finding, decision or handoff; empty lists all"`
	After   string `json:"after,omitempty" jsonschema:"object ID to continue after; pass next_after from the previous page"`
	Limit   int    `json:"limit,omitempty" jsonschema:"1 to 200, default 50"`
}

type recordIn struct {
	Project        string                  `json:"project" jsonschema:"project slug or ID"`
	Title          string                  `json:"title" jsonschema:"the statement itself, 1 to 200 characters"`
	Body           string                  `json:"body,omitempty" jsonschema:"optional Markdown detail, at most 256 KiB"`
	References     []core.RefInput         `json:"references,omitempty" jsonschema:"evidence, of this project or another: object_id, revision (0 or absent pins the current one) and optional section heading; at most 50"`
	Artifacts      []core.ArtifactRefInput `json:"artifacts,omitempty" jsonschema:"files of this project to cite: artifact_id and revision (0 or absent pins the current one); at most 50"`
	IdempotencyKey string                  `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice; at most 200 printable ASCII characters"`
}

type handoffIn struct {
	Project        string                  `json:"project" jsonschema:"project slug or ID"`
	Objective      string                  `json:"objective" jsonschema:"what the task is for, 1 to 200 characters"`
	NextAction     string                  `json:"next_action" jsonschema:"the next concrete step"`
	Progress       string                  `json:"progress,omitempty" jsonschema:"what is already done"`
	Body           string                  `json:"body,omitempty" jsonschema:"optional Markdown detail"`
	References     []core.RefInput         `json:"references,omitempty" jsonschema:"evidence, of this project or another: object_id, revision (0 or absent pins the current one) and optional section heading; at most 50"`
	Artifacts      []core.ArtifactRefInput `json:"artifacts,omitempty" jsonschema:"files of this project to cite: artifact_id and revision (0 or absent pins the current one); at most 50"`
	IdempotencyKey string                  `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice"`
}

type globalListIn struct {
	Kind           string `json:"kind,omitempty" jsonschema:"context, decision, finding or skill; empty lists all"`
	IncludeRemoved bool   `json:"include_removed,omitempty" jsonschema:"also list removed entries; ignored without full access"`
	After          string `json:"after,omitempty" jsonschema:"entry ID to continue after; pass next_after from the previous page"`
	Limit          int    `json:"limit,omitempty" jsonschema:"1 to 50, default 20"`
}

type globalListOut struct {
	Entries []core.GlobalChange `json:"entries"`
	// NextAfter is set when more entries remain.
	NextAfter string `json:"next_after,omitempty"`
}

type globalReadIn struct {
	EntryID  string `json:"entry_id" jsonschema:"global memory entry ID from global.list"`
	Revision int    `json:"revision,omitempty" jsonschema:"revision number; 0 or absent means current"`
}

type globalEntryIn struct {
	EntryID string `json:"entry_id" jsonschema:"global memory entry ID from global.list"`
}

type globalRevisionsOut struct {
	Revisions []core.GlobalChange `json:"revisions"`
}

type globalChangeIn struct {
	EntryID          string `json:"entry_id" jsonschema:"global memory entry ID from global.list"`
	ExpectedRevision int    `json:"expected_revision" jsonschema:"the current revision you read; the change fails if it changed since"`
	IdempotencyKey   string `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice"`
}

type globalRecordIn struct {
	Kind           string `json:"kind" jsonschema:"context (standing instructions and background), decision or finding; skills use skills.record"`
	Title          string `json:"title" jsonschema:"1 to 200 characters"`
	Body           string `json:"body,omitempty" jsonschema:"Markdown, at most 256 KiB"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice"`
}

type globalUpdateIn struct {
	EntryID          string `json:"entry_id" jsonschema:"global memory entry ID from global.list"`
	ExpectedRevision int    `json:"expected_revision" jsonschema:"the current revision you read; the update fails if it changed since"`
	Title            string `json:"title" jsonschema:"the whole new title"`
	Body             string `json:"body" jsonschema:"the whole new Markdown body, at most 256 KiB; it replaces the old one"`
	IdempotencyKey   string `json:"idempotency_key,omitempty" jsonschema:"retrying with the same key returns the original result instead of writing twice"`
}

const (
	globalDefaultLimit = 20
	globalMaxLimit     = 50
)

type projectsOut struct {
	Projects []core.Project `json:"projects"`
}

type objectsOut struct {
	Objects []core.Change `json:"objects"`
	// NextAfter is set when more objects remain.
	NextAfter string `json:"next_after,omitempty"`
}

type citationsIn struct {
	Project    string `json:"project" jsonschema:"project slug or ID of the object or artifact"`
	ObjectID   string `json:"object_id,omitempty" jsonschema:"object ID; give this or artifact_id"`
	ArtifactID string `json:"artifact_id,omitempty" jsonschema:"artifact ID; give this or object_id"`
	After      string `json:"after,omitempty" jsonschema:"object ID to continue after; pass next_after from the previous page"`
	Limit      int    `json:"limit,omitempty" jsonschema:"1 to 200, default 50"`
}

type citationsOut struct {
	Citations []core.Citation `json:"citations"`
	// NextAfter is set when more citations remain.
	NextAfter string `json:"next_after,omitempty"`
}

type outdatedIn struct {
	Project string `json:"project" jsonschema:"project slug or ID"`
	After   string `json:"after,omitempty" jsonschema:"pass next_after from the previous page"`
	Limit   int    `json:"limit,omitempty" jsonschema:"1 to 200, default 50"`
}

type outdatedOut struct {
	Citations []core.OutdatedCitation `json:"citations"`
	// NextAfter is set when more citations remain.
	NextAfter string `json:"next_after,omitempty"`
}

// catalog is the content module: the operations clients run through execute.
// Core lets a client with full access do what the owner does here. Connections, sign-in,
// semantic search, private notes and emptying the trash are deliberately absent: they stay the owner's.
func catalog(svc *core.Service) []registry.Operation {
	const timeout, limit = 10 * time.Second, registry.MaxOutputBytes
	read := func(id, desc string, perms ...string) registry.Operation {
		return registry.Operation{ID: id, Version: "1.0.0", Description: desc, Effects: registry.EffectRead,
			Permissions: perms, Timeout: timeout, MaxOutputBytes: limit}
	}
	write := func(id, desc string) registry.Operation {
		return registry.Operation{ID: id, Version: "1.0.0", Description: desc, Effects: registry.EffectWrite,
			Permissions: []string{registry.PermObjectsWrite}, Timeout: timeout, MaxOutputBytes: limit}
	}
	globalWrite := func(id, desc string) registry.Operation {
		op := write(id, desc)
		op.Permissions = []string{registry.PermGlobalWrite}
		return op
	}
	projectWrite := func(id, desc string) registry.Operation {
		op := write(id, desc)
		op.Permissions = []string{registry.PermProjectsWrite}
		return op
	}
	record := func(typ string) func(context.Context, core.Principal, recordIn) (core.Object, error) {
		return func(ctx context.Context, p core.Principal, in recordIn) (core.Object, error) {
			return svc.CreateObject(ctx, p, in.Project, in.IdempotencyKey,
				core.Draft{Type: typ, Title: in.Title, Body: in.Body, References: in.References, Artifacts: in.Artifacts})
		}
	}
	return []registry.Operation{
		registry.New(read("projects.list", "List the projects this identity can access: {projects: [{id, slug, name, created_at}]}.", registry.PermProjectsRead),
			func(ctx context.Context, p core.Principal, _ struct{}) (projectsOut, error) {
				ps, err := svc.ListProjects(ctx, p)
				return projectsOut{ps}, err
			}),
		registry.New(projectWrite("projects.create", "Create a project. Needs full access. Returns {id, slug, name, created_at}."),
			func(ctx context.Context, p core.Principal, in projectCreateIn) (core.Project, error) {
				return svc.CreateProject(ctx, p, in.Slug, in.Name)
			}),
		registry.New(projectWrite("projects.update", "Change a project's slug and name. Its ID and content stay; the old slug stops resolving. Needs full access."),
			func(ctx context.Context, p core.Principal, in projectUpdateIn) (core.Project, error) {
				return svc.UpdateProject(ctx, p, in.Project, in.Slug, in.Name)
			}),
		registry.New(projectWrite("projects.delete", "Move a project to the trash with everything in it, the owner's private notes included. trash.restore brings it back for 30 days. Only when the user asked for it. Needs full access."),
			func(ctx context.Context, p core.Principal, in projectDeleteIn) (deletedOut, error) {
				project, err := svc.GetProject(ctx, p, in.Project)
				if err != nil {
					return deletedOut{}, err
				}
				if in.Confirm != project.Slug {
					return deletedOut{}, fmt.Errorf("%w: confirm must be the project's slug", core.ErrInvalid)
				}
				return deletedOut{project.ID}, svc.DeleteProject(ctx, p, project.ID)
			}),
		registry.New(read("trash.list", "List deleted projects, artifacts, objects and global entries with who deleted them and when they expire; each can be restored until then. Needs full access.", registry.PermProjectsRead),
			func(ctx context.Context, p core.Principal, _ struct{}) (trashOut, error) {
				list, err := svc.Trash(ctx, p)
				return trashOut{list}, err
			}),
		registry.New(projectWrite("trash.restore", "Bring a project, an artifact, an object or a global entry back from the trash by ID as it was, with its history. Needs full access."),
			func(ctx context.Context, p core.Principal, in trashIn) (restoredOut, error) {
				return restoredOut{in.ID}, svc.Restore(ctx, p, in.ID)
			}),
		registry.New(read("log.list", "List project renames, artifact page changes, deletions and restorations, newest first, with author and the values before and after. Needs full access.", registry.PermProjectsRead),
			func(ctx context.Context, p core.Principal, in logIn) (logOut, error) {
				if in.Limit == 0 {
					in.Limit = globalDefaultLimit
				}
				if in.Limit < 1 || in.Limit > globalMaxLimit {
					return logOut{}, fmt.Errorf("%w: limit must be 1 to %d", core.ErrInvalid, globalMaxLimit)
				}
				list, err := svc.Log(ctx, p, in.Project, in.Before, in.Limit)
				return logOut{list}, err
			}),
		registry.New(projectWrite("log.revert", "Undo one project rename, artifact page change or deletion from log.list, unless it has changed since. Needs full access."),
			func(ctx context.Context, p core.Principal, in revertIn) (revertedOut, error) {
				return revertedOut{in.ID}, svc.Revert(ctx, p, in.ID)
			}),
		registry.New(read("objects.list", "List a project's current objects (documents, findings, decisions, handoffs): ID, type, revision, title, author, in pages, for read and references. closed: finished handoff. historical: superseded.", registry.PermObjectsRead),
			func(ctx context.Context, p core.Principal, in listObjectsIn) (objectsOut, error) {
				list, next, err := documents.ListPage(ctx, svc, p, in.Project, core.ListOptions{Type: in.Type, After: in.After, Limit: in.Limit})
				return objectsOut{list, next}, err
			}),
		registry.New(read("citations.list", "List the entries whose current revision cites an object or an artifact, in pages. project_id and project_slug name another project; outdated says it changed since.", registry.PermObjectsRead),
			func(ctx context.Context, p core.Principal, in citationsIn) (citationsOut, error) {
				if (in.ObjectID == "") == (in.ArtifactID == "") {
					return citationsOut{}, fmt.Errorf("%w: give object_id or artifact_id, not both", core.ErrInvalid)
				}
				cited, id := documents.Citations, in.ObjectID
				if in.ArtifactID != "" {
					cited, id = documents.ArtifactCitations, in.ArtifactID
				}
				list, next, err := cited(ctx, svc, p, in.Project, id, in.After, in.Limit)
				return citationsOut{list, next}, err
			}),
		registry.New(read("citations.outdated", "List a project's references to an older revision than the target's current one, in pages. Fix one with memory.update or documents.update references. section_missing: the section is gone.", registry.PermObjectsRead),
			func(ctx context.Context, p core.Principal, in outdatedIn) (outdatedOut, error) {
				list, next, err := documents.OutdatedCitations(ctx, svc, p, in.Project, in.After, in.Limit)
				return outdatedOut{list, next}, err
			}),
		registry.New(write("objects.restore_revision", "Save an earlier revision of an object again as a new one, references and marks included. For an object in the trash use trash.restore."),
			func(ctx context.Context, p core.Principal, in restoreRevisionIn) (core.Object, error) {
				return svc.RestoreRevision(ctx, p, in.Project, in.ObjectID, in.IdempotencyKey, in.ExpectedRevision, in.Revision)
			}),
		registry.New(write("objects.delete", "Move an object at expected_revision to the trash, where trash.restore brings it back for 30 days. Only when the user asked for it. Needs full access."),
			func(ctx context.Context, p core.Principal, in objectDeleteIn) (objectDeletedOut, error) {
				o, err := svc.DeleteObject(ctx, p, in.Project, in.ObjectID, in.IdempotencyKey, in.ExpectedRevision)
				return objectDeletedOut{o.ID, o.Revision, o.CitedBy}, err
			}),
		registry.New(read("global.list", "List the owner's global memory (context, decisions, findings, skills) independent of projects: entry ID, kind, revision, title, author. Needs access to it. Pages of at most 50.", registry.PermGlobalRead),
			func(ctx context.Context, p core.Principal, in globalListIn) (globalListOut, error) {
				if in.Limit == 0 {
					in.Limit = globalDefaultLimit
				}
				if in.Limit < 1 || in.Limit > globalMaxLimit {
					return globalListOut{}, fmt.Errorf("%w: limit must be 1 to %d", core.ErrInvalid, globalMaxLimit)
				}
				// One extra row tells whether another page exists.
				list, err := svc.ListGlobal(ctx, p, in.Kind, in.IncludeRemoved, in.After, in.Limit+1)
				out := globalListOut{Entries: list}
				if len(list) > in.Limit {
					out.Entries = list[:in.Limit]
					out.NextAfter = out.Entries[in.Limit-1].EntryID
				}
				return out, err
			}),
		registry.New(read("global.read", "Read one global memory entry at its current or a given revision: {id, kind, revision, current_revision, title, body, author, created_at}. Needs access to it.", registry.PermGlobalRead),
			func(ctx context.Context, p core.Principal, in globalReadIn) (core.GlobalEntry, error) {
				if in.Revision < 0 {
					return core.GlobalEntry{}, fmt.Errorf("%w: revision must not be negative", core.ErrInvalid)
				}
				return svc.GetGlobal(ctx, p, in.EntryID, in.Revision)
			}),
		registry.New(globalWrite("global.record", "Record an entry in the owner's global memory, which guides every agent in every project. Needs full access. Returns the entry at revision 1."),
			func(ctx context.Context, p core.Principal, in globalRecordIn) (core.GlobalEntry, error) {
				return svc.CreateGlobal(ctx, p, in.IdempotencyKey, core.GlobalDraft{Kind: in.Kind, Title: in.Title, Body: in.Body})
			}),
		registry.New(globalWrite("global.update", "Replace the title and body of a global memory entry at expected_revision; read it first. Skills change through skills.update. Needs full access. Returns the new revision."),
			func(ctx context.Context, p core.Principal, in globalUpdateIn) (core.GlobalEntry, error) {
				return svc.UpdateGlobal(ctx, p, in.EntryID, in.IdempotencyKey, in.ExpectedRevision, core.GlobalDraft{Title: in.Title, Body: in.Body})
			}),
		registry.New(globalWrite("global.remove", "Move a global memory entry at expected_revision to the trash, where it can be restored for 30 days. Only when the user asked for it. Needs full access."),
			func(ctx context.Context, p core.Principal, in globalChangeIn) (core.GlobalEntry, error) {
				return svc.RemoveGlobal(ctx, p, in.EntryID, in.IdempotencyKey, in.ExpectedRevision)
			}),
		registry.New(globalWrite("global.restore", "Bring back a removed global memory entry at expected_revision; find it with global.list include_removed. Needs full access. Returns the new revision."),
			func(ctx context.Context, p core.Principal, in globalChangeIn) (core.GlobalEntry, error) {
				return svc.RestoreGlobal(ctx, p, in.EntryID, in.IdempotencyKey, in.ExpectedRevision)
			}),
		registry.New(globalWrite("global.restore_revision", "Save an earlier revision of a global memory entry again as a new one. A removed entry needs global.restore first. Needs full access."),
			func(ctx context.Context, p core.Principal, in globalRestoreRevisionIn) (core.GlobalEntry, error) {
				return svc.RestoreGlobalRevision(ctx, p, in.EntryID, in.IdempotencyKey, in.ExpectedRevision, in.Revision)
			}),
		registry.New(read("global.revisions", "List a global memory entry's revisions, oldest first, without bodies: revision, action, title, author, time. Read one with global.read. Needs full access.", registry.PermGlobalRead),
			func(ctx context.Context, p core.Principal, in globalEntryIn) (globalRevisionsOut, error) {
				list, err := svc.GlobalRevisions(ctx, p, in.EntryID)
				return globalRevisionsOut{list}, err
			}),
		registry.New(write("findings.record", "Record a finding (something established) citing pinned evidence. Returns the stored object at revision 1."),
			record(core.TypeFinding)),
		registry.New(write("decisions.record", "Record a decision and its reason citing pinned evidence. Returns the stored object at revision 1."),
			record(core.TypeDecision)),
		registry.New(write("handoffs.record", "Leave a handoff for the next agent: objective, progress, next action and pinned references. Close it with memory.update once its work is done. Returns the stored object at revision 1."),
			func(ctx context.Context, p core.Principal, in handoffIn) (core.Object, error) {
				fields := map[string]string{"next_action": in.NextAction}
				if in.Progress != "" {
					fields["progress"] = in.Progress
				}
				return svc.CreateObject(ctx, p, in.Project, in.IdempotencyKey, core.Draft{Type: core.TypeHandoff,
					Title: in.Objective, Body: in.Body, Fields: fields, References: in.References, Artifacts: in.Artifacts})
			}),
	}
}
