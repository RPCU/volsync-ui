// Package config reads the VOLSYNC_UI_* environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Config is the validated configuration.
type Config struct {
	// Port is LISTEN_PORT: Kubernetes sets VOLSYNC_UI_PORT=tcp://… itself for a
	// Service named volsync-ui.
	Port string
	// Demo serves made-up volumes without login, cluster or storage.
	Demo bool

	// PublicURL is the address users open, e.g. https://volsync.example.
	PublicURL    string
	Issuer       string
	ClientID     string
	ClientSecret string
	// AdminGroup is the only group allowed in.
	AdminGroup string

	// RepositoryBase + "/" + the ReplicationSource's name is its restic repository.
	RepositoryBase string
	ResticPassword string
	AccessKeyID    string
	SecretKey      string
	Region         string
	// CACert is the PEM certificate the storage is checked against (optional).
	CACert string
}

// Load reads the configuration and reports every problem at once.
func Load(getenv func(string) string) (Config, error) {
	get := func(name, fallback string) string {
		if v := strings.TrimSpace(getenv("VOLSYNC_UI_" + name)); v != "" {
			return v
		}
		return fallback
	}
	c := Config{
		Port:           get("LISTEN_PORT", "8080"),
		Demo:           get("DEMO", "false") == "true",
		PublicURL:      strings.TrimRight(get("PUBLIC_URL", ""), "/"),
		Issuer:         strings.TrimRight(get("OIDC_ISSUER", ""), "/"),
		ClientID:       get("OIDC_CLIENT_ID", ""),
		ClientSecret:   get("OIDC_CLIENT_SECRET", ""),
		AdminGroup:     get("ADMIN_GROUP", ""),
		RepositoryBase: strings.TrimRight(get("REPOSITORY_BASE", ""), "/"),
		ResticPassword: get("RESTIC_PASSWORD", ""),
		AccessKeyID:    get("S3_ACCESS_KEY_ID", ""),
		SecretKey:      get("S3_SECRET_ACCESS_KEY", ""),
		Region:         get("S3_REGION", "garage"),
		CACert:         get("CA_CERT", ""),
	}
	if c.Demo {
		return c, nil
	}
	var errs []error
	for _, r := range []struct{ name, value string }{
		{"PUBLIC_URL", c.PublicURL},
		{"OIDC_ISSUER", c.Issuer},
		{"OIDC_CLIENT_ID", c.ClientID},
		{"OIDC_CLIENT_SECRET", c.ClientSecret},
		{"ADMIN_GROUP", c.AdminGroup},
		{"REPOSITORY_BASE", c.RepositoryBase},
		{"RESTIC_PASSWORD", c.ResticPassword},
		{"S3_ACCESS_KEY_ID", c.AccessKeyID},
		{"S3_SECRET_ACCESS_KEY", c.SecretKey},
	} {
		if r.value == "" {
			errs = append(errs, fmt.Errorf("VOLSYNC_UI_%s is required", r.name))
		}
	}
	for _, r := range []struct{ name, value string }{{"PUBLIC_URL", c.PublicURL}, {"OIDC_ISSUER", c.Issuer}} {
		if u, err := url.Parse(r.value); r.value != "" && (err != nil || u.Scheme != "https" || u.Host == "") {
			errs = append(errs, fmt.Errorf("VOLSYNC_UI_%s must be an https:// address", r.name))
		}
	}
	return c, errors.Join(errs...)
}
