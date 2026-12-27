package recovery

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/assurrussa/dokploymigrator/internal/model"
)

const (
	routeHost = "app.example.test"
	apiDetail = routeHost + "/api"
)

type routeProbe func(*http.Request) (*http.Response, error)

func (f routeProbe) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func routePreview(health string, domains ...string) Preview {
	s := model.Service{Kind: applicationKind, ID: "app", AppName: "demo", Domains: domains}
	cfg := Config{Resources: map[string]Policy{"application/app": {HealthPath: health, Volumes: []string{}}}}
	var p Preview
	p.buildSteps(cfg, []model.Service{s}, time.Time{})
	return p
}

func TestDomainProbesUseDistinctPaths(t *testing.T) {
	for _, health := range []string{"", "/health"} {
		t.Run("root"+health, func(t *testing.T) {
			p := routePreview(health, routeHost, apiDetail)
			p.checkDomainOwnership([]model.Service{{Domains: []string{routeHost, apiDetail}}})
			if len(p.Blockers) > 0 || len(p.Steps) != 4 {
				t.Fatalf("invalid preview: %+v", p)
			}
			root := "/" + strings.TrimPrefix(health, "/")
			if p.Steps[2].Detail != routeHost+root || p.Steps[3].Detail != apiDetail {
				t.Fatalf("wrong routes: %+v", p.Steps)
			}
			var paths []string
			client := http.Client{Transport: routeProbe(func(r *http.Request) (*http.Response, error) {
				if r.Host != routeHost || r.URL.Host != routeHost || r.URL.Scheme != "https" || r.Method != http.MethodGet {
					t.Fatalf("bad HTTPS request: %+v", r)
				}
				paths = append(paths, r.URL.RequestURI())
				status := http.StatusOK
				if r.URL.Path == "/api" {
					status = http.StatusServiceUnavailable
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
			})}
			if err := probeHTTPS(t.Context(), &client, p.Steps[2].Detail); err != nil {
				t.Fatal(err)
			}
			if err := probeHTTPS(t.Context(), &client, p.Steps[3].Detail); err == nil {
				t.Fatal("healthy root hid failing API")
			}
			if len(paths) != 2 || paths[0] != root || paths[1] != "/api" {
				t.Fatalf("probed %v", paths)
			}
		})
	}
}

func TestDomainPreviewRejectsAmbiguousRoutes(t *testing.T) {
	for _, bad := range []string{
		"*.example.test", routeHost + "//extra", routeHost + "/../api", apiDetail + "?q=1", routeHost + "/%2F",
	} {
		if p := routePreview("", bad); len(p.Blockers) == 0 {
			t.Errorf("accepted %q", bad)
		}
	}
	if p := routePreview("", apiDetail, strings.ToUpper(routeHost)+"/api"); len(p.Blockers) == 0 {
		t.Error("accepted duplicate")
	}
	p := routePreview("/api/health", routeHost)
	p.checkDomainOwnership([]model.Service{{Domains: []string{routeHost}}, {Domains: []string{apiDetail}}})
	if len(p.Blockers) == 0 {
		t.Fatal("root check could be served by another service")
	}
}
