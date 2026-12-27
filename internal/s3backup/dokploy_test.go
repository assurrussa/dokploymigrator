package s3backup

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

const testStamp = "2026-12-27T00-00-01-123Z"

func TestDokployNamesAndRunWindow(t *testing.T) {
	for _, tc := range []struct {
		kind, key string
		encrypted bool
	}{
		{"volume", "kuma-" + testStamp + ".tar", false},
		{"postgres", "daily-" + testStamp + "-xyz.sql.gz", false},
		{"postgres", "daily-" + testStamp + "-xyz.sql.gz.bin", true},
		{"web-server", "webserver-backup-daily-" + testStamp + ".zip", false},
	} {
		b := model.Backup{
			Kind: tc.kind, Volume: "kuma", BackupName: "backup-xyz", CustomName: "daily",
			Encrypted: tc.encrypted, Started: "2026-12-27T00:00:00Z", LastSuccess: "2026-12-27T00:00:02Z",
		}
		if !matchesRun(tc.key, b) || matchesRun("old-"+tc.key, b) || matchesRun(tc.key+".bad", b) {
			t.Errorf("wrong match %s", tc.key)
		}
		b.LastSuccess = b.Started
		if matchesRun(tc.key, b) {
			t.Error("matched object outside successful run")
		}
	}
}

func TestVerifiedDownload(t *testing.T) {
	key := "prefix/stack_api/kuma-" + testStamp + ".tar"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") == "2" {
			if r.URL.Query().Get("prefix") != "prefix/stack_api/" {
				t.Error("service folder mismatch")
			}
			_, _ = fmt.Fprintf(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>%s</Key>
    <ETag>"etag"</ETag><Size>4</Size></Contents></ListBucketResult>`, key)
			return
		}
		if r.URL.Path != "/test/"+key || r.Header.Get("If-Match") != `"etag"` {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		w.Header().Set("ETag", `"etag"`)
		w.Header().Set("Content-Length", "4")
		if r.Method == http.MethodGet {
			fmt.Fprint(w, "data")
		}
	}))
	defer srv.Close()
	c, err := New(t.Context(), Config{Endpoint: srv.URL, Bucket: "test", AccessKeyID: "fixture", SecretAccessKey: "local"})
	if err != nil {
		t.Fatal(err)
	}
	b := model.Backup{
		Kind: "volume", Volume: "kuma", Prefix: "/prefix/", ServiceName: "api",
		Started: "2026-12-27T00:00:00Z", LastSuccess: "2026-12-27T00:00:02Z",
	}
	obj, err := c.Locate(t.Context(), "stack", b)
	if err != nil {
		t.Fatal(err)
	}
	body, err := c.OpenVerified(t.Context(), *obj)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil || string(got) != "data" {
		t.Fatalf("content %q, err %v", got, err)
	}
	obj.ETag = "old"
	if changed, err := c.OpenVerified(t.Context(), *obj); err == nil {
		_ = changed.Close()
		t.Error("changed backup was accepted")
	}
}
