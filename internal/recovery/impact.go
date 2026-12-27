package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/assurrussa/dokploymigrator/internal/model"
	"github.com/assurrussa/dokploymigrator/internal/s3backup"
)

const (
	atRisk = "at_risk"

	volumeKind      = "volume"
	postgresKind    = "postgres"
	composeKind     = "compose"
	applicationKind = "application"
	objectFound     = "found"
	unconfigured    = "not_configured"
	runtimeOK       = "observed"
	latestDone      = "done"
	maxAge          = 48 * time.Hour
)

// Report describes the impact of losing one server at a point in time.
type Report struct {
	ServerID      string         `json:"serverId"`
	CheckedAt     time.Time      `json:"checkedAt"`
	RuntimeStatus string         `json:"runtimeStatus"`
	Panel         *model.Service `json:"panel,omitempty"`
	Resources     []Finding      `json:"resources"`
}

// Finding distinguishes evidence from a guarantee of recoverability.
type Finding struct {
	model.Service
	Assessment string        `json:"assessment"`
	Issues     []string      `json:"issues"`
	Runtime    []model.Mount `json:"runtime"`
}

// Impact never changes the source, target, migration state or backup store.
func (e *Engine) Impact(ctx context.Context, id string) (Report, error) {
	services, err := e.db.Inventory(ctx, id)
	if err != nil {
		return Report{}, errors.New("cannot read complete Dokploy v0.32 inventory")
	}
	observations, status := e.observe(ctx, id)
	r := Report{ServerID: id, CheckedAt: time.Now().UTC(), RuntimeStatus: status, Resources: make([]Finding, 0, len(services))}
	for _, s := range services {
		if err = ctx.Err(); err != nil {
			return Report{}, err
		}
		e.locate(ctx, s)
		if s.Kind == "web-server" {
			r.Panel = &s
			continue
		}
		mounts, seen := observations[s.Kind+"/"+s.AppName]
		r.Resources = append(r.Resources, assess(s, mounts, seen, r.CheckedAt))
	}
	return r, ctx.Err()
}

func (e *Engine) locate(ctx context.Context, s model.Service) {
	for i := range s.Backups {
		b := &s.Backups[i]
		b.Object = nil
		bucket := e.buckets[b.Destination]
		switch {
		case !b.Enabled:
			b.Storage = "disabled"
		case b.LastSuccess == "":
			b.Storage = "no_success"
		case bucket == nil:
			b.Storage = unconfigured
		default:
			obj, err := bucket.Locate(ctx, s.AppName, *b)
			switch {
			case errors.Is(err, s3backup.ErrMissingObject):
				b.Storage = "missing"
			case err != nil:
				b.Storage = "unverified"
			default:
				b.Storage = objectFound
				b.Object = obj
			}
		}
	}
}

func assess(s model.Service, mounts []model.Mount, seen bool, now time.Time) Finding {
	f := Finding{Service: s, Runtime: mounts, Issues: []string{}, Assessment: "unknown"}
	if !seen {
		f.issue("runtime_unknown")
	}
	if len(s.Domains) > 0 {
		f.issue("dns")
	}
	volumeSet := make(map[string]bool)
	for _, m := range append(slices.Clone(s.Mounts), mounts...) {
		switch m.Type {
		case volumeKind:
			volumeSet[m.Name] = false
		case "bind":
			f.issue("bind")
		case "file":
			f.issue("file")
		default:
			f.issue("mount_unknown")
		}
	}
	covered := f.coverage(mounts, volumeSet, seen, now)
	switch s.Kind {
	case applicationKind, composeKind:
		for _, hasJob := range volumeSet {
			if !hasJob {
				f.issue("uncovered_volume")
			}
		}
	case postgresKind:
		if !validPostgresMount(s) || (seen && !postgresMountsMatch(s, mounts)) {
			f.issue("postgres_storage")
		} else if seen && slices.ContainsFunc(mounts, func(m model.Mount) bool { return postgresParent(s.Mounts[0], m) }) {
			f.issue("postgres_parent")
		}
	default:
		f.issue("manual_database")
	}
	f.classify(covered, seen, len(volumeSet))
	return f
}

func (f *Finding) coverage(mounts []model.Mount, volumeSet map[string]bool, seen bool, now time.Time) int {
	covered := 0
	for _, b := range f.Backups {
		if !b.Enabled {
			continue
		}
		f.checkRun(b, now)
		if b.Kind == volumeKind && seen && !hasVolume(mounts, b.Volume) {
			f.issue("mismatch")
			continue
		}
		if b.Kind == volumeKind {
			if volumeSet[b.Volume] || f.Kind == postgresKind {
				f.issue("manual_data")
			}
			volumeSet[b.Volume] = true
		}
		if b.Kind != volumeKind && (f.Kind == composeKind || covered > 0) {
			f.issue("manual_data")
		}
		if b.Kind == postgresKind && f.Kind == postgresKind && b.Database != f.Database {
			f.issue("database_mismatch")
			continue
		}
		covered++
	}
	return covered
}

func (f *Finding) issue(code string) {
	if !slices.Contains(f.Issues, code) {
		f.Issues = append(f.Issues, code)
	}
}

func (f *Finding) checkRun(b model.Backup, now time.Time) {
	if b.Latest != latestDone {
		f.issue("run_failed")
	}
	if b.Encrypted {
		f.issue("encrypted")
	}
	if !fresh(b, now) {
		f.issue("stale")
	}
	if b.Storage != objectFound || b.Object == nil {
		f.issue("storage_unverified")
	}
}

func fresh(b model.Backup, now time.Time) bool {
	t, err := time.Parse(time.RFC3339Nano, b.LastSuccess)
	return err == nil && !t.After(now) && now.Sub(t) <= maxAge
}

func (f *Finding) classify(covered int, seen bool, volumes int) {
	switch {
	case slices.Contains(f.Issues, "mismatch") || slices.Contains(f.Issues, "database_mismatch") ||
		slices.Contains(f.Issues, "uncovered_volume") || slices.Contains(f.Issues, "postgres_storage"):
		f.Assessment = atRisk
	case slices.Contains(f.Issues, "manual_data") || slices.Contains(f.Issues, "bind") ||
		slices.Contains(f.Issues, "manual_database") ||
		slices.Contains(f.Issues, "mount_unknown") || slices.Contains(f.Issues, "file"):
		f.Assessment = "manual"
	case covered == 0 && (f.Kind == applicationKind || f.Kind == composeKind) && volumes == 0:
		if seen {
			f.Assessment = "redeploy"
		}
	case covered == 0:
		f.Assessment = atRisk
		f.issue("no_backup")
	case slices.Contains(f.Issues, "stale") || slices.Contains(f.Issues, "run_failed"):
		f.Assessment = atRisk
	case slices.Contains(f.Issues, "encrypted"):
		f.Assessment = "manual"
	case slices.Contains(f.Issues, "storage_unverified"):
		f.Assessment = "unverified"
	case seen:
		f.Assessment = "candidate"
	}
}

func hasVolume(ms []model.Mount, name string) bool {
	return slices.ContainsFunc(ms, func(m model.Mount) bool { return m.Type == volumeKind && m.Name == name })
}

// Stopped containers can hold the only persistent storage in a Compose project.
// Swarm also retains old task generations. Only current tasks describe a service.
const inspectMounts = `ids=$(docker ps -aq --no-trunc) || exit 1
if [ -n "$ids" ]; then
 docker inspect --format '{{json .State.Running}} {{json (index .Config.Labels "com.docker.compose.project")}} ` +
	`{{json (index .Config.Labels "com.docker.swarm.service.name")}} {{json .Mounts}}' $ids; fi`

func (e *Engine) observe(ctx context.Context, id string) (map[string][]model.Mount, string) {
	h, ok := e.cfg.Hosts[id]
	if !ok {
		return nil, unconfigured
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := e.db.CheckAddress(ctx, id, h.Address); err != nil {
		return nil, "address_unverified"
	}
	c, err := e.dial(ctx, h)
	if err != nil {
		return nil, "unreachable"
	}
	defer c.Close()
	data, err := c.Stream(ctx, inspectMounts, nil)
	if err != nil {
		return nil, "unreachable"
	}
	return parseMounts(string(data))
}

func parseMounts(data string) (map[string][]model.Mount, string) {
	out := map[string][]model.Mount{}
	for line := range strings.SplitSeq(strings.TrimSpace(data), "\n") {
		if line == "" {
			continue
		}
		var project, swarm string
		var active bool
		var mounts []dockerMount
		d := json.NewDecoder(strings.NewReader(line))
		if d.Decode(&active) != nil || d.Decode(&project) != nil || d.Decode(&swarm) != nil || d.Decode(&mounts) != nil {
			return nil, "invalid"
		}
		if swarm != "" && !active {
			continue
		}
		key := composeKind + "/" + project
		if project == "" {
			if swarm == "" {
				continue
			}
			key = applicationKind + "/" + swarm
		}
		out[key] = append(out[key], dockerMounts(mounts)...)
		if swarm != "" {
			for _, kind := range []string{postgresKind, "mysql", "mariadb", "libsql", "redis", "mongo"} {
				dbKey := kind + "/" + swarm
				if _, duplicate := out[dbKey]; duplicate && kind == postgresKind {
					// A single-database dump cannot prove coverage of multiple live tasks.
					out[dbKey] = nil
					continue
				}
				out[dbKey] = out[key]
			}
		}
	}
	return out, runtimeOK
}

type dockerMount struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
}

func dockerMounts(mounts []dockerMount) []model.Mount {
	out := make([]model.Mount, 0, len(mounts))
	for _, m := range mounts {
		name := m.Name
		if m.Type == "bind" {
			name = m.Source
		}
		out = append(out, model.Mount{Type: m.Type, Name: name, Path: m.Destination})
	}
	return out
}
