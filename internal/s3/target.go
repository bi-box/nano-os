package s3

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Target holds the S3-compatible backup destination and credentials.
// Stored separately from Settings in data/backup_target.json (0600) so it is
// never exposed by the settings API or included in the state.json backup export.
type Target struct {
	Endpoint   string `json:"endpoint"`
	Bucket     string `json:"bucket"`
	Region     string `json:"region,omitempty"`
	AccessKey  string `json:"access_key"`
	SecretKey  string `json:"secret_key"`
	Prefix     string `json:"prefix,omitempty"`     // object key prefix, default "nano"
	EncryptKey string `json:"encrypt_key,omitempty"` // optional AES-256-GCM passphrase for backup encryption
}

func TargetPath(dataDir string) string {
	return filepath.Join(dataDir, "backup_target.json")
}

// LoadTarget reads the saved target; returns (nil, nil) when not configured yet.
func LoadTarget(dataDir string) (*Target, error) {
	b, err := os.ReadFile(TargetPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var t Target
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, err
	}
	t.normalize()
	return &t, nil
}

func (t *Target) normalize() {
	t.Endpoint = strings.TrimRight(strings.TrimSpace(t.Endpoint), "/")
	t.Bucket = strings.TrimSpace(t.Bucket)
	t.Region = strings.TrimSpace(t.Region)
	if t.Region == "" {
		t.Region = "auto"
	}
	t.Prefix = strings.Trim(strings.TrimSpace(t.Prefix), "/")
	if t.Prefix == "" {
		t.Prefix = "nano"
	}
	t.AccessKey = strings.TrimSpace(t.AccessKey)
}

func (t *Target) Validate() error {
	t.normalize()
	if t.Endpoint == "" || t.Bucket == "" || t.AccessKey == "" || t.SecretKey == "" {
		return fmt.Errorf("s3: endpoint, bucket, access key and secret key are all required")
	}
	if !strings.HasPrefix(t.Endpoint, "https://") && !strings.HasPrefix(t.Endpoint, "http://") {
		return fmt.Errorf("s3: endpoint must start with http:// or https://")
	}
	if strings.ContainsAny(t.Endpoint, " \t\n") || strings.ContainsAny(t.Bucket, " \t\n/") {
		return fmt.Errorf("s3: invalid endpoint or bucket characters")
	}
	return nil
}

// SaveTarget validates and atomically writes the target file with 0600 perms.
func SaveTarget(dataDir string, t *Target) error {
	if err := t.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	tmp := TargetPath(dataDir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, TargetPath(dataDir))
}

// Masked returns a copy with the secret key replaced by a non-reversible mask,
// safe to return from API responses.
func (t *Target) Masked() Target {
	c := *t
	if c.SecretKey != "" {
		c.SecretKey = maskSecret(c.SecretKey)
	}
	if c.EncryptKey != "" {
		c.EncryptKey = "****"
	}
	if len(c.AccessKey) > 4 {
		c.AccessKey = c.AccessKey[:len(c.AccessKey)-4] + "****"
	} else if c.AccessKey != "" {
		c.AccessKey = "****"
	}
	return c
}

func maskSecret(s string) string {
	if len(s) < 4 {
		return "****"
	}
	return s[:2] + "****" + s[len(s)-2:]
}
