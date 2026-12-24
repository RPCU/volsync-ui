package config

import (
	"strings"
	"testing"
)

var complete = map[string]string{
	"PUBLIC_URL": "https://app.test/", "OIDC_ISSUER": "https://idp.test", "OIDC_CLIENT_ID": "id", "OIDC_CLIENT_SECRET": "s",
	"ADMIN_GROUP": "admins", "REPOSITORY_BASE": "s3:https://s3.test/bucket/", "RESTIC_PASSWORD": "p", "S3_ACCESS_KEY_ID": "a", "S3_SECRET_ACCESS_KEY": "b",
}

func load(change map[string]string) (Config, error) {
	return Load(func(name string) string {
		name = strings.TrimPrefix(name, "VOLSYNC_UI_")
		if v, ok := change[name]; ok {
			return v
		}
		return complete[name]
	})
}

func TestLoad(t *testing.T) {
	// Kubernetes sets PORT to this for a Service named volsync-ui.
	c, err := load(map[string]string{"PORT": "tcp://10.0.0.1:8080"})
	if err != nil || c.Port != "8080" || c.PublicURL != "https://app.test" || c.RepositoryBase != "s3:https://s3.test/bucket" {
		t.Errorf("%+v, %v", c, err)
	}
	for name := range complete {
		if _, err := load(map[string]string{name: ""}); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("without %s: %v", name, err)
		}
	}
	if _, err := load(map[string]string{"PUBLIC_URL": "http://app.test"}); err == nil {
		t.Error("http is accepted")
	}
}
