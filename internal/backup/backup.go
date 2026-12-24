// Package backup holds the types shared by the cluster, the storage and the
// server.
package backup

import (
	"context"
	"errors"
	"io"
	"time"
)

// Errors the server turns into answers for the user.
var (
	ErrNotFound = errors.New("not found")
	ErrBusy     = errors.New("a backup of this volume is already running")
	ErrNotBegun = errors.New("VolSync did not start the backup in time")
	ErrLocked   = errors.New("the repository is in use, try again in a minute")
)

// Volume is one VolSync ReplicationSource backed by restic.
type Volume struct {
	Namespace string     `json:"namespace"`
	Name      string     `json:"name"`
	PVC       string     `json:"pvc"`
	Schedule  string     `json:"schedule"`
	Retention Retention  `json:"retention"`
	Paused    bool       `json:"paused"`
	Running   bool       `json:"running"`
	Result    string     `json:"result"` // of the last run: Successful, Failed or empty
	Message   string     `json:"message"`
	Log       string     `json:"log"`
	LastSync  *time.Time `json:"lastSync"`
	NextSync  *time.Time `json:"nextSync"`
	Duration  string     `json:"duration"`
}

// Retention is how many backups VolSync keeps.
type Retention struct {
	Last    string `json:"last,omitempty"`
	Hourly  int    `json:"hourly,omitempty"`
	Daily   int    `json:"daily,omitempty"`
	Weekly  int    `json:"weekly,omitempty"`
	Monthly int    `json:"monthly,omitempty"`
	Yearly  int    `json:"yearly,omitempty"`
	Within  string `json:"within,omitempty"`
}

// Snapshot is one backup of a volume.
type Snapshot struct {
	ID    string    `json:"id"`
	Time  time.Time `json:"time"`
	Files int64     `json:"files"`
	Size  int64     `json:"size"`
	Added int64     `json:"added"`
	// Kept backups are left alone by VolSync's retention.
	Kept bool `json:"kept"`
}

// File is an entry of a backup's folder.
type File struct {
	Name string    `json:"name"`
	Path string    `json:"path"`
	Dir  bool      `json:"dir"`
	Size int64     `json:"size"`
	Time time.Time `json:"time"`
}

// Cluster lists the volumes and starts backups.
type Cluster interface {
	Volumes(ctx context.Context) ([]Volume, error)
	// Trigger starts a backup now, leaving the schedule as it is.
	Trigger(ctx context.Context, namespace, name string) error
}

// Store reads and changes a volume's backups. repo is the volume's name.
type Store interface {
	Snapshots(ctx context.Context, repo string) ([]Snapshot, error)
	Files(ctx context.Context, repo, id, dir string) ([]File, error)
	// Dump writes a file as is, or a folder as a zip archive.
	Dump(ctx context.Context, repo, id, path string, w io.Writer) error
	Delete(ctx context.Context, repo, id string) error
	SetKept(ctx context.Context, repo, id string, kept bool) error
}
