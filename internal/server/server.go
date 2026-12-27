// Package server is the HTTP side: the page, the sign-in and the JSON API.
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RPCU/volsync-ui/internal/auth"
	"github.com/RPCU/volsync-ui/internal/backup"
	"github.com/RPCU/volsync-ui/internal/config"
	"github.com/RPCU/volsync-ui/web"
)

const (
	// maxRunning limits simultaneous backups: each one attaches a few more
	// disks to a worker, and a worker VM only has so many slots.
	maxRunning   = 3
	writeTimeout = 5 * time.Minute
	// root of a backup: VolSync backs up "." from inside the volume.
	root = "/"
)

var snapshotID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Server serves the app.
type Server struct {
	cfg     config.Config
	log     *slog.Logger
	cluster backup.Cluster
	store   backup.Store
	cache   *cache
	auth    *auth.Auth // nil in demo mode
	assets  map[string]asset
	notice  *template.Template

	// The cluster shows a backup or a restore as running only some seconds
	// after it was asked for. starting holds the volumes in between, by key;
	// true is for a restore.
	mu       sync.Mutex
	starting map[string]bool
}

type asset struct {
	body []byte
	etag string
}

type userKey struct{}

// New prepares the server. a may be nil only in demo mode.
func New(cfg config.Config, log *slog.Logger, cluster backup.Cluster, store backup.Store, a *auth.Auth) (*Server, error) {
	if a == nil && !cfg.Demo {
		return nil, errors.New("sign-in is required outside demo mode")
	}
	s := &Server{
		cfg:      cfg,
		log:      log,
		cluster:  cluster,
		store:    store,
		cache:    newCache(store, log),
		auth:     a,
		assets:   map[string]asset{},
		starting: map[string]bool{},
	}
	err := fs.WalkDir(web.FS, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := web.FS.ReadFile(p)
		sum := sha256.Sum256(b)
		s.assets[strings.TrimPrefix(p, "static/")] = asset{b, `"` + hex.EncodeToString(sum[:8]) + `"`}
		return err
	})
	if err != nil {
		return nil, err
	}
	s.notice, err = template.ParseFS(web.FS, "notice.html")
	return s, err
}

// Warm keeps the volumes' backups known until ctx ends, so that nobody waits for
// the storage when opening the page, even after a restart.
func (s *Server) Warm(ctx context.Context) {
	for {
		wait := warmEvery
		list, err := s.cluster.Volumes(ctx)
		if err != nil && ctx.Err() == nil {
			wait = 15 * time.Second
			s.log.Warn("list the volumes in advance", "error", err)
		}
		for _, v := range list {
			s.cache.warm(v.Name, v.Changed())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Handler returns the routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /static/{file}", func(w http.ResponseWriter, r *http.Request) { s.asset(w, r, r.PathValue("file")) })
	mux.HandleFunc("GET /auth/login", s.login)
	mux.HandleFunc("GET /auth/callback", s.callback)
	mux.HandleFunc("GET /auth/signed-out", s.signedOut)
	mux.HandleFunc("POST /auth/logout", s.logout)

	mux.HandleFunc("GET /{$}", s.private(func(w http.ResponseWriter, r *http.Request) { s.asset(w, r, "index.html") }))
	mux.HandleFunc("GET /api/me", s.private(s.me))
	mux.HandleFunc("GET /api/volumes", s.private(s.volumes))
	const volume = "/api/volumes/{namespace}/{name}"
	mux.HandleFunc("POST "+volume+"/backups", s.private(s.create))
	mux.HandleFunc("GET "+volume+"/backups", s.private(s.snapshots))
	mux.HandleFunc("DELETE "+volume+"/backups/{id}", s.private(s.delete))
	mux.HandleFunc("PUT "+volume+"/backups/{id}/kept", s.private(s.setKept(true)))
	mux.HandleFunc("DELETE "+volume+"/backups/{id}/kept", s.private(s.setKept(false)))
	mux.HandleFunc("POST "+volume+"/backups/{id}/restore", s.private(s.restore))
	mux.HandleFunc("GET "+volume+"/backups/{id}/files", s.private(s.files))
	mux.HandleFunc("GET "+volume+"/backups/{id}/download", s.private(s.download))

	// Refuses writes coming from another site, on top of the SameSite cookie.
	return headers(http.NewCrossOriginProtection().Handler(mux))
}

func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src 'self'; "+
			"img-src 'self' https://cdn.jsdelivr.net; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) asset(w http.ResponseWriter, r *http.Request, name string) {
	a, ok := s.assets[name]
	if !ok || (name == "index.html" && r.URL.Path != "/") {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", a.etag)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(a.body))
}

// private lets only signed-in admins through.
func (s *Server) private(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.auth == nil {
			next(w, r.WithContext(context.WithValue(r.Context(), userKey{}, auth.User{Subject: "demo", Name: "Demo"})))
			return
		}
		u, ok := s.auth.User(r)
		switch {
		case ok:
			next(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
		case r.URL.Path == "/":
			http.Redirect(w, r, "/auth/login", http.StatusFound)
		default:
			fail(w, http.StatusUnauthorized, "Your session ended. Sign in again.")
		}
	}
}

type notice struct {
	Title, Text, Button string
}

func (s *Server) showNotice(w http.ResponseWriter, code int, n notice) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	if err := s.notice.Execute(w, n); err != nil {
		s.log.Warn("render page", "error", err)
	}
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	if err := s.auth.Login(w, r); err != nil {
		s.log.Warn("start sign-in", "error", err)
		s.showNotice(w, http.StatusBadGateway, notice{"Sign-in is unavailable", "The RPCU login server did not answer. Try again in a minute.", "Try again"})
	}
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	u, err := s.auth.Callback(w, r)
	switch {
	case err == nil:
		s.log.Info("signed in", "user", u.Subject, "name", u.Name)
		http.Redirect(w, r, "/", http.StatusFound)
	case errors.Is(err, auth.ErrForbidden):
		s.log.Warn("sign-in refused", "user", u.Subject, "name", u.Name, "reason", err)
		s.showNotice(w, http.StatusForbidden, notice{"Admins only", "Your account works, but only RPCU admins can open the backups.", "Use another account"})
	default:
		s.log.Warn("sign-in failed", "reason", err)
		s.showNotice(w, http.StatusBadRequest, notice{"Sign-in didn't finish", "It took too long or was started in another tab.", "Sign in again"})
	}
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if s.auth != nil {
		s.auth.Logout(w, r)
	}
	http.Redirect(w, r, "/auth/signed-out", http.StatusSeeOther)
}

func (s *Server) signedOut(w http.ResponseWriter, _ *http.Request) {
	s.showNotice(w, http.StatusOK, notice{"You're signed out", "See you next time.", "Sign in"})
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	reply(w, code, map[string]string{"error": msg})
}

// refuse answers an error: the known ones in words, the others logged.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, what string, err error) {
	switch {
	case errors.Is(err, backup.ErrNotFound):
		fail(w, http.StatusNotFound, "This backup or volume no longer exists.")
	case errors.Is(err, backup.ErrBusy):
		fail(w, http.StatusConflict, "A backup of this volume is already running.")
	case errors.Is(err, backup.ErrLocked):
		fail(w, http.StatusConflict, "The backup storage is busy with this volume. Try again in a minute.")
	case errors.Is(err, backup.ErrNotBegun):
		fail(w, http.StatusGatewayTimeout, "VolSync didn't start the backup. Check that it is running.")
	case r.Context().Err() != nil:
		// The browser left.
	default:
		s.log.Warn(what, "path", r.URL.Path, "error", err)
		fail(w, http.StatusBadGateway, "Could not "+what+". The app's logs have the details.")
	}
}

func user(r *http.Request) auth.User {
	u, _ := r.Context().Value(userKey{}).(auth.User)
	return u
}

// audit records who changed or took out what.
func (s *Server) audit(r *http.Request, action string, v backup.Volume, args ...any) {
	u := user(r)
	s.log.Info("audit", append([]any{"action", action, "user", u.Subject, "name", u.Name, "namespace", v.Namespace, "volume", v.Name}, args...)...)
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	reply(w, http.StatusOK, map[string]any{"name": user(r).Name, "demo": s.cfg.Demo})
}

type volumeView struct {
	backup.Volume
	// Loaded is false until the storage has been read once.
	Loaded     bool       `json:"loaded"`
	Unreadable bool       `json:"unreadable"`
	Copies     int        `json:"copies"`
	Kept       int        `json:"kept"`
	Size       int64      `json:"size"`
	Newest     *time.Time `json:"newest"`
}

func (s *Server) volumes(w http.ResponseWriter, r *http.Request) {
	list, err := s.cluster.Volumes(r.Context())
	if err != nil {
		s.refuse(w, r, "list the volumes", err)
		return
	}
	out := make([]volumeView, 0, len(list))
	for _, v := range list {
		snaps, ok, err := s.cache.peek(v.Name, v.Changed())
		view := volumeView{Volume: v, Loaded: ok, Unreadable: err != nil, Copies: len(snaps)}
		if len(snaps) > 0 {
			view.Size, view.Newest = snaps[0].Size, &snaps[0].Time
		}
		for _, sn := range snaps {
			if sn.Kept {
				view.Kept++
			}
		}
		out = append(out, view)
	}
	reply(w, http.StatusOK, out)
}

// volume finds the volume in the address among the cluster's, which is also
// what keeps other repositories of the bucket out of reach.
func (s *Server) volume(r *http.Request) (backup.Volume, []backup.Volume, error) {
	list, err := s.cluster.Volumes(r.Context())
	if err != nil {
		return backup.Volume{}, nil, err
	}
	i := slices.IndexFunc(list, func(v backup.Volume) bool {
		return v.Namespace == r.PathValue("namespace") && v.Name == r.PathValue("name")
	})
	if i < 0 {
		return backup.Volume{}, nil, backup.ErrNotFound
	}
	return list[i], list, nil
}

func (s *Server) snapshot(r *http.Request) (backup.Volume, backup.Snapshot, error) {
	id := r.PathValue("id")
	if !snapshotID.MatchString(id) {
		return backup.Volume{}, backup.Snapshot{}, backup.ErrNotFound
	}
	v, _, err := s.volume(r)
	if err != nil {
		return v, backup.Snapshot{}, err
	}
	list, err := s.cache.get(r.Context(), v.Name, v.Changed())
	if err != nil {
		return v, backup.Snapshot{}, err
	}
	i := slices.IndexFunc(list, func(sn backup.Snapshot) bool { return sn.ID == id })
	if i < 0 {
		return v, backup.Snapshot{}, backup.ErrNotFound
	}
	return v, list[i], nil
}

func key(v backup.Volume) string { return v.Namespace + "/" + v.Name }

// restoring is also true for one that is just starting.
func (s *Server) restoring(v backup.Volume) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starting[key(v)] || (v.Restore != nil && v.Restore.Running)
}

// begin reserves the volume in the address for a backup or a restore, or
// answers why not. check gets the volumes as they are now, those that are just
// starting included, and says what is against it. Two requests can't both pass.
func (s *Server) begin(
	w http.ResponseWriter, r *http.Request, what string, restore bool, check func(v backup.Volume, all []backup.Volume) string,
) (v backup.Volume, end func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, all, err := s.volume(r)
	if err != nil {
		s.refuse(w, r, what, err)
		return v, nil, false
	}
	for i := range all {
		if restoring, ok := s.starting[key(all[i])]; restoring {
			all[i].Restore = &backup.Restore{Running: true}
		} else if ok {
			all[i].Running = true
		}
		if key(all[i]) == key(v) {
			v = all[i]
		}
	}
	if refusal := check(v, all); refusal != "" {
		fail(w, http.StatusConflict, refusal)
		return v, nil, false
	}
	s.starting[key(v)] = restore
	return v, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.starting, key(v))
	}, true
}

func canBackUp(v backup.Volume, all []backup.Volume) string {
	running := 0
	for _, o := range all {
		if o.Running && o.Database == "" {
			running++
		}
	}
	switch {
	case v.Running:
		return "A backup of this volume is already running."
	case v.Paused:
		return "This volume's backups are paused in Git."
	case v.Restore != nil && v.Restore.Running:
		return "It is being restored. Wait for the end."
	case v.Database == "" && running >= maxRunning:
		return "Three backups are already running. Try again when one ends."
	}
	return ""
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	v, end, ok := s.begin(w, r, "start the backup", false, canBackUp)
	if !ok {
		return
	}
	defer end()
	s.audit(r, "create", v)
	if err := s.cluster.Trigger(r.Context(), v); err != nil {
		s.refuse(w, r, "start the backup", err)
		return
	}
	reply(w, http.StatusAccepted, map[string]bool{"started": true})
}

// restore replaces a volume's or a database's content. The browser sends the
// name the user typed: nothing is restored by a stray click or a wrong tab.
func (s *Server) restore(w http.ResponseWriter, r *http.Request) {
	v, sn, err := s.snapshot(r)
	if err != nil {
		s.refuse(w, r, "start the restore", err)
		return
	}
	name := v.Database
	if name == "" {
		name = v.Name
	}
	if r.URL.Query().Get("confirm") != name {
		fail(w, http.StatusBadRequest, "Type the name to confirm.")
		return
	}
	if v.Database == "" && !s.canTellApart(w, r, v, sn) {
		return
	}
	v, end, ok := s.begin(w, r, "start the restore", true, canRestore)
	if !ok {
		return
	}
	defer end()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), writeTimeout)
	defer cancel()
	// The state is backed up first, and the cleanup that may follow must not
	// remove the backup about to be restored.
	if v.Database == "" && !sn.Kept {
		err := s.store.SetKept(ctx, v.Name, sn.ID, true)
		s.cache.invalidate(v.Name)
		if err != nil {
			s.refuse(w, r, "keep the backup", err)
			return
		}
	}
	s.audit(r, "restore", v, "backup", sn.ID, "taken", sn.Time)
	if err := s.cluster.Restore(ctx, v, sn); err != nil {
		s.refuse(w, r, "start the restore", err)
		return
	}
	reply(w, http.StatusAccepted, map[string]bool{"started": true})
}

func canRestore(v backup.Volume, all []backup.Volume) string {
	switch {
	case v.Running || (v.Restore != nil && v.Restore.Running):
		return "A backup or a restore is already running here. Try again when it ends."
	case v.Database != "":
		return ""
	case v.Paused:
		return "This volume's backups are paused in Git, so its current state can't be saved first."
	}
	for _, o := range all {
		if o.Database == "" && o.Restore != nil && o.Restore.Running {
			return "Another volume is being restored. Try again when it ends."
		}
	}
	return ""
}

// canTellApart checks that VolSync, which chooses by date, to the second, will
// take this backup.
func (s *Server) canTellApart(w http.ResponseWriter, r *http.Request, v backup.Volume, sn backup.Snapshot) bool {
	list, err := s.cache.get(r.Context(), v.Name, v.Changed())
	if err != nil {
		s.refuse(w, r, "start the restore", err)
		return false
	}
	asOf := backup.AsOf(sn.Time)
	for _, o := range list {
		if o.Time.After(sn.Time) && !o.Time.After(asOf) {
			fail(w, http.StatusConflict, "Another backup was made in the same second: VolSync can't tell them apart.")
			return false
		}
	}
	return true
}

func (s *Server) snapshots(w http.ResponseWriter, r *http.Request) {
	v, _, err := s.volume(r)
	if err != nil {
		s.refuse(w, r, "list the backups", err)
		return
	}
	list, err := s.cache.get(r.Context(), v.Name, v.Changed())
	if err != nil {
		s.refuse(w, r, "list the backups", err)
		return
	}
	reply(w, http.StatusOK, list)
}

// change runs a write to the end even if the browser goes away.
func (s *Server) change(w http.ResponseWriter, r *http.Request, action, what string, f func(ctx context.Context, repo, id string) error) {
	v, sn, err := s.snapshot(r)
	if err != nil {
		s.refuse(w, r, what, err)
		return
	}
	// The restore needs its backup, under the ID and date it has now.
	if s.restoring(v) {
		fail(w, http.StatusConflict, "It is being restored. Wait for the end.")
		return
	}
	s.audit(r, action, v, "backup", sn.ID, "taken", sn.Time)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), writeTimeout)
	defer cancel()
	err = f(ctx, v.Name, sn.ID)
	s.cache.invalidate(v.Name)
	if err != nil {
		s.refuse(w, r, what, err)
		return
	}
	reply(w, http.StatusOK, map[string]bool{"done": true})
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request) {
	s.change(w, r, "delete", "delete the backup", s.store.Delete)
}

func (s *Server) setKept(kept bool) http.HandlerFunc {
	action := "release"
	if kept {
		action = "keep"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		s.change(w, r, action, "change the backup", func(ctx context.Context, repo, id string) error {
			return s.store.SetKept(ctx, repo, id, kept)
		})
	}
}

// pathIn reads ?path=, a clean absolute path inside the backup.
func pathIn(r *http.Request) (string, bool) {
	p := r.URL.Query().Get("path")
	if p == "" {
		return root, true
	}
	return p, path.IsAbs(p) && path.Clean(p) == p && !strings.ContainsRune(p, 0)
}

func (s *Server) files(w http.ResponseWriter, r *http.Request) {
	p, ok := pathIn(r)
	if !ok {
		fail(w, http.StatusBadRequest, "This folder isn't part of the backup.")
		return
	}
	v, sn, err := s.snapshot(r)
	if err != nil {
		s.refuse(w, r, "open the backup", err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readTimeout)
	defer cancel()
	list, err := s.store.Files(ctx, v.Name, sn.ID, p)
	if err != nil {
		s.refuse(w, r, "open the backup", err)
		return
	}
	reply(w, http.StatusOK, list)
}

// firstWrite sets the download's headers on the first byte, so that an error
// before it can still be answered as one.
type firstWrite struct {
	http.ResponseWriter
	begin func()
	begun bool
}

func (f *firstWrite) Write(b []byte) (int, error) {
	if !f.begun {
		f.begun = true
		f.begin()
	}
	return f.ResponseWriter.Write(b)
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	p, ok := pathIn(r)
	if !ok {
		fail(w, http.StatusBadRequest, "This file isn't part of the backup.")
		return
	}
	v, sn, err := s.snapshot(r)
	if err != nil {
		s.refuse(w, r, "download the backup", err)
		return
	}
	s.audit(r, "download", v, "backup", sn.ID, "taken", sn.Time, "path", p)

	name := path.Base(p)
	if r.URL.Query().Get("dir") == "1" || p == root {
		name = v.Name
		if p != root {
			name += "-" + path.Base(p)
		}
		name += "-" + sn.Time.UTC().Format("2006-01-02-1504") + ".zip"
	} else if v.Database != "" {
		name = strings.TrimSuffix(name, ".dump") + "-" + sn.Time.UTC().Format("2006-01-02-1504") + ".dump"
	}
	// As long as it takes; the other routes keep the server's timeouts.
	rc := http.NewResponseController(w)
	rc.SetWriteDeadline(time.Time{})
	rc.SetReadDeadline(time.Time{})
	out := &firstWrite{ResponseWriter: w, begin: func() {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}}
	err = s.store.Dump(r.Context(), v.Name, sn.ID, p, out)
	switch {
	case err == nil && !out.begun:
		out.begin() // an empty file
	case err != nil && !out.begun:
		s.refuse(w, r, "download the backup", err)
	case err != nil:
		if r.Context().Err() == nil {
			s.log.Warn("download cut short", "volume", v.Name, "path", p, "error", err)
		}
		// Break the connection so the browser reports a failed download rather
		// than saving a truncated file.
		panic(http.ErrAbortHandler)
	}
}
