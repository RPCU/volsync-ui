package kube

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RPCU/volsync-ui/internal/backup"
)

// api is a tiny ReplicationSource API. VolSync "starts" two reads after a
// manual trigger is set.
type api struct {
	manual  any
	running bool
	reads   int
	patches []string
}

func (a *api) object() map[string]any {
	status := map[string]any{"lastSyncTime": "2026-12-24T03:00:00Z", "lastSyncDuration": "4m21.9s", "latestMoverStatus": map[string]any{"result": "Successful"}}
	if a.running {
		status["lastSyncStartTime"] = "2026-12-24T04:00:00Z"
	}
	return map[string]any{
		"metadata": map[string]any{"name": "vol", "namespace": "ns"},
		"spec": map[string]any{
			"sourcePVC": "pvc", "restic": map[string]any{"retain": map[string]any{"daily": 7}},
			"trigger": map[string]any{"schedule": "0 3 * * *", "manual": a.manual},
		},
		"status": status,
	}
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPatch:
		b, _ := io.ReadAll(r.Body)
		a.patches = append(a.patches, string(b))
		var p struct {
			Spec struct{ Trigger map[string]any }
		}
		json.Unmarshal(b, &p)
		a.manual = p.Spec.Trigger["manual"]
	case strings.HasSuffix(r.URL.Path, "/replicationsources"):
		rclone := map[string]any{"metadata": map[string]any{"name": "other"}, "spec": map[string]any{}}
		json.NewEncoder(w).Encode(map[string]any{"items": []any{a.object(), rclone}})
		return
	case strings.HasPrefix(r.URL.Path, "/apis/batch/"):
		io.WriteString(w, `{"items":[]}`)
		return
	default:
		if a.reads++; a.manual != nil && a.reads > 2 {
			a.running = true
		}
	}
	json.NewEncoder(w).Encode(a.object())
}

func client(t *testing.T, a *api) *Client {
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	return &Client{base: srv.URL, token: func() (string, error) { return "t", nil }, http: srv.Client(), poll: time.Millisecond}
}

func TestVolumes(t *testing.T) {
	list, err := client(t, &api{}).Volumes(t.Context())
	if err != nil || len(list) != 1 {
		t.Fatalf("%v, %v", list, err)
	}
	if v := list[0]; v.PVC != "pvc" || v.Schedule != "0 3 * * *" || v.Retention.Daily != 7 || v.Duration != "4m22s" || v.Running {
		t.Errorf("unexpected volume: %+v", v)
	}
}

func TestTriggerRemovesItselfAndOnlyTouchesManual(t *testing.T) {
	a := &api{}
	c := client(t, a)
	if err := c.Trigger(t.Context(), backup.Volume{Namespace: "ns", Name: "vol"}); err != nil {
		t.Fatal(err)
	}
	if len(a.patches) != 2 || !strings.Contains(a.patches[0], manualPrefix) || a.patches[1] != `{"spec":{"trigger":{"manual":null}}}` {
		t.Errorf("patches: %q", a.patches)
	}
	if err := c.Trigger(t.Context(), backup.Volume{Namespace: "ns", Name: "vol"}); !errors.Is(err, backup.ErrBusy) {
		t.Errorf("while running: %v", err)
	}
}

func TestCleanLeftovers(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	for manual, want := range map[string]int{manualPrefix + "1000": 1, "someone-else": 0, manualPrefix + "99999999999": 0} {
		a := &api{manual: manual}
		client(t, a).cleanOnce(t.Context(), log)
		if len(a.patches) != want {
			t.Errorf("%s: %d patches, want %d", manual, len(a.patches), want)
		}
	}
}
