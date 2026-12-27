package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

func declaredPathsMatch(declared, actual []model.Mount) bool {
	for _, m := range declared {
		if !slices.Contains(actual, m) {
			return false
		}
	}
	return true
}

func validPostgresMount(s model.Service) bool {
	if len(s.Mounts) != 1 || s.Mounts[0].Type != volumeKind || s.Mounts[0].Name == "" {
		return false
	}
	dir := s.Mounts[0].Path
	return path.IsAbs(dir) && path.Clean(dir) == dir && dir != "/"
}

var anonymousVolume = regexp.MustCompile("^[0-9a-f]{64}$")

// PostgreSQL 18 images may allocate an anonymous parent in addition to the
// Dokploy volume mounted directly at PGDATA. Never skip another child or bind.
func postgresMountsMatch(s model.Service, actual []model.Mount) bool {
	if !validPostgresMount(s) || !declaredPathsMatch(s.Mounts, actual) {
		return false
	}
	data := s.Mounts[0]
	return len(actual) == 1 || len(actual) == 2 && slices.ContainsFunc(actual, func(m model.Mount) bool {
		return postgresParent(data, m)
	})
}

func postgresParent(data, m model.Mount) bool {
	return data.Path == "/var/lib/postgresql/18/docker" && m.Type == volumeKind &&
		m.Path == "/var/lib/postgresql" && anonymousVolume.MatchString(m.Name)
}

func checkPostgres(ctx context.Context, c remote, id string, service model.Service, volumes []string) error {
	data, err := c.Stream(ctx, "docker inspect --format '{{json .Mounts}}' "+id, nil)
	var mounts []dockerMount
	if err != nil || json.Unmarshal(data, &mounts) != nil || !postgresMountsMatch(service, dockerMounts(mounts)) ||
		len(volumes) != 1 || !exactVolumes(service.Mounts, volumes) {
		return errors.New("PostgreSQL storage does not match approved volume")
	}
	// Query the running database using the same connection parameters as pg_restore.
	query := "docker exec " + id + ` sh -ec '
test -n "$POSTGRES_USER" && test -n "$POSTGRES_DB"
exec psql -X -w -At -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" \
  -c "SELECT current_database()" -c "SHOW data_directory"'`
	out, err := c.Stream(ctx, query, nil)
	name, dir, ok := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\n")
	if err != nil || !ok || name != service.Database || strings.Contains(dir, "\n") {
		return errors.New("PostgreSQL database does not match approved database")
	}
	root := service.Mounts[0].Path
	if path.Clean(dir) != dir || (dir != root && !strings.HasPrefix(dir, root+"/")) {
		return errors.New("PostgreSQL data directory is outside the approved volume")
	}
	return nil
}
