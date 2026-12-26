// Package restic runs the restic command on the volumes' repositories.
package restic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/RPCU/volsync-ui/internal/backup"
	"github.com/RPCU/volsync-ui/internal/config"
)

const (
	// VolSync backs up as this host, and its retention only looks at this host.
	volsyncHost = "volsync"
	// keptHost takes a backup out of the retention's sight. VolSync restores
	// don't filter on the host, so a kept backup restores like any other.
	keptHost = "kept"
	// The databases' own two, see atlas' infrastructure/backups/postgres.
	databaseHost = "postgres-backup"
	safetyHost   = "before-restore"

	exitNoRepository = 10
	exitLocked       = 11
	parallel         = 4
	maxFiles         = 5000
)

// Store implements backup.Store.
type Store struct {
	base string
	env  []string
	bin  string
	// Downloads last long: they queue apart, so they never hold up the page.
	slots, downloads chan struct{}
}

// New prepares the environment restic runs in.
func New(cfg config.Config) (*Store, error) {
	dir, err := os.MkdirTemp("", "volsync-ui-")
	if err != nil {
		return nil, err
	}
	// Only what restic needs: the login's secrets stay out of its environment.
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"TMPDIR=" + dir,
		"RESTIC_CACHE_DIR=" + filepath.Join(dir, "cache"),
		"RESTIC_PASSWORD=" + cfg.ResticPassword,
		"AWS_ACCESS_KEY_ID=" + cfg.AccessKeyID,
		"AWS_SECRET_ACCESS_KEY=" + cfg.SecretKey,
		"AWS_DEFAULT_REGION=" + cfg.Region,
		"GOMAXPROCS=2",
	}
	if cfg.CACert != "" {
		ca := filepath.Join(dir, "ca.crt")
		if err := os.WriteFile(ca, []byte(cfg.CACert+"\n"), 0o600); err != nil {
			return nil, err
		}
		env = append(env, "RESTIC_CACERT="+ca)
	}
	return &Store{base: cfg.RepositoryBase, env: env, bin: "restic", slots: make(chan struct{}, parallel), downloads: make(chan struct{}, parallel)}, nil
}

func (s *Store) run(ctx context.Context, repo string, stdout io.Writer, args ...string) error {
	queue := s.slots
	if args[0] == "dump" {
		queue = s.downloads
	}
	select {
	case queue <- struct{}{}:
		defer func() { <-queue }()
	case <-ctx.Done():
		return ctx.Err()
	}
	cmd := exec.CommandContext(ctx, s.bin, append([]string{"--repo", s.base + "/" + repo, "--quiet"}, args...)...)
	cmd.Env = s.env
	cmd.Stdout = stdout
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	// SIGTERM lets restic remove its lock.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		switch exit.ExitCode() {
		case exitNoRepository:
			return backup.ErrNotFound
		case exitLocked:
			return backup.ErrLocked
		}
		msg := strings.TrimSpace(stderr.String())
		return fmt.Errorf("restic %s: %w: %s", args[0], err, msg[max(0, len(msg)-400):])
	}
	return err
}

type snapshot struct {
	ID       string    `json:"id"`
	Time     time.Time `json:"time"`
	Hostname string    `json:"hostname"`
	Summary  struct {
		Files int64 `json:"total_files_processed"`
		Bytes int64 `json:"total_bytes_processed"`
		Added int64 `json:"data_added_packed"`
	} `json:"summary"`
}

// Snapshots lists a volume's backups, newest first. No repository yet means no
// backup.
func (s *Store) Snapshots(ctx context.Context, repo string) ([]backup.Snapshot, error) {
	var out bytes.Buffer
	if err := s.run(ctx, repo, &out, "snapshots", "--json", "--no-lock"); err != nil {
		if errors.Is(err, backup.ErrNotFound) {
			return []backup.Snapshot{}, nil
		}
		return nil, err
	}
	return parseSnapshots(out.Bytes())
}

// MarkSafety implements backup.Store.
func (s *Store) MarkSafety(ctx context.Context, repo string, after time.Time) error {
	list, err := s.Snapshots(ctx, repo)
	if err != nil {
		return err
	}
	switch {
	case len(list) == 0 || !list[0].Time.After(after):
		return backup.ErrNotFound
	case list[0].Safety:
		return nil // done before a restart of this app
	}
	return s.run(ctx, repo, io.Discard, "rewrite", "--retry-lock", "1m", "--forget", "--new-host", safetyHost, "--", list[0].ID)
}

func parseSnapshots(b []byte) ([]backup.Snapshot, error) {
	var raw []snapshot
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("restic snapshots: %w", err)
	}
	list := make([]backup.Snapshot, 0, len(raw))
	for _, r := range raw {
		list = append(list, backup.Snapshot{
			ID: r.ID, Time: r.Time, Files: r.Summary.Files, Size: r.Summary.Bytes, Added: r.Summary.Added,
			Kept: r.Hostname == keptHost || r.Hostname == safetyHost, Safety: r.Hostname == safetyHost,
		})
	}
	slices.SortFunc(list, func(a, b backup.Snapshot) int { return b.Time.Compare(a.Time) })
	return list, nil
}

// Files lists the entries right under dir, folders first.
func (s *Store) Files(ctx context.Context, repo, id, dir string) ([]backup.File, error) {
	var out bytes.Buffer
	if err := s.run(ctx, repo, &out, "ls", "--json", "--no-lock", "--", id, dir); err != nil {
		return nil, err
	}
	return parseFiles(&out, dir)
}

func parseFiles(r io.Reader, dir string) ([]backup.File, error) {
	files := []backup.File{}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var n struct {
			Name  string    `json:"name"`
			Type  string    `json:"type"`
			Path  string    `json:"path"`
			Size  int64     `json:"size"`
			MTime time.Time `json:"mtime"`
		}
		if err := json.Unmarshal(sc.Bytes(), &n); err != nil {
			return nil, fmt.Errorf("restic ls: %w", err)
		}
		if n.Path == "" || n.Path == dir || path.Dir(n.Path) != dir {
			continue
		}
		files = append(files, backup.File{Name: n.Name, Path: n.Path, Dir: n.Type == "dir", Size: n.Size, Time: n.MTime})
	}
	slices.SortFunc(files, func(a, b backup.File) int {
		if a.Dir != b.Dir {
			if a.Dir {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	if len(files) > maxFiles {
		files = files[:maxFiles]
	}
	return files, sc.Err()
}

// Dump writes a file, or a folder as a zip archive.
func (s *Store) Dump(ctx context.Context, repo, id, p string, w io.Writer) error {
	return s.run(ctx, repo, w, "dump", "--no-lock", "--archive", "zip", "--", id, p)
}

// Delete forgets one backup. The space is freed by VolSync's weekly prune.
func (s *Store) Delete(ctx context.Context, repo, id string) error {
	return s.run(ctx, repo, io.Discard, "forget", "--retry-lock", "1m", "--", id)
}

// SetKept changes the backup's host name. restic replaces the snapshot, so its
// ID changes; its date and content don't.
func (s *Store) SetKept(ctx context.Context, repo, id string, kept bool) error {
	host := volsyncHost
	switch {
	case kept:
		host = keptHost
	case strings.HasPrefix(repo, backup.DatabasePrefix):
		host = databaseHost
	}
	return s.run(ctx, repo, io.Discard, "rewrite", "--retry-lock", "1m", "--forget", "--new-host", host, "--", id)
}
