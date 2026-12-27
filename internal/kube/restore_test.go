package kube

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RPCU/volsync-ui/internal/backup"
)

// cluster is an app with one volume. Its controller replaces a deleted pod at
// once; the policy holds the replacement while the restore is labelled.
type cluster struct {
	mu sync.Mutex

	noPolicy   bool   // the hold is missing
	noDelete   bool   // pods can't be deleted
	noSource   bool   // the ReplicationSource is removed during the safety backup
	comesBack  bool   // the app starts again during the safety backup
	stopping   int    // how many looks its pod takes to go away
	saveResult string // of the safety backup
	copyResult string // of the restore

	dest     map[string]any
	manual   any
	lastSync string
	claim    string // of the app's pod
	started  int
	log      []string
}

func (c *cluster) held() bool {
	labels, _ := c.dest["metadata"].(map[string]any)["labels"].(map[string]any)
	return !c.noPolicy && labels[restoreLabel] == holding
}

func (c *cluster) step() string {
	s, _ := c.dest["metadata"].(map[string]any)["annotations"].(map[string]any)[stepAnnotation].(string)
	return s
}

func (c *cluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	switch p := r.URL.Path; {
	case strings.HasSuffix(p, "/pods"):
		reply(map[string]any{"items": []any{
			map[string]any{
				"metadata": map[string]any{"name": "app"}, "status": map[string]any{"phase": "Running"},
				"spec": map[string]any{"volumes": []any{map[string]any{}, map[string]any{"persistentVolumeClaim": map[string]any{"claimName": c.claim}}}},
			},
			map[string]any{
				"metadata": map[string]any{"name": "mover", "labels": map[string]any{"app.kubernetes.io/created-by": "volsync"}},
				"spec":     map[string]any{"volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "pvc"}}}},
			},
			map[string]any{
				"metadata": map[string]any{"name": "neighbour"},
				"spec":     map[string]any{"volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "other"}}}},
			},
		}})
	case strings.Contains(p, "/pods/"):
		if !strings.HasSuffix(p, "/app") {
			c.log = append(c.log, "deleted "+p)
		}
		if c.noDelete {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		if c.stopping--; c.stopping > 0 {
			return
		}
		c.claim = "pvc"
		if c.held() {
			c.claim = heldPrefix + "pvc"
			c.log = append(c.log, "held")
		} else {
			c.started++
		}
		reply(map[string]any{})
	case strings.HasSuffix(p, "/replicationsources/vol") && c.noSource && c.dest != nil && c.step() == stepSave:
		http.NotFound(w, r)
	case strings.HasSuffix(p, "/replicationsources/vol"):
		if r.Method == http.MethodPatch {
			c.manual = body["spec"].(map[string]any)["trigger"].(map[string]any)["manual"]
			if c.manual != nil {
				c.log = append(c.log, "saved with "+c.claim)
				if c.saveResult == "Successful" {
					c.lastSync = "2026-12-26T05:00:00Z"
				}
			}
		}
		status := map[string]any{"lastSyncTime": c.lastSync, "latestMoverStatus": map[string]any{"result": c.saveResult}}
		if c.saveResult != "Successful" && c.manual != nil {
			status["lastSyncStartTime"] = "2026-12-26T05:00:00Z"
		}
		reply(map[string]any{
			"metadata": map[string]any{"name": "vol", "namespace": "ns"}, "status": status,
			"spec": map[string]any{"sourcePVC": "pvc", "restic": map[string]any{
				"repository": "secret", "retain": map[string]any{"daily": 7}, "moverSecurityContext": map[string]any{"runAsUser": 1000},
			}},
		})
	case strings.HasSuffix(p, "/replicationdestinations") && r.Method == http.MethodPost:
		c.dest = body
		c.dest["metadata"].(map[string]any)["namespace"] = "ns"
		reply(body)
	case strings.HasSuffix(p, "/replicationdestinations"):
		items := []any{}
		if c.dest != nil {
			items = append(items, c.dest)
		}
		reply(map[string]any{"items": items})
	case strings.HasSuffix(p, "/replicationdestinations/vol") && r.Method == http.MethodPatch:
		merge(c.dest, body)
		if c.comesBack && c.step() == stepSave {
			c.comesBack, c.claim, c.stopping = false, "pvc", 3
		}
		if spec, _ := body["spec"].(map[string]any); spec["paused"] == false {
			c.log = append(c.log, "restored with "+c.claim)
			status := map[string]any{"latestMoverStatus": map[string]any{"result": c.copyResult, "logs": "disk full"}}
			if c.copyResult == "Successful" {
				status["lastManualSync"] = restoreTrigger
			}
			c.dest["status"] = status
		}
		reply(c.dest)
	default:
		http.NotFound(w, r)
	}
}

func merge(into, patch map[string]any) {
	for k, v := range patch {
		if m, ok := v.(map[string]any); ok {
			if old, ok := into[k].(map[string]any); ok {
				merge(old, m)
				continue
			}
		}
		into[k] = v
	}
}

type safety struct {
	backup.Store
	marked int
	err    error
	gone   bool // the chosen backup was deleted
}

var taken = time.Date(2026, 12, 24, 5, 0, 0, 500, time.UTC)

func (s *safety) Snapshots(context.Context, string) ([]backup.Snapshot, error) {
	list := []backup.Snapshot{{Time: taken.Add(24 * time.Hour)}, {Time: taken}, {Time: taken.Add(-24 * time.Hour)}}
	if s.gone {
		list = slices.Delete(list, 1, 2)
	}
	return list, nil
}

func (s *safety) MarkSafety(context.Context, string, time.Time) error { s.marked++; return s.err }

func restoreClient(t *testing.T, c *cluster) *Client {
	c.lastSync, c.claim = "2026-12-25T05:00:00Z", "pvc"
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	k := &Client{base: srv.URL, token: func() (string, error) { return "t", nil }, http: srv.Client(), poll: time.Millisecond, restorePoll: time.Millisecond}
	if err := k.Restore(t.Context(), backup.Volume{Namespace: "ns", Name: "vol"}, backup.Snapshot{Time: taken}); err != nil {
		t.Fatal(err)
	}
	return k
}

// run drives the restore until its record is final. age makes the step that is
// meant to fail look that old, to reach its time limit.
func run(t *testing.T, k *Client, c *cluster, s backup.Store, age time.Duration) *backup.Restore {
	t.Helper()
	quiet := map[string]int{}
	for range 200 {
		list, err := k.restores(t.Context())
		if err != nil || len(list) != 1 {
			t.Fatalf("%v, %v", list, err)
		}
		d := list[0]
		if d.step() == stepDone {
			return d.restore()
		}
		if (d.step() == stepStop) == c.noPolicy {
			d.Metadata.Annotations[sinceAnnotation] = stamp(time.Now().Add(-age))
		}
		if _, err := k.advance(t.Context(), s, d, quiet); err != nil && age == 0 {
			t.Fatal(err)
		}
	}
	t.Fatalf("not finished: %v", c.log)
	return nil
}

func TestRestoreVolume(t *testing.T) {
	c, s := &cluster{saveResult: "Successful", copyResult: "Successful"}, &safety{}
	k := restoreClient(t, c)

	spec := c.dest["spec"].(map[string]any)
	restic := spec["restic"].(map[string]any)
	if spec["paused"] != true || restic["destinationPVC"] != "pvc" || restic["repository"] != "secret" ||
		restic["restoreAsOf"] != "2026-12-24T05:00:01Z" || restic["retain"] != nil || restic["moverSecurityContext"] == nil {
		t.Errorf("unexpected restore: %v", spec)
	}

	r := run(t, k, c, s, 0)
	if r.Failed || r.Running || r.Ended == nil || s.marked != 1 {
		t.Errorf("%+v, marked %d", r, s.marked)
	}
	// Saved and restored with the app stopped, which then started once.
	want := "held, saved with being-restored-pvc, restored with being-restored-pvc"
	if got := strings.Join(c.log, ", "); got != want {
		t.Errorf("got %s", got)
	}
	if c.claim != "pvc" || c.started != 1 || c.manual != nil {
		t.Errorf("claim %s, started %d, trigger %v", c.claim, c.started, c.manual)
	}
}

func TestRestoreEmptyVolume(t *testing.T) {
	c := &cluster{saveResult: "Successful", copyResult: "Successful"}
	if r := run(t, restoreClient(t, c), c, &safety{err: backup.ErrNotFound}, 0); r.Failed {
		t.Errorf("%+v", r)
	}
}

func TestRestoreFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		cluster *cluster
		want    string
		copied  bool
	}{
		"the app can't be stopped": {&cluster{noPolicy: true, saveResult: "Successful", copyResult: "Successful"}, "could not be stopped. Nothing", false},
		"no safety backup":         {&cluster{saveResult: "Failed", copyResult: "Successful"}, "could not be backed up. Nothing", false},
		"the copy fails":           {&cluster{saveResult: "Successful", copyResult: "Failed"}, "disk full", true},
	} {
		t.Run(name, func(t *testing.T) {
			c := tc.cluster
			r := run(t, restoreClient(t, c), c, &safety{}, retryFor+time.Second)
			if !r.Failed || !strings.Contains(r.Message, tc.want) {
				t.Errorf("%+v", r)
			}
			if copied := strings.Contains(strings.Join(c.log, " "), "restored with"); copied != tc.copied {
				t.Errorf("copied: %v", c.log)
			}
			if c.claim != "pvc" || c.started == 0 {
				t.Errorf("the app was not started again: %s", c.claim)
			}
		})
	}
}

// Whatever goes wrong before the files are touched, they aren't, and the
// restore ends: until then the app is stopped and no other can start.
func TestRestoreGivesUp(t *testing.T) {
	for name, tc := range map[string]struct {
		cluster *cluster
		store   *safety
		step    string // that takes too long
		want    string
	}{
		"pods can't be deleted":  {&cluster{noDelete: true}, &safety{}, stepStop, "403"},
		"no longer in Git":       {&cluster{noSource: true}, &safety{}, stepSave, "not found"},
		"the chosen one is gone": {&cluster{}, &safety{gone: true}, "", "no longer exists"},
	} {
		t.Run(name, func(t *testing.T) {
			c := tc.cluster
			c.saveResult, c.copyResult = "Successful", "Successful"
			k, quiet := restoreClient(t, c), map[string]int{}
			for range 100 {
				list, err := k.restores(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				d := list[0]
				if d.step() == stepDone {
					break
				}
				if d.step() == tc.step {
					d.Metadata.Annotations[sinceAnnotation] = stamp(time.Now().Add(-saveTimeout - time.Second))
				}
				k.advance(t.Context(), tc.store, d, quiet)
			}
			list, _ := k.restores(t.Context())
			r := list[0].restore()
			if r.Running || !strings.Contains(r.Message, tc.want) || !strings.Contains(r.Message, "Nothing was changed") {
				t.Errorf("%+v", r)
			}
			if c.claim != "pvc" || strings.Contains(strings.Join(c.log, " "), "restored with") {
				t.Errorf("claim %s, %v", c.claim, c.log)
			}
		})
	}
}

func TestRestoreWaitsForTheAppToStop(t *testing.T) {
	c := &cluster{saveResult: "Successful", copyResult: "Successful", comesBack: true}
	if r := run(t, restoreClient(t, c), c, &safety{}, 0); r.Failed {
		t.Errorf("%+v", r)
	}
	if got := strings.Join(c.log, ", "); !strings.HasSuffix(got, "held, restored with being-restored-pvc") {
		t.Errorf("got %s", got)
	}
}

func TestOneRestoreAtATime(t *testing.T) {
	c := &cluster{saveResult: "Successful", copyResult: "Successful"}
	k := restoreClient(t, c)
	again := func() error {
		return k.Restore(t.Context(), backup.Volume{Namespace: "ns", Name: "vol"}, backup.Snapshot{Time: taken})
	}
	if err := again(); !errors.Is(err, backup.ErrBusy) {
		t.Errorf("replaced one in progress: %v", err)
	}
}

func TestRunRestoresResumes(t *testing.T) {
	c := &cluster{saveResult: "Successful", copyResult: "Successful"}
	k := restoreClient(t, c)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Restarted every few milliseconds, it still ends.
	for deadline := time.Now().Add(20 * time.Second); ; {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
		k.RunRestores(ctx, log, &safety{})
		cancel()
		list, err := k.restores(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if list[0].step() == stepDone {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stuck at %s", list[0].step())
		}
	}
}
