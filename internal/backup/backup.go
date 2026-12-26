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

// DatabasePrefix starts the name of a database's repository.
const DatabasePrefix = "postgres-"

// Volume is something backed up with restic: a VolSync ReplicationSource, or a
// Postgres database dumped by a CronJob when Database is set. Name is also the
// name of its repository.
type Volume struct {
	Namespace string     `json:"namespace"`
	Name      string     `json:"name"`
	Database  string     `json:"database,omitempty"`
	Restore   *Restore   `json:"restore,omitempty"`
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

// Restore is the last restore of a volume or a database. A volume's is known by
// the backup's date, which stays the same when the backup is kept or released.
type Restore struct {
	Snapshot string     `json:"snapshot,omitempty"`
	Taken    *time.Time `json:"taken,omitempty"`
	Step     string     `json:"step,omitempty"`
	Running  bool       `json:"running"`
	Failed   bool       `json:"failed"`
	Message  string     `json:"message"`
	Ended    *time.Time `json:"ended"`
}

// Changed is when the repository last got a new backup, as far as the cluster
// knows: a restore first saves the current state.
func (v Volume) Changed() *time.Time {
	t := v.LastSync
	if r := v.Restore; r != nil && r.Ended != nil && (t == nil || r.Ended.After(*t)) {
		t = r.Ended
	}
	return t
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
	// Kept backups are left alone by the retention.
	Kept bool `json:"kept"`
	// Safety backups were made by a restore, of the state it replaced. They
	// are kept too.
	Safety bool `json:"safety"`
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
	Trigger(ctx context.Context, v Volume) error
	// Restore starts replacing the content with a backup's. A volume's app is
	// stopped meanwhile.
	Restore(ctx context.Context, v Volume, s Snapshot) error
}

// AsOf is the date that makes VolSync restore a backup taken at t: it takes the
// last one up to that date, which has no fractions of a second.
func AsOf(t time.Time) time.Time {
	if u := t.UTC().Truncate(time.Second); u.Equal(t) {
		return u
	}
	return t.UTC().Truncate(time.Second).Add(time.Second)
}

// Store reads and changes a volume's backups. repo is the volume's name.
type Store interface {
	Snapshots(ctx context.Context, repo string) ([]Snapshot, error)
	Files(ctx context.Context, repo, id, dir string) ([]File, error)
	// Dump writes a file as is, or a folder as a zip archive.
	Dump(ctx context.Context, repo, id, path string, w io.Writer) error
	Delete(ctx context.Context, repo, id string) error
	SetKept(ctx context.Context, repo, id string, kept bool) error
	// MarkSafety marks the newest backup, which must be from after the given
	// date, as the state a restore replaced.
	MarkSafety(ctx context.Context, repo string, after time.Time) error
}
