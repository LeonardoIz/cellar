package backup

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

// TestRestoreCrashHelper is the child process of TestRestoreInterruptedByCrash: it restores
// and kills itself with SIGKILL at the named step, as a power loss or OOM kill would.
func TestRestoreCrashHelper(t *testing.T) {
	step := os.Getenv("CELLAR_TEST_CRASH_AT")
	if step == "" {
		t.Skip("run by TestRestoreInterruptedByCrash")
	}
	testHookRestore = func(s string) {
		if s == step {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	Restore(t.Context(), os.Getenv("CELLAR_TEST_IN"), os.Getenv("CELLAR_TEST_DATA"))
	t.Fatal("restore finished without reaching " + step)
}

func TestRestoreInterruptedByCrash(t *testing.T) {
	f := setup(t)
	in := makeBackup(t, f)
	for _, step := range []string{"database", "blobs", "published blobs", "published database"} {
		t.Run(step, func(t *testing.T) {
			data := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestRestoreCrashHelper$")
			cmd.Env = append(os.Environ(), "CELLAR_TEST_CRASH_AT="+step, "CELLAR_TEST_IN="+in, "CELLAR_TEST_DATA="+data)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child was not killed: %v\n%s", err, out)
			}
			var marker string
			for _, name := range entries(t, data) {
				if strings.HasPrefix(name, store.RestorePrefix) {
					marker = name
				}
			}
			if marker == "" {
				t.Fatalf("no pending-restore marker in %v", entries(t, data))
			}

			// Every way of opening the installation refuses it and changes nothing.
			before := fingerprint(t, data)
			_, err1 := store.Open(f.ctx, data)
			_, err2 := store.OpenWritable(f.ctx, data)
			_, err3 := store.OpenExisting(f.ctx, data)
			for _, err := range []error{err1, err2, err3} {
				if err == nil || !strings.Contains(err.Error(), "unfinished restore") {
					t.Fatalf("pending restore opened: %v", err)
				}
			}
			if after := fingerprint(t, data); !maps.Equal(before, after) {
				t.Fatalf("refused open changed the data directory: %v, want %v", after, before)
			}

			if step != "published database" {
				return
			}
			// Cut off only before cleanup: the marker is empty, and removing it, as the error says, yields the restored installation.
			if err := os.Remove(filepath.Join(data, marker)); err != nil {
				t.Fatal(err)
			}
			db := must(store.Open(f.ctx, data))
			defer db.Close()
			if _, err := core.New(db).Authenticate(f.ctx, f.token); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRestoreAcceptsAnalyzedDatabase(t *testing.T) {
	f := setup(t)
	rawExec(t, f, `ANALYZE`)
	ro := must(store.OpenExisting(f.ctx, f.dir))
	n := count(t, ro, `SELECT count(*) FROM sqlite_schema WHERE name LIKE 'sqlite_stat%'`)
	ro.Close()
	if n == 0 {
		t.Fatal("ANALYZE created no statistics tables")
	}
	in := makeBackup(t, f)
	data := t.TempDir()
	if _, err := Restore(f.ctx, in, data); err != nil {
		t.Fatal(err)
	}
	ro = must(store.OpenExisting(f.ctx, data))
	defer ro.Close()
	if got := count(t, ro, `SELECT count(*) FROM sqlite_schema WHERE name LIKE 'sqlite_stat%'`); got != n {
		t.Fatalf("restored %d statistics tables, want %d", got, n)
	}
}

func TestBackupRefusesWhatRestoreRejects(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, f *fixture){
		"extra index after ANALYZE": func(t *testing.T, f *fixture) {
			rawExec(t, f, `ANALYZE`, `CREATE INDEX extra ON projects(name)`)
		},
		"dropped index": func(t *testing.T, f *fixture) { rawExec(t, f, `DROP INDEX revisions_created`) },
		"extra table":   func(t *testing.T, f *fixture) { rawExec(t, f, `CREATE TABLE extra (x)`) },
		"extra trigger": func(t *testing.T, f *fixture) {
			rawExec(t, f, `CREATE TRIGGER extra AFTER INSERT ON projects BEGIN SELECT 1; END`)
		},
		"large manifest": func(t *testing.T, f *fixture) { setMaxManifest(t, 200) },
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			damage(t, f)
			parent := t.TempDir()
			if _, err := f.backup(f.ctx, filepath.Join(parent, "out")); err == nil {
				t.Fatal("backup that Restore would reject was published")
			} else {
				t.Log(err)
			}
			assertEmpty(t, parent)
		})
	}
}

func TestRestoreRejectsLargeManifest(t *testing.T) {
	f := setup(t)
	in := makeBackup(t, f)
	setMaxManifest(t, 200)
	if _, err := Restore(f.ctx, in, t.TempDir()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
}

func setMaxManifest(t *testing.T, n int64) {
	old := maxManifest
	maxManifest = n
	t.Cleanup(func() { maxManifest = old })
}
