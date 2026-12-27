package kube

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RPCU/volsync-ui/internal/backup"
)

const cron = `{"metadata":{"name":"postgres-backup","namespace":"ns","uid":"u"},"spec":{"schedule":"20 2 * * *","jobTemplate":{"spec":{"backoffLimit":2,"template":{
 "metadata":{},"spec":{"initContainers":[{"name":"dump","env":[{"name":"PGDATABASE","value":"app_db"}]}],
 "containers":[{"name":"restic","args":["restic forget --keep-daily 7 --keep-weekly 4"],"env":[{"name":"RESTIC_REPOSITORY","value":"s3:https://s3.test/bucket/postgres-app"}]}]}}}}},
 "status":{"lastSuccessfulTime":"2026-12-24T02:21:00Z"}}`

type batch struct {
	jobs   string
	posted []string
}

func (b *batch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost:
		body, _ := io.ReadAll(r.Body)
		b.posted = append(b.posted, r.URL.Path+" "+r.Header.Get("Content-Type")+" "+string(body))
		io.WriteString(w, `{}`)
	case strings.HasSuffix(r.URL.Path, "/cronjobs"):
		io.WriteString(w, `{"items":[`+cron+`]}`)
	case strings.Contains(r.URL.Path, "/cronjobs/"):
		io.WriteString(w, cron)
	case strings.HasSuffix(r.URL.Path, "/jobs"):
		io.WriteString(w, `{"items":[`+b.jobs+`]}`)
	case strings.HasSuffix(r.URL.Path, "/pods"):
		io.WriteString(
			w,
			`{"items":[{"status":{"initContainerStatuses":[{"state":{"terminated":{"exitCode":0,"message":"fine"}}},{"state":{"terminated":{"exitCode":1,"message":"disk full"}}}]}}]}`,
		)
	default:
		io.WriteString(w, `{"items":[]}`)
	}
}

func newBatch(jobs string) (*Client, *batch) {
	b := &batch{jobs: jobs}
	c := &Client{base: "http://api.test", token: func() (string, error) { return "t", nil }, http: &http.Client{Transport: handler{b}}}
	return c, b
}

// handler serves requests without a network.
type handler struct{ h http.Handler }

func (h handler) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h.h.ServeHTTP(w, r)
	return w.Result(), nil
}

func TestDatabases(t *testing.T) {
	c, _ := newBatch(`
	 {"metadata":{"name":"b1","namespace":"ns","creationTimestamp":"2026-12-24T02:20:00Z","ownerReferences":[{"kind":"CronJob","name":"postgres-backup"}]},
	  "status":{"startTime":"2026-12-24T02:20:00Z","conditions":[{"type":"Complete","status":"True","lastTransitionTime":"2026-12-24T02:20:30Z"}]}},
	 {"metadata":{"name":"b2","namespace":"ns","creationTimestamp":"2026-12-24T09:00:00Z","ownerReferences":[{"kind":"CronJob","name":"postgres-backup"}]},"status":{}},
	 {"metadata":{"name":"r1","namespace":"ns","creationTimestamp":"2026-12-24T08:00:00Z","ownerReferences":[{"kind":"CronJob","name":"postgres-restore"}]},
	  "spec":{"template":{"metadata":{"annotations":{"volsync-ui.rpcu.io/snapshot":"abc"}}}},
	  "status":{"conditions":[{"type":"Failed","status":"True","message":"generic","lastTransitionTime":"2026-12-24T08:01:00Z"}]}}`)
	list, err := c.Volumes(t.Context())
	if err != nil || len(list) != 1 {
		t.Fatalf("%+v, %v", list, err)
	}
	v := list[0]
	if v.Name != "postgres-app" || v.Database != "app_db" || !v.Running || v.Retention.Daily != 7 || v.Retention.Weekly != 4 || v.LastSync == nil ||
		v.NextSync == nil {
		t.Errorf("unexpected database: %+v", v)
	}
	if r := v.Restore; r == nil || !r.Failed || r.Running || r.Snapshot != "abc" || r.Message != "disk full" {
		t.Errorf("unexpected restore: %+v", r)
	}
	if at := v.Changed(); at == nil || at.Hour() != 8 {
		t.Errorf("changed: %v", at)
	}
}

func TestNextRun(t *testing.T) {
	at := func(s string) *time.Time {
		d, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return &d
	}
	for name, tc := range map[string]struct {
		scheduled, successful *time.Time
		want                  string
	}{
		"new":                    {nil, nil, "2026-12-21T02:20:00Z"},
		"on time":                {at("2026-12-24T02:20:00Z"), at("2026-12-24T02:21:00Z"), "2026-12-25T02:20:00Z"},
		"failed, tried on time":  {at("2026-12-31T02:20:00Z"), at("2026-12-29T02:21:00Z"), "2027-01-01T02:20:00Z"},
		"backed up by hand once": {nil, at("2026-12-24T01:00:00Z"), "2026-12-24T02:20:00Z"},
	} {
		var c cronJob
		if err := json.Unmarshal([]byte(cron), &c); err != nil {
			t.Fatal(err)
		}
		c.Metadata.CreationTimestamp = *at("2026-12-20T12:00:00Z")
		c.Status.LastScheduleTime, c.Status.LastSuccessfulTime = tc.scheduled, tc.successful
		if v, ok := c.database(); !ok || v.NextSync.Format(time.RFC3339) != tc.want {
			t.Errorf("%s: %v, want %s", name, v.NextSync, tc.want)
		}
	}
}

func TestStartJobs(t *testing.T) {
	c, b := newBatch("")
	v := backup.Volume{Namespace: "ns", Name: "postgres-app", Database: "app_db"}
	if err := c.Trigger(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	if err := c.Restore(t.Context(), v, backup.Snapshot{ID: "abc"}); err != nil {
		t.Fatal(err)
	}
	if len(b.posted) != 2 {
		t.Fatalf("%q", b.posted)
	}
	var want struct {
		Spec struct {
			JobTemplate struct{ Spec map[string]any }
		}
	}
	json.Unmarshal([]byte(cron), &want)
	for i, from := range []string{"postgres-backup", "postgres-restore"} {
		where, body, _ := strings.Cut(b.posted[i], " application/json ")
		var j struct {
			Metadata struct{ Labels map[string]string }
			Spec     struct {
				Template struct {
					Metadata struct{ Annotations map[string]string }
					Spec     map[string]any
				}
			}
		}
		if err := json.Unmarshal([]byte(body), &j); err != nil || where != "/apis/batch/v1/namespaces/ns/jobs" || j.Metadata.Labels[fromLabel] != from {
			t.Errorf("%s: %s %v", from, b.posted[i], err)
		}
		// The admission policy compares exactly this.
		got, _ := json.Marshal(j.Spec.Template.Spec)
		exp, _ := json.Marshal(want.Spec.JobTemplate.Spec["template"].(map[string]any)["spec"])
		if string(got) != string(exp) {
			t.Errorf("%s: the template changed: %s", from, got)
		}
		if a := j.Spec.Template.Metadata.Annotations; (from == "postgres-restore") != (a[snapshotAnnotation] == "abc") {
			t.Errorf("%s: annotations %v", from, a)
		}
	}
}
