package auth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/RPCU/volsync-ui/internal/config"
)

// idp is a provider whose ID token carries the given claims.
func idp(t *testing.T, claims map[string]any) *Auth {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"issuer": srv.URL, "authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token", "userinfo_endpoint": srv.URL + "/me",
		})
	})
	mux.HandleFunc("/me", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"sub": "u1", "name": "From userinfo", "groups": []string{"rpcu-admin"}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if id, secret, _ := r.BasicAuth(); id != "client" || secret != "secret" || r.FormValue("code_verifier") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		c := map[string]any{
			"iss":   srv.URL,
			"sub":   "u1",
			"aud":   "client",
			"exp":   time.Now().Add(time.Hour).Unix(),
			"nonce": r.FormValue("code"),
			"name":  "Admin",
		}
		for k, v := range claims {
			if v == nil {
				delete(c, k)
			} else {
				c[k] = v
			}
		}
		b, _ := json.Marshal(c)
		json.NewEncoder(w).Encode(map[string]string{"id_token": "e30." + base64.RawURLEncoding.EncodeToString(b) + ".sig", "access_token": "at"})
	})
	a, err := New(
		config.Config{PublicURL: "https://app.test", Issuer: srv.URL, ClientID: "client", ClientSecret: "secret", AdminGroup: "rpcu-admin"},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatal(err)
	}
	a.http = srv.Client()
	return a
}

// signIn goes through the login. The fake provider uses the code as the nonce.
func signIn(t *testing.T, a *Auth, tamper func(q url.Values)) (*httptest.ResponseRecorder, error) {
	t.Helper()
	start := httptest.NewRecorder()
	if err := a.Login(start, httptest.NewRequest("GET", "/auth/login", nil)); err != nil {
		t.Fatal(err)
	}
	to, _ := url.Parse(start.Header().Get("Location"))
	q := url.Values{"state": {to.Query().Get("state")}, "code": {to.Query().Get("nonce")}}
	if tamper != nil {
		tamper(q)
	}
	r := httptest.NewRequest("GET", "/auth/callback?"+q.Encode(), nil)
	for _, c := range start.Result().Cookies() {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	_, err := a.Callback(w, r)
	return w, err
}

func session(a *Auth, w *httptest.ResponseRecorder) (User, bool) {
	r := httptest.NewRequest("GET", "/", nil)
	for _, c := range w.Result().Cookies() {
		if c.MaxAge > 0 {
			r.AddCookie(c)
		}
	}
	return a.User(r)
}

func TestAdminGetsIn(t *testing.T) {
	a := idp(t, map[string]any{"groups": []string{"other", "rpcu-admin"}})
	w, err := signIn(t, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := session(a, w); !ok || u.Name != "Admin" || u.Subject != "u1" {
		t.Errorf("session: %+v, %v", u, ok)
	}
	for _, c := range w.Result().Cookies() {
		if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode {
			t.Errorf("weak cookie: %+v", c)
		}
	}
	// Another client secret can't read the session.
	b := idp(t, nil)
	b.aead = func() *Auth {
		n, _ := New(config.Config{ClientSecret: "rotated"}, slog.New(slog.DiscardHandler))
		return n
	}().aead
	if _, ok := session(b, w); ok {
		t.Error("the session outlived the client secret")
	}
}

func TestGroupsFromUserinfo(t *testing.T) {
	if _, err := signIn(t, idp(t, nil), nil); err != nil {
		t.Error(err)
	}
}

func TestRefused(t *testing.T) {
	for name, claims := range map[string]map[string]any{
		"not an admin":   {"groups": []string{"public-user"}},
		"empty groups":   {"groups": []string{}},
		"other audience": {"groups": []string{"rpcu-admin"}, "aud": []string{"else"}},
		"other issuer":   {"groups": []string{"rpcu-admin"}, "iss": "https://evil.test"},
		"expired":        {"groups": []string{"rpcu-admin"}, "exp": time.Now().Add(-time.Hour).Unix()},
		"other nonce":    {"groups": []string{"rpcu-admin"}, "nonce": "x"},
	} {
		a := idp(t, claims)
		w, err := signIn(t, a, nil)
		if err == nil {
			t.Errorf("%s: got in", name)
		}
		if _, ok := session(a, w); ok {
			t.Errorf("%s: has a session", name)
		}
		if name == "not an admin" && !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
	a := idp(t, map[string]any{"groups": []string{"rpcu-admin"}})
	if _, err := signIn(t, a, func(q url.Values) { q.Set("state", "x") }); err == nil {
		t.Error("another state got in")
	}
}

func TestCookiesAreNotInterchangeable(t *testing.T) {
	a := idp(t, nil)
	w := httptest.NewRecorder()
	a.seal(w, loginCookie, User{Subject: "x", Expires: time.Now().Add(time.Hour)}, time.Hour)
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: strings.TrimSpace(w.Result().Cookies()[0].Value)})
	if _, ok := a.User(r); ok {
		t.Error("the login cookie works as a session")
	}
}

func TestSignOutEndsEveryCopy(t *testing.T) {
	a := idp(t, map[string]any{"groups": []string{"rpcu-admin"}})
	stolen, err := signIn(t, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := signIn(t, a, nil)
	r := httptest.NewRequest("POST", "/auth/logout", nil)
	for _, c := range stolen.Result().Cookies() {
		r.AddCookie(c)
	}
	a.Logout(httptest.NewRecorder(), r)
	if _, ok := session(a, stolen); ok {
		t.Error("a copy of the cookie still works")
	}
	if _, ok := session(a, other); !ok {
		t.Error("another browser was signed out too")
	}
	// The list of ended sessions is lost in a restart: so are the sessions.
	a.started, a.ended = time.Now(), map[string]time.Time{}
	if _, ok := session(a, stolen); ok {
		t.Error("a restart brought the session back")
	}
	if _, ok := session(a, other); ok {
		t.Error("a session from before the restart works")
	}
}
