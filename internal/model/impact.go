package model

// Service describes one application, stack or managed database without credentials.
type Service struct {
	Kind        string   `json:"kind"`
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Project     string   `json:"project"`
	Environment string   `json:"environment"`
	AppName     string   `json:"appName"`
	Database    string   `json:"database,omitempty"`
	Domains     []string `json:"domains"`
	Mounts      []Mount  `json:"mounts"`
	Backups     []Backup `json:"backups"`
}

// Mount is an actual or declared storage dependency.
type Mount struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Path string `json:"path"`
}

// Backup is a safe projection of a Dokploy schedule and its most recent runs.
type Backup struct {
	Kind        string           `json:"kind"`
	ID          string           `json:"id"`
	Destination string           `json:"destination"`
	Enabled     bool             `json:"enabled"`
	Encrypted   bool             `json:"encrypted"`
	Volume      string           `json:"volume,omitempty"`
	Database    string           `json:"database,omitempty"`
	ServiceName string           `json:"serviceName,omitempty"`
	Prefix      string           `json:"prefix"`
	BackupName  string           `json:"backupName"`
	CustomName  string           `json:"customName"`
	Latest      string           `json:"latest"`
	Started     string           `json:"started"`
	LastSuccess string           `json:"lastSuccess"`
	LastFailure string           `json:"lastFailure"`
	Object      *BackupCandidate `json:"object,omitempty"`
	Storage     string           `json:"storage"`
}
