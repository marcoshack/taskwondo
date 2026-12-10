package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const (
	firstPartyClientID = "taskwondo-mcp"
	tokenFileName      = "taskwondo-mcp.json"
	tokenLockName      = "taskwondo-mcp.lock"
	lockTimeout        = 30 * time.Second
	maxConfigFileBytes = 1 << 20
)

var errLockTimeout = errors.New("timed out waiting for another taskwondo-mcp process to finish refreshing the sign-in; try again")

// tokenFile is oauth/taskwondo-mcp.json. Keys this build does not know are
// kept as they were. Every fmt verb prints it with its tokens redacted.
type tokenFile struct {
	URL                string
	Issuer             string
	ClientID           string
	Resource           string
	Scope              string
	AccessToken        secret
	AccessExpiresAt    time.Time
	RefreshToken       secret
	SignedOut          bool
	TokenEndpoint      string
	RevocationEndpoint string

	extra map[string]json.RawMessage
}

var tokenFileKeys = []string{"url", "issuer", "client_id", "resource", "scope", "access_token", "access_expires_at",
	"refresh_token", "signed_out", "token_endpoint", "revocation_endpoint"}

func (t tokenFile) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "tokenFile{url=%s client_id=%s signed_out=%t access_token=%s refresh_token=%s}",
		t.URL, t.ClientID, t.SignedOut, t.AccessToken, t.RefreshToken)
}

// hasTokens reports whether the file can sign requests.
func (t *tokenFile) hasTokens() bool {
	return t != nil && !t.SignedOut && t.RefreshToken != ""
}

func (t *tokenFile) UnmarshalJSON(data []byte) error {
	raw := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	str := func(key string) string {
		var s string
		if v, ok := raw[key]; ok {
			_ = json.Unmarshal(v, &s)
		}
		return s
	}
	t.URL = str("url")
	t.Issuer = str("issuer")
	t.ClientID = str("client_id")
	t.Resource = str("resource")
	t.Scope = str("scope")
	t.AccessToken = secret(str("access_token"))
	t.RefreshToken = secret(str("refresh_token"))
	t.TokenEndpoint = str("token_endpoint")
	t.RevocationEndpoint = str("revocation_endpoint")
	if s := str("access_expires_at"); s != "" {
		if ts, err := time.Parse(time.RFC3339, s); err == nil {
			t.AccessExpiresAt = ts
		}
	}
	if v, ok := raw["signed_out"]; ok {
		_ = json.Unmarshal(v, &t.SignedOut)
	}
	for _, k := range tokenFileKeys {
		delete(raw, k)
	}
	t.extra = raw
	return nil
}

func (t tokenFile) MarshalJSON() ([]byte, error) {
	out := map[string]any{}
	for k, v := range t.extra {
		out[k] = v
	}
	out["url"] = t.URL
	out["client_id"] = t.ClientID
	out["signed_out"] = t.SignedOut
	setIf := func(key, value string) {
		if value != "" {
			out[key] = value
		}
	}
	setIf("issuer", t.Issuer)
	setIf("resource", t.Resource)
	setIf("scope", t.Scope)
	setIf("access_token", string(t.AccessToken))
	setIf("refresh_token", string(t.RefreshToken))
	setIf("token_endpoint", t.TokenEndpoint)
	setIf("revocation_endpoint", t.RevocationEndpoint)
	if !t.AccessExpiresAt.IsZero() {
		out["access_expires_at"] = t.AccessExpiresAt.UTC().Format(time.RFC3339)
	}
	return json.MarshalIndent(out, "", "  ")
}

// tombstone is the signed-out form of t: url, client id and signed_out, plus
// the keys this build does not know.
func (t *tokenFile) tombstone() *tokenFile {
	return &tokenFile{URL: t.URL, ClientID: t.ClientID, SignedOut: true, extra: t.extra}
}

// tokenStore reads and writes the token file under a config directory.
type tokenStore struct {
	configDir string
}

func newTokenStore(configDir string) *tokenStore { return &tokenStore{configDir: configDir} }

func (s *tokenStore) dir() string      { return filepath.Join(s.configDir, "oauth") }
func (s *tokenStore) path() string     { return filepath.Join(s.dir(), tokenFileName) }
func (s *tokenStore) lockPath() string { return filepath.Join(s.dir(), tokenLockName) }

// load reads the token file; a missing file is (nil, nil). A symlink or a
// reparse point is refused.
func (s *tokenStore) load() (*tokenFile, error) {
	f, err := openNoFollow(s.path())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read token file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxConfigFileBytes))
	if err != nil {
		return nil, fmt.Errorf("read token file: %w", err)
	}
	var tf tokenFile
	if err := json.Unmarshal(data, &tf); err != nil {
		return nil, fmt.Errorf("parse token file %s: %w", s.path(), err)
	}
	return &tf, nil
}

// ensureDir creates the oauth directory private to the user and refuses one
// that is a symlink.
func (s *tokenStore) ensureDir() error {
	if err := os.MkdirAll(s.dir(), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", s.dir(), err)
	}
	fi, err := os.Lstat(s.dir())
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to use %s: not a directory", s.dir())
	}
	return restrictDir(s.dir())
}

func (s *tokenStore) save(tf *tokenFile) error {
	if err := s.ensureDir(); err != nil {
		return err
	}
	data, err := json.Marshal(tf)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path(), data)
}

// lock takes the cross-process lock that serialises refreshes.
func (s *tokenStore) lock(ctx context.Context) (func(), error) {
	if err := s.ensureDir(); err != nil {
		return nil, err
	}
	return lockFile(ctx, s.lockPath(), lockTimeout)
}

// writeFileAtomic writes data to a new 0600 file beside path and renames it
// over path, so a reader sees the old file or the new one, never half of one.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil && !isWindows() {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	ok = true
	return nil
}

// --- credentials.json ---

// credentialsPath is <config dir>/credentials.json, the home of url and
// namespace (and, for the legacy flow, api_key).
func credentialsPath(configDir string) string {
	return filepath.Join(configDir, "credentials.json")
}

// loadCredentialsRaw reads credentials.json as raw values so keys this build
// does not own survive a rewrite. A missing file is (nil, nil). Like the token
// file, it is opened without following a symlink (or, on Windows, a reparse
// point): it can hold an API key and decides which server tokens go to.
func loadCredentialsRaw(configDir string) (map[string]json.RawMessage, error) {
	f, err := openNoFollow(credentialsPath(configDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read credentials: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxConfigFileBytes))
	if err != nil {
		return nil, fmt.Errorf("read credentials: %w", err)
	}
	raw := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse credentials: %w", err)
	}
	return raw, nil
}

func rawString(raw map[string]json.RawMessage, key string) string {
	var s string
	if v, ok := raw[key]; ok {
		_ = json.Unmarshal(v, &s)
	}
	return s
}

// updateCredentials rewrites credentials.json read-modify-write. It never
// deletes the file; a missing one is created.
func updateCredentials(configDir string, mutate func(map[string]json.RawMessage)) error {
	raw, err := loadCredentialsRaw(configDir)
	if err != nil {
		return err
	}
	if raw == nil {
		raw = map[string]json.RawMessage{}
	}
	mutate(raw)
	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	return writeFileAtomic(credentialsPath(configDir), data)
}

func setRawString(raw map[string]json.RawMessage, key, value string) {
	b, _ := json.Marshal(value)
	raw[key] = b
}
