package recovery

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/assurrussa/dokploymigrator/internal/model"
	"github.com/assurrussa/dokploymigrator/internal/state"
)

const (
	demoID  = "demo"
	demoOld = "old"

	demoApp      = "demo-stack"
	demoVolume   = "stack_data"
	demoKey      = "compose/demo"
	demoTarget   = "target"
	testApproval = "approved"
	testJob      = "job"
)

type fakeSource struct {
	wrongHost bool
	items     []model.Service
	fail      bool
}

func (f *fakeSource) Inventory(_ context.Context, _ string) ([]model.Service, error) {
	if f.fail {
		return nil, errors.New("incomplete inventory")
	}
	return f.items, nil
}

func (f *fakeSource) ValidateRecovery(_ context.Context, _ model.MigrationPlan, approval string) error {
	if f.fail || approval != testApproval {
		return errors.New("approval missing")
	}
	return nil
}

func (f *fakeSource) CheckAddress(_ context.Context, _, _ string) error {
	if f.wrongHost {
		return errors.New("wrong host")
	}
	return nil
}

func (f *fakeSource) DeploymentResult(_ context.Context, _ model.Service, _ string) (string, error) {
	return latestDone, nil
}

type fakeBucket struct {
	data []byte
	etag string
}

func (f *fakeBucket) Locate(_ context.Context, _ string, _ model.Backup) (*model.BackupCandidate, error) {
	return &model.BackupCandidate{Key: "volume.tar", ETag: f.etag, Size: int64(len(f.data))}, nil
}

func (f *fakeBucket) OpenVerified(_ context.Context, _ model.BackupCandidate) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(f.data)), nil
}

type testRemote struct {
	stopped  bool
	existing bool
	writes   int
	fail     bool
}

func (m *testRemote) Close() error { return nil }
func (m *testRemote) Stream(_ context.Context, command string, src io.Reader) ([]byte, error) {
	switch {
	case command == inspectTarget:
		if m.existing {
			return []byte("volume stack_data\ncomplete\n"), nil
		}
		return []byte("complete\n"), nil
	case command == inspectMounts:
		if m.stopped {
			data := `true "demo-stack" "" []` + "\n"
			if strings.Contains(command, "docker ps -aq") {
				data += `false "demo-stack" "" [{"Type":"volume","Name":"stopped_data","Destination":"/data"}]`
			}
			return []byte(data), nil
		}
		return []byte(`true "demo-stack" "" [{"Type":"volume","Name":"stack_data","Destination":"/data"}]`), nil
	case strings.Contains(command, "docker volume create"):
		m.writes++
		if m.fail {
			return nil, errors.New("failed volume import")
		}
		_, err := io.Copy(io.Discard, src)
		return []byte{}, err
	case strings.Contains(command, ".State.Status"):
		return []byte("running healthy\n"), nil
	default:
		return nil, errors.New("unexpected remote command")
	}
}

func demoArchive(t *testing.T, name string) []byte {
	t.Helper()
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := tw.WriteHeader(&tar.Header{Name: name, Size: 4, Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestArchiveValidation(t *testing.T) {
	for _, name := range []string{"../outside", "/absolute", "a/../b", "./../file", "x\\y"} {
		if sanitizeTar(bytes.NewReader(demoArchive(t, name)), io.Discard, 4096) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	data := demoArchive(t, "./root/file")
	if sanitizeTar(bytes.NewReader(data), io.Discard, 4) != nil {
		t.Error("valid archive rejected")
	}
	if sanitizeTar(bytes.NewReader(data), io.Discard, 3) == nil {
		t.Error("accepted oversized entry")
	}
	for _, offset := range []int{514, 1024, 1536} {
		if sanitizeTar(bytes.NewReader(data[:offset]), io.Discard, 4096) == nil {
			t.Errorf("accepted truncated archive at %d", offset)
		}
	}
	var dump bytes.Buffer
	w := gzip.NewWriter(&dump)
	if _, err := w.Write([]byte("PGDMP-test")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := decodePostgres(bytes.NewReader(dump.Bytes()), io.Discard, 32); err != nil {
		t.Fatal(err)
	}
	if decodePostgres(bytes.NewReader(dump.Bytes()[:dump.Len()-1]), io.Discard, 32) == nil {
		t.Error("accepted bad gzip")
	}
}

func TestTruncatedExtendedTarHeader(t *testing.T) {
	for _, format := range []tar.Format{tar.FormatGNU, tar.FormatPAX} {
		var data bytes.Buffer
		tw := tar.NewWriter(&data)
		for _, name := range []string{"first", strings.Repeat("x", 120)} {
			if err := tw.WriteHeader(&tar.Header{Name: name, Format: format, Size: 1}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := sanitizeTar(bytes.NewReader(data.Bytes()), io.Discard, 4096); err != nil {
			t.Fatalf("%v rejected valid archive: %v", format, err)
		}
		// First file plus a long-name extension, missing the second file.
		for _, padding := range []int{0, 512, 1024} {
			broken := append(bytes.Clone(data.Bytes()[:2048]), make([]byte, padding)...)
			if sanitizeTar(bytes.NewReader(broken), io.Discard, 4096) == nil {
				t.Errorf("%v accepted orphaned extension with %d padding bytes", format, padding)
			}
		}
	}
}

func demoService() model.Service {
	return model.Service{Kind: composeKind, ID: demoID, AppName: demoApp, Backups: []model.Backup{{
		Kind: volumeKind, Enabled: true, Volume: demoVolume, LastSuccess: time.Now().UTC().Format(time.RFC3339),
		Latest: latestDone, Destination: "dest",
	}}}
}

func TestImpactEvidence(t *testing.T) {
	c := &testRemote{}
	s := demoService()
	source := &fakeSource{items: []model.Service{s}}
	e, err := New(t.Context(), source, nil, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	check := func(want string, issue string) {
		t.Helper()
		r, err := e.Impact(t.Context(), demoTarget)
		if err != nil || len(r.Resources) != 1 {
			t.Fatalf("impact %+v %v", r, err)
		}
		f := r.Resources[0]
		if f.Assessment != want || issue != "" && !slices.Contains(f.Issues, issue) {
			t.Fatalf("want %s / %s, got %+v", want, issue, f)
		}
	}
	check("unverified", "runtime_unknown")
	e.buckets["dest"] = &fakeBucket{etag: "current"}
	check("unknown", "runtime_unknown")
	e.cfg.Hosts = map[string]Host{demoTarget: {}}
	e.dial = func(context.Context, Host) (remote, error) { return c, nil }
	source.wrongHost = true
	check("unknown", "runtime_unknown")
	source.wrongHost = false
	check("candidate", "")
	b := &s.Backups[0]
	b.Volume = "wrong"
	check(atRisk, "mismatch")
	b.Volume = demoVolume
	b.Latest = "error"
	check(atRisk, "run_failed")
	b.Latest = latestDone
	b.LastSuccess = time.Now().Add(-72 * time.Hour).Format(time.RFC3339)
	check(atRisk, "stale")
	b.Enabled = false
	check(atRisk, "uncovered_volume")
	c.stopped = true
	source.items[0].Backups = nil
	check(atRisk, "uncovered_volume")
	source.fail = true
	if _, err = e.Impact(t.Context(), demoTarget); err == nil || c.writes != 0 {
		t.Fatal("partial or mutating report")
	}
}

func appliedStore(t *testing.T) *state.Store {
	t.Helper()
	ctx := t.Context()
	s, err := state.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	plan := model.MigrationPlan{
		ID: "plan", SourceServerID: demoOld, TargetServerID: demoTarget, SchemaHash: testApproval,
		Rows: []model.PlanRow{{Table: composeKind, ID: demoID, OldServerID: demoOld, NewServerID: demoTarget}},
	}
	job := state.Job{
		ID: testJob, Status: state.JobPaused, Checkpoint: "dry-run-ready",
		SourceServerID: demoOld, TargetServerID: demoTarget,
	}
	if err = s.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err = s.BeginApply(ctx, testJob, plan); err != nil {
		t.Fatal(err)
	}
	if err = s.FinishApply(ctx, testJob, plan, "{}", "report"); err != nil {
		t.Fatal(err)
	}
	return s
}

func demoEngine(t *testing.T, c *testRemote, b *fakeBucket) *Engine {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		var payload map[string]string
		if err != nil || json.Unmarshal(data, &payload) != nil || payload["composeId"] != demoID ||
			!strings.HasPrefix(payload["title"], "recovery-") ||
			r.Header.Get("x-api-key") != "key" ||
			r.URL.Path != "/api/compose.deploy" {
			t.Error("wrong deployment request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	e, err := New(t.Context(), &fakeSource{items: []model.Service{demoService()}}, appliedStore(t), "", srv.URL, "key")
	if err != nil {
		t.Fatal(err)
	}
	e.cfg = Config{EnableRestore: true, Resources: map[string]Policy{demoKey: {Target: demoTarget, Volumes: []string{demoVolume}}}}
	e.dial = func(context.Context, Host) (remote, error) { return c, nil }
	e.transport = srv.Client().Transport
	e.buckets["dest"] = b
	return e
}

func TestRecoveryGatesAndJournal(t *testing.T) {
	for _, fail := range []bool{false, true} {
		c := &testRemote{fail: fail}
		b := &fakeBucket{etag: "v1", data: demoArchive(t, "fixture")}
		e := demoEngine(t, c, b)
		req := Request{JobID: testJob}
		ctx := t.Context()
		if _, err := e.Preview(ctx, req); err == nil {
			t.Fatal("missing schema approval accepted")
		}
		req.SchemaHashApproval = testApproval
		preview, err := e.Preview(ctx, req)
		if err != nil || len(preview.Steps) != 3 || preview.Digest == "" {
			t.Fatalf("preview %+v %v", preview, err)
		}
		req.Digest = preview.Digest
		if _, err = e.Run(ctx, req); err == nil {
			t.Fatal("missing RESTORE accepted")
		}
		req.ConfirmationText = "RESTORE"
		b.etag = "v2"
		if _, err = e.Run(ctx, req); err == nil {
			t.Fatal("stale preview accepted")
		}
		b.etag = "v1"
		c.existing = true
		if _, err = e.Run(ctx, req); err == nil || c.writes != 0 {
			t.Fatal("existing volume was not protected")
		}
		c.existing = false
		got, err := e.Run(ctx, req)
		want := completed
		if fail {
			want = failed
		}
		if err != nil || got.Status != want || c.writes != 1 {
			t.Fatalf("result %+v %v", got, err)
		}
		log, err := e.Status(ctx, testJob)
		if err != nil || log.Status != want || len(log.Steps) != 3 {
			t.Fatalf("journal %+v %v", log, err)
		}
		if fail && log.Steps[1].Status != "" {
			t.Error("continued after failure")
		}
		if _, err = e.Run(ctx, req); err == nil || c.writes != 1 {
			t.Fatal("repeated a reserved recovery")
		}
	}
}

func TestRecoveryOrderingAndUnsupportedCases(t *testing.T) {
	s := demoService()
	s.Domains = []string{"example.test"}
	pg := model.Service{
		Kind: postgresKind, ID: "db", AppName: "pgsql", Database: "test",
		Mounts: []model.Mount{{Type: volumeKind, Name: "data", Path: "/pgdata"}},
	}
	pg.Backups = slices.Clone(s.Backups)
	pg.Backups[0].Kind = postgresKind
	pg.Backups[0].Database = "test"
	for _, item := range []model.Service{s, pg} {
		item.Backups[0].Object = &model.BackupCandidate{Key: "obj", Size: 5}
		item.Backups[0].Storage = objectFound
	}
	cfg := Config{Resources: map[string]Policy{demoKey: {Volumes: []string{demoVolume}}, "postgres/db": {Volumes: []string{"data"}}}}
	selected, err := selectServices([]model.Service{s, pg}, []model.PlanRow{
		{Table: composeKind, ID: demoID}, {Table: postgresKind, ID: "db"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var p Preview
	p.buildSteps(cfg, selected, time.Now())
	if len(p.Blockers) != 0 || len(p.Steps) != 7 || p.Steps[0].Action != deployPG || p.Steps[6].Action != checkDomain {
		t.Fatalf("wrong sequence: %+v", p)
	}
	pg.Backups[0].Encrypted = true
	p.buildSteps(cfg, selected, time.Now())
	if len(p.Blockers) == 0 {
		t.Fatal("encrypted archive accepted")
	}
}

func TestRequireExactRuntimeVolumes(t *testing.T) {
	v := model.Mount{Type: volumeKind, Name: demoVolume}
	got := []model.Mount{v}
	expected := []string{demoVolume}
	if !exactVolumes(got, expected) || !exactVolumes(nil, nil) {
		t.Fatal("rejected matching storage")
	}
	if exactVolumes(got, nil) || exactVolumes(nil, expected) {
		t.Fatal("ignored missing or unexpected volume")
	}
	for _, extra := range []model.Mount{{Type: volumeKind, Name: "extra"}, {Type: "bind", Name: demoVolume}, {Type: "file"}} {
		if exactVolumes([]model.Mount{v, extra}, expected) {
			t.Fatalf("unexpected mount accepted: %v", extra)
		}
	}
}

func TestEveryVolumeBeforeFirstApp(t *testing.T) {
	stack := demoService()
	stack.Backups[0].Storage = objectFound
	stack.Backups[0].Object = &model.BackupCandidate{Key: "fixture", Size: 32}
	app := model.Service{Kind: applicationKind, ID: "writer", AppName: "writer"}
	cfg := Config{Resources: map[string]Policy{
		"application/writer": {Volumes: []string{}}, demoKey: {Volumes: []string{demoVolume}},
	}}
	var p Preview
	p.buildSteps(cfg, []model.Service{app, stack}, time.Now())
	if len(p.Blockers) != 0 || len(p.Steps) != 5 || p.Steps[0].Action != restoreVolume || p.Steps[1].Action != deployApp {
		t.Fatalf("writer before volume restore: %+v", p)
	}
}

func TestPostgresCoverageAndExtraJobs(t *testing.T) {
	const candidate = "candidate"
	data := model.Mount{Type: volumeKind, Name: demoVolume, Path: "/var/lib/postgresql/18/docker"}
	s := model.Service{Kind: postgresKind, ID: demoID, AppName: "pg", Database: "main", Mounts: []model.Mount{data}}
	b := demoService().Backups[0]
	b.Kind, b.Volume, b.Database, b.Storage = postgresKind, "", s.Database, objectFound
	b.Object = &model.BackupCandidate{Key: "dbdump", Size: 81}
	s.Backups = []model.Backup{b}
	parent := model.Mount{Type: volumeKind, Name: strings.Repeat("a", 64), Path: "/var/lib/postgresql"}
	old := parent
	old.Name = strings.Repeat("b", 64)
	for _, tc := range []struct {
		mounts []model.Mount
		want   string
	}{
		{nil, "unknown"},
		{[]model.Mount{data}, candidate},
		{[]model.Mount{data, parent}, candidate},
		{[]model.Mount{data, parent, data, old}, atRisk},
		{[]model.Mount{data, parent, {Type: volumeKind, Name: "other", Path: data.Path}, old}, atRisk},
		{[]model.Mount{data, {Type: volumeKind, Name: "extra", Path: "/extra"}}, atRisk},
		{[]model.Mount{{Type: volumeKind, Name: data.Name, Path: "/backup"}}, atRisk},
		{[]model.Mount{data, {Type: volumeKind, Name: "named", Path: parent.Path}}, atRisk},
	} {
		if f := assess(s, tc.mounts, tc.mounts != nil, time.Now()); f.Assessment != tc.want {
			t.Fatalf("storage %+v: got %+v, want %s", tc.mounts, f, tc.want)
		}
	}
	for _, extra := range []model.Backup{
		{Kind: postgresKind, Database: "analytics", Enabled: true},
		{Kind: volumeKind, Volume: data.Name, Enabled: true},
	} {
		s.Backups = []model.Backup{b, extra}
		var p Preview
		cfg := Config{Resources: map[string]Policy{"postgres/demo": {Volumes: []string{data.Name}}}}
		p.buildSteps(cfg, []model.Service{s}, time.Now())
		if len(p.Blockers) == 0 {
			t.Fatalf("ignored extra job: %+v", extra)
		}
	}
}

type storageRemote struct {
	testRemote
	dir string
}

func TestSwarmTaskGenerations(t *testing.T) {
	const mount = ` "" "pg" [{"Type":"volume","Name":"db","Destination":"/pgdata"}]`
	const missing = `true "" "pg" []`
	const service = "postgres/pg"
	for _, tc := range []struct {
		data string
		want bool
	}{
		{"false" + mount + "\n" + missing, false},
		{"false" + mount + "\ntrue" + mount, true},
		{"true" + mount + "\n" + missing, false},
		{"false" + mount, false},
	} {
		got, status := parseMounts(tc.data)
		if status != runtimeOK || hasVolume(got[service], "db") != tc.want {
			t.Fatalf("bad generation selection: %s, %+v", tc.data, got)
		}
	}
}

func (r *storageRemote) Stream(_ context.Context, cmd string, _ io.Reader) ([]byte, error) {
	if strings.Contains(cmd, "docker inspect") {
		return []byte(`[{"Type":"volume","Name":"stack_data","Destination":"/data"}]`), nil
	}
	if strings.Contains(cmd, "SHOW data_directory") {
		return []byte("app\n" + r.dir + "\n"), nil
	}
	return nil, errors.New("unexpected command")
}

func TestPostgresEffectiveDataDirectory(t *testing.T) {
	const root = "/data"
	s := model.Service{Database: "app", Mounts: []model.Mount{{Type: volumeKind, Name: demoVolume, Path: root}}}
	for _, dir := range []string{root, "/data/pgdata", "/database", "/temp", "/data/../temp"} {
		err := checkPostgres(t.Context(), &storageRemote{dir: dir}, "id", s, []string{demoVolume})
		if (err == nil) != (dir == root || dir == "/data/pgdata") {
			t.Fatalf("directory %q: %v", dir, err)
		}
	}
}
