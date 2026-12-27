//go:build dokploy_e2e

package dokploydb

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

func TestDokployDatabase(t *testing.T) {
	data := []byte(os.Getenv("E2E_PLAN"))
	var payload struct {
		Plan model.MigrationPlan `json:"plan"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	plan := payload.Plan
	a, err := OpenPostgres(os.Getenv("E2E_DSN"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx := t.Context()
	if err := a.ValidateRecovery(ctx, plan, ""); err == nil || !strings.Contains(err.Error(), "schema approval") {
		t.Fatalf("missing recovery approval: %v", err)
	}
	err = a.ValidateRecovery(ctx, plan, plan.SchemaHash)
	switch os.Getenv("E2E_PHASE") {
	case "planned":
		if err == nil || !strings.Contains(err.Error(), "verify binding") {
			t.Fatalf("recovery before apply: %v", err)
		}
		checkServerMetadata(t, a, plan)
		checkPanelAndDeployments(t, a)
		checkInventory(t, a, plan.SourceServerID)
	case "applied":
		if err != nil {
			t.Fatal(err)
		}
		checkInventory(t, a, plan.TargetServerID)
	case "inactive":
		if err == nil || !strings.Contains(err.Error(), "serverStatus must be active") {
			t.Fatalf("recovery after target deactivation: %v", err)
		}
	default:
		t.Fatal("missing e2e phase")
	}
}

func checkServerMetadata(t *testing.T, a *Adapter, plan model.MigrationPlan) {
	t.Helper()
	servers, err := a.ListServers(t.Context(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]model.Server{}
	for _, s := range servers {
		byID[s.ID] = s
	}
	target := byID[plan.TargetServerID]
	if target.ServerType != "deploy" || target.ServerStatus != testActive || target.Status != model.ServerUnknown ||
		target.OrganizationID != "e2e-organization" || byID["e2e-build"].ServerType != testBuild ||
		byID[plan.SourceServerID].ServerStatus != testInactive || byID[plan.SourceServerID].Status != model.ServerUnknown {
		t.Fatalf("server metadata: %+v", servers)
	}
	for _, tc := range []struct{ source, target, want string }{
		{plan.SourceServerID, "e2e-build", "serverType must be deploy"},
		{plan.SourceServerID, "e2e-other", "incompatible organization"},
		{plan.SourceServerID, "e2e-missing", "read target server"},
		{model.LocalServerID, plan.SourceServerID, "serverStatus must be active"},
		{model.LocalServerID, "e2e-other", "incompatible organization"},
	} {
		_, err := a.BuildRetargetPlan(t.Context(), tc.source, tc.target)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("plan %s -> %s expected %s, got %v", tc.source, tc.target, tc.want, err)
		}
	}
}

func checkInventory(t *testing.T, a *Adapter, id string) {
	t.Helper()
	inventory, err := a.Inventory(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	byKind := map[string]model.Service{}
	for _, s := range inventory {
		if s.Project != "e2e project" || s.Environment != "e2e environment" || s.AppName == "" || s.ID != "e2e-"+s.Kind {
			t.Fatalf("bad service: %+v", s)
		}
		byKind[s.Kind] = s
	}
	domains := byKind["application"].Domains
	mounts := byKind["compose"].Mounts
	backups := byKind["postgres"].Backups
	if len(inventory) != 4 || byKind["redis"].ID != "e2e-redis" ||
		len(domains) != 2 || domains[0] != "app.example.test" || domains[1] != "app.example.test/api" ||
		len(mounts) != 1 || mounts[0].Name != "e2e-data" || len(backups) != 1 || backups[0].ID != "e2e-backup" ||
		backups[0].Latest != "done" || backups[0].LastSuccess == "" {
		t.Fatalf("bad inventory: %+v", inventory)
	}
}

func checkPanelAndDeployments(t *testing.T, a *Adapter) {
	t.Helper()
	services, err := a.Inventory(t.Context(), model.LocalServerID)
	if err != nil {
		t.Fatal(err)
	}
	panels := 0
	for _, s := range services {
		if s.Kind == "web-server" && s.ID == "panel" {
			panels++
			if len(s.Backups) != 1 || s.Backups[0].ID != "e2e-panel-backup" {
				t.Fatalf("panel backups: %+v", s.Backups)
			}
		}
	}
	if panels != 1 {
		t.Fatalf("expected one local panel, got %d", panels)
	}
	app := model.Service{Kind: "application", ID: "e2e-application"}
	for _, tc := range []struct{ title, want string }{
		{"e2e requested deployment", "done"},
		{"e2e unrelated deployment", "error"},
		{"e2e missing deployment", ""},
	} {
		status, err := a.DeploymentResult(t.Context(), app, tc.title)
		if err != nil || status != tc.want {
			t.Fatalf("deployment %s: %q, %v", tc.title, status, err)
		}
	}
}
