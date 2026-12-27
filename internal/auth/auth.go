// Package auth signs users in with OpenID Connect and keeps the session in an
// encrypted cookie.
package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RPCU/volsync-ui/internal/config"
)

const (
	sessionCookie = "__Host-volsync-session"
	loginCookie   = "__Host-volsync-login"
	// Group membership is checked at sign-in, so this is also how long a
	// removed admin keeps access.
	sessionTTL = 8 * time.Hour
	loginTTL   = 10 * time.Minute
	clockSkew  = time.Minute
)

// ErrForbidden means the user signed in but is not in the admin group.
var ErrForbidden = errors.New("not in the admin group")

// User is who is signed in.
type User struct {
	Subject string `json:"sub"`
	Name    string `json:"name"`
	// ID and Started let a sign-out end this session, wherever its cookie went.
	ID      string    `json:"id"`
	Started time.Time `json:"iat"`
	Expires time.Time `json:"exp"`
}

type login struct {
	State    string    `json:"state"`
	Nonce    string    `json:"nonce"`
	Verifier string    `json:"verifier"`
	Expires  time.Time `json:"exp"`
}

type provider struct {
	Issuer   string `json:"issuer"`
	Auth     string `json:"authorization_endpoint"`
	Token    string `json:"token_endpoint"`
	UserInfo string `json:"userinfo_endpoint"`
}

// Auth is the OpenID Connect client.
type Auth struct {
	cfg  config.Config
	log  *slog.Logger
	aead cipher.AEAD
	http *http.Client

	mu       sync.Mutex
	provider *provider

	// started and ended are only in memory: a restart ends every session, so it
	// can't bring back one that was signed out.
	started time.Time
	ended   map[string]time.Time // by session, until it would have expired
}

// New derives the cookie key from the client secret: rotating the secret signs
// everyone out, and there is no second secret to manage.
func New(cfg config.Config, log *slog.Logger) (*Auth, error) {
	key, err := hkdf.Key(sha256.New, []byte(cfg.ClientSecret), nil, "volsync-ui session cookie", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &Auth{
		cfg: cfg, log: log, aead: aead, http: &http.Client{Timeout: 10 * time.Second},
		started: time.Now(), ended: map[string]time.Time{},
	}, nil
}

func (a *Auth) seal(w http.ResponseWriter, name string, v any, ttl time.Duration) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	// The name is authenticated too, so one cookie can't stand in for the other.
	value := base64.RawURLEncoding.EncodeToString(a.aead.Seal(nil, nil, b, []byte(name)))
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(ttl.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	return nil
}

func (a *Auth) open(r *http.Request, name string, v any) bool {
	c, err := r.Cookie(name)
	if err != nil {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return false
	}
	b, err = a.aead.Open(nil, nil, b, []byte(name))
	return err == nil && json.Unmarshal(b, v) == nil
}

func clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

// User returns the signed-in user, if any.
func (a *Auth) User(r *http.Request) (User, bool) {
	var u User
	if !a.open(r, sessionCookie, &u) || time.Now().After(u.Expires) || u.ID == "" || u.Started.Before(a.started) {
		return User{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ended := a.ended[u.ID]; ended {
		return User{}, false
	}
	return u, true
}

// Logout ends the session, for every copy of its cookie.
func (a *Auth) Logout(w http.ResponseWriter, r *http.Request) {
	clearCookie(w, sessionCookie)
	u, ok := a.User(r)
	if !ok {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	maps.DeleteFunc(a.ended, func(_ string, until time.Time) bool { return time.Now().After(until) })
	a.ended[u.ID] = u.Expires
}

func (a *Auth) discover(ctx context.Context) (*provider, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.provider != nil {
		return a.provider, nil
	}
	var p provider
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.Issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	if err := a.json(req, &p); err != nil {
		return nil, err
	}
	if p.Issuer != a.cfg.Issuer {
		return nil, fmt.Errorf("the provider calls itself %q", p.Issuer)
	}
	for _, u := range []string{p.Auth, p.Token, p.UserInfo} {
		if !strings.HasPrefix(u, "https://") {
			return nil, fmt.Errorf("the provider's address %q is not https", u)
		}
	}
	a.provider = &p
	return a.provider, nil
}

func (a *Auth) json(req *http.Request, out any) error {
	res, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", req.URL.Path, res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
}

func (a *Auth) redirectURI() string { return a.cfg.PublicURL + "/auth/callback" }

// Login sends the browser to the provider.
func (a *Auth) Login(w http.ResponseWriter, r *http.Request) error {
	p, err := a.discover(r.Context())
	if err != nil {
		return err
	}
	l := login{State: rand.Text(), Nonce: rand.Text(), Verifier: rand.Text() + rand.Text(), Expires: time.Now().Add(loginTTL)}
	if err := a.seal(w, loginCookie, l, loginTTL); err != nil {
		return err
	}
	challenge := sha256.Sum256([]byte(l.Verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {a.cfg.ClientID},
		"redirect_uri":          {a.redirectURI()},
		"scope":                 {"openid profile email"},
		"state":                 {l.State},
		"nonce":                 {l.Nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}
	http.Redirect(w, r, p.Auth+"?"+q.Encode(), http.StatusFound)
	return nil
}

type claims struct {
	Issuer   string   `json:"iss"`
	Subject  string   `json:"sub"`
	Audience audience `json:"aud"`
	Expires  int64    `json:"exp"`
	Nonce    string   `json:"nonce"`
	Name     string   `json:"name"`
	Username string   `json:"preferred_username"`
	Groups   []string `json:"groups"`
}

// audience is a string or a list of strings.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = audience{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(a))
}

// Callback finishes the sign-in and starts the session.
func (a *Auth) Callback(w http.ResponseWriter, r *http.Request) (User, error) {
	var l login
	ok := a.open(r, loginCookie, &l) && time.Now().Before(l.Expires)
	clearCookie(w, loginCookie)
	q := r.URL.Query()
	if !ok || l.State == "" || subtle.ConstantTimeCompare([]byte(l.State), []byte(q.Get("state"))) != 1 {
		return User{}, errors.New("the sign-in expired or was started elsewhere")
	}
	if e := q.Get("error"); e != "" {
		return User{}, fmt.Errorf("the provider refused: %.60q", e)
	}
	p, err := a.discover(r.Context())
	if err != nil {
		return User{}, err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {q.Get("code")},
		"redirect_uri":  {a.redirectURI()},
		"code_verifier": {l.Verifier},
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, p.Token, strings.NewReader(form.Encode()))
	if err != nil {
		return User{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(a.cfg.ClientID), url.QueryEscape(a.cfg.ClientSecret))
	var tok struct {
		ID     string `json:"id_token"`
		Access string `json:"access_token"`
	}
	if err := a.json(req, &tok); err != nil {
		return User{}, err
	}
	c, err := a.check(tok.ID, l.Nonce)
	if err != nil {
		return User{}, err
	}
	if c.Groups == nil || c.Name == "" {
		if err := a.userInfo(r.Context(), p, tok.Access, &c); err != nil {
			return User{}, err
		}
	}
	u := User{Subject: c.Subject, Name: cmpOr(c.Name, c.Username, "Admin"), ID: rand.Text(), Started: time.Now(), Expires: time.Now().Add(sessionTTL)}
	if !slices.Contains(c.Groups, a.cfg.AdminGroup) {
		return u, ErrForbidden
	}
	return u, a.seal(w, sessionCookie, u, sessionTTL)
}

func (a *Auth) userInfo(ctx context.Context, p *provider, token string, c *claims) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.UserInfo, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	var info claims
	if err := a.json(req, &info); err != nil {
		return err
	}
	if info.Subject != c.Subject {
		return errors.New("userinfo is about someone else")
	}
	if c.Groups == nil {
		c.Groups = info.Groups
	}
	c.Name = cmpOr(c.Name, info.Name)
	c.Username = cmpOr(c.Username, info.Username)
	return nil
}

// check validates the ID token's claims. It came straight from the token
// endpoint over TLS, which OpenID Connect Core 3.1.3.7 (6) accepts in place of
// checking its signature.
func (a *Auth) check(token, nonce string) (claims, error) {
	var c claims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errors.New("the ID token is malformed")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return c, errors.New("the ID token is malformed")
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("the ID token is malformed: %w", err)
	}
	switch {
	case c.Issuer != a.cfg.Issuer:
		return c, errors.New("the ID token is from another issuer")
	case !slices.Contains(c.Audience, a.cfg.ClientID):
		return c, errors.New("the ID token is for another app")
	case time.Now().After(time.Unix(c.Expires, 0).Add(clockSkew)):
		return c, errors.New("the ID token expired")
	case nonce == "" || c.Nonce != nonce:
		return c, errors.New("the ID token is from another sign-in")
	case c.Subject == "":
		return c, errors.New("the ID token names nobody")
	}
	return c, nil
}

func cmpOr(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
