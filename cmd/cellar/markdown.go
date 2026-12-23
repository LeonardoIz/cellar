package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

// importMarkdown stores one loose Markdown file as a new note or document in an existing
// project, as the owner. It reads and validates the file before it opens the database.
// The idempotency key covers the project ID, type, title and exact bytes, so an identical
// retry returns the first object, even after it was edited, and any change creates another.
func importMarkdown(ctx context.Context, dir, in, projectRef, typ, title string, stdout io.Writer) error {
	if typ != core.TypeNote && typ != core.TypeDocument {
		return fmt.Errorf("-type must be note (private to the owner) or document (visible to every client), not %q", typ)
	}
	body, err := readMarkdown(in)
	if err != nil {
		return err
	}
	if title == "" {
		base := filepath.Base(in)
		title = strings.TrimSuffix(base, filepath.Ext(base))
	}
	d := core.Draft{Type: typ, Title: strings.TrimSpace(title), Body: body}
	if err := core.ValidateDraft(d); err != nil {
		return fmt.Errorf("%s: %w (pass -title to choose another title)", in, err)
	}
	db, err := store.OpenWritable(ctx, dir)
	if err != nil {
		return err
	}
	defer db.Close()
	svc := core.New(db)
	owner, err := svc.Owner(ctx)
	if err != nil {
		return err
	}
	p, err := svc.GetProject(ctx, owner, projectRef)
	if err != nil {
		return fmt.Errorf("project %q: %w", projectRef, err)
	}
	// JSON quotes every string, so no two (project, type, title, body) tuples share a key.
	req, err := json.Marshal([]string{p.ID, d.Type, d.Title, d.Body})
	if err != nil {
		return err
	}
	sum := sha256.Sum256(req)
	// A replay commits nothing, so only a new object fires this in-process callback.
	created := false
	svc.OnCommit(func(core.Event) { created = true })
	obj, err := svc.CreateObject(ctx, owner, p.ID, "markdown-import:"+hex.EncodeToString(sum[:]), d)
	if err != nil {
		return err
	}
	if created {
		fmt.Fprintf(stdout, "Imported %q as %s %s %q revision 1 in project %s (%s), %d bytes\n",
			in, obj.Type, obj.ID, obj.Title, p.Slug, p.ID, len(d.Body))
		return nil
	}
	state := fmt.Sprintf("current revision %d", obj.CurrentRevision)
	if cur, err := svc.GetObject(context.WithoutCancel(ctx), owner, p.ID, obj.ID, 0); err == nil && cur.Removed {
		state += ", removed"
	}
	fmt.Fprintf(stdout, "Unchanged: %q was already imported as %s %s %q in project %s (%s), %s; nothing written\n",
		in, obj.Type, obj.ID, obj.Title, p.Slug, p.ID, state)
	return nil
}

// readMarkdown returns the bytes of a regular file of at most core.MaxObjectBody bytes.
// RESOLVE_NO_SYMLINKS rejects links throughout the path and O_NONBLOCK keeps a FIFO from blocking the open.
func readMarkdown(path string) (string, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if errors.Is(err, unix.ELOOP) {
		return "", fmt.Errorf("%q contains a symbolic link, pass the real path", path)
	}
	if err != nil {
		return "", &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, core.MaxObjectBody+1))
	if err != nil {
		return "", err
	}
	if len(b) > core.MaxObjectBody {
		return "", fmt.Errorf("%s is larger than %d bytes", path, core.MaxObjectBody)
	}
	return string(b), nil
}
