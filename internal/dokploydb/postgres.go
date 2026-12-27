// Package dokploydb contains the guarded Dokploy database adapter.
package dokploydb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	// Register pgx as a database/sql driver for the Dokploy PostgreSQL adapter.
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

var retargetTables = []string{
	string(model.ResourceApplication),
	string(model.ResourceCompose),
	string(model.ResourcePostgres),
	string(model.ResourceMySQL),
	string(model.ResourceMariaDB),
	string(model.ResourceMongo),
	string(model.ResourceRedis),
	string(model.ResourceLibSQL),
	string(model.ResourceDomain),
}

const (
	applicationIDColumn = "applicationId"
	composeIDColumn     = "composeId"
	mongoIDColumn       = "mongoId"
	lastSeenAtColumn    = "lastSeenAt"
	serverTable         = "server"
	statusColumn        = "status"
)

// Adapter performs guarded reads and writes against Dokploy PostgreSQL.
type Adapter struct {
	db             *sql.DB
	allowedHashes  map[string]struct{}
	requiredTables []string
}

// OpenPostgres opens a Dokploy PostgreSQL adapter.
func OpenPostgres(dsn string, allowedHashes []string) (*Adapter, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open dokploy postgres: %w", err)
	}
	allowed := make(map[string]struct{}, len(allowedHashes))
	for _, hash := range allowedHashes {
		if trimmed := strings.TrimSpace(hash); trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}
	return &Adapter{db: db, allowedHashes: allowed, requiredTables: retargetTables}, nil
}

// Close closes the adapter.
func (a *Adapter) Close() error {
	return a.db.Close()
}

// SchemaFingerprint returns a stable hash of supported Dokploy table columns.
func (a *Adapter) SchemaFingerprint(ctx context.Context) (string, error) {
	return a.schemaFingerprint(ctx, a.db)
}

type schemaReader interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (a *Adapter) schemaFingerprint(ctx context.Context, db schemaReader) (string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT table_name, column_name, data_type
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = ANY($1)
		ORDER BY table_name, ordinal_position
	`, append([]string{"server", "environment", "project"}, a.requiredTables...))
	if err != nil {
		return "", fmt.Errorf("query schema fingerprint: %w", err)
	}
	defer rows.Close()

	var parts []string
	for rows.Next() {
		var tableName, columnName, dataType string
		if err := rows.Scan(&tableName, &columnName, &dataType); err != nil {
			return "", fmt.Errorf("scan schema fingerprint: %w", err)
		}
		parts = append(parts, tableName+"."+columnName+":"+dataType)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate schema fingerprint: %w", err)
	}
	if len(parts) == 0 {
		return "", errors.New("no supported Dokploy tables found")
	}

	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:]), nil
}

// ValidateSchema refuses writes when schema allowlist is configured and current
// fingerprint is not in that allowlist.
func (a *Adapter) ValidateSchema(ctx context.Context) (string, error) {
	hash, err := a.SchemaFingerprint(ctx)
	if err != nil {
		return "", err
	}
	if len(a.allowedHashes) == 0 {
		return hash, nil
	}
	if _, ok := a.allowedHashes[hash]; !ok {
		return hash, fmt.Errorf("schema fingerprint %s is not allowlisted", hash)
	}
	return hash, nil
}

// ListServers returns Dokploy servers with best-effort status and resource counts.
func (a *Adapter) ListServers(ctx context.Context, deadAfter time.Duration) ([]model.Server, error) {
	columns, err := a.tableColumns(ctx, serverTable)
	if err != nil {
		return nil, err
	}
	if _, ok := columns["serverId"]; !ok {
		return nil, errors.New(`dokploy "server" table does not have "serverId" column`)
	}

	nameExpr := `''::text`
	if _, ok := columns["name"]; ok {
		nameExpr = `COALESCE("name"::text, '')`
	}
	statusExpr := `NULL::text`
	if selectedStatusColumn := firstExistingColumn(columns, []string{statusColumn, "state"}); selectedStatusColumn != "" {
		statusExpr = quoteIdentifier(selectedStatusColumn) + `::text`
	}
	lastSeenExpr := `NULL::timestamptz`
	if lastSeenColumn := firstTemporalColumn(columns, []string{
		lastSeenAtColumn,
		"lastSeen",
		"lastOnlineAt",
		"lastPingAt",
		"lastHeartbeatAt",
		"lastHealthCheckAt",
		"lastHealthAt",
	}); lastSeenColumn != "" {
		lastSeenExpr = quoteIdentifier(lastSeenColumn)
	}

	resourceCounts, err := a.resourceCountsByServer(ctx)
	if err != nil {
		return nil, err
	}

	metadata := func(column string) string {
		if _, ok := columns[column]; ok {
			return `COALESCE(` + quoteIdentifier(column) + `::text, '')`
		}
		return `''::text`
	}
	//nolint:gosec // All column names come from fixed lists and are quoted.
	query := fmt.Sprintf(
		`SELECT "serverId"::text, %s, %s, %s, %s, %s, %s FROM public."server" ORDER BY 2, 1`,
		nameExpr,
		statusExpr,
		lastSeenExpr, metadata("serverStatus"), metadata("serverType"), metadata("organizationId"),
	)
	rows, err := a.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("query Dokploy servers: %w", err)
	}
	defer rows.Close()

	now := time.Now().UTC()
	servers := make([]model.Server, 0)
	for rows.Next() {
		var server model.Server
		var rawStatus sql.NullString
		var lastSeen sql.NullTime
		if err := rows.Scan(&server.ID, &server.Name, &rawStatus, &lastSeen,
			&server.ServerStatus, &server.ServerType, &server.OrganizationID); err != nil {
			return nil, fmt.Errorf("scan Dokploy server: %w", err)
		}
		if server.Name == "" {
			server.Name = server.ID
		}
		if lastSeen.Valid {
			seen := lastSeen.Time.UTC()
			server.LastSeenAt = &seen
		}
		server.Status = classifyServerStatus(rawStatus.String, server.LastSeenAt, deadAfter, now)
		server.ResourceCount = resourceCounts[server.ID]
		servers = append(servers, server)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Dokploy servers: %w", err)
	}
	servers = ensureLocalServer(servers, resourceCounts[model.LocalServerID])
	sort.SliceStable(servers, func(i, j int) bool {
		if servers[i].Status != servers[j].Status {
			return serverStatusRank(servers[i].Status) < serverStatusRank(servers[j].Status)
		}
		if servers[i].ResourceCount != servers[j].ResourceCount {
			return servers[i].ResourceCount > servers[j].ResourceCount
		}
		return strings.ToLower(servers[i].Name) < strings.ToLower(servers[j].Name)
	})
	return servers, nil
}

// ListServerResources returns all supported resources attached to one server.
func (a *Adapter) ListServerResources(ctx context.Context, serverID string) ([]model.Resource, error) {
	tables, err := a.supportedTables(ctx)
	if err != nil {
		return nil, err
	}

	resources := make([]model.Resource, 0)
	for _, table := range tables {
		nameExpr := `''`
		if table.HasName {
			nameExpr = `"name"`
		}
		whereClause := `"serverId" = $1`
		args := []any{serverID}
		if serverID == model.LocalServerID {
			whereClause = `"serverId" IS NULL`
			args = nil
		}
		//nolint:gosec // Table and ID column names come only from supportedTables, which requires expected schema columns first.
		query := fmt.Sprintf(
			`SELECT %s::text, COALESCE(%s::text, '') FROM public.%s WHERE %s ORDER BY %s::text`,
			quoteIdentifier(table.IDColumn),
			nameExpr,
			quoteIdentifier(table.Name),
			whereClause,
			quoteIdentifier(table.IDColumn),
		)
		rows, err := a.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("query %s resources: %w", table.Name, err)
		}
		if err := scanResources(rows, table, serverID, &resources); err != nil {
			return nil, err
		}
	}
	return resources, nil
}

func (a *Adapter) resourceCountsByServer(ctx context.Context) (map[string]int, error) {
	tables, err := a.supportedTables(ctx)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int)
	for _, table := range tables {
		//nolint:gosec // Table name comes from supportedTables after information_schema verification.
		query := fmt.Sprintf(
			`SELECT "serverId"::text, count(*) FROM public.%s GROUP BY "serverId"`,
			quoteIdentifier(table.Name),
		)
		rows, err := a.db.QueryContext(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("query %s resource counts: %w", table.Name, err)
		}
		if err := scanResourceCounts(rows, table.Name, counts); err != nil {
			return nil, err
		}
	}
	return counts, nil
}

func scanResourceCounts(rows *sql.Rows, table string, counts map[string]int) error {
	defer rows.Close()
	for rows.Next() {
		var serverID sql.NullString
		var count int
		if err := rows.Scan(&serverID, &count); err != nil {
			return fmt.Errorf("scan %s resource count: %w", table, err)
		}
		if !serverID.Valid {
			counts[model.LocalServerID] += count
			continue
		}
		trimmedServerID := strings.TrimSpace(serverID.String)
		if trimmedServerID == "" {
			continue
		}
		counts[trimmedServerID] += count
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate %s resource counts: %w", table, err)
	}
	return nil
}

func scanResources(
	rows *sql.Rows,
	table supportedTable,
	serverID string,
	resources *[]model.Resource,
) error {
	defer rows.Close()

	for rows.Next() {
		var resource model.Resource
		if err := rows.Scan(&resource.ID, &resource.Name); err != nil {
			return fmt.Errorf("scan %s resource: %w", table.Name, err)
		}
		resource.Type = model.ResourceType(table.Name)
		resource.IDColumn = table.IDColumn
		resource.ServerID = serverID
		*resources = append(*resources, resource)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate %s resources: %w", table.Name, err)
	}
	return nil
}

// BuildRetargetPlan creates a dry-run plan without writing to Dokploy.
func (a *Adapter) BuildRetargetPlan(
	ctx context.Context,
	sourceServerID string,
	targetServerID string,
) (model.MigrationPlan, error) {
	sourceServerID = strings.TrimSpace(sourceServerID)
	targetServerID = strings.TrimSpace(targetServerID)
	if sourceServerID == "" || targetServerID == "" {
		return model.MigrationPlan{}, errors.New("source and target server IDs are required")
	}
	if sourceServerID == targetServerID {
		return model.MigrationPlan{}, errors.New("source and target server IDs must differ")
	}
	hash, err := a.ValidateSchema(ctx)
	if err != nil {
		return model.MigrationPlan{}, err
	}
	resources, err := a.ListServerResources(ctx, sourceServerID)
	if err != nil {
		return model.MigrationPlan{}, err
	}
	plan := model.MigrationPlan{
		ID:             fmt.Sprintf("plan-%d", time.Now().UTC().UnixNano()),
		SourceServerID: sourceServerID,
		TargetServerID: targetServerID,
		CreatedAt:      time.Now().UTC(),
		SchemaHash:     hash,
		Rows:           make([]model.PlanRow, 0, len(resources)),
	}
	for _, resource := range resources {
		plan.Rows = append(plan.Rows, model.PlanRow{
			Table:       string(resource.Type),
			IDColumn:    resource.IDColumn,
			ID:          resource.ID,
			Name:        resource.Name,
			OldServerID: sourceServerID,
			NewServerID: targetServerID,
		})
	}
	if err := a.checkPlan(ctx, &plan, "", planning); err != nil {
		return model.MigrationPlan{}, err
	}
	return plan, nil
}

// ApplyRetargetPlan applies a previously reviewed retarget plan in one transaction.
func (a *Adapter) ApplyRetargetPlan(
	ctx context.Context,
	plan model.MigrationPlan,
	schemaHashApproval string,
) error {
	err := a.checkPlan(ctx, &plan, schemaHashApproval, applying)
	var commitErr commitError
	if err != nil && !errors.As(err, &commitErr) {
		return beforeCommitError{err}
	}
	return err
}

type beforeCommitError struct{ error }

func (e beforeCommitError) BeforeCommit() bool { return true }
func (e beforeCommitError) Unwrap() error      { return e.error }

type commitError struct{ error }

func (e commitError) Unwrap() error { return e.error }

// ValidateRecovery checks the current schema, destination and post-apply bindings without writing.
func (a *Adapter) ValidateRecovery(ctx context.Context, plan model.MigrationPlan, approval string) error {
	return a.checkPlan(ctx, &plan, approval, recovering)
}

type validationPhase int

const (
	planning validationPhase = iota
	applying
	recovering
)

func (a *Adapter) checkPlan(ctx context.Context, plan *model.MigrationPlan, approval string, phase validationPhase) error {
	if phase != planning {
		if err := validateRetargetPlanForWrite(*plan); err != nil {
			return err
		}
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: phase != applying})
	if err != nil {
		return fmt.Errorf("begin retarget transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	hash, err := a.schemaFingerprint(ctx, tx)
	if err != nil {
		return err
	}
	if phase == planning {
		if hash != plan.SchemaHash {
			return errors.New("schema changed during planning")
		}
	} else if err := validateWriteSchema(hash, plan.SchemaHash, approval, a.allowedHashes); err != nil {
		return err
	}
	lock := ""
	if phase == applying {
		lock = " FOR SHARE"
	}
	org, err := destinationOrganization(ctx, tx, plan.TargetServerID, lock)
	if err != nil {
		return err
	}
	if err := checkBindings(ctx, tx, plan, phase, org, lock); err != nil {
		return err
	}
	if phase == applying {
		if err := writeRows(ctx, tx, plan.Rows); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return commitError{fmt.Errorf("commit retarget transaction: %w", err)}
	}
	return nil
}

var errOtherOrganization = errors.New("incompatible organization")

func checkBindings(ctx context.Context, tx *sql.Tx, plan *model.MigrationPlan, phase validationPhase, org, lock string) error {
	expected := plan.SourceServerID
	if phase == recovering {
		expected = plan.TargetServerID
	}
	// Only a local dry-run spans organizations. Writes and recovery always require
	// every reviewed row to match, even if ownership changed after planning.
	filter := phase == planning && expected == model.LocalServerID
	var selected []model.PlanRow
	if filter {
		selected = make([]model.PlanRow, 0, len(plan.Rows))
	}
	for _, row := range plan.Rows {
		err := validateBinding(ctx, tx, row, expected, org, lock)
		if filter && errors.Is(err, errOtherOrganization) {
			continue
		}
		if err != nil {
			return err
		}
		if filter {
			selected = append(selected, row)
		}
	}
	if filter {
		if len(selected) == 0 && len(plan.Rows) > 0 {
			return errOtherOrganization
		}
		plan.ExcludedOtherOrganizations = len(plan.Rows) - len(selected)
		plan.Rows = selected
	}
	return nil
}

func destinationOrganization(ctx context.Context, tx *sql.Tx, id, lock string) (string, error) {
	if id == model.LocalServerID {
		return "", nil
	}
	var server model.Server
	err := tx.QueryRowContext(ctx, `SELECT "serverType", "serverStatus", "organizationId"
		FROM public."server" WHERE "serverId" = $1`+lock, id).Scan(
		&server.ServerType, &server.ServerStatus, &server.OrganizationID)
	if err != nil {
		return "", fmt.Errorf("read target server %q: %w", id, err)
	}
	if err := validateDestination(server); err != nil {
		return "", fmt.Errorf("target server %q: %w", id, err)
	}
	return server.OrganizationID, nil
}

func validateDestination(server model.Server) error {
	if server.ServerType != "deploy" {
		return errors.New("serverType must be deploy")
	}
	if server.ServerStatus != "active" {
		return errors.New("serverStatus must be active")
	}
	if strings.TrimSpace(server.OrganizationID) == "" {
		return errors.New("missing server organization")
	}
	return nil
}

func validateBinding(ctx context.Context, tx *sql.Tx, row model.PlanRow, expected, org, lock string) error {
	if !isRetargetTable(row.Table) {
		return fmt.Errorf("table %q is not in retarget allowlist", row.Table)
	}
	idColumn, err := validatedIDColumn(row.Table, row.IDColumn)
	if err != nil {
		return err
	}
	var serverID any = expected
	if expected == model.LocalServerID {
		serverID = nil
	}
	//nolint:gosec // Identifiers are allowlisted above and the lock clause is an internal constant.
	query := fmt.Sprintf(`SELECT p."organizationId"
		FROM public.%s AS r
		JOIN public."environment" AS e ON e."environmentId" = r."environmentId"
		JOIN public."project" AS p ON p."projectId" = e."projectId"
		WHERE r.%s = $1 AND r."serverId" IS NOT DISTINCT FROM $2%s`,
		quoteIdentifier(row.Table), quoteIdentifier(idColumn), lock)
	var resourceOrg string
	if err := tx.QueryRowContext(ctx, query, row.ID, serverID).Scan(&resourceOrg); err != nil {
		return fmt.Errorf("verify binding and organization for %s/%s on %s: %w", row.Table, row.ID, expected, err)
	}
	if strings.TrimSpace(resourceOrg) == "" {
		return fmt.Errorf("missing organization for %s/%s", row.Table, row.ID)
	}
	if org != "" && org != resourceOrg {
		return fmt.Errorf("%w for %s/%s", errOtherOrganization, row.Table, row.ID)
	}
	return nil
}

func writeRows(ctx context.Context, tx *sql.Tx, rows []model.PlanRow) error {
	for _, row := range rows {
		idColumn, err := validatedIDColumn(row.Table, row.IDColumn)
		if err != nil {
			return err
		}
		query, args := retargetSQL(row, idColumn)
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("retarget %s/%s: %w", row.Table, row.ID, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("retarget %s/%s rows affected: %w", row.Table, row.ID, err)
		}
		if affected != 1 {
			return fmt.Errorf("retarget %s/%s affected %d rows", row.Table, row.ID, affected)
		}
	}

	return nil
}

func ensureLocalServer(servers []model.Server, resourceCount int) []model.Server {
	for i := range servers {
		if servers[i].ID != model.LocalServerID {
			continue
		}
		servers[i].Name = model.LocalServerName
		servers[i].Status = model.ServerUnknown
		servers[i].LastSeenAt = nil
		servers[i].ResourceCount = resourceCount
		return servers
	}
	return append(servers, model.Server{
		ID:            model.LocalServerID,
		Name:          model.LocalServerName,
		Status:        model.ServerUnknown,
		ResourceCount: resourceCount,
	})
}

func retargetSQL(row model.PlanRow, idColumn string) (string, []any) {
	switch {
	case row.NewServerID == model.LocalServerID:
		return fmt.Sprintf(
			`UPDATE public.%s SET "serverId" = NULL WHERE %s = $1 AND "serverId" = $2`,
			quoteIdentifier(row.Table),
			quoteIdentifier(idColumn),
		), []any{row.ID, row.OldServerID}
	case row.OldServerID == model.LocalServerID:
		return fmt.Sprintf(
			`UPDATE public.%s SET "serverId" = $1 WHERE %s = $2 AND "serverId" IS NULL`,
			quoteIdentifier(row.Table),
			quoteIdentifier(idColumn),
		), []any{row.NewServerID, row.ID}
	default:
		return fmt.Sprintf(
			`UPDATE public.%s SET "serverId" = $1 WHERE %s = $2 AND "serverId" = $3`,
			quoteIdentifier(row.Table),
			quoteIdentifier(idColumn),
		), []any{row.NewServerID, row.ID, row.OldServerID}
	}
}

// RollbackRetargetPlan reverses metadata changes from a retarget plan.
func (a *Adapter) RollbackRetargetPlan(
	ctx context.Context,
	plan model.MigrationPlan,
	schemaHashApproval string,
) error {
	reversed := plan
	reversed.SourceServerID, reversed.TargetServerID = plan.TargetServerID, plan.SourceServerID
	reversed.Rows = make([]model.PlanRow, 0, len(plan.Rows))
	for i := len(plan.Rows) - 1; i >= 0; i-- {
		row := plan.Rows[i]
		row.OldServerID, row.NewServerID = row.NewServerID, row.OldServerID
		reversed.Rows = append(reversed.Rows, row)
	}
	return a.ApplyRetargetPlan(ctx, reversed, schemaHashApproval)
}

func validateRetargetPlanForWrite(plan model.MigrationPlan) error {
	if strings.TrimSpace(plan.ID) == "" {
		return errors.New("plan ID is required")
	}
	if strings.TrimSpace(plan.SourceServerID) == "" || strings.TrimSpace(plan.TargetServerID) == "" {
		return errors.New("plan source and target server IDs are required")
	}
	if plan.SourceServerID == plan.TargetServerID {
		return errors.New("plan source and target server IDs must differ")
	}
	if strings.TrimSpace(plan.SchemaHash) == "" {
		return errors.New("plan schema hash is required")
	}
	if len(plan.Rows) == 0 {
		return errors.New("plan has no rows")
	}
	for _, row := range plan.Rows {
		if strings.TrimSpace(row.Table) == "" || strings.TrimSpace(row.ID) == "" {
			return errors.New("plan rows require table and ID")
		}
		if row.OldServerID != plan.SourceServerID || row.NewServerID != plan.TargetServerID {
			return fmt.Errorf(
				"plan row %s/%s changes %s -> %s, want %s -> %s",
				row.Table,
				row.ID,
				row.OldServerID,
				row.NewServerID,
				plan.SourceServerID,
				plan.TargetServerID,
			)
		}
	}
	return nil
}

type supportedTable struct {
	Name     string
	IDColumn string
	HasName  bool
}

type columnInfo struct {
	Name     string
	DataType string
}

func (a *Adapter) tableColumns(ctx context.Context, table string) (map[string]columnInfo, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT column_name, data_type
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = $1
	`, table)
	if err != nil {
		return nil, fmt.Errorf("query %s columns: %w", table, err)
	}
	defer rows.Close()

	columns := make(map[string]columnInfo)
	for rows.Next() {
		var column columnInfo
		if err := rows.Scan(&column.Name, &column.DataType); err != nil {
			return nil, fmt.Errorf("scan %s column: %w", table, err)
		}
		columns[column.Name] = column
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s columns: %w", table, err)
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("dokploy %q table was not found", table)
	}
	return columns, nil
}

func (a *Adapter) supportedTables(ctx context.Context) ([]supportedTable, error) {
	rows, err := a.db.QueryContext(ctx, `
		SELECT table_name, column_name
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = ANY($1)
	`, a.requiredTables)
	if err != nil {
		return nil, fmt.Errorf("query supported tables: %w", err)
	}
	defer rows.Close()

	columns := make(map[string]map[string]struct{})
	for rows.Next() {
		var tableName, columnName string
		if err := rows.Scan(&tableName, &columnName); err != nil {
			return nil, fmt.Errorf("scan supported tables: %w", err)
		}
		if columns[tableName] == nil {
			columns[tableName] = make(map[string]struct{})
		}
		columns[tableName][columnName] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate supported tables: %w", err)
	}

	out := make([]supportedTable, 0, len(columns))
	for _, table := range a.requiredTables {
		tableColumns := columns[table]
		if tableColumns == nil {
			continue
		}
		if _, ok := tableColumns["serverId"]; !ok {
			if table == string(model.ResourceDomain) {
				continue
			}
			return nil, fmt.Errorf("missing serverId for resource table %s", table)
		}
		idColumn, ok := resourceIDColumn(table, tableColumns)
		if !ok {
			return nil, fmt.Errorf("unknown ID for resource table %s", table)
		}
		_, hasName := tableColumns["name"]
		out = append(out, supportedTable{Name: table, IDColumn: idColumn, HasName: hasName})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func firstExistingColumn(columns map[string]columnInfo, candidates []string) string {
	for _, candidate := range candidates {
		if _, ok := columns[candidate]; ok {
			return candidate
		}
	}
	return ""
}

func firstTemporalColumn(columns map[string]columnInfo, candidates []string) string {
	for _, candidate := range candidates {
		column, ok := columns[candidate]
		if !ok {
			continue
		}
		dataType := strings.ToLower(column.DataType)
		if strings.Contains(dataType, "timestamp") || strings.Contains(dataType, "date") {
			return candidate
		}
	}
	return ""
}

func classifyServerStatus(
	rawStatus string,
	lastSeenAt *time.Time,
	deadAfter time.Duration,
	now time.Time,
) model.ServerStatus {
	normalized := strings.ToLower(strings.TrimSpace(rawStatus))
	switch normalized {
	case "online",
		"healthy",
		"connected",
		"running",
		"ready":
		return model.ServerOnline
	case "offline",
		"dead",
		"failed",
		"disconnected",
		"error",
		"unreachable":
		return model.ServerOffline
	}
	if lastSeenAt == nil || deadAfter <= 0 {
		return model.ServerUnknown
	}
	if now.Sub(*lastSeenAt) > deadAfter {
		return model.ServerOffline
	}
	return model.ServerOnline
}

func serverStatusRank(status model.ServerStatus) int {
	switch status {
	case model.ServerOffline:
		return 0
	case model.ServerUnknown:
		return 1
	case model.ServerOnline:
		return 2
	default:
		return 3
	}
}

func resourceIDColumn(table string, columns map[string]struct{}) (string, bool) {
	for _, candidate := range idColumnCandidates(table) {
		if _, ok := columns[candidate]; ok {
			return candidate, true
		}
	}
	return "", false
}

func validateWriteSchema(
	currentHash string,
	planHash string,
	schemaHashApproval string,
	allowedHashes map[string]struct{},
) error {
	if planHash == "" {
		return errors.New("plan schema hash is required")
	}
	if planHash != currentHash {
		return fmt.Errorf("plan schema hash %s does not match current hash %s", planHash, currentHash)
	}
	if schemaHashApproval != "" {
		if schemaHashApproval != currentHash {
			return fmt.Errorf("schema approval %s does not match current hash %s", schemaHashApproval, currentHash)
		}
		return nil
	}
	if len(allowedHashes) == 0 {
		return errors.New("schema approval is required: provide schemaHashApproval or MIGRATOR_SCHEMA_ALLOWLIST")
	}
	if _, ok := allowedHashes[currentHash]; !ok {
		return fmt.Errorf("schema fingerprint %s is not allowlisted", currentHash)
	}
	return nil
}

func validatedIDColumn(table string, candidate string) (string, error) {
	for _, allowed := range idColumnCandidates(table) {
		if candidate == "" && allowed == defaultIDColumn(table) {
			return allowed, nil
		}
		if candidate == allowed {
			return allowed, nil
		}
	}
	return "", fmt.Errorf("id column %q is not valid for table %q", candidate, table)
}

func idColumnCandidates(table string) []string {
	candidates := []string{defaultIDColumn(table), "id"}
	switch table {
	case string(model.ResourceApplication):
		candidates = append([]string{applicationIDColumn}, candidates...)
	case string(model.ResourceCompose):
		candidates = append([]string{composeIDColumn}, candidates...)
	case string(model.ResourcePostgres):
		candidates = append([]string{"postgresId"}, candidates...)
	case string(model.ResourceMySQL):
		candidates = append([]string{"mysqlId"}, candidates...)
	case string(model.ResourceMariaDB):
		candidates = append([]string{"mariadbId"}, candidates...)
	case string(model.ResourceMongo):
		candidates = append([]string{mongoIDColumn}, candidates...)
	case string(model.ResourceRedis):
		candidates = append([]string{"redisId"}, candidates...)
	case string(model.ResourceLibSQL):
		candidates = append([]string{"libsqlId"}, candidates...)
	case string(model.ResourceDomain):
		candidates = append([]string{"domainId"}, candidates...)
	}
	return uniqueStrings(candidates)
}

func defaultIDColumn(table string) string {
	return table + "Id"
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func isRetargetTable(table string) bool {
	for _, allowed := range retargetTables {
		if table == allowed {
			return true
		}
	}
	return false
}

func quoteIdentifier(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}
