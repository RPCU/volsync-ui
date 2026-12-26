package restic

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/RPCU/volsync-ui/internal/backup"
	"github.com/RPCU/volsync-ui/internal/config"
)

// repository makes a real repository with three backups by "volsync".
func repository(t *testing.T) *Store {
	t.Helper()
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic is not installed")
	}
	s, err := New(config.Config{RepositoryBase: t.TempDir(), ResticPassword: "test"})
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "a b.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.run(t.Context(), "vol", io.Discard, "init"); err != nil {
		t.Fatal(err)
	}
	for _, day := range []string{"01 08:00:00", "01 20:00:00", "02 08:00:00"} {
		// Like VolSync's mover: "." from inside the volume.
		cmd := exec.Command("restic", "--repo", s.base+"/vol", "backup", "--host", volsyncHost, "--time", "2026-12-"+day, ".")
		cmd.Dir, cmd.Env = src, s.env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	return s
}

func TestStore(t *testing.T) {
	s := repository(t)
	ctx := t.Context()

	list, err := s.Snapshots(ctx, "vol")
	if err != nil || len(list) != 3 {
		t.Fatalf("got %d backups, %v", len(list), err)
	}
	if !list[0].Time.After(list[2].Time) || list[0].Size != 5 || list[0].Files != 1 {
		t.Errorf("unexpected first backup: %+v", list[0])
	}

	files, err := s.Files(ctx, "vol", list[0].ID, "/")
	if err != nil || len(files) != 1 || !files[0].Dir || files[0].Name != "sub" {
		t.Fatalf("root: %+v, %v", files, err)
	}
	files, err = s.Files(ctx, "vol", list[0].ID, "/sub")
	if err != nil || len(files) != 1 || files[0].Name != "a b.txt" || files[0].Size != 5 {
		t.Fatalf("sub: %+v, %v", files, err)
	}

	var out bytes.Buffer
	if err := s.Dump(ctx, "vol", list[0].ID, "/sub/a b.txt", &out); err != nil || out.String() != "hello" {
		t.Fatalf("file: %q, %v", out.String(), err)
	}
	out.Reset()
	if err := s.Dump(ctx, "vol", list[0].ID, "/", &out); err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if err != nil || len(z.File) == 0 {
		t.Fatalf("zip: %v", err)
	}

	// A kept backup survives VolSync's cleanup, with its date.
	oldest := list[2]
	if err := s.SetKept(ctx, "vol", oldest.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.run(ctx, "vol", io.Discard, "forget", "--host", volsyncHost, "--keep-daily", "1"); err != nil {
		t.Fatal(err)
	}
	list, err = s.Snapshots(ctx, "vol")
	if err != nil || len(list) != 2 || !list[1].Kept || list[0].Kept || !list[1].Time.Equal(oldest.Time) {
		t.Fatalf("after cleanup: %+v, %v", list, err)
	}
	if err := s.SetKept(ctx, "vol", list[1].ID, false); err != nil {
		t.Fatal(err)
	}
	if list, _ = s.Snapshots(ctx, "vol"); len(list) != 2 || list[1].Kept {
		t.Fatalf("after release: %+v", list)
	}

	if err := s.Delete(ctx, "vol", list[1].ID); err != nil {
		t.Fatal(err)
	}
	if list, _ = s.Snapshots(ctx, "vol"); len(list) != 1 {
		t.Fatalf("after delete: %+v", list)
	}
}

func TestSafetyBackups(t *testing.T) {
	list, err := parseSnapshots([]byte(`[{"id":"a","hostname":"before-restore"},{"id":"b","hostname":"postgres-backup"},{"id":"c","hostname":"kept"}]`))
	if err != nil || !list[0].Safety || !list[0].Kept || list[1].Safety || list[1].Kept || list[2].Safety || !list[2].Kept {
		t.Errorf("%+v, %v", list, err)
	}
}

func TestNoRepository(t *testing.T) {
	s := repository(t)
	if list, err := s.Snapshots(t.Context(), "none"); err != nil || len(list) != 0 {
		t.Errorf("Snapshots: %v, %v", list, err)
	}
	if _, err := s.Files(t.Context(), "none", "latest", "/"); !errors.Is(err, backup.ErrNotFound) {
		t.Errorf("Files: %v", err)
	}
}

func TestMarkSafety(t *testing.T) {
	s := repository(t)
	ctx := t.Context()
	list, err := s.Snapshots(ctx, "vol")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkSafety(ctx, "vol", list[0].Time); !errors.Is(err, backup.ErrNotFound) {
		t.Errorf("marked an older backup: %v", err)
	}
	for range 2 { // again after a restart
		if err := s.MarkSafety(ctx, "vol", list[1].Time); err != nil {
			t.Fatal(err)
		}
	}
	after, err := s.Snapshots(ctx, "vol")
	if err != nil || len(after) != 3 || !after[0].Safety || after[1].Safety || !after[0].Time.Equal(list[0].Time) {
		t.Errorf("%+v, %v", after, err)
	}
}
