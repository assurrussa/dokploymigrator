package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/assurrussa/dokploymigrator/internal/recovery"
)

type mockRecovery struct {
	calls int
}

func (m *mockRecovery) Impact(_ context.Context, id string) (recovery.Report, error) {
	m.calls++
	return recovery.Report{ServerID: id}, nil
}

func (m *mockRecovery) Preview(_ context.Context, r recovery.Request) (recovery.Preview, error) {
	m.calls++
	return recovery.Preview{JobID: r.JobID}, nil
}

func (m *mockRecovery) Run(_ context.Context, _ recovery.Request) (recovery.Progress, error) {
	m.calls++
	return recovery.Progress{Status: "completed"}, nil
}

func (m *mockRecovery) Status(_ context.Context, _ string) (recovery.Progress, error) {
	m.calls++
	return recovery.Progress{Status: "running"}, nil
}

func TestRecoveryRoutes(t *testing.T) {
	const runPath = "/api/recovery/run"
	const body = `{"jobId":"job"}`
	for _, tc := range []struct {
		method, path, payload string
		basic, admin          bool
		code                  int
	}{
		{http.MethodGet, "/api/impact?serverId=source", "", false, false, 401},
		{http.MethodGet, "/api/impact", "", true, false, 400},
		{http.MethodGet, "/api/impact?serverId=source", "", true, false, 200},
		{http.MethodGet, "/api/recovery/status?jobId=job", "", true, false, 200},
		{http.MethodPost, "/api/recovery/preview", body, true, false, 403},
		{http.MethodPost, "/api/recovery/preview", body, true, true, 200},
		{http.MethodPost, runPath, body, false, true, 401},
		{http.MethodPost, runPath, body, true, false, 403},
		{http.MethodPost, runPath, body + body, true, true, 400},
		{http.MethodPost, runPath, `{"jobId":"job","volume":"other"}`, true, true, 400},
		{http.MethodPost, runPath, body, true, true, 200},
	} {
		m := &mockRecovery{}
		srv := New(Config{BasicUser: "u", BasicPassword: "p", AdminToken: "t"}, nil, nil)
		srv.WithRecovery(m)
		req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(tc.payload))
		if tc.basic {
			req.SetBasicAuth("u", "p")
		}
		if tc.admin {
			req.Header.Set("X-Migrator-Admin-Token", "t")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.code || (rec.Code == http.StatusOK) != (m.calls == 1) {
			t.Errorf("%s: status %d calls %d", tc.path, rec.Code, m.calls)
		}
	}
}
