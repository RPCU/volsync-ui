// Package kube talks to the Kubernetes API with the pod's ServiceAccount.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/RPCU/volsync-ui/internal/backup"
)

const (
	saDir   = "/var/run/secrets/kubernetes.io/serviceaccount"
	apiPath = "/apis/volsync.backube/v1alpha1"
	// manualPrefix marks the triggers this app sets, so that a leftover one is
	// recognised. While `trigger.manual` is set VolSync ignores the schedule.
	manualPrefix = "volsync-ui-"
	startTimeout = 45 * time.Second
	leftoverAge  = 2 * time.Minute
)

// Client implements backup.Cluster.
type Client struct {
	base  string
	token func() (string, error)
	http  *http.Client
	poll  time.Duration

	restorePoll time.Duration
	wake        chan struct{} // a restore was created
}

// InCluster builds a client from the pod's ServiceAccount.
func InCluster() (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not running in a Kubernetes cluster")
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("no certificate in the ServiceAccount's ca.crt")
	}
	return &Client{
		base: "https://" + net.JoinHostPort(host, port),
		// Read every time: the kubelet rotates it.
		token: func() (string, error) {
			b, err := os.ReadFile(saDir + "/token")
			return strings.TrimSpace(string(b)), err
		},
		http: &http.Client{
			Timeout:   15 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
		poll: time.Second,

		restorePoll: restorePoll,
		wake:        make(chan struct{}, 1),
	}, nil
}

type source struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		SourcePVC string `json:"sourcePVC"`
		Paused    bool   `json:"paused"`
		Trigger   struct {
			Schedule string `json:"schedule"`
			Manual   string `json:"manual"`
		} `json:"trigger"`
		Restic *struct {
			Retain struct {
				Last    string `json:"last"`
				Hourly  int    `json:"hourly"`
				Daily   int    `json:"daily"`
				Weekly  int    `json:"weekly"`
				Monthly int    `json:"monthly"`
				Yearly  int    `json:"yearly"`
				Within  string `json:"within"`
			} `json:"retain"`
		} `json:"restic"`
	} `json:"spec"`
	Status struct {
		LastSyncStartTime *time.Time `json:"lastSyncStartTime"`
		LastSyncTime      *time.Time `json:"lastSyncTime"`
		NextSyncTime      *time.Time `json:"nextSyncTime"`
		LastSyncDuration  string     `json:"lastSyncDuration"`
		LatestMoverStatus struct {
			Result string `json:"result"`
			Logs   string `json:"logs"`
		} `json:"latestMoverStatus"`
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

func (s source) volume() backup.Volume {
	v := backup.Volume{
		Namespace: s.Metadata.Namespace,
		Name:      s.Metadata.Name,
		PVC:       s.Spec.SourcePVC,
		Schedule:  s.Spec.Trigger.Schedule,
		Retention: backup.Retention(s.Spec.Restic.Retain),
		Paused:    s.Spec.Paused,
		Running:   s.Status.LastSyncStartTime != nil,
		Result:    s.Status.LatestMoverStatus.Result,
		Log:       s.Status.LatestMoverStatus.Logs,
		LastSync:  s.Status.LastSyncTime,
		NextSync:  s.Status.NextSyncTime,
	}
	if d, err := time.ParseDuration(s.Status.LastSyncDuration); err == nil {
		v.Duration = d.Round(time.Second).String()
	}
	for _, c := range s.Status.Conditions {
		if c.Type == "Synchronizing" && c.Reason == "Error" {
			v.Message = c.Message
		}
	}
	return v
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return err
	}
	token, err := c.token()
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		if method == http.MethodPatch {
			req.Header.Set("Content-Type", "application/merge-patch+json")
		}
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return backup.ErrNotFound
	}
	if res.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 500))
		return fmt.Errorf("kubernetes: %s %s: %s: %s", method, path, res.Status, msg)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func (c *Client) list(ctx context.Context) ([]source, error) {
	var l struct {
		Items []source `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, apiPath+"/replicationsources", nil, &l); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(l.Items, func(s source) bool { return s.Spec.Restic == nil }), nil
}

// Volumes lists the restic ReplicationSources and the databases of every
// namespace.
func (c *Client) Volumes(ctx context.Context) ([]backup.Volume, error) {
	items, err := c.list(ctx)
	if err != nil {
		return nil, err
	}
	out, err := c.databases(ctx)
	if err != nil {
		return nil, err
	}
	restores, err := c.restores(ctx)
	if err != nil {
		return nil, err
	}
	last := map[string]*backup.Restore{}
	for _, d := range restores {
		last[d.key()] = d.restore()
	}
	for _, s := range items {
		v := s.volume()
		v.Restore = last[v.Namespace+"/"+v.Name]
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b backup.Volume) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func sourcePath(namespace, name string) string {
	return apiPath + "/namespaces/" + url.PathEscape(namespace) + "/replicationsources/" + url.PathEscape(name)
}

func (c *Client) setManual(ctx context.Context, path string, value any) error {
	return c.do(ctx, http.MethodPatch, path, map[string]any{
		"spec": map[string]any{"trigger": map[string]any{"manual": value}},
	}, nil)
}

// Trigger sets a manual trigger, waits for VolSync to start on it, then removes
// it: the schedule, owned by Git, is never touched and applies again.
func (c *Client) Trigger(ctx context.Context, v backup.Volume) (err error) {
	if v.Database != "" {
		return c.startJob(ctx, v, backupJob, "")
	}
	// Finish even if the browser goes away.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startTimeout+20*time.Second)
	defer cancel()
	path := sourcePath(v.Namespace, v.Name)
	var s source
	if err := c.do(ctx, http.MethodGet, path, nil, &s); err != nil {
		return err
	}
	if s.Status.LastSyncStartTime != nil || s.Spec.Trigger.Manual != "" {
		return backup.ErrBusy
	}
	if err := c.setManual(ctx, path, manualPrefix+strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.setManual(ctx, path, nil)) }()

	before := s.Status.LastSyncTime
	for deadline := time.Now().Add(startTimeout); time.Now().Before(deadline); {
		time.Sleep(c.poll)
		var now source
		if err := c.do(ctx, http.MethodGet, path, nil, &now); err != nil {
			return err
		}
		finished := now.Status.LastSyncTime != nil && (before == nil || now.Status.LastSyncTime.After(*before))
		if now.Status.LastSyncStartTime != nil || finished {
			return nil
		}
	}
	return backup.ErrNotBegun
}

// CleanLeftovers removes triggers left by a pod that died in the middle of
// Trigger, which would keep the volume off its schedule. It runs until ctx ends.
func (c *Client) CleanLeftovers(ctx context.Context, log *slog.Logger) {
	for {
		c.cleanOnce(ctx, log)
		select {
		case <-ctx.Done():
			return
		case <-time.After(leftoverAge):
		}
	}
}

func (c *Client) cleanOnce(ctx context.Context, log *slog.Logger) {
	items, err := c.list(ctx)
	if err != nil {
		log.Warn("look for leftover triggers", "error", err)
		return
	}
	for _, s := range items {
		stamp, ours := strings.CutPrefix(s.Spec.Trigger.Manual, manualPrefix)
		unix, err := strconv.ParseInt(stamp, 10, 64)
		if !ours || err != nil || time.Since(time.Unix(unix, 0)) < leftoverAge {
			continue
		}
		err = c.setManual(ctx, sourcePath(s.Metadata.Namespace, s.Metadata.Name), nil)
		log.Warn("removed a leftover trigger", "namespace", s.Metadata.Namespace, "volume", s.Metadata.Name, "error", err)
	}
}
