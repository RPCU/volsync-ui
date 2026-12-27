// Package demo is a made-up cluster and storage, for development and for the
// environments that have no backups.
package demo

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RPCU/volsync-ui/internal/backup"
)

const runTime = 8 * time.Second

// Demo implements backup.Cluster and backup.Store.
type Demo struct {
	mu      sync.Mutex
	volumes []backup.Volume
	snaps   map[string][]backup.Snapshot
	next    int
}

// New makes the volumes up.
func New() *Demo {
	d := &Demo{snaps: map[string][]backup.Snapshot{}}
	now := time.Now().UTC().Truncate(time.Minute)
	for i, v := range []struct {
		namespace, name string
		size            int64
	}{
		{"airtrail", "airtrail-uploads", 1_348_000},
		{"dawarich", "dawarich-storage", 88_000_000},
		{"media", "jellyfin-config", 2_410_000_000},
		{"media", "komga-config", 12_269_000},
		{"media", "radarr-config", 164_000_000},
		{"media", "sonarr-config", 231_000_000},
		{"media", "seerr-config", 4_100_000},
		{"airtrail", "postgres-airtrail", 12_400_000},
		{"dawarich", "postgres-dawarich", 141_000_000},
	} {
		last := now.Add(-time.Duration(3+i) * time.Hour)
		next := last.Add(24 * time.Hour)
		vol := backup.Volume{
			Namespace: v.namespace, Name: v.name, PVC: v.name, Result: "Successful", Duration: "48s",
			Schedule:  fmt.Sprintf("%d %d * * *", last.Minute(), last.Hour()),
			Retention: backup.Retention{Daily: 7, Weekly: 4}, LastSync: &last, NextSync: &next,
			Log: "using parent snapshot 8c0403a9\nprocessed 454 files\nRestic completed in 3s",
		}
		if db, ok := strings.CutPrefix(v.name, backup.DatabasePrefix); ok {
			vol.Database = db
		}
		if v.name == "sonarr-config" {
			vol.Result, vol.Log = "Failed", "Fatal: unable to open repository: connection refused"
		}
		d.volumes = append(d.volumes, vol)
		for day := range 9 {
			d.next++
			at := last.Add(-time.Duration(day) * 24 * time.Hour)
			d.snaps[v.name] = append(d.snaps[v.name], backup.Snapshot{
				ID: id(d.next), Time: at, Files: 454, Size: v.size - int64(day)*v.size/200, Added: v.size / 90, Kept: day == 8,
			})
		}
	}
	return d
}

func id(n int) string { return fmt.Sprintf("%064x", uint64(n)*0x9e3779b97f4a7c15) }

// Volumes implements backup.Cluster.
func (d *Demo) Volumes(context.Context) ([]backup.Volume, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.volumes), nil
}

func (d *Demo) volume(name string) *backup.Volume {
	for i := range d.volumes {
		if d.volumes[i].Name == name {
			return &d.volumes[i]
		}
	}
	return nil
}

// Trigger implements backup.Cluster.
func (d *Demo) Trigger(_ context.Context, vol backup.Volume) error {
	name := vol.Name
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volume(name)
	if v == nil {
		return backup.ErrNotFound
	}
	if v.Running {
		return backup.ErrBusy
	}
	v.Running = true
	time.AfterFunc(runTime, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		now := time.Now().UTC()
		v.Running, v.Result, v.LastSync = false, "Successful", &now
		d.next++
		s := backup.Snapshot{ID: id(d.next), Time: now, Files: 455, Size: 2_000_000, Added: 21_000}
		if len(d.snaps[name]) > 0 {
			s.Size = d.snaps[name][0].Size
		}
		d.snaps[name] = slices.Insert(d.snaps[name], 0, s)
	})
	return nil
}

// Restore implements backup.Cluster.
func (d *Demo) Restore(_ context.Context, vol backup.Volume, sn backup.Snapshot) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	v := d.volume(vol.Name)
	if v == nil {
		return backup.ErrNotFound
	}
	v.Restore = &backup.Restore{Taken: &sn.Time, Running: true}
	if vol.Database == "" {
		for i, step := range []string{"stopping", "saving", "restoring", "starting"} {
			time.AfterFunc(time.Duration(i)*runTime/4, func() {
				d.mu.Lock()
				defer d.mu.Unlock()
				v.Restore = &backup.Restore{Taken: &sn.Time, Running: true, Step: step}
			})
		}
	}
	time.AfterFunc(runTime, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		now := time.Now().UTC()
		v.Restore = &backup.Restore{Taken: &sn.Time, Ended: &now}
		d.next++
		s := d.snaps[vol.Name][0]
		s.ID, s.Time, s.Kept, s.Safety = id(d.next), now.Add(-runTime), true, true
		d.snaps[vol.Name] = slices.Insert(d.snaps[vol.Name], 0, s)
	})
	return nil
}

// Snapshots implements backup.Store.
func (d *Demo) Snapshots(_ context.Context, repo string) ([]backup.Snapshot, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.snaps[repo]), nil
}

// Files implements backup.Store.
func (d *Demo) Files(_ context.Context, _, _, dir string) ([]backup.File, error) {
	at := time.Now().Add(-30 * time.Hour)
	file := func(name string, isDir bool, size int64) backup.File {
		return backup.File{Name: name, Path: path.Join(dir, name), Dir: isDir, Size: size, Time: at}
	}
	files := []backup.File{file("config.xml", false, 812), file("database.sqlite", false, 9_830_400), file("server.log", false, 40_210)}
	if strings.Count(dir, "/") < 2 {
		files = slices.Insert(files, 0, file("covers", true, 0), file("logs", true, 0))
	}
	return files, nil
}

// Dump implements backup.Store.
func (d *Demo) Dump(_ context.Context, repo, _, p string, w io.Writer) error {
	if path.Ext(p) != "" {
		_, err := fmt.Fprintf(w, "demo content of %s\n", p)
		return err
	}
	z := zip.NewWriter(w)
	f, err := z.Create("readme.txt")
	if err != nil {
		return err
	}
	fmt.Fprintf(f, "demo backup of %s\n", repo)
	return z.Close()
}

// Delete implements backup.Store.
func (d *Demo) Delete(_ context.Context, repo, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.snaps[repo] = slices.DeleteFunc(d.snaps[repo], func(s backup.Snapshot) bool { return s.ID == id })
	return nil
}

// SetKept implements backup.Store.
func (d *Demo) SetKept(_ context.Context, repo, id string, kept bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.snaps[repo] {
		if d.snaps[repo][i].ID == id {
			d.snaps[repo][i].Kept = kept
		}
	}
	return nil
}

// MarkSafety implements backup.Store.
func (d *Demo) MarkSafety(context.Context, string, time.Time) error { return nil }
