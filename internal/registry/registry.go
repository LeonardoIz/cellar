// Package registry holds the operations that internal Go modules contribute to the
// execute catalog. Each operation declares a namespaced ID, a version, schemas,
// permissions, effects, a timeout and a response limit; the registry validates the
// declaration once and enforces the input schema, deadline and limit on every run.
// Access to data is not decided here: handlers call core with the caller's principal,
// so every execution sees the access current at that moment.
package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/LeonardoIz/cellar/internal/core"
)

const (
	EffectRead  = "read"
	EffectWrite = "write"

	// Permissions an operation may request. A write permission implies the matching read.
	PermProjectsRead = "projects:read"
	// PermProjectsWrite covers creating, renaming and deleting projects.
	PermProjectsWrite = "projects:write"
	PermObjectsRead   = "objects:read"
	PermObjectsWrite  = "objects:write"
	// PermArtifactsRead covers artifact metadata and short-lived delivery links.
	PermArtifactsRead  = "artifacts:read"
	PermArtifactsWrite = "artifacts:write"
	// PermGlobalRead covers the owner's global memory, which the client's access may leave out.
	PermGlobalRead  = "global:read"
	PermGlobalWrite = "global:write"

	MaxDescription = 200
	MaxTimeout     = time.Minute
	MaxOutputBytes = 1 << 20
	// DiscoverLimit caps discover results so its size does not grow with the catalog.
	DiscoverLimit = 50
)

var (
	// ErrTimeout and ErrTooLarge are execution failures caused by an operation's bounds.
	ErrTimeout  = errors.New("timeout")
	ErrTooLarge = errors.New("too_large")

	idPattern      = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	permissions    = []string{PermProjectsRead, PermProjectsWrite, PermObjectsRead, PermObjectsWrite, PermArtifactsRead, PermArtifactsWrite, PermGlobalRead, PermGlobalWrite}
)

// Operation is one registered operation. Build it with New so the schemas match the
// handler's Go types.
type Operation struct {
	ID             string
	Version        string
	Description    string
	Effects        string
	Permissions    []string
	Timeout        time.Duration
	MaxOutputBytes int
	Input, Output  *jsonschema.Schema

	input *jsonschema.Resolved
	run   func(context.Context, core.Principal, json.RawMessage) ([]byte, error)
}

// New builds an operation whose input and output schemas are inferred from In and
// Out. Arguments are validated against the input schema, then decoded strictly into
// In; the handler's result is encoded as JSON.
func New[In, Out any](op Operation, fn func(context.Context, core.Principal, In) (Out, error)) Operation {
	var err error
	if op.Input, err = jsonschema.For[In](nil); err == nil {
		op.Output, err = jsonschema.For[Out](nil)
	}
	if err != nil {
		panic(fmt.Sprintf("operation %s: %v", op.ID, err))
	}
	op.run = func(ctx context.Context, p core.Principal, raw json.RawMessage) ([]byte, error) {
		var in In
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			return nil, fmt.Errorf("%w: arguments: %v", core.ErrInvalid, err)
		}
		out, err := fn(ctx, p, in)
		if err != nil {
			return nil, err
		}
		return json.Marshal(out)
	}
	return op
}

// Registry is safe for concurrent use once registration is complete.
type Registry struct {
	ops map[string]*Operation
}

func NewRegistry() *Registry { return &Registry{ops: map[string]*Operation{}} }

// Register adds a module's operations. It checks every declaration and every ID
// against the registry and the batch before adding any, so a failed module leaves
// nothing behind.
func (r *Registry) Register(ops ...Operation) error {
	batch := map[string]*Operation{}
	for i := range ops {
		op := ops[i]
		if err := op.check(); err != nil {
			return fmt.Errorf("operation %q: %w", op.ID, err)
		}
		if _, dup := r.ops[op.ID]; dup || batch[op.ID] != nil {
			return fmt.Errorf("operation %q: already registered", op.ID)
		}
		resolved, err := op.Input.Resolve(nil)
		if err != nil {
			return fmt.Errorf("operation %q: input schema: %w", op.ID, err)
		}
		if _, err := op.Output.Resolve(nil); err != nil {
			return fmt.Errorf("operation %q: output schema: %w", op.ID, err)
		}
		op.input = resolved
		op.Permissions = slices.Clone(op.Permissions)
		batch[op.ID] = &op
	}
	for id, op := range batch {
		r.ops[id] = op
	}
	return nil
}

func (op *Operation) check() error {
	switch {
	case !idPattern.MatchString(op.ID):
		return errors.New("ID must be dotted lowercase segments such as module.action")
	case !versionPattern.MatchString(op.Version):
		return errors.New("version must be MAJOR.MINOR.PATCH")
	case strings.TrimSpace(op.Description) == "" || len(op.Description) > MaxDescription:
		return fmt.Errorf("description must be 1 to %d bytes", MaxDescription)
	case op.Effects != EffectRead && op.Effects != EffectWrite:
		return errors.New("effects must be read or write")
	case op.Timeout <= 0 || op.Timeout > MaxTimeout:
		return fmt.Errorf("timeout must be positive and at most %s", MaxTimeout)
	case op.MaxOutputBytes <= 0 || op.MaxOutputBytes > MaxOutputBytes:
		return fmt.Errorf("response limit must be 1 to %d bytes", MaxOutputBytes)
	case op.Input == nil || op.Output == nil || op.run == nil:
		return errors.New("build the operation with registry.New")
	case op.Input.Type != "object":
		return errors.New("input schema must describe an object")
	case len(op.Permissions) == 0:
		return errors.New("at least one permission is required")
	}
	writes := false
	for i, p := range op.Permissions {
		if !slices.Contains(permissions, p) {
			return fmt.Errorf("unknown permission %q", p)
		}
		if slices.Contains(op.Permissions[:i], p) {
			return fmt.Errorf("duplicate permission %q", p)
		}
		writes = writes || strings.HasSuffix(p, ":write")
	}
	if writes != (op.Effects == EffectWrite) {
		return errors.New("write effects require a write permission, and only they may request one")
	}
	return nil
}

// Summary is what discover returns for an operation.
type Summary struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Effects     string `json:"effects"`
}

// Description is what describe returns: the full declaration of one operation.
type Description struct {
	Name           string             `json:"name"`
	Version        string             `json:"version"`
	Description    string             `json:"description"`
	Effects        string             `json:"effects"`
	Permissions    []string           `json:"permissions"`
	TimeoutMS      int64              `json:"timeout_ms"`
	MaxOutputBytes int                `json:"max_output_bytes"`
	InputSchema    *jsonschema.Schema `json:"input_schema"`
	OutputSchema   *jsonschema.Schema `json:"output_schema"`
}

func (r *Registry) get(id string) (*Operation, error) {
	if op, ok := r.ops[id]; ok {
		return op, nil
	}
	return nil, fmt.Errorf("%w: unknown operation %q; use discover", core.ErrNotFound, id)
}

// Describe returns one operation's declaration and schemas.
func (r *Registry) Describe(id string) (Description, error) {
	op, err := r.get(id)
	if err != nil {
		return Description{}, err
	}
	return Description{Name: op.ID, Version: op.Version, Description: op.Description, Effects: op.Effects,
		Permissions: op.Permissions, TimeoutMS: op.Timeout.Milliseconds(), MaxOutputBytes: op.MaxOutputBytes,
		InputSchema: op.Input, OutputSchema: op.Output}, nil
}

// Discover ranks operations by how many query words appear in their ID or
// description, best first, and returns at most DiscoverLimit. An empty query lists
// them by ID.
// shortcut: a linear scan with word overlap; move to the FTS index or aliases when
// modules register hundreds of operations.
func (r *Registry) Discover(query string) []Summary {
	words := strings.Fields(strings.ToLower(query))
	type scored struct {
		op    *Operation
		score int
	}
	var hits []scored
	for _, op := range r.ops {
		text := strings.ToLower(op.ID + " " + op.Description)
		n := 0
		for _, w := range words {
			if strings.Contains(text, w) {
				n++
			}
		}
		if n > 0 || len(words) == 0 {
			hits = append(hits, scored{op, n})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].op.ID < hits[j].op.ID
	})
	out := []Summary{}
	for _, h := range hits[:min(len(hits), DiscoverLimit)] {
		out = append(out, Summary{Name: h.op.ID, Description: h.op.Description, Effects: h.op.Effects})
	}
	return out
}

// Execute validates args against the operation's input schema and runs it as p under
// the operation's timeout. The handler must honor ctx. A handler that succeeds is
// never reported as timed out, so a committed write is not presented as a failure; a
// write whose result exceeds the limit says that it took effect.
func (r *Registry) Execute(ctx context.Context, p core.Principal, id string, args any) ([]byte, error) {
	op, err := r.get(id)
	if err != nil {
		return nil, err
	}
	obj, isObject := args.(map[string]any)
	if args == nil {
		obj, isObject = map[string]any{}, true
	}
	if !isObject {
		return nil, fmt.Errorf("%w: arguments must be an object", core.ErrInvalid)
	}
	if err := op.input.Validate(obj); err != nil {
		return nil, fmt.Errorf("%w: arguments: %v", core.ErrInvalid, err)
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("%w: arguments: %v", core.ErrInvalid, err)
	}
	ctx, cancel := context.WithTimeout(ctx, op.Timeout)
	defer cancel()
	out, err := op.run(ctx, p, raw)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if op.Effects == EffectWrite {
				return nil, fmt.Errorf("%w: %s exceeded %s; it may have taken effect, retry with the same idempotency_key", ErrTimeout, op.ID, op.Timeout)
			}
			return nil, fmt.Errorf("%w: %s exceeded %s", ErrTimeout, op.ID, op.Timeout)
		}
		return nil, err
	}
	if len(out) > op.MaxOutputBytes {
		if op.Effects == EffectWrite {
			return nil, fmt.Errorf("%w: %s took effect but its %d-byte result exceeds the %d-byte limit; do not retry it", ErrTooLarge, op.ID, len(out), op.MaxOutputBytes)
		}
		return nil, fmt.Errorf("%w: %s result of %d bytes exceeds the %d-byte limit; narrow the request", ErrTooLarge, op.ID, len(out), op.MaxOutputBytes)
	}
	return out, nil
}
