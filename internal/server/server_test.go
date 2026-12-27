package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RPCU/volsync-ui/internal/auth"
	"github.com/RPCU/volsync-ui/internal/backup"
	"github.com/RPCU/volsync-ui/internal/config"
	"github.com/RPCU/volsync-ui/internal/demo"
)

func start(t *testing.T, store func(*demo.Demo) backup.Store) *httptest.Server {
	t.Helper()
	d := demo.New()
	var st backup.Store = d
	if store != nil {
		st = store(d)
	}
	s, err := New(config.Config{Demo: true}, slog.New(slog.DiscardHandler), d, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv
}

func call(t *testing.T, srv *httptest.Server, method, path string, header ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

const vol = "/api/volumes/media/komga-config/backups"

func ids(t *testing.T, srv *httptest.Server) []backup.Snapshot {
	t.Helper()
	res, body := call(t, srv, "GET", vol)
	var list []backup.Snapshot
	if err := json.Unmarshal([]byte(body), &list); err != nil || res.StatusCode != 200 {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	return list
}

func TestBackups(t *testing.T) {
	srv := start(t, nil)
	list := ids(t, srv)
	if len(list) != 9 {
		t.Fatalf("%d backups", len(list))
	}
	one := vol + "/" + list[0].ID
	if res, body := call(t, srv, "PUT", one+"/kept"); res.StatusCode != 200 {
		t.Fatalf("keep: %d %s", res.StatusCode, body)
	}
	if !ids(t, srv)[0].Kept {
		t.Error("the change does not show right away")
	}
	res, body := call(t, srv, "GET", one+"/download")
	if res.StatusCode != 200 || !strings.HasPrefix(body, "PK") || !strings.Contains(res.Header.Get("Content-Disposition"), "komga-config-20") {
		t.Errorf("download: %d %v", res.StatusCode, res.Header)
	}
	if res, _ := call(t, srv, "DELETE", one); res.StatusCode != 200 || len(ids(t, srv)) != 8 {
		t.Errorf("delete: %d", res.StatusCode)
	}
	if res, _ := call(t, srv, "DELETE", one); res.StatusCode != 404 {
		t.Errorf("delete again: %d", res.StatusCode)
	}
	if res, _ := call(t, srv, "POST", vol); res.StatusCode != 202 {
		t.Errorf("create: %d", res.StatusCode)
	}
	if res, _ := call(t, srv, "POST", vol); res.StatusCode != 409 {
		t.Errorf("create twice: %d", res.StatusCode)
	}
}

func TestOutOfReach(t *testing.T) {
	srv := start(t, nil)
	id := ids(t, srv)[0].ID
	for path, want := range map[string]int{
		"/api/volumes/media/vault-mgmt/backups":                404, // a repository, but not a volume
		"/api/volumes/other/komga-config/backups":              404,
		vol + "/latest/files":                                  404,
		vol + "/" + strings.Repeat("0", 64) + "/download":      404,
		vol + "/" + id + "/files?path=etc":                     400,
		vol + "/" + id + "/files?path=/logs/../etc":            400,
		vol + "/" + id + "/files?path=/logs/":                  400,
		vol + "/" + id + "/download?path=--password-command=x": 400,
		vol + "/" + id + "/files?path=/logs":                   200,
		"/static/index.html":                                   404,
		"/static/app.js":                                       200,
	} {
		if res, body := call(t, srv, "GET", path); res.StatusCode != want {
			t.Errorf("%s: %d, want %d: %s", path, res.StatusCode, want, body)
		}
	}
}

func TestOtherSitesCantWrite(t *testing.T) {
	srv := start(t, nil)
	id := ids(t, srv)[0].ID
	if res, _ := call(t, srv, "DELETE", vol+"/"+id, "Sec-Fetch-Site", "cross-site"); res.StatusCode != 403 {
		t.Errorf("cross-site: %d", res.StatusCode)
	}
	if res, _ := call(t, srv, "POST", vol, "Origin", "https://evil.test"); res.StatusCode != 403 {
		t.Errorf("other origin: %d", res.StatusCode)
	}
	if len(ids(t, srv)) != 9 {
		t.Error("a backup is gone")
	}
}

func TestSignInRequired(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	d := demo.New()
	if _, err := New(config.Config{}, log, d, d, nil); err == nil {
		t.Fatal("started without sign-in")
	}
	a, err := auth.New(config.Config{ClientSecret: "x"}, log)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(config.Config{}, log, d, d, a)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	x := vol + "/" + strings.Repeat("0", 64)
	for _, c := range [][2]string{
		{"GET", "/api/me"},
		{"GET", "/api/volumes"},
		{"GET", vol},
		{"POST", vol},
		{"DELETE", x},
		{"PUT", x + "/kept"},
		{"DELETE", x + "/kept"},
		{"POST", x + "/restore?confirm=komga"},
		{"GET", x + "/files"},
		{"GET", x + "/download"},
	} {
		if res, body := call(t, srv, c[0], c[1]); res.StatusCode != 401 {
			t.Errorf("%s %s: %d %s", c[0], c[1], res.StatusCode, body)
		}
	}
	if res, _ := call(t, srv, "GET", "/"); res.StatusCode != 302 {
		t.Errorf("page: %d", res.StatusCode)
	}
}

// brokenDump fails after some bytes, or before any.
type brokenDump struct {
	backup.Store
	first string
}

func (b brokenDump) Dump(_ context.Context, _, _, _ string, w io.Writer) error {
	if b.first != "" {
		io.WriteString(w, b.first)
	}
	return errors.New("storage went away")
}

func TestBrokenDownload(t *testing.T) {
	srv := start(t, func(d *demo.Demo) backup.Store { return brokenDump{Store: d} })
	if res, _ := call(t, srv, "GET", vol+"/"+ids(t, srv)[0].ID+"/download"); res.StatusCode != 502 || res.Header.Get("Content-Disposition") != "" {
		t.Errorf("failed at once: %d", res.StatusCode)
	}
	srv = start(t, func(d *demo.Demo) backup.Store { return brokenDump{Store: d, first: strings.Repeat("x", 100_000)} })
	res, err := http.Get(srv.URL + vol + "/" + ids(t, srv)[0].ID + "/download")
	if err == nil {
		_, err = io.ReadAll(res.Body)
	}
	if err == nil {
		t.Error("a truncated download looks complete")
	}
}

func TestRestore(t *testing.T) {
	srv := start(t, nil)
	const db = "/api/volumes/airtrail/postgres-airtrail/backups"
	_, body := call(t, srv, "GET", db)
	var list []backup.Snapshot
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	restore := db + "/" + list[1].ID + "/restore"
	for _, c := range []struct {
		path string
		want int
	}{
		{restore, 400},
		{restore + "?confirm=postgres-airtrail", 400},
		{vol + "/" + ids(t, srv)[0].ID + "/restore?confirm=komga", 400},
		{db + "/" + strings.Repeat("0", 64) + "/restore?confirm=airtrail", 404},
		{restore + "?confirm=airtrail", 202},
		{restore + "?confirm=airtrail", 409},
		{db, 409},
	} {
		if res, body := call(t, srv, "POST", c.path); res.StatusCode != c.want {
			t.Errorf("%s: %d, want %d: %s", c.path, res.StatusCode, c.want, body)
		}
	}
	res, _ := call(t, srv, "GET", db+"/"+list[1].ID+"/download?path=/dump/airtrail.dump")
	if d := res.Header.Get("Content-Disposition"); !strings.Contains(d, "airtrail-20") || !strings.HasSuffix(d, ".dump") {
		t.Errorf("download name: %s", d)
	}
}

func TestRestoreVolume(t *testing.T) {
	srv := start(t, nil)
	chosen := ids(t, srv)[1]
	path := vol + "/" + chosen.ID + "/restore?confirm=komga-config"
	if res, body := call(t, srv, "POST", path); res.StatusCode != 202 {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	// The cleanup after the safety backup must leave it alone.
	if got := ids(t, srv)[1]; !got.Kept || !got.Time.Equal(chosen.Time) {
		t.Errorf("the chosen backup isn't kept: %+v", got)
	}
	if res, _ := call(t, srv, "POST", path); res.StatusCode != 409 {
		t.Errorf("a second restore: %d", res.StatusCode)
	}
	// The restore needs it.
	kept := vol + "/" + ids(t, srv)[1].ID
	for _, c := range [][2]string{{"DELETE", kept}, {"DELETE", kept + "/kept"}} {
		if res, _ := call(t, srv, c[0], c[1]); res.StatusCode != 409 {
			t.Errorf("%s of the backup being restored: %d", c[0], res.StatusCode)
		}
	}
	const other = "/api/volumes/media/seerr-config/backups"
	_, body := call(t, srv, "GET", other)
	var list []backup.Snapshot
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	if res, _ := call(t, srv, "POST", other+"/"+list[0].ID+"/restore?confirm=seerr-config"); res.StatusCode != 409 {
		t.Errorf("a restore of another volume meanwhile: %d", res.StatusCode)
	}
}

// slowStart is a cluster that shows nothing running until released.
type slowStart struct {
	*demo.Demo
	started atomic.Int32
	release chan struct{}
}

func (c *slowStart) Trigger(context.Context, backup.Volume) error { return c.wait() }

func (c *slowStart) Restore(context.Context, backup.Volume, backup.Snapshot) error { return c.wait() }

func (c *slowStart) wait() error {
	c.started.Add(1)
	<-c.release
	return nil
}

// Asked at the same moment, before the cluster shows anything as running.
func TestAtTheSameMoment(t *testing.T) {
	names := []string{"media/komga-config", "media/radarr-config", "media/seerr-config", "media/jellyfin-config", "dawarich/dawarich-storage"}
	for name, tc := range map[string]struct {
		paths func(srv *httptest.Server) []string
		want  int32
	}{
		"backups": {func(*httptest.Server) (out []string) {
			for _, n := range names {
				out = append(out, "/api/volumes/"+n+"/backups")
			}
			return out
		}, maxRunning},
		"restores of one database": {func(srv *httptest.Server) []string {
			const db = "/api/volumes/airtrail/postgres-airtrail/backups"
			var list []backup.Snapshot
			_, body := call(t, srv, "GET", db)
			json.Unmarshal([]byte(body), &list)
			return slices.Repeat([]string{db + "/" + list[0].ID + "/restore?confirm=airtrail"}, 5)
		}, 1},
		"restores of volumes": {func(srv *httptest.Server) (out []string) {
			for _, n := range names {
				var list []backup.Snapshot
				_, body := call(t, srv, "GET", "/api/volumes/"+n+"/backups")
				json.Unmarshal([]byte(body), &list)
				out = append(out, "/api/volumes/"+n+"/backups/"+list[0].ID+"/restore?confirm="+path.Base(n))
			}
			return out
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			c := &slowStart{Demo: demo.New(), release: make(chan struct{})}
			s, err := New(config.Config{Demo: true}, slog.New(slog.DiscardHandler), c, c, nil)
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(s.Handler())
			defer srv.Close()
			paths := tc.paths(srv)
			codes := make(chan int, len(paths))
			for _, p := range paths {
				go func() {
					res, err := http.Post(srv.URL+p, "", nil)
					if err != nil {
						codes <- 0
						return
					}
					res.Body.Close()
					codes <- res.StatusCode
				}()
			}
			for range len(paths) - int(tc.want) {
				select {
				case code := <-codes:
					if code != http.StatusConflict {
						t.Errorf("refused with %d", code)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("%d started, want %d", c.started.Load(), tc.want)
				}
			}
			close(c.release)
			for range tc.want {
				if code := <-codes; code != http.StatusAccepted {
					t.Errorf("accepted with %d", code)
				}
			}
			if n := c.started.Load(); n != tc.want {
				t.Errorf("%d started, want %d", n, tc.want)
			}
			if len(s.starting) != 0 {
				t.Errorf("left behind: %v", s.starting)
			}
		})
	}
}

// slowList answers each listing when told to.
type slowList struct {
	backup.Store
	calls chan chan []backup.Snapshot
}

func (s slowList) Snapshots(context.Context, string) ([]backup.Snapshot, error) {
	answer := make(chan []backup.Snapshot)
	s.calls <- answer
	return <-answer, nil
}

func TestListDuringAChange(t *testing.T) {
	store := slowList{calls: make(chan chan []backup.Snapshot)}
	c := newCache(store, slog.New(slog.DiscardHandler))
	got := make(chan []backup.Snapshot)
	go func() { list, _ := c.get(t.Context(), "vol", nil); got <- list }()
	first := <-store.calls
	c.invalidate("vol")
	c.peek("vol", nil)
	second := <-store.calls
	first <- []backup.Snapshot{{ID: "deleted"}}
	second <- []backup.Snapshot{{ID: "current"}}
	if list := <-got; len(list) != 1 || list[0].ID != "current" {
		t.Errorf("got %+v", list)
	}
}

// counting counts the reads of the storage.
type counting struct {
	backup.Store
	reads atomic.Int64
}

func (c *counting) Snapshots(ctx context.Context, repo string) ([]backup.Snapshot, error) {
	c.reads.Add(1)
	return c.Store.Snapshots(ctx, repo)
}

func TestWarm(t *testing.T) {
	d := demo.New()
	store := &counting{Store: d}
	s, err := New(config.Config{Demo: true}, slog.New(slog.DiscardHandler), d, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	go s.Warm(t.Context())
	list, _ := d.Volumes(t.Context())
	known := func() bool {
		s.cache.mu.Lock()
		defer s.cache.mu.Unlock()
		n := 0
		for _, e := range s.cache.repos {
			if !e.at.IsZero() {
				n++
			}
		}
		return n == len(list)
	}
	for i := 0; !known(); i++ {
		if i > 200 {
			t.Fatal("not read before the first visit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	read := store.reads.Load()
	past, later := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	s.cache.warm(list[0].Name, &past)
	if s.cache.repos[list[0].Name].loading != nil || store.reads.Load() != read {
		t.Error("read again though nothing changed")
	}
	s.cache.warm(list[0].Name, &later)
	if _, err := s.cache.get(t.Context(), list[0].Name, nil); err != nil || store.reads.Load() != read+1 {
		t.Errorf("a new backup isn't read: %d, %v", store.reads.Load()-read, err)
	}
}
