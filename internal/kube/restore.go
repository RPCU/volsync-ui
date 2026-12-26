package kube

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/RPCU/volsync-ui/internal/backup"
)

// Restoring a volume needs its app stopped, without changing anything Flux,
// kro or OpenChoreo would put back. So the app's Deployment is left alone: the
// ReplicationDestination that will restore carries a label, and an admission
// policy (atlas, infrastructure/backups/volumes/policy.yaml) holds every new
// pod that uses the volume while a labelled one exists. Deleting the app's pod
// then stops it, deleting the held one brings it back.
//
// The steps are kept on the ReplicationDestination: a restart of this app
// resumes where it was. It stays afterwards, as the record of the last restore.
const (
	restoreLabel = "volsync-ui.rpcu.io/restore"
	holding      = "true"
	released     = "done"
	restoreGate  = "volsync-ui.rpcu.io/restore"
	heldPrefix   = "being-restored-" // the policy renames the held pod's volume

	stepAnnotation   = "volsync-ui.rpcu.io/step"
	sinceAnnotation  = "volsync-ui.rpcu.io/since" // when the step began
	beforeAnnotation = "volsync-ui.rpcu.io/last-backup"
	takenAnnotation  = "volsync-ui.rpcu.io/taken"
	endedAnnotation  = "volsync-ui.rpcu.io/ended"
	errorAnnotation  = "volsync-ui.rpcu.io/error"

	stepStop    = "stopping"
	stepSave    = "saving"
	stepRestore = "restoring"
	stepStart   = "starting"
	stepDone    = "done"

	restoreTrigger = "restore"
	restorePoll    = 2 * time.Second
	// The policy sees a new ReplicationDestination with a small delay, and a
	// controller takes a moment to replace a pod.
	quietChecks = 4
	stopTimeout = 10 * time.Minute
	saveTimeout = 2 * time.Hour
	// VolSync tries again by itself after a failure.
	retryFor       = 10 * time.Minute
	restoreTimeout = 4 * time.Hour
)

type destination struct {
	Metadata struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Restic *struct {
			DestinationPVC string `json:"destinationPVC"`
		} `json:"restic"`
	} `json:"spec"`
	Status struct {
		LastManualSync    string `json:"lastManualSync"`
		LatestMoverStatus struct {
			Result string `json:"result"`
			Logs   string `json:"logs"`
		} `json:"latestMoverStatus"`
	} `json:"status"`
}

func (d destination) key() string  { return d.Metadata.Namespace + "/" + d.Metadata.Name }
func (d destination) step() string { return d.Metadata.Annotations[stepAnnotation] }
func (d destination) path() string { return destinationPath(d.Metadata.Namespace, d.Metadata.Name) }

func (d destination) time(annotation string) *time.Time {
	t, err := time.Parse(time.RFC3339Nano, d.Metadata.Annotations[annotation])
	if err != nil {
		return nil
	}
	return &t
}

func (d destination) restore() *backup.Restore {
	message := d.Metadata.Annotations[errorAnnotation]
	return &backup.Restore{
		Taken: d.time(takenAnnotation), Step: d.step(), Running: d.step() != stepDone,
		Failed: message != "", Message: message, Ended: d.time(endedAnnotation),
	}
}

func destinationPath(namespace, name string) string {
	p := apiPath + "/namespaces/" + url.PathEscape(namespace) + "/replicationdestinations"
	if name != "" {
		p += "/" + url.PathEscape(name)
	}
	return p
}

func (c *Client) restores(ctx context.Context) ([]destination, error) {
	var l struct {
		Items []destination `json:"items"`
	}
	err := c.do(ctx, http.MethodGet, apiPath+"/replicationdestinations?labelSelector="+url.QueryEscape(restoreLabel), nil, &l)
	return l.Items, err
}

// restoreVolume creates the ReplicationDestination, paused: RunRestores does
// the rest. taken is the backup's date, the only way VolSync can choose one.
func (c *Client) restoreVolume(ctx context.Context, v backup.Volume, taken time.Time) error {
	var src struct {
		Spec struct {
			SourcePVC string         `json:"sourcePVC"`
			Restic    map[string]any `json:"restic"`
		} `json:"spec"`
	}
	if err := c.do(ctx, http.MethodGet, sourcePath(v.Namespace, v.Name), nil, &src); err != nil {
		return err
	}
	// The record of the previous restore.
	if err := c.do(ctx, http.MethodDelete, destinationPath(v.Namespace, v.Name), nil, nil); err != nil && !errors.Is(err, backup.ErrNotFound) {
		return err
	}
	restic := map[string]any{
		"copyMethod":         "Direct",
		"destinationPVC":     src.Spec.SourcePVC,
		"enableFileDeletion": true,
		"cleanupCachePVC":    true,
		"restoreAsOf":        backup.AsOf(taken).Format(time.RFC3339),
	}
	for _, k := range []string{"repository", "customCA", "cacheCapacity", "cacheStorageClassName", "moverSecurityContext"} {
		if value, ok := src.Spec.Restic[k]; ok {
			restic[k] = value
		}
	}
	return c.do(ctx, http.MethodPost, destinationPath(v.Namespace, ""), map[string]any{
		"apiVersion": "volsync.backube/v1alpha1",
		"kind":       "ReplicationDestination",
		"metadata": map[string]any{
			"name":   v.Name,
			"labels": map[string]string{restoreLabel: holding},
			"annotations": map[string]string{
				stepAnnotation: stepStop, sinceAnnotation: stamp(time.Now()), takenAnnotation: stamp(taken),
			},
		},
		"spec": map[string]any{
			"paused":  true,
			"trigger": map[string]string{"manual": restoreTrigger},
			"restic":  restic,
		},
	}, nil)
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// RunRestores moves the restores in progress forward, until ctx ends.
func (c *Client) RunRestores(ctx context.Context, log *slog.Logger, store backup.Store) {
	quiet := map[string]int{}
	for {
		list, err := c.restores(ctx)
		if err != nil && ctx.Err() == nil {
			log.Warn("look for restores", "error", err)
		}
		for _, d := range list {
			if d.step() == stepDone || d.Spec.Restic == nil {
				continue
			}
			before := d.step()
			after, err := c.advance(ctx, store, d, quiet)
			if err != nil && ctx.Err() == nil {
				log.Warn("restore", "volume", d.key(), "step", before, "error", err)
			} else if after != before {
				log.Info("restore", "volume", d.key(), "finished", before, "next", after)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(c.restorePoll):
		}
	}
}

// advance does what the current step still needs and returns the step it is
// in afterwards. An error is tried again at the next round.
func (c *Client) advance(ctx context.Context, store backup.Store, d destination, quiet map[string]int) (string, error) {
	step := d.step()
	since := time.Duration(0)
	if t := d.time(sinceAnnotation); t != nil {
		since = time.Since(*t)
	}
	left, err := c.removePods(ctx, d, step == stepStart)
	if err != nil {
		return step, err
	}
	if left > 0 {
		quiet[d.key()] = 0
	} else {
		quiet[d.key()]++
	}
	stopped := quiet[d.key()] >= quietChecks

	switch step {
	case stepStop:
		if !stopped {
			if since > stopTimeout {
				return c.finish(ctx, d, "The app could not be stopped. Nothing was changed.")
			}
			return step, nil
		}
		var s source
		if err := c.do(ctx, http.MethodGet, sourcePath(d.Metadata.Namespace, d.Metadata.Name), nil, &s); err != nil {
			return step, err
		}
		before := time.Time{}
		if s.Status.LastSyncTime != nil {
			before = *s.Status.LastSyncTime
		}
		err := c.Trigger(ctx, backup.Volume{Namespace: d.Metadata.Namespace, Name: d.Metadata.Name})
		if err != nil {
			if since > stopTimeout {
				return c.finish(ctx, d, "The current state could not be backed up. Nothing was changed.")
			}
			return step, err
		}
		return c.next(ctx, d, stepSave, map[string]any{beforeAnnotation: stamp(before)}, nil)

	case stepSave:
		var s source
		if err := c.do(ctx, http.MethodGet, sourcePath(d.Metadata.Namespace, d.Metadata.Name), nil, &s); err != nil {
			return step, err
		}
		before := d.time(beforeAnnotation)
		ended := s.Status.LastSyncTime != nil && before != nil && s.Status.LastSyncTime.After(*before)
		switch {
		case ended && s.Status.LatestMoverStatus.Result == "Successful":
			// Not found: VolSync skips an empty volume, there is nothing to save.
			if err := store.MarkSafety(ctx, d.Metadata.Name, *before); err != nil && !errors.Is(err, backup.ErrNotFound) {
				if since > saveTimeout {
					return c.finish(ctx, d, "The backup of the current state could not be marked. Nothing was changed.")
				}
				return step, err
			}
			return c.next(ctx, d, stepRestore, nil, map[string]any{"paused": false})
		case since > saveTimeout, s.Status.LatestMoverStatus.Result == "Failed" && since > retryFor:
			return c.finish(ctx, d, "The current state could not be backed up. Nothing was changed.")
		}

	case stepRestore:
		m := d.Status.LatestMoverStatus
		switch {
		case d.Status.LastManualSync == restoreTrigger:
			return c.finish(ctx, d, "")
		case since > restoreTimeout, m.Result == "Failed" && since > retryFor:
			return c.finish(ctx, d, "Files may be missing or mixed: restore again, or go back to the backup marked “Before restore”.\n"+tail(m.Logs, 1000))
		}

	case stepStart:
		if stopped {
			delete(quiet, d.key())
			return c.next(ctx, d, stepDone, nil, nil)
		}

	default:
		return step, fmt.Errorf("unknown step %q", step)
	}
	return step, nil
}

func tail(s string, n int) string { return strings.TrimSpace(s[max(0, len(s)-n):]) }

func (c *Client) next(ctx context.Context, d destination, step string, annotations, spec map[string]any) (string, error) {
	if annotations == nil {
		annotations = map[string]any{}
	}
	annotations[stepAnnotation], annotations[sinceAnnotation] = step, stamp(time.Now())
	meta := map[string]any{"annotations": annotations}
	if step == stepStart {
		meta["labels"] = map[string]string{restoreLabel: released}
	}
	patch := map[string]any{"metadata": meta}
	if spec != nil {
		patch["spec"] = spec
	}
	if err := c.do(ctx, http.MethodPatch, d.path(), patch, nil); err != nil {
		return d.step(), err
	}
	return step, nil
}

// finish lets the app start again, whatever happened.
func (c *Client) finish(ctx context.Context, d destination, failure string) (string, error) {
	return c.next(ctx, d, stepStart, map[string]any{endedAnnotation: stamp(time.Now()), errorAnnotation: failure}, map[string]any{"paused": true})
}

// removePods deletes the pods that use the volume or, once the restore is
// over, those still held for it. It returns how many it found.
func (c *Client) removePods(ctx context.Context, d destination, held bool) (int, error) {
	claim := d.Spec.Restic.DestinationPVC
	if held {
		claim = heldPrefix + claim
	}
	pods := "/api/v1/namespaces/" + url.PathEscape(d.Metadata.Namespace) + "/pods"
	var l struct {
		Items []struct {
			Metadata struct {
				Name              string            `json:"name"`
				Labels            map[string]string `json:"labels"`
				DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
			} `json:"metadata"`
			Spec struct {
				Volumes []struct {
					Claim *struct {
						Name string `json:"claimName"`
					} `json:"persistentVolumeClaim"`
				} `json:"volumes"`
			} `json:"spec"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, pods, nil, &l); err != nil {
		return 0, err
	}
	found := 0
	for _, p := range l.Items {
		uses := false
		for _, v := range p.Spec.Volumes {
			uses = uses || (v.Claim != nil && v.Claim.Name == claim)
		}
		ended := p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed"
		if !uses || ended || p.Metadata.Labels["app.kubernetes.io/created-by"] == "volsync" {
			continue
		}
		found++
		if p.Metadata.DeletionTimestamp != nil {
			continue
		}
		if err := c.do(ctx, http.MethodDelete, pods+"/"+url.PathEscape(p.Metadata.Name), nil, nil); err != nil && !errors.Is(err, backup.ErrNotFound) {
			return found, err
		}
	}
	return found, nil
}
