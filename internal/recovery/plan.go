package recovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

const (
	deployPG            = "deploy_postgres"
	restorePG           = "restore_postgres"
	restoreVolume       = "restore_volume"
	deployApp           = "deploy"
	verifyApp           = "verify"
	checkDomain         = "check_domain"
	maxBytes      int64 = 4 << 30
)

var dockerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,200}$`)

// Request contains only operator confirmations. Commands, paths and keys stay server-owned.
type Request struct {
	JobID              string `json:"jobId"`
	SchemaHashApproval string `json:"schemaHashApproval"`
	ConfirmationText   string `json:"confirmationText"`
	Digest             string `json:"digest"`
}

// Preview is rebuilt and compared before any side effects.
type Preview struct {
	JobID          string   `json:"jobId"`
	TargetServerID string   `json:"targetServerId"`
	Digest         string   `json:"digest"`
	Blockers       []string `json:"blockers"`
	Steps          []Step   `json:"steps"`
	plan           model.MigrationPlan
}

// Step is one inspectable operation. Internal parameters are never decoded from the browser.
type Step struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Detail   string `json:"detail"`
	Status   string `json:"status,omitempty"`
	service  model.Service
	backup   model.Backup
}

// Preview returns work exclusively for the rows recorded by this job's successful apply.
func (e *Engine) Preview(ctx context.Context, req Request) (Preview, error) {
	p := Preview{JobID: req.JobID, Steps: []Step{}, Blockers: []string{}}
	job, err := e.store.GetJob(ctx, req.JobID)
	if err != nil || job.Checkpoint != "metadata-retarget-complete" {
		return p, errors.New("a fresh completed apply is required")
	}
	p.plan, err = e.store.AppliedPlan(ctx, req.JobID)
	if err != nil {
		return p, errors.New("no confirmed selection for this job")
	}
	p.TargetServerID = p.plan.TargetServerID
	if err = e.db.ValidateRecovery(ctx, p.plan, req.SchemaHashApproval); err != nil {
		return p, errors.New("check schema approval, server eligibility and current bindings")
	}
	if !e.cfg.EnableRestore {
		p.block("Recovery is disabled in operator configuration")
	}
	if !secureURL(e.api) || e.token == "" {
		p.block("HTTPS Dokploy API and API key required")
	}
	services, err := e.db.Inventory(ctx, p.TargetServerID)
	if err != nil {
		return p, errors.New("cannot read destination inventory")
	}
	selected, err := selectServices(services, p.plan.Rows)
	if err != nil {
		return p, err
	}
	for _, s := range selected {
		e.locate(ctx, s)
	}
	p.buildSteps(e.cfg, selected, time.Now().UTC())
	p.checkDomainOwnership(services)
	if len(p.Blockers) == 0 {
		if err = e.preflight(ctx, p, selected); err != nil {
			p.block(err.Error())
		}
	}
	if len(p.Blockers) == 0 {
		raw, encodeErr := json.Marshal([]any{p, p.plan, selected, e.cfg.Resources, e.cfg.Hosts[p.TargetServerID], e.api})
		if encodeErr != nil {
			return p, errors.New("cannot fingerprint preview")
		}
		sum := sha256.Sum256(raw)
		p.Digest = hex.EncodeToString(sum[:])
	}
	return p, ctx.Err()
}

func selectServices(all []model.Service, rows []model.PlanRow) ([]model.Service, error) {
	byID := map[string]model.Service{}
	for _, s := range all {
		byID[s.Kind+"/"+s.ID] = s
	}
	selected := make([]model.Service, 0, len(rows))
	for _, row := range rows {
		s, ok := byID[row.Table+"/"+row.ID]
		if !ok || s.AppName == "" || !dockerName.MatchString(s.AppName) {
			return nil, errors.New("missing or invalid applied service")
		}
		selected = append(selected, s)
	}
	sort.SliceStable(selected, func(i, j int) bool { return selected[i].Kind == postgresKind && selected[j].Kind != postgresKind })
	return selected, nil
}

func (p *Preview) block(reason string) { p.Blockers = append(p.Blockers, reason) }

func (p *Preview) add(s model.Service, action, detail string, b model.Backup) {
	p.Steps = append(p.Steps, Step{Action: action, Resource: s.Kind + "/" + s.ID, Detail: detail, service: s, backup: b})
}

func (p *Preview) buildSteps(cfg Config, selected []model.Service, now time.Time) {
	used := map[string]bool{}
	var apps []model.Service
	for _, s := range selected {
		policy, ok := cfg.Resources[s.Kind+"/"+s.ID]
		if !ok || policy.Target != p.TargetServerID || policy.Volumes == nil {
			p.block(s.AppName + ": declare target and expected volumes explicitly")
			continue
		}
		p.validateStorage(s, policy, used)
		switch s.Kind {
		case postgresKind:
			p.add(s, deployPG, s.AppName, model.Backup{})
			p.addBackup(s, "", now)
			p.add(s, verifyApp, s.AppName, model.Backup{})
		case applicationKind, composeKind:
			for _, v := range policy.Volumes {
				p.addBackup(s, v, now)
			}
			apps = append(apps, s)
		default:
			p.block(s.AppName + ": database engine requires manual restore")
			continue
		}
	}
	// Restore the complete selection before starting any application writer.
	for _, s := range apps {
		p.add(s, deployApp, s.AppName, model.Backup{})
		p.add(s, verifyApp, s.AppName, model.Backup{})
	}
	seen := make(map[string]bool)
	for _, s := range selected {
		for _, domain := range s.Domains {
			host, path, ok := domainRoute(domain, cfg.Resources[s.Kind+"/"+s.ID].HealthPath)
			if !ok {
				p.block(s.AppName + ": invalid domain or route")
				continue
			}
			if seen[host+path] {
				p.block(s.AppName + ": ambiguous domain check " + host + path)
				continue
			}
			seen[host+path] = true
			p.add(s, checkDomain, host+path, model.Backup{})
		}
	}
}

func (p *Preview) validateStorage(s model.Service, policy Policy, used map[string]bool) {
	for _, v := range policy.Volumes {
		if !dockerName.MatchString(v) || used[v] {
			p.block(s.AppName + ": invalid or shared volume")
		}
		used[v] = true
	}
	for _, m := range s.Mounts {
		if m.Type != volumeKind || !slices.Contains(policy.Volumes, m.Name) {
			p.block(s.AppName + ": undeclared mount or manual bind/file dependency")
		}
	}
	if s.Kind == postgresKind && (!validPostgresMount(s) || len(policy.Volumes) != 1 || s.Database == "") {
		p.block(s.AppName + ": expected one PostgreSQL data volume and a database")
	}
	for _, b := range s.Backups {
		if !b.Enabled {
			continue
		}
		valid := b.Kind == volumeKind && slices.Contains(policy.Volumes, b.Volume)
		if s.Kind == postgresKind {
			valid = b.Kind == postgresKind && b.Database == s.Database
		}
		if !valid {
			p.block(s.AppName + ": schedule conflicts with the declared service storage")
		}
	}
}

func (p *Preview) addBackup(s model.Service, volume string, now time.Time) {
	var matches []model.Backup
	for _, b := range s.Backups {
		if !b.Enabled {
			continue
		}
		if volume != "" && b.Kind == volumeKind && b.Volume == volume ||
			volume == "" && b.Kind == postgresKind && b.Database == s.Database {
			matches = append(matches, b)
		}
	}
	if len(matches) != 1 {
		p.block(s.AppName + ": need one matching schedule for " + volume)
		return
	}
	b := matches[0]
	if b.Encrypted || b.Storage != objectFound || b.Object == nil || b.Latest != latestDone ||
		!fresh(b, now) || b.Object.Size > maxBytes {
		p.block(s.AppName + ": need a recent, successful, unencrypted and verified S3 object")
		return
	}
	action, where := restoreVolume, volume
	if volume == "" {
		action, where = restorePG, s.Database
	}
	p.add(s, action, fmt.Sprintf("%s → %s (%d bytes)", b.Object.Key, where, b.Object.Size), b)
}

// A root health probe must not be served by a more specific route, including
// one owned by a service outside the reviewed selection.
func (p *Preview) checkDomainOwnership(all []model.Service) {
	routes := make(map[string][]string)
	for _, service := range all {
		for _, domain := range service.Domains {
			host, path, ok := domainRoute(domain, "")
			if ok {
				routes[host] = append(routes[host], path)
			}
		}
	}
	for _, step := range p.Steps {
		if step.Action != checkDomain {
			continue
		}
		host, path, _ := domainRoute(step.Detail, "")
		owner := "/"
		for _, domain := range step.service.Domains {
			h, route, ok := domainRoute(domain, "")
			if ok && h == host && route == path {
				owner = route
			}
		}
		count := 0
		for _, route := range routes[host] {
			if len(route) >= len(owner) && strings.HasPrefix(path, route) {
				count++
			}
		}
		if count != 1 {
			p.block("ambiguous domain route " + step.Detail)
		}
	}
}

var routePath = regexp.MustCompile(`^/[a-zA-Z0-9._~/-]*$`)

func domainRoute(domain, healthPath string) (host, path string, ok bool) {
	host, suffix, _ := strings.Cut(domain, "/")
	path = "/" + suffix
	if path == "/" && healthPath != "" {
		path = healthPath
	}
	if !validDomain(host) || !routePath.MatchString(path) || strings.Contains(path, "//") {
		return "", "", false
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "." || part == ".." {
			return "", "", false
		}
	}
	return strings.ToLower(host), path, true
}

func validDomain(domain string) bool {
	if len(domain) > 253 || !strings.Contains(domain, ".") {
		return false
	}
	for label := range strings.SplitSeq(domain, ".") {
		if len(label) > 63 || !dockerName.MatchString(label) || strings.Contains(label, "_") || strings.HasSuffix(label, "-") {
			return false
		}
	}
	return true
}
