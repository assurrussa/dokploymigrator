package dokploydb

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

//go:embed impact.sql
var impactQuery string

// Inventory reads the v0.32 resource graph in one PostgreSQL snapshot.
// Unsupported schemas must fail the assessment instead of hiding dependencies.
func (a *Adapter) Inventory(ctx context.Context, serverID string) ([]model.Service, error) {
	if serverID == "" {
		return nil, errors.New("server ID is required")
	}
	if serverID != model.LocalServerID {
		var exists bool
		err := a.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM public.server WHERE "serverId"=$1)`, serverID).Scan(&exists)
		if err != nil || !exists {
			return nil, errors.New("server not found or unavailable")
		}
	}
	var source any = serverID
	if serverID == model.LocalServerID {
		source = nil
	}
	rows, err := a.db.QueryContext(ctx, impactQuery, source)
	if err != nil {
		return nil, fmt.Errorf("read Dokploy v0.32 inventory: %w", err)
	}
	defer rows.Close()
	services := make([]model.Service, 0)
	for rows.Next() {
		var item model.Service
		var domains, mounts, backups []byte
		err = rows.Scan(&item.Kind, &item.ID, &item.Name, &item.AppName, &item.Database, &item.Project, &item.Environment,
			&domains, &mounts, &backups)
		if err != nil {
			return nil, fmt.Errorf("read resource: %w", err)
		}
		if json.Unmarshal(domains, &item.Domains) != nil || json.Unmarshal(mounts, &item.Mounts) != nil ||
			json.Unmarshal(backups, &item.Backups) != nil {
			return nil, errors.New("invalid inventory metadata")
		}
		services = append(services, item)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("inventory incomplete: %w", err)
	}
	return services, nil
}

// CheckAddress protects against deploying to a remote host different from the SSH target.
func (a *Adapter) CheckAddress(ctx context.Context, id, address string) error {
	if id == model.LocalServerID {
		return nil
	}
	var actual string
	err := a.db.QueryRowContext(ctx, `SELECT "ipAddress" FROM public.server WHERE "serverId"=$1`, id).Scan(&actual)
	if err != nil || actual != address {
		return errors.New("host address does not match Dokploy")
	}
	return nil
}

// DeploymentResult reads only the specific deployment requested by recovery.
func (a *Adapter) DeploymentResult(ctx context.Context, s model.Service, title string) (string, error) {
	var status string
	err := a.db.QueryRowContext(ctx, `SELECT status FROM public.deployment WHERE title=$1 AND
  (($2='compose' AND "composeId"=$3) OR ($2='application' AND "applicationId"=$3))
  ORDER BY "createdAt" DESC LIMIT 1`, title, s.Kind, s.ID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return status, err
}
