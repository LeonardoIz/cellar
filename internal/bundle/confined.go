package bundle

import (
	"context"
	"io"
	"os"
	"path"

	"golang.org/x/sys/unix"
)

// OpenBeneath opens rel inside the directory root, refusing links, escapes and, unless dir is
// O_DIRECTORY, anything but a regular file. O_NONBLOCK keeps a FIFO from blocking the open.
// Every refusal is an error from invalid. Backups share it.
func OpenBeneath(root int, rel string, dir int, invalid func(string, ...any) error) (*os.File, error) {
	fd, err := unix.Openat2(root, rel, &unix.OpenHow{
		Flags:   uint64(unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK | dir),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, invalid("open %s: %v", rel, err)
	}
	f := os.NewFile(uintptr(fd), rel)
	if dir == 0 {
		if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
			f.Close()
			return nil, invalid("%s is not a regular file", rel)
		}
	}
	return f, nil
}

// CheckTree requires root to hold exactly the paths in want, true for directories and false
// for regular files, so no link, special file or unlisted entry. Every mismatch is an error
// from invalid; cancellation and read errors are returned as they are. Backups share it.
func CheckTree(ctx context.Context, root int, want map[string]bool, invalid func(string, ...any) error) error {
	seen := 0
	var walk func(dir string) error
	walk = func(dir string) error {
		d, err := OpenBeneath(root, dir, unix.O_DIRECTORY, invalid)
		if err != nil {
			return err
		}
		defer d.Close()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			entries, err := d.ReadDir(256)
			for _, e := range entries {
				rel := path.Join(dir, e.Name())
				isDir, ok := want[rel]
				if !ok || isDir != e.IsDir() || !isDir && !e.Type().IsRegular() {
					return invalid("unexpected entry %s", rel)
				}
				if seen++; isDir {
					if err := walk(rel); err != nil {
						return err
					}
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	if err := walk("."); err != nil {
		return err
	}
	if seen != len(want) {
		return invalid("%d listed files or directories are missing", len(want)-seen)
	}
	return nil
}
