package recovery

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

const inspectTarget = `set -e
docker volume ls --format 'volume {{.Name}}'
docker service ls --format 'service {{.Name}}'
docker ps -a --format 'project {{.Label "com.docker.compose.project"}}'
echo complete`

func (e *Engine) preflight(ctx context.Context, p Preview, services []model.Service) error {
	host := e.cfg.Hosts[p.TargetServerID]
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := e.db.CheckAddress(ctx, p.TargetServerID, host.Address); err != nil {
		return errors.New("target address changed")
	}
	c, err := e.dial(ctx, host)
	if err != nil {
		return errors.New("pinned target SSH connection unavailable")
	}
	defer c.Close()
	out, err := c.Stream(ctx, inspectTarget, nil)
	if err != nil || !strings.HasSuffix(string(out), "complete\n") {
		return errors.New("target Docker inventory unavailable")
	}
	existing := strings.Split(string(out), "\n")
	for _, s := range services {
		if slices.Contains(existing, "service "+s.AppName) || slices.Contains(existing, "project "+s.AppName) {
			return errors.New("target service already exists: " + s.AppName)
		}
		for _, v := range e.cfg.Resources[s.Kind+"/"+s.ID].Volumes {
			if slices.Contains(existing, "volume "+v) {
				return errors.New("target volume already exists: " + v)
			}
		}
	}
	return nil
}

func (e *Engine) execute(ctx context.Context, target string, step Step, file io.Reader) error {
	if err := e.db.CheckAddress(ctx, target, e.cfg.Hosts[target].Address); err != nil {
		return err
	}
	s := step.service
	switch step.Action {
	case deployApp, deployPG:
		return e.deploy(ctx, s)
	case checkDomain:
		return e.checkHTTPS(ctx, target, step)
	}
	conn, err := e.dial(ctx, e.cfg.Hosts[target])
	if err != nil {
		return errors.New("target SSH unavailable")
	}
	defer conn.Close()
	switch step.Action {
	case restoreVolume:
		return importVolume(ctx, conn, step.backup.Volume, file)
	case restorePG:
		return importPostgres(ctx, conn, s, e.cfg.Resources[step.Resource].Volumes, file)
	case verifyApp:
		return verifyRuntime(ctx, conn, s, e.cfg.Resources[step.Resource].Volumes)
	default:
		return errors.New("unsupported recovery step")
	}
}

func importVolume(ctx context.Context, c remote, volume string, file io.Reader) error {
	if !dockerName.MatchString(volume) {
		return errors.New("invalid volume name")
	}
	// Verify ownership after create. Docker also returns success for existing volumes.
	owner := hex.EncodeToString(randomBytes())
	cmd := `set -e
docker volume create --label migrator.owner=` + owner + " " + volume + ` >/dev/null
test "$(docker volume inspect --format '{{index .Labels "migrator.owner"}}' ` + volume + `)" = ` + owner + `
docker run --rm -i --network none --read-only -v ` + volume + `:/restore alpine:3.23.5 tar -xf - -C /restore`
	_, err := c.Stream(ctx, cmd, file)
	return err
}

func randomBytes() []byte {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return b
}

func importPostgres(ctx context.Context, c remote, service model.Service, volumes []string, file io.Reader) error {
	if !dockerName.MatchString(service.AppName) || service.Database == "" {
		return errors.New("missing database or invalid postgres service name")
	}
	lookup := "docker ps -q --filter label=com.docker.swarm.service.name=" + service.AppName
	var id string
	err := waitFor(ctx, func(ctx context.Context) bool {
		out, err := c.Stream(ctx, lookup, nil)
		id = strings.TrimSpace(string(out))
		if err != nil || !dockerName.MatchString(id) {
			return false
		}
		_, err = c.Stream(ctx, "docker exec "+id+` sh -ec 'pg_isready -h 127.0.0.1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"'`, nil)
		return err == nil
	})
	if err != nil {
		return err
	}
	if err = checkPostgres(ctx, c, id, service, volumes); err != nil {
		return err
	}
	// Do not run SQL scripts, --clean, or a partial dump restore into an existing service.
	cmd := "docker exec -i " + id + ` sh -ec '
test -n "$POSTGRES_USER" && test -n "$POSTGRES_DB"
exec pg_restore --no-owner --no-privileges --single-transaction --exit-on-error -U "$POSTGRES_USER" -d "$POSTGRES_DB"'`
	_, err = c.Stream(ctx, cmd, file)
	return err
}

func waitFor(ctx context.Context, ready func(context.Context) bool) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for {
		if ready(ctx) {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func verifyRuntime(ctx context.Context, c remote, s model.Service, volumes []string) error {
	flags := "-q"
	label := "com.docker.swarm.service.name="
	if s.Kind == composeKind {
		flags = "-aq"
		label = "com.docker.compose.project="
	}
	cmd := "ids=$(docker ps " + flags + " --filter label=" + label + s.AppName + `) || exit 1
test -n "$ids" || exit 1
docker inspect --format '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' $ids`
	return waitFor(ctx, func(ctx context.Context) bool {
		data, err := c.Stream(ctx, cmd, nil)
		if err != nil || len(data) == 0 {
			return false
		}
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line != "running healthy" && line != "running none" {
				return false
			}
		}
		data, err = c.Stream(ctx, inspectMounts, nil)
		if err != nil {
			return false
		}
		observed, status := parseMounts(string(data))
		mounts, ok := observed[s.Kind+"/"+s.AppName]
		if !ok || status != runtimeOK {
			return false
		}
		if s.Kind == postgresKind {
			return postgresMountsMatch(s, mounts) && exactVolumes(s.Mounts, volumes)
		}
		return exactVolumes(mounts, volumes) && declaredPathsMatch(s.Mounts, mounts)
	})
}

// A new empty volume or an unexpected bind is a failed verification even if
// every explicitly restored volume also exists.
func exactVolumes(mounts []model.Mount, expected []string) bool {
	for _, m := range mounts {
		if m.Type != volumeKind || !slices.Contains(expected, m.Name) {
			return false
		}
	}
	for _, name := range expected {
		if !hasVolume(mounts, name) {
			return false
		}
	}
	return true
}

func noRedirect(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

func (e *Engine) deploy(ctx context.Context, s model.Service) error {
	payload := map[string]string{s.Kind + "Id": s.ID}
	if s.Kind != postgresKind {
		payload["title"] = "recovery-" + hex.EncodeToString(randomBytes())
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.api+"/api/"+s.Kind+".deploy", bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", e.token)
	client := http.Client{Transport: e.transport, Timeout: 90 * time.Second, CheckRedirect: noRedirect}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("deployment request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("deployment rejected")
	}
	if s.Kind == postgresKind {
		return nil
	}
	var status string
	err = waitFor(ctx, func(ctx context.Context) bool {
		var dbErr error
		status, dbErr = e.db.DeploymentResult(ctx, s, payload["title"])
		return dbErr == nil && (status == latestDone || status == "error" || status == "cancelled")
	})
	if err != nil || status != latestDone {
		return errors.New("deployment did not finish successfully")
	}
	return nil
}

func (e *Engine) checkHTTPS(ctx context.Context, target string, step Step) error {
	host := e.cfg.Hosts[target].Address
	// Keep the domain for TLS and Host, but connect only to the pinned target.
	t := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(host, "443"))
	}, DisableKeepAlives: true}
	client := http.Client{Timeout: 15 * time.Second, Transport: t, CheckRedirect: noRedirect}
	return probeHTTPS(ctx, &client, step.Detail)
}

func probeHTTPS(ctx context.Context, client *http.Client, detail string) error {
	host, path, ok := domainRoute(detail, "")
	if !ok {
		return errors.New("invalid domain route")
	}
	probe := url.URL{Scheme: "https", Host: host, Path: path}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probe.String(), nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("target TLS/HTTP check failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("unhealthy recovery endpoint")
	}
	return nil
}
