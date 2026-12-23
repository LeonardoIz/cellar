// Package core holds Cellar's application services: identities, projects and access.
// HTTP, MCP and the UI call these services instead of the database, so every adapter
// enforces the same policy.
package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/LeonardoIz/cellar/internal/store"
)

// Errors returned by the services. Adapters map them to protocol status codes.
var (
	ErrUnauthenticated = errors.New("unauthenticated")
	ErrForbidden       = errors.New("forbidden")
	ErrNotFound        = errors.New("not found")
	ErrConflict        = errors.New("conflict")
	ErrInvalid         = errors.New("invalid input")
)

const (
	KindOwner  = "owner"
	KindClient = "client"

	// What a client may do, in every project alike. Private notes stay the owner's.
	AccessFull     = "full"     // whatever the owner can do with projects, artifacts and global memory
	AccessProjects = "projects" // read and write projects; global memory stays closed
	AccessRead     = "read"     // read projects and global memory

	tokenPrefix = "cellar_"
)

// ErrReadOnly is returned to a client that may only read.
var ErrReadOnly = fmt.Errorf("%w: the owner has given this client read-only access", ErrForbidden)

// ErrNeedsFull is returned to a client without full access that manages projects, deletes or undoes.
var ErrNeedsFull = fmt.Errorf("%w: only the owner or a client with full access can do this", ErrForbidden)

// Principal is an authenticated identity: the single owner or one client.
type Principal struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind"`
	Name      string     `json:"name"`
	Access    string     `json:"access,omitempty"` // clients only, as last read: canWrite checks the stored one
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	// LastUsedAt is filled by ListClients only, so that no client learns it of another.
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

func (p Principal) IsOwner() bool { return p.Kind == KindOwner }

// Project is a container for knowledge that every active client can read.
type Project struct {
	ID        string    `json:"id"`
	Slug      string    `json:"slug"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

// Service implements the application operations on top of the store.
type Service struct {
	db     *store.DB
	now    func() time.Time
	notify func(Event)
	// rankTimeout overrides DefaultSemanticTimeout (tests).
	rankTimeout time.Duration

	// uses counts the writes of last_used_at in flight; noting holds their clients.
	uses   sync.WaitGroup
	useMu  sync.Mutex
	noting map[string]bool
	closed bool
}

// Event names what a committed write touched, so the owner's view can reload it.
// It carries identifiers only, never content, names or credentials.
type Event struct {
	Kind       string `json:"kind"` // projects, clients, objects, artifacts or global; global sets ObjectID to the entry ID
	ProjectID  string `json:"project_id,omitempty"`
	ObjectID   string `json:"object_id,omitempty"`
	ArtifactID string `json:"artifact_id,omitempty"`
	Revision   int    `json:"revision,omitempty"`
}

// OnCommit registers f to receive an Event after each committed write. Call it before serving.
// f runs on the writer's goroutine and must not block.
func (s *Service) OnCommit(f func(Event)) { s.notify = f }

func (s *Service) publish(e Event) {
	if s.notify != nil {
		s.notify(e)
	}
}

func New(db *store.DB) *Service {
	return &Service{db: db, now: time.Now}
}

// BootstrapOwner creates the owner and returns its token, shown only once.
// With rotate, it replaces the token of an existing owner instead.
// It is meant for the local CLI, whose filesystem access already implies ownership.
func (s *Service) BootstrapOwner(ctx context.Context, rotate bool) (string, error) {
	token, hash, err := newToken(tokenPrefix)
	if err != nil {
		return "", err
	}
	err = s.db.Write(ctx, func(tx *sql.Tx) error {
		if rotate {
			res, err := tx.ExecContext(ctx, `UPDATE principals SET token_hash = ? WHERE kind = 'owner'`, hash)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return fmt.Errorf("%w: no owner exists yet, run bootstrap without --rotate", ErrNotFound)
			}
			return nil
		}
		id, err := newID()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO principals (id, kind, name, token_hash, created_at) VALUES (?, 'owner', 'Owner', ?, ?)`,
			id, hash, s.timestamp())
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: the owner already exists, use --rotate to replace its token", ErrConflict)
		}
		return err
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// EnsureOwner creates the owner if there is none, with a token nobody knows. It serves
// installations whose owner signs in by configuration; BootstrapOwner with rotate still
// issues a usable token.
func (s *Service) EnsureOwner(ctx context.Context) error {
	_, err := s.Owner(ctx)
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	if _, err = s.BootstrapOwner(ctx, false); errors.Is(err, ErrConflict) {
		return nil // created meanwhile
	}
	return err
}

// Authenticate resolves a bearer token. It reads the database on every call so that
// revocation takes effect on the next request.
func (s *Service) Authenticate(ctx context.Context, token string) (Principal, error) {
	if !strings.HasPrefix(token, tokenPrefix) {
		return Principal{}, ErrUnauthenticated
	}
	var used sql.NullString
	p, err := s.scanPrincipal(s.db.Read.QueryRowContext(ctx,
		`SELECT id, kind, name, access, created_at, revoked_at, last_used_at FROM principals WHERE token_hash = ?`, hashToken(token)), &used)
	if errors.Is(err, sql.ErrNoRows) || err == nil && p.RevokedAt != nil {
		return Principal{}, ErrUnauthenticated
	}
	if err == nil {
		s.noteUse(p, used)
	}
	return p, err
}

// Owner returns the bootstrapped owner, or ErrNotFound before bootstrap. It is for
// adapters that authenticate the owner by other means, such as an OIDC session.
func (s *Service) Owner(ctx context.Context) (Principal, error) {
	p, err := s.scanPrincipal(s.db.Read.QueryRowContext(ctx,
		`SELECT id, kind, name, access, created_at, revoked_at FROM principals WHERE kind = 'owner'`))
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, ErrNotFound
	}
	return p, err
}

// CreateClient registers a client identity with an access level and returns it with its token, shown only once.
func (s *Service) CreateClient(ctx context.Context, actor Principal, name, access string) (Principal, string, error) {
	if !actor.IsOwner() {
		return Principal{}, "", ErrForbidden
	}
	name = strings.TrimSpace(name)
	if err := validName(name); err != nil {
		return Principal{}, "", err
	}
	if err := validAccess(access); err != nil {
		return Principal{}, "", err
	}
	token, hash, err := newToken(tokenPrefix)
	if err != nil {
		return Principal{}, "", err
	}
	id, err := newID()
	if err != nil {
		return Principal{}, "", err
	}
	now := s.now().UTC()
	err = s.db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO principals (id, kind, name, access, token_hash, created_at) VALUES (?, 'client', ?, ?, ?, ?)`,
			id, name, access, hash, formatTime(now))
		return err
	})
	if err != nil {
		return Principal{}, "", err
	}
	s.publish(Event{Kind: "clients"})
	return Principal{ID: id, Kind: KindClient, Name: name, Access: access, CreatedAt: now}, token, nil
}

// ListClients returns every client, including revoked ones, oldest first.
func (s *Service) ListClients(ctx context.Context, actor Principal) ([]Principal, error) {
	if !actor.IsOwner() {
		return nil, ErrForbidden
	}
	rows, err := s.db.Read.QueryContext(ctx,
		`SELECT id, kind, name, access, created_at, revoked_at, last_used_at FROM principals WHERE kind = 'client' ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	clients := []Principal{}
	for rows.Next() {
		var used sql.NullString
		p, err := s.scanPrincipal(rows, &used)
		if err != nil {
			return nil, err
		}
		if p.LastUsedAt, err = parseNullTime(used); err != nil {
			return nil, err
		}
		clients = append(clients, p)
	}
	return clients, rows.Err()
}

// RevokeClient permanently disables a client's token. The identity stays for attribution.
// Revoking an already revoked client succeeds and keeps the original time.
func (s *Service) RevokeClient(ctx context.Context, actor Principal, clientID string) error {
	if !actor.IsOwner() {
		return ErrForbidden
	}
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE principals SET revoked_at = coalesce(revoked_at, ?) WHERE id = ? AND kind = 'client'`, s.timestamp(), clientID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err == nil {
		s.publish(Event{Kind: "clients"})
	}
	return err
}

// SetClientAccess changes what an active client may do, from its next request on.
func (s *Service) SetClientAccess(ctx context.Context, actor Principal, clientID, access string) error {
	if !actor.IsOwner() {
		return ErrForbidden
	}
	if err := validAccess(access); err != nil {
		return err
	}
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := activeClient(ctx, tx, clientID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE principals SET access = ? WHERE id = ?`, access, clientID)
		return err
	})
	if err == nil {
		s.publish(Event{Kind: "clients"})
	}
	return err
}

func validAccess(access string) error {
	switch access {
	case AccessFull, AccessProjects, AccessRead:
		return nil
	}
	return fmt.Errorf("%w: access must be full, projects or read", ErrInvalid)
}

// clientAccess returns the stored level of an active client. It runs on q so a write
// transaction can check the access it commits under.
func clientAccess(ctx context.Context, q querier, actor Principal) (string, error) {
	var access string
	err := q.QueryRowContext(ctx, `SELECT access FROM principals WHERE id = ? AND kind = 'client' AND revoked_at IS NULL`, actor.ID).Scan(&access)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrForbidden
	}
	return access, err
}

// canWrite allows the owner and a client that may write in projects.
func canWrite(ctx context.Context, q querier, actor Principal) error {
	if actor.IsOwner() {
		return nil
	}
	access, err := clientAccess(ctx, q, actor)
	if err == nil && access != AccessFull && access != AccessProjects {
		err = ErrReadOnly
	}
	return err
}

// canManage allows the owner and a client with full access: managing projects, deleting and
// undoing. Private notes, connections, sign-in and semantic search stay the owner's.
func canManage(ctx context.Context, q querier, actor Principal) error {
	if actor.IsOwner() {
		return nil
	}
	access, err := clientAccess(ctx, q, actor)
	if err == nil && access != AccessFull {
		err = ErrNeedsFull
	}
	return err
}

// resolveManageable is resolveProject for managing or deleting.
func resolveManageable(ctx context.Context, q querier, actor Principal, ref string) (Project, error) {
	p, err := resolveProject(ctx, q, actor, ref)
	if err == nil {
		err = canManage(ctx, q, actor)
	}
	return p, err
}

// resolveWritable is resolveProject for a write.
func resolveWritable(ctx context.Context, q querier, actor Principal, ref string) (Project, error) {
	p, err := resolveProject(ctx, q, actor, ref)
	if err == nil {
		err = canWrite(ctx, q, actor)
	}
	return p, err
}

var (
	slugPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)
	uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// CreateProject creates a project. Slugs are lowercase letters, digits and inner hyphens,
// and never UUID-shaped, so a reference cannot match one project's ID and another's slug.
// For the owner or a client with full access.
func (s *Service) CreateProject(ctx context.Context, actor Principal, slug, name string) (Project, error) {
	if err := canManage(ctx, s.db.Read, actor); err != nil {
		return Project{}, err
	}
	name = strings.TrimSpace(name)
	if err := validSlug(slug); err != nil {
		return Project{}, err
	}
	if err := validName(name); err != nil {
		return Project{}, err
	}
	id, err := newID()
	if err != nil {
		return Project{}, err
	}
	p := Project{ID: id, Slug: slug, Name: name, CreatedAt: s.now().UTC()}
	err = s.db.Write(ctx, func(tx *sql.Tx) error {
		if err := canManage(ctx, tx, actor); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO projects (id, slug, name, created_at) VALUES (?, ?, ?, ?)`,
			p.ID, p.Slug, p.Name, formatTime(p.CreatedAt))
		if isUniqueViolation(err) {
			return slugTaken(ctx, tx, slug)
		}
		return err
	})
	if err != nil {
		return Project{}, err
	}
	s.publish(Event{Kind: "projects"})
	return p, nil
}

// UpdateProject changes a project's slug and name. Its ID and content stay; references
// by the old slug stop resolving. For the owner or a client with full access.
func (s *Service) UpdateProject(ctx context.Context, actor Principal, ref, slug, name string) (Project, error) {
	if err := canManage(ctx, s.db.Read, actor); err != nil {
		return Project{}, err
	}
	name = strings.TrimSpace(name)
	if err := validSlug(slug); err != nil {
		return Project{}, err
	}
	if err := validName(name); err != nil {
		return Project{}, err
	}
	var p Project
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		var err error
		if p, err = resolveManageable(ctx, tx, actor, ref); err != nil {
			return err
		}
		p, err = s.renameTx(ctx, tx, actor, p, slug, name)
		return err
	})
	if err != nil {
		return Project{}, err
	}
	s.publishTarget(p.ID, "")
	return p, nil
}

func (s *Service) renameTx(ctx context.Context, tx *sql.Tx, actor Principal, p Project, slug, name string) (Project, error) {
	old := p
	p.Slug, p.Name = slug, name
	if p == old {
		return p, nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE projects SET slug = ?, name = ? WHERE id = ?`, slug, name, p.ID)
	if isUniqueViolation(err) {
		return p, slugTaken(ctx, tx, slug)
	}
	if err != nil {
		return p, err
	}
	return p, s.logTx(ctx, tx, actor.ID, logChange{action: LogRename, projectID: p.ID, title: name, before: projectValues(old), after: projectValues(p)})
}

// DeleteProject moves a project to the trash with everything in it, and keeps its slug taken.
// For the owner or a client with full access.
func (s *Service) DeleteProject(ctx context.Context, actor Principal, ref string) error {
	if err := canManage(ctx, s.db.Read, actor); err != nil {
		return err
	}
	var p Project
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		var err error
		if p, err = resolveManageable(ctx, tx, actor, ref); err != nil {
			return err
		}
		return s.trashTx(ctx, tx, actor, "projects", p.ID, logChange{action: LogDelete, projectID: p.ID, title: p.Name})
	})
	if err == nil {
		s.publishTarget(p.ID, "")
	}
	return err
}

// trashTx moves the row id of table to the trash. The log entry has the same time, which
// tells this deletion from an earlier one.
func (s *Service) trashTx(ctx context.Context, tx *sql.Tx, actor Principal, table, id string, c logChange) error {
	if err := s.logTx(ctx, tx, actor.ID, c); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE `+table+` SET trashed_at = (SELECT created_at FROM change_log WHERE id = last_insert_rowid()), trashed_by = ? WHERE id = ?`, actor.ID, id)
	return err
}

// canSee is true when the principal with ?1 kind and ?2 ID may read project p:
// the owner and every active client, unless it is in the trash.
const canSee = `p.trashed_at IS NULL AND (?1 = 'owner' OR EXISTS (
		SELECT 1 FROM principals c WHERE c.id = ?2 AND c.kind = 'client' AND c.revoked_at IS NULL))`

const visibleProjects = `SELECT p.id, p.slug, p.name, p.created_at FROM projects p WHERE ` + canSee

// ListProjects returns the projects visible to actor, ordered by slug.
func (s *Service) ListProjects(ctx context.Context, actor Principal) ([]Project, error) {
	rows, err := s.db.Read.QueryContext(ctx, visibleProjects+` ORDER BY p.slug`, actor.Kind, actor.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projects := []Project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

// GetProject finds a project by ID or slug. A revoked client finds none.
func (s *Service) GetProject(ctx context.Context, actor Principal, ref string) (Project, error) {
	return resolveProject(ctx, s.db.Read, actor, ref)
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// resolveProject implements GetProject on q, which may be a write transaction.
// Databases from before slugs excluded UUID shapes may hold a slug equal to another
// project's ID. Such a reference is refused instead of picking either project.
func resolveProject(ctx context.Context, q querier, actor Principal, ref string) (Project, error) {
	rows, err := q.QueryContext(ctx, `SELECT p.id, p.slug, p.name, p.created_at, `+canSee+`
		FROM projects p WHERE p.id = ?3 OR p.slug = ?3 LIMIT 2`, actor.Kind, actor.ID, ref)
	if err != nil {
		return Project{}, err
	}
	defer rows.Close()
	var matches []Project
	visible := false
	for rows.Next() {
		var p Project
		var created string
		if err := rows.Scan(&p.ID, &p.Slug, &p.Name, &created, &visible); err != nil {
			return Project{}, err
		}
		if p.CreatedAt, err = parseTime(created); err != nil {
			return Project{}, err
		}
		matches = append(matches, p)
	}
	if err := rows.Err(); err != nil {
		return Project{}, err
	}
	switch {
	case len(matches) == 2 && actor.IsOwner():
		return Project{}, fmt.Errorf("%w: %q is one project's ID and another's slug, use the other identifier", ErrConflict, ref)
	case len(matches) != 1 || !visible:
		return Project{}, ErrNotFound
	}
	return matches[0], nil
}

type scanner interface{ Scan(...any) error }

// scanPrincipal reads the columns of a principal, and any that follow them into more.
func (s *Service) scanPrincipal(row scanner, more ...any) (Principal, error) {
	var p Principal
	var created string
	var revoked sql.NullString
	if err := row.Scan(append([]any{&p.ID, &p.Kind, &p.Name, &p.Access, &created, &revoked}, more...)...); err != nil {
		return Principal{}, err
	}
	if p.IsOwner() {
		p.Access = ""
	}
	var err error
	if p.CreatedAt, err = parseTime(created); err != nil {
		return Principal{}, err
	}
	p.RevokedAt, err = parseNullTime(revoked)
	return p, err
}

func scanProject(row scanner) (Project, error) {
	var p Project
	var created string
	if err := row.Scan(&p.ID, &p.Slug, &p.Name, &created); err != nil {
		return Project{}, err
	}
	var err error
	p.CreatedAt, err = parseTime(created)
	return p, err
}

func validSlug(slug string) error {
	if !slugPattern.MatchString(slug) {
		return fmt.Errorf("%w: slug must be 1-64 lowercase letters, digits or inner hyphens", ErrInvalid)
	}
	if uuidPattern.MatchString(slug) {
		return fmt.Errorf("%w: slug must not have the shape of a UUID", ErrInvalid)
	}
	return nil
}

func validName(name string) error {
	if name == "" || utf8.RuneCountInString(name) > 200 || !utf8.ValidString(name) {
		return fmt.Errorf("%w: name must be 1-200 characters", ErrInvalid)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: name must not contain control characters", ErrInvalid)
		}
	}
	return nil
}

// newToken returns a random bearer token and the SHA-256 hash stored in its place.
// 256 random bits make a fast hash sufficient: tokens cannot be guessed offline.
func newToken(prefix string) (string, []byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	token := prefix + base64.RawURLEncoding.EncodeToString(b)
	return token, hashToken(token), nil
}

func hashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// newID returns a UUIDv7 (RFC 9562): a millisecond timestamp followed by random bits.
func newID() (string, error) {
	var u [16]byte
	if _, err := rand.Read(u[6:]); err != nil {
		return "", err
	}
	ms := uint64(time.Now().UnixMilli())
	for i := 0; i < 6; i++ {
		u[i] = byte(ms >> (40 - 8*i))
	}
	u[6] = u[6]&0x0f | 0x70
	u[8] = u[8]&0x3f | 0x80
	h := hex.EncodeToString(u[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

const timeLayout = "2006-01-02T15:04:05.000000000Z"

func (s *Service) timestamp() string { return formatTime(s.now()) }

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(v string) (time.Time, error) { return time.Parse(timeLayout, v) }

func parseNullTime(v sql.NullString) (*time.Time, error) {
	if !v.Valid {
		return nil, nil
	}
	t, err := parseTime(v.String)
	return &t, err
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
