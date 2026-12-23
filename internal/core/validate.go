package core

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// The helpers below expose the service's own validation to bundle import, which must
// accept exactly what the service could have stored and nothing else.

// MaxObjectBody is the largest object body in bytes.
const MaxObjectBody = maxObjectBody

// ValidateDraft checks a revision's type, title, body, fields and reference count as
// CreateObject and UpdateObject do. Titles are stored trimmed; callers check that.
func ValidateDraft(d Draft) error { return validDraft(d) }

// ValidType reports whether t is an object type.
func ValidType(t string) bool {
	_, ok := objectFields[t]
	return ok
}

// ValidateProject checks a project slug and name as CreateProject does.
func ValidateProject(slug, name string) error {
	if err := validSlug(slug); err != nil {
		return err
	}
	return validName(name)
}

// ValidateName checks a principal or project name.
func ValidateName(name string) error { return validName(name) }

// NormalizeArtifactInput validates an artifact filename and canonicalizes its media type.
func NormalizeArtifactInput(in ArtifactInput) (ArtifactInput, error) {
	return normalizeArtifactInput(in)
}

// HasSection reports whether body has a Markdown section that references can cite as name.
func HasSection(body, name string) bool {
	_, ok := section(body, name)
	return ok
}

// ParseTimestamp parses a stored timestamp and requires its canonical UTC form.
func ParseTimestamp(v string) (time.Time, error) {
	t, err := parseTime(v)
	if err != nil || formatTime(t) != v {
		return t, fmt.Errorf("%w: timestamp %q is not in the form %s", ErrInvalid, v, timeLayout)
	}
	return t, nil
}

// NewID returns a new ID in the form the service generates.
func NewID() (string, error) { return newID() }

// FormatTimestamp returns t in the stored timestamp form.
func FormatTimestamp(t time.Time) string { return formatTime(t) }

// Reindex makes local search match the current revision of objectID inside tx, as
// every object write does.
func Reindex(ctx context.Context, tx *sql.Tx, objectID string) error {
	return reindex(ctx, tx, objectID)
}
