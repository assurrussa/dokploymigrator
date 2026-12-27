// Package recovery assesses outages and restores reviewed resources on clean targets.
package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/assurrussa/dokploymigrator/internal/model"
	"github.com/assurrussa/dokploymigrator/internal/s3backup"
	"github.com/assurrussa/dokploymigrator/internal/sshrestore"
	"github.com/assurrussa/dokploymigrator/internal/state"
)

// Config is private, loaded once from an operator-managed, read-only file.
type Config struct {
	EnableRestore bool                   `json:"enableRestore"`
	Hosts         map[string]Host        `json:"hosts"`
	Destinations  map[string]Destination `json:"destinations"`
	Resources     map[string]Policy      `json:"resources"`
}

// Host binds a Dokploy ID to an independently trusted Docker host.
type Host struct {
	Address     string `json:"address"`
	Port        string `json:"port"`
	User        string `json:"user"`
	KeyFile     string `json:"keyFile"`
	Fingerprint string `json:"fingerprint"`
}

// Destination explicitly associates a Dokploy destination with read-only S3 credentials.
type Destination struct {
	Bucket          string `json:"bucket"`
	Region          string `json:"region"`
	Endpoint        string `json:"endpoint"`
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
}

// Policy enumerates the approved target, data dependencies and health path for a resource.
type Policy struct {
	Target     string   `json:"target"`
	Volumes    []string `json:"volumes"`
	HealthPath string   `json:"healthPath"`
}

type inventory interface {
	CheckAddress(ctx context.Context, id, address string) error
	DeploymentResult(ctx context.Context, s model.Service, title string) (string, error)
	Inventory(ctx context.Context, serverID string) ([]model.Service, error)
	ValidateRecovery(ctx context.Context, plan model.MigrationPlan, approval string) error
}
type storage interface {
	Locate(ctx context.Context, app string, b model.Backup) (*model.BackupCandidate, error)
	OpenVerified(ctx context.Context, object model.BackupCandidate) (io.ReadCloser, error)
}
type remote interface {
	Stream(ctx context.Context, command string, input io.Reader) ([]byte, error)
	Close() error
}

// Engine coordinates read-only inspections and explicitly enabled recovery.
type Engine struct {
	lock      sync.Mutex
	transport http.RoundTripper
	db        inventory
	store     *state.Store
	cfg       Config
	buckets   map[string]storage
	dial      func(context.Context, Host) (remote, error)
	api       string
	token     string
}

// New enables inventory even when no optional connectors are configured.
func New(ctx context.Context, db inventory, store *state.Store, file, api, token string) (*Engine, error) {
	e := &Engine{
		db: db, store: store, buckets: make(map[string]storage), dial: connect,
		api: strings.TrimSuffix(strings.TrimSuffix(api, "/"), "/api"), token: token,
	}
	if file == "" {
		return e, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, errors.New("cannot open recovery config")
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if dec.Decode(&e.cfg) != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		return nil, errors.New("invalid recovery config")
	}
	for id, d := range e.cfg.Destinations {
		if id == "" || d.AccessKeyID == "" || d.SecretAccessKey == "" || (d.Endpoint != "" && !secureURL(d.Endpoint)) {
			return nil, errors.New("invalid S3 destination configuration")
		}
		c, openErr := s3backup.New(ctx, s3backup.Config{
			Endpoint: d.Endpoint, Region: d.Region, Bucket: d.Bucket,
			AccessKeyID: d.AccessKeyID, SecretAccessKey: d.SecretAccessKey,
		})
		if openErr != nil {
			return nil, errors.New("cannot configure recovery storage")
		}
		e.buckets[id] = c
	}
	return e, nil
}

func secureURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && u.Scheme == "https"
}

func connect(ctx context.Context, h Host) (remote, error) {
	if net.ParseIP(h.Address) == nil || h.Fingerprint == "" || h.KeyFile == "" {
		return nil, errors.New("SSH not configured")
	}
	key, err := os.ReadFile(h.KeyFile)
	if err != nil {
		return nil, errors.New("SSH identity unavailable")
	}
	return sshrestore.Dial(ctx, sshrestore.Config{
		Host: h.Address, Port: h.Port, User: h.User, PrivateKey: key,
		HostFingerprint: h.Fingerprint, Timeout: 10 * time.Second,
	})
}
