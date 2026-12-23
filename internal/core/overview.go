package core

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Overview bounds. Edges are capped separately because every object may cite up to
// maxReferences others and a canvas may also show artifacts.
const (
	OverviewDefaultLimit = 200
	OverviewMaxLimit     = 500
	overviewMaxEdges     = 2000
)

// OverviewNode is the current revision of an unremoved object, an artifact, or an
// unremoved global memory entry. It carries no body, fields or digest.
type OverviewNode struct {
	Kind      string `json:"kind"` // object, artifact or global
	ID        string `json:"id"`
	ProjectID string `json:"project_id,omitempty"` // empty for global memory
	Type      string `json:"type,omitempty"`       // object type or global kind; empty for artifacts
	Format    string `json:"format,omitempty"`     // objects: markdown or canvas
	MediaType string `json:"media_type,omitempty"` // artifacts: declared media type
	Title     string `json:"title"`                // artifacts: filename
	Closed    bool   `json:"closed,omitempty"`     // a finished handoff
	// Historical marks a superseded entry.
	Historical bool      `json:"historical,omitempty"`
	Revision   int       `json:"revision"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// OverviewEdge is a stored link from an object's current revision to another returned
// node: a reference (including canvas cards and cited artifacts) or a canvas image of an artifact.
type OverviewEdge struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Kind     string `json:"kind"` // reference or image
	Revision int    `json:"revision"`
	Section  string `json:"section,omitempty"`
	Outdated bool   `json:"outdated"` // the cited revision is older than the target's current one
}

// Overview is the bounded workspace graph for the owner's home view.
type Overview struct {
	ProjectID      string         `json:"project_id,omitempty"`
	Limit          int            `json:"limit"`
	Truncated      bool           `json:"truncated"`
	EdgesTruncated bool           `json:"edges_truncated"`
	Nodes          []OverviewNode `json:"nodes"`
	Edges          []OverviewEdge `json:"edges"`
}

// Overview returns the limit most recently changed nodes, newest first, and the edges
// among them. With projectRef it covers that project only, without global memory.
// Owner only, so private notes are included.
// shortcut: sorts every current revision in SQL, add an updated_at index once workspaces hold ~100k items.
func (s *Service) Overview(ctx context.Context, actor Principal, projectRef string, limit int) (Overview, error) {
	if !actor.IsOwner() {
		return Overview{}, ErrForbidden
	}
	if limit == 0 {
		limit = OverviewDefaultLimit
	}
	if limit < 1 || limit > OverviewMaxLimit {
		return Overview{}, fmt.Errorf("%w: limit must be 1-%d", ErrInvalid, OverviewMaxLimit)
	}
	ov := Overview{Limit: limit, Nodes: []OverviewNode{}, Edges: []OverviewEdge{}}
	if projectRef != "" {
		p, err := s.GetProject(ctx, actor, projectRef)
		if err != nil {
			return Overview{}, err
		}
		ov.ProjectID = p.ID
	}
	rows, err := s.db.Read.QueryContext(ctx, `
		SELECT 'object', o.id, o.project_id, o.type, `+formatColumn+`, '', r.title, o.current_revision, r.created_at, `+closedColumn+`, `+historicalColumn+`
		FROM objects o JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision
		WHERE r.removed = 0 AND (?1 = '' OR o.project_id = ?1) AND `+inLiveProject+`
		UNION ALL
		SELECT 'artifact', a.id, a.project_id, '', '', r.declared_media_type, r.filename, a.current_revision, r.created_at, 0, 0
		FROM artifacts a JOIN artifact_revisions r ON r.artifact_id = a.id AND r.revision = a.current_revision
		JOIN projects j ON j.id = a.project_id AND j.trashed_at IS NULL
		WHERE a.trashed_at IS NULL AND (?1 = '' OR a.project_id = ?1)
		UNION ALL
		SELECT 'global', e.id, '', e.kind, '', '', r.title, e.current_revision, r.created_at, 0, 0
		FROM global_entries e JOIN global_revisions r ON r.entry_id = e.id AND r.revision = e.current_revision
		WHERE r.removed = 0 AND ?1 = ''
		ORDER BY 9 DESC, 1, 2 LIMIT ?2`, ov.ProjectID, limit+1)
	if err != nil {
		return Overview{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var n OverviewNode
		var updated string
		if err := rows.Scan(&n.Kind, &n.ID, &n.ProjectID, &n.Type, &n.Format, &n.MediaType, &n.Title, &n.Revision, &updated, &n.Closed, &n.Historical); err != nil {
			return Overview{}, err
		}
		if n.UpdatedAt, err = parseTime(updated); err != nil {
			return Overview{}, err
		}
		ov.Nodes = append(ov.Nodes, n)
	}
	if err := rows.Err(); err != nil {
		return Overview{}, err
	}
	if len(ov.Nodes) > limit {
		ov.Nodes, ov.Truncated = ov.Nodes[:limit], true
	}

	var sources, targets []string
	for _, n := range ov.Nodes {
		if n.Kind == "object" {
			sources = append(sources, n.ID)
		}
		if n.Kind != "global" {
			targets = append(targets, n.ID)
		}
	}
	if len(sources) == 0 {
		return ov, nil
	}
	src, _ := json.Marshal(sources)
	dst, _ := json.Marshal(targets)
	// Only current revisions are read; a removed target is never among the nodes.
	erows, err := s.db.Read.QueryContext(ctx, `
		SELECT f.object_id, f.target_id, 'reference', f.target_revision, f.section, t.current_revision
		FROM objects o JOIN refs f ON f.object_id = o.id AND f.revision = o.current_revision
		JOIN objects t ON t.id = f.target_id
		WHERE o.id IN (SELECT value FROM json_each(?1)) AND f.target_id IN (SELECT value FROM json_each(?2))
		UNION
		SELECT f.object_id, f.artifact_id, 'reference', f.artifact_revision, '', a.current_revision
		FROM objects o JOIN artifact_refs f ON f.object_id = o.id AND f.revision = o.current_revision
		JOIN artifacts a ON a.id = f.artifact_id AND a.project_id = o.project_id
		WHERE o.id IN (SELECT value FROM json_each(?1)) AND a.id IN (SELECT value FROM json_each(?2))
		UNION
		SELECT o.id, a.id, 'image', json_extract(el.value, '$.revision'), '', a.current_revision
		FROM objects o JOIN revisions r ON r.object_id = o.id AND r.revision = o.current_revision,
			json_each(json_extract(r.fields, '$.canvas'), '$.elements') el
		JOIN artifacts a ON a.id = json_extract(el.value, '$.artifact_id')
		WHERE o.id IN (SELECT value FROM json_each(?1)) AND json_type(r.fields, '$.canvas') IS NOT NULL
			AND json_extract(el.value, '$.kind') = 'image' AND a.id IN (SELECT value FROM json_each(?2))
		ORDER BY 1, 3, 2, 4, 5 LIMIT ?3`, string(src), string(dst), overviewMaxEdges+1)
	if err != nil {
		return Overview{}, err
	}
	defer erows.Close()
	for erows.Next() {
		var e OverviewEdge
		var current int
		if err := erows.Scan(&e.From, &e.To, &e.Kind, &e.Revision, &e.Section, &current); err != nil {
			return Overview{}, err
		}
		e.Outdated = e.Revision < current
		ov.Edges = append(ov.Edges, e)
	}
	if err := erows.Err(); err != nil {
		return Overview{}, err
	}
	if len(ov.Edges) > overviewMaxEdges {
		ov.Edges, ov.EdgesTruncated = ov.Edges[:overviewMaxEdges], true
	}
	return ov, nil
}
