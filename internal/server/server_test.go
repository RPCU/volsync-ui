package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
