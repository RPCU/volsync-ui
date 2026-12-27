package kube

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/RPCU/volsync-ui/internal/backup"
)

// Every database has these two CronJobs, defined in Git (atlas,
// infrastructure/backups/postgres). This app only starts Jobs from them, and
// an admission policy there refuses a Job that isn't an exact copy.
const (
	backupJob  = "postgres-backup"
	restoreJob = "postgres-restore" // suspended: only ever started from here

	batchPath          = "/apis/batch/v1"
	fromLabel          = "volsync-ui.rpcu.io/from"
	snapshotAnnotation = "volsync-ui.rpcu.io/snapshot"
)

type cronJob struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		UID       string `json:"uid"`

		CreationTimestamp time.Time `json:"creationTimestamp"`
	} `json:"metadata"`
	Spec struct {
		Schedule    string `json:"schedule"`
		Suspend     bool   `json:"suspend"`
		JobTemplate struct {
			Spec map[string]any `json:"spec"`
		} `json:"jobTemplate"`
	} `json:"spec"`
	Status struct {
		LastScheduleTime   *time.Time `json:"lastScheduleTime"`
		LastSuccessfulTime *time.Time `json:"lastSuccessfulTime"`
	} `json:"status"`
}

type job struct {
	Metadata struct {
		Name              string    `json:"name"`
		Namespace         string    `json:"namespace"`
		CreationTimestamp time.Time `json:"creationTimestamp"`
		OwnerReferences   []struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		Template struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		StartTime  *time.Time `json:"startTime"`
		Conditions []struct {
			Type               string    `json:"type"`
			Status             string    `json:"status"`
			Message            string    `json:"message"`
			LastTransitionTime time.Time `json:"lastTransitionTime"`
		} `json:"conditions"`
	} `json:"status"`
}

// end tells when the Job ended (nil while it runs) and why it failed, if so.
func (j job) end() (at *time.Time, failure string) {
	for _, c := range j.Status.Conditions {
		if c.Status != "True" {
			continue
		}
		switch c.Type {
		case "Complete":
			return &c.LastTransitionTime, ""
		case "Failed":
			return &c.LastTransitionTime, cmpOr(c.Message, "The job failed.")
		}
	}
	return nil, ""
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// databases lists the namespaces' databases that have a backup CronJob.
func (c *Client) databases(ctx context.Context) ([]backup.Volume, error) {
	var crons struct {
		Items []cronJob `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, batchPath+"/cronjobs?fieldSelector=metadata.name%3D"+backupJob, nil, &crons); err != nil {
		return nil, err
	}
	var jobs struct {
		Items []job `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, batchPath+"/jobs", nil, &jobs); err != nil {
		return nil, err
	}
	// The newest Job of each CronJob.
	latest := map[string]job{}
	for _, j := range jobs.Items {
		for _, o := range j.Metadata.OwnerReferences {
			k := j.Metadata.Namespace + "/" + o.Name
			if old, ok := latest[k]; o.Kind == "CronJob" && (!ok || j.Metadata.CreationTimestamp.After(old.Metadata.CreationTimestamp)) {
				latest[k] = j
			}
		}
	}
	out := []backup.Volume{}
	for _, cron := range crons.Items {
		v, ok := cron.database()
		if !ok {
			continue
		}
		if j, ok := latest[v.Namespace+"/"+backupJob]; ok {
			at, failure := j.end()
			v.Running = at == nil
			v.Result = "Successful"
			if failure != "" {
				v.Result, v.Log = "Failed", cmpOr(c.failureLog(ctx, j), failure)
			}
			if at != nil && j.Status.StartTime != nil {
				v.Duration = at.Sub(*j.Status.StartTime).Round(time.Second).String()
			}
		}
		if j, ok := latest[v.Namespace+"/"+restoreJob]; ok {
			at, failure := j.end()
			v.Restore = &backup.Restore{
				Snapshot: j.Spec.Template.Metadata.Annotations[snapshotAnnotation],
				Running:  at == nil,
				Failed:   failure != "",
				Ended:    at,
			}
			if failure != "" {
				v.Restore.Message = cmpOr(c.failureLog(ctx, j), failure)
			}
		}
		out = append(out, v)
	}
	return out, nil
}

var (
	daily     = regexp.MustCompile(`^(\d{1,2}) (\d{1,2}) \* \* \*$`)
	keepCount = regexp.MustCompile(`--keep-(daily|weekly) (\d+)`)
)

// database reads what the CronJob backs up from its environment variables.
func (c cronJob) database() (backup.Volume, bool) {
	raw, err := json.Marshal(c.Spec.JobTemplate.Spec)
	if err != nil {
		return backup.Volume{}, false
	}
	type container struct {
		Args []string `json:"args"`
		Env  []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"env"`
	}
	var spec struct {
		Template struct {
			Spec struct {
				Init []container `json:"initContainers"`
				Main []container `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return backup.Volume{}, false
	}
	v := backup.Volume{Namespace: c.Metadata.Namespace, Schedule: c.Spec.Schedule, Paused: c.Spec.Suspend, LastSync: c.Status.LastSuccessfulTime}
	for _, ct := range append(spec.Template.Spec.Init, spec.Template.Spec.Main...) {
		for _, e := range ct.Env {
			switch e.Name {
			case "PGDATABASE":
				v.Database = e.Value
			case "RESTIC_REPOSITORY":
				v.Name = path.Base(e.Value)
			}
		}
		for _, m := range keepCount.FindAllStringSubmatch(strings.Join(ct.Args, " "), -1) {
			n, _ := strconv.Atoi(m[2])
			if m[1] == "daily" {
				v.Retention.Daily = n
			} else {
				v.Retention.Weekly = n
			}
		}
	}
	v.PVC = v.Database
	if m := daily.FindStringSubmatch(c.Spec.Schedule); m != nil && !c.Spec.Suspend {
		minute, _ := strconv.Atoi(m[1])
		hour, _ := strconv.Atoi(m[2])
		// Like VolSync's: the first run due since the last one, so it stays in
		// the past when Kubernetes didn't start it.
		last := c.Metadata.CreationTimestamp
		for _, t := range []*time.Time{c.Status.LastScheduleTime, c.Status.LastSuccessfulTime} {
			if t != nil && t.After(last) {
				last = *t
			}
		}
		last = last.UTC()
		next := time.Date(last.Year(), last.Month(), last.Day(), hour, minute, 0, 0, time.UTC)
		if !next.After(last) {
			next = next.AddDate(0, 0, 1)
		}
		v.NextSync = &next
	}
	return v, v.Database != "" && strings.HasPrefix(v.Name, backup.DatabasePrefix)
}

// failureLog is the end of the failed container's log.
func (c *Client) failureLog(ctx context.Context, j job) string {
	type status struct {
		State struct {
			Terminated *struct {
				ExitCode int    `json:"exitCode"`
				Message  string `json:"message"`
			} `json:"terminated"`
		} `json:"state"`
	}
	var pods struct {
		Items []struct {
			Status struct {
				Init []status `json:"initContainerStatuses"`
				Main []status `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	p := "/api/v1/namespaces/" + url.PathEscape(
		j.Metadata.Namespace,
	) + "/pods?labelSelector=" + url.QueryEscape(
		"batch.kubernetes.io/job-name="+j.Metadata.Name,
	)
	if c.do(ctx, http.MethodGet, p, nil, &pods) != nil {
		return ""
	}
	for _, pod := range pods.Items {
		for _, s := range append(pod.Status.Init, pod.Status.Main...) {
			if t := s.State.Terminated; t != nil && t.ExitCode != 0 && t.Message != "" {
				return strings.TrimSpace(t.Message[max(0, len(t.Message)-1500):])
			}
		}
	}
	return ""
}

// Restore implements backup.Cluster.
func (c *Client) Restore(ctx context.Context, v backup.Volume, s backup.Snapshot) error {
	if v.Database == "" {
		return c.restoreVolume(ctx, v, s.Time)
	}
	return c.startJob(ctx, v, restoreJob, s.ID)
}

// startJob copies the CronJob's template, like `kubectl create job --from`.
func (c *Client) startJob(ctx context.Context, v backup.Volume, from, snapshot string) error {
	ns := batchPath + "/namespaces/" + url.PathEscape(v.Namespace)
	var cron cronJob
	if err := c.do(ctx, http.MethodGet, ns+"/cronjobs/"+from, nil, &cron); err != nil {
		return err
	}
	spec := cron.Spec.JobTemplate.Spec
	if snapshot != "" {
		template, ok := spec["template"].(map[string]any)
		if !ok {
			return errors.New("the CronJob has no template")
		}
		meta, ok := template["metadata"].(map[string]any)
		if !ok {
			meta = map[string]any{}
			template["metadata"] = meta
		}
		meta["annotations"] = map[string]string{snapshotAnnotation: snapshot}
	}
	return c.do(ctx, http.MethodPost, ns+"/jobs", map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata": map[string]any{
			"name":   from + "-ui-" + strings.ToLower(rand.Text()[:8]),
			"labels": map[string]string{fromLabel: from},
			// The CronJob then cleans it up with its own.
			"ownerReferences": []map[string]any{{
				"apiVersion": "batch/v1", "kind": "CronJob", "name": from, "uid": cron.Metadata.UID, "controller": true,
			}},
		},
		"spec": spec,
	}, nil)
}
