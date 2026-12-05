package oauthstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	_ "modernc.org/sqlite"
)

// The refresh owner bounds its two HTTP requests and final write to less than
// this crash-recovery lease, then releases it as soon as the operation ends.
const refreshLease = 90 * time.Second
const loginLease = 7 * time.Minute

// Credentials are the client credentials issued for one upstream resource.
type Credentials struct {
	ClientID                string
	ClientSecret            string
	Issuer                  string
	TokenEndpointAuthMethod string
	AuthServerMetadataURL   string
	ProtectedResourceURL    string
	Resource                string
	RedirectURI             string
	DynamicClient           bool
}

// MergeCredentials preserves nonempty configuration while filling omitted
// values from the credentials already saved for the selected client.
func MergeCredentials(configured, saved Credentials) Credentials {
	if configured.ClientID == "" {
		configured.ClientID = saved.ClientID
	}
	if configured.ClientID != saved.ClientID {
		return configured
	}
	if configured.ClientSecret == "" {
		configured.ClientSecret = saved.ClientSecret
	}
	if configured.Issuer == "" {
		configured.Issuer = saved.Issuer
	}
	if configured.TokenEndpointAuthMethod == "" {
		configured.TokenEndpointAuthMethod = saved.TokenEndpointAuthMethod
	}
	if configured.AuthServerMetadataURL == "" {
		configured.AuthServerMetadataURL = saved.AuthServerMetadataURL
	}
	if configured.ProtectedResourceURL == "" {
		configured.ProtectedResourceURL = saved.ProtectedResourceURL
	}
	if configured.Resource == "" {
		configured.Resource = saved.Resource
	}
	if configured.RedirectURI == "" {
		configured.RedirectURI = saved.RedirectURI
	}
	configured.DynamicClient = saved.DynamicClient
	return configured
}

// Store persists OAuth credentials and tokens in a private SQLite database.
type Store struct {
	db   *sql.DB
	path string
}

// DefaultPath returns the per-user OAuth database path.
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config directory: %w", err)
	}
	return filepath.Join(dir, "leanproxy", "oauth.db"), nil
}

// ResolvePath returns the database path for a configured token_store_path:
// the per-user default when it is empty, with a leading ~ expanded. A
// relative path is refused: the gateway and `server login` rarely share a
// working directory, and would each open a different database.
func ResolvePath(configured string) (string, error) {
	if configured == "" {
		return DefaultPath()
	}
	if configured == "~" || strings.HasPrefix(configured, "~/") || strings.HasPrefix(configured, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory for token_store_path: %w", err)
		}
		configured = filepath.Join(home, configured[1:])
	}
	if !filepath.IsAbs(configured) {
		return "", fmt.Errorf("token_store_path %q must be an absolute path or start with ~/", configured)
	}
	return filepath.Clean(configured), nil
}

// Open creates or opens a private OAuth database at path.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("OAuth token store path is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve OAuth token store path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
		return nil, fmt.Errorf("create OAuth token store directory: %w", err)
	}
	if info, err := os.Lstat(abs); err == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
		return nil, fmt.Errorf("OAuth token store %q is not a regular file", abs)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect OAuth token store: %w", err)
	}

	// SQLite would create the file with the process umask, leaving it readable
	// by others until the chmod below. Create it private from the start.
	file, err := os.OpenFile(abs, os.O_RDWR|os.O_CREATE, 0600) // #nosec G304 -- the configured token store path
	if err != nil {
		return nil, fmt.Errorf("create OAuth token store: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("create OAuth token store: %w", err)
	}

	db, err := sql.Open("sqlite", abs+"?_pragma=journal_mode(DELETE)&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)")
	if err != nil {
		return nil, fmt.Errorf("open OAuth token store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open OAuth token store: %w", err)
	}
	if err := os.Chmod(abs, 0600); err != nil {
		db.Close()
		return nil, fmt.Errorf("protect OAuth token store permissions: %w", err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS oauth_state (
		state_key TEXT PRIMARY KEY,
		client_id TEXT NOT NULL DEFAULT '',
		client_secret TEXT NOT NULL DEFAULT '',
		issuer TEXT NOT NULL DEFAULT '',
		auth_method TEXT NOT NULL DEFAULT '',
		auth_metadata_url TEXT NOT NULL DEFAULT '',
		prm_url TEXT NOT NULL DEFAULT '',
		resource TEXT NOT NULL DEFAULT '',
		redirect_uri TEXT NOT NULL DEFAULT '',
		dynamic_client INTEGER NOT NULL DEFAULT 0,
		token_json TEXT NOT NULL DEFAULT '',
		token_client_id TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE IF NOT EXISTS oauth_refresh_lock (
		state_key TEXT PRIMARY KEY,
		owner TEXT NOT NULL,
		expires_at INTEGER NOT NULL
	);`); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize OAuth token store: %w", err)
	}
	for _, column := range []struct {
		name string
		sql  string
	}{
		{"auth_metadata_url", `ALTER TABLE oauth_state ADD COLUMN auth_metadata_url TEXT NOT NULL DEFAULT ''`},
		{"prm_url", `ALTER TABLE oauth_state ADD COLUMN prm_url TEXT NOT NULL DEFAULT ''`},
		{"resource", `ALTER TABLE oauth_state ADD COLUMN resource TEXT NOT NULL DEFAULT ''`},
		{"redirect_uri", `ALTER TABLE oauth_state ADD COLUMN redirect_uri TEXT NOT NULL DEFAULT ''`},
		{"dynamic_client", `ALTER TABLE oauth_state ADD COLUMN dynamic_client INTEGER NOT NULL DEFAULT 0`},
	} {
		if err := ensureColumn(db, column.name, column.sql); err != nil {
			db.Close()
			return nil, fmt.Errorf("upgrade OAuth token store: %w", err)
		}
	}
	return &Store{db: db, path: abs}, nil
}

// Path returns the absolute path of this store.
func (s *Store) Path() string { return s.path }

// Close closes the underlying database.
func (s *Store) Close() error { return s.db.Close() }

// GetCredentials loads credentials for a server and its exact configured resource URL.
func (s *Store) GetCredentials(ctx context.Context, server, resource string) (Credentials, bool, error) {
	if err := ctx.Err(); err != nil {
		return Credentials{}, false, err
	}
	var c Credentials
	var dynamic int
	err := s.db.QueryRowContext(ctx, `SELECT client_id, client_secret, issuer, auth_method,
		auth_metadata_url, prm_url, resource, redirect_uri, dynamic_client
		FROM oauth_state WHERE state_key = ?`, stateKey(server, resource)).
		Scan(&c.ClientID, &c.ClientSecret, &c.Issuer, &c.TokenEndpointAuthMethod,
			&c.AuthServerMetadataURL, &c.ProtectedResourceURL, &c.Resource, &c.RedirectURI, &dynamic)
	if errors.Is(err, sql.ErrNoRows) {
		return Credentials{}, false, nil
	}
	if err != nil {
		return Credentials{}, false, fmt.Errorf("read OAuth credentials: %w", err)
	}
	c.DynamicClient = dynamic != 0
	return c, true, nil
}

// SaveCredentials atomically saves credentials for a server and resource.
func (s *Store) SaveCredentials(ctx context.Context, server, resource string, c Credentials) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dynamic := 0
	if c.DynamicClient {
		dynamic = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO oauth_state
		(state_key, client_id, client_secret, issuer, auth_method, auth_metadata_url,
		prm_url, resource, redirect_uri, dynamic_client)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(state_key) DO UPDATE SET client_id=excluded.client_id,
		client_secret=excluded.client_secret, issuer=excluded.issuer, auth_method=excluded.auth_method,
		auth_metadata_url=excluded.auth_metadata_url, prm_url=excluded.prm_url,
		resource=excluded.resource, redirect_uri=excluded.redirect_uri, dynamic_client=excluded.dynamic_client`,
		stateKey(server, resource), c.ClientID, c.ClientSecret, c.Issuer, c.TokenEndpointAuthMethod,
		c.AuthServerMetadataURL, c.ProtectedResourceURL, c.Resource, c.RedirectURI, dynamic)
	if err != nil {
		return fmt.Errorf("save OAuth credentials: %w", err)
	}
	return nil
}

// Tokens returns an mcp-go TokenStore scoped to one server and resource.
func (s *Store) Tokens(server, resource string, clientID string) *TokenStore {
	return &TokenStore{
		store:    s,
		key:      stateKey(server, resource),
		id:       newOwnerID(),
		clientID: clientID,
	}
}

// LockLogin serializes sign-ins and refreshes for one server/resource across
// processes. The returned token store keeps the lease through token saving.
func (s *Store) LockLogin(ctx context.Context, server, resource string) (*TokenStore, error) {
	t := &TokenStore{
		store:    s,
		key:      stateKey(server, resource),
		id:       newOwnerID(),
		holdLock: true,
	}
	if _, err := t.acquireLease(ctx, loginLease); err != nil {
		return nil, fmt.Errorf("wait for OAuth sign-in lock: %w", err)
	}
	return t, nil
}

type TokenStore struct {
	store       *Store
	key         string
	id          string
	mu          sync.RWMutex
	clientID    string
	holdLock    bool
	leaseActive bool
}

// SetClientID binds tokens to the public client ID after dynamic registration.
func (t *TokenStore) SetClientID(clientID string) {
	t.mu.Lock()
	t.clientID = clientID
	t.mu.Unlock()
}

func (t *TokenStore) expectedClientID() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.clientID
}

// OwnsRefreshLease reports whether an expired-token read acquired a lease.
func (t *TokenStore) OwnsRefreshLease() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.leaseActive && !t.holdLock
}

// ValidToken reads an unexpired, issuer-bound token without taking a refresh
// lease. It is suitable for the offline metadata fallback only.
func (t *TokenStore) ValidToken(ctx context.Context, issuer string) (bool, error) {
	var raw, clientID string
	err := t.store.db.QueryRowContext(ctx, `SELECT token_json, token_client_id FROM oauth_state
		WHERE state_key = ?`, t.key).Scan(&raw, &clientID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && raw == "") {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read OAuth token: %w", err)
	}
	var token transport.Token
	if err := json.Unmarshal([]byte(raw), &token); err != nil {
		return false, fmt.Errorf("decode OAuth token: %w", err)
	}
	return issuer != "" && clientID == t.expectedClientID() && token.Issuer == issuer &&
		token.AccessToken != "" && !token.IsExpired(), nil
}

func (t *TokenStore) GetToken(ctx context.Context) (*transport.Token, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for {
		var raw, clientID string
		err := t.store.db.QueryRowContext(ctx, `SELECT token_json, token_client_id FROM oauth_state
			WHERE state_key = ?`, t.key).Scan(&raw, &clientID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && raw == "") {
			return nil, transport.ErrNoToken
		}
		if err != nil {
			return nil, fmt.Errorf("read OAuth token: %w", err)
		}
		var token transport.Token
		if err := json.Unmarshal([]byte(raw), &token); err != nil {
			return nil, fmt.Errorf("decode OAuth token: %w", err)
		}
		expectedID := t.expectedClientID()
		if expectedID == "" || clientID != expectedID {
			return nil, transport.ErrNoToken
		}
		if !token.IsExpired() || token.RefreshToken == "" {
			return &token, nil
		}

		acquired, err := t.acquireRefresh(ctx)
		if err != nil {
			return nil, err
		}
		if !acquired {
			continue
		}
		// The lock may have been released by a process that refreshed the
		// token while this caller waited. Read again before returning it.
		var latest, latestClientID string
		if err := t.store.db.QueryRowContext(ctx, `SELECT token_json, token_client_id FROM oauth_state WHERE state_key = ?`, t.key).
			Scan(&latest, &latestClientID); err != nil {
			t.releaseRefresh(context.Background())
			return nil, fmt.Errorf("recheck OAuth token: %w", err)
		}
		if latestClientID != expectedID || latest == "" {
			t.releaseRefresh(context.Background())
			return nil, transport.ErrNoToken
		}
		if err := json.Unmarshal([]byte(latest), &token); err != nil {
			t.releaseRefresh(context.Background())
			return nil, fmt.Errorf("decode OAuth token: %w", err)
		}
		if !token.IsExpired() {
			t.releaseRefresh(context.Background())
		}
		return &token, nil
	}
}

func (t *TokenStore) acquireRefresh(ctx context.Context) (bool, error) {
	return t.acquireLease(ctx, refreshLease)
}

func (t *TokenStore) acquireLease(ctx context.Context, lease time.Duration) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		owner, err := t.tryLease(ctx, lease)
		if err != nil {
			return false, err
		}
		if owner == t.id {
			t.mu.Lock()
			t.leaseActive = true
			t.mu.Unlock()
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// tryLease takes the lease when it is free, expired or already this owner's,
// and returns whoever owns it afterwards.
func (t *TokenStore) tryLease(ctx context.Context, lease time.Duration) (string, error) {
	now := time.Now().UnixNano()
	tx, err := t.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin OAuth refresh lock: %w", err)
	}
	// A rollback after a successful commit is a no-op.
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `INSERT INTO oauth_refresh_lock(state_key, owner, expires_at)
		VALUES (?, ?, ?) ON CONFLICT(state_key) DO UPDATE SET owner=excluded.owner,
		expires_at=excluded.expires_at
		WHERE oauth_refresh_lock.owner = excluded.owner OR oauth_refresh_lock.expires_at <= ?`,
		t.key, t.id, now+int64(lease), now)
	if err != nil {
		return "", fmt.Errorf("acquire OAuth refresh lock: %w", err)
	}
	var owner string
	err = tx.QueryRowContext(ctx, `SELECT owner FROM oauth_refresh_lock WHERE state_key = ?`, t.key).Scan(&owner)
	if err != nil {
		return "", fmt.Errorf("read OAuth refresh lock: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit OAuth refresh lock: %w", err)
	}
	return owner, nil
}

func (t *TokenStore) SaveToken(ctx context.Context, token *transport.Token) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if token == nil {
		return errors.New("cannot save a nil OAuth token")
	}
	if token.AccessToken == "" {
		return errors.New("cannot save an OAuth token without an access token")
	}
	clientID := t.expectedClientID()
	if clientID == "" {
		return errors.New("cannot save OAuth token without a client ID")
	}
	// Persisting the token is this store's purpose; the file is private (0600).
	raw, err := json.Marshal(token) // #nosec G117 -- stored in the private token database, never logged
	if err != nil {
		return fmt.Errorf("encode OAuth token: %w", err)
	}
	tx, err := t.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin OAuth token save: %w", err)
	}
	// A rollback after a successful commit is a no-op.
	defer func() { _ = tx.Rollback() }()
	// Acquire SQLite's write reservation before reading the lease. A deferred
	// transaction that reads first cannot wait when upgrading to a writer if
	// another process already holds the reservation, and fails SQLITE_BUSY.
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_refresh_lock SET expires_at = expires_at WHERE state_key = ?`, t.key); err != nil {
		return fmt.Errorf("reserve OAuth token write: %w", err)
	}
	var owner string
	var expiresAt int64
	err = tx.QueryRowContext(ctx, `SELECT owner, expires_at FROM oauth_refresh_lock WHERE state_key = ?`, t.key).
		Scan(&owner, &expiresAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check OAuth refresh lock: %w", err)
	}
	t.mu.RLock()
	leaseActive, holdLock := t.leaseActive, t.holdLock
	t.mu.RUnlock()
	if leaseActive && (errors.Is(err, sql.ErrNoRows) || owner != t.id || expiresAt <= time.Now().UnixNano()) {
		return errors.New("OAuth refresh lock expired or was superseded; refusing to overwrite the newer token")
	}
	if err == nil && (owner != t.id || expiresAt <= time.Now().UnixNano()) {
		return errors.New("OAuth refresh lock expired or was superseded; refusing to overwrite the newer token")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO oauth_state(state_key, token_json, token_client_id)
		VALUES (?, ?, ?) ON CONFLICT(state_key) DO UPDATE SET token_json=excluded.token_json,
		token_client_id=excluded.token_client_id`, t.key, string(raw), clientID)
	if err == nil && !holdLock {
		_, err = tx.ExecContext(ctx, `UPDATE oauth_refresh_lock SET expires_at = ?
			WHERE state_key = ? AND owner = ?`, time.Now().UnixNano()-1, t.key, t.id)
	}
	if err != nil {
		return fmt.Errorf("save OAuth token: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit OAuth token: %w", err)
	}
	if !holdLock {
		t.mu.Lock()
		t.leaseActive = false
		t.mu.Unlock()
	}
	return nil
}

func (t *TokenStore) releaseRefresh(ctx context.Context) {
	_, _ = t.store.db.ExecContext(ctx, `UPDATE oauth_refresh_lock SET expires_at = ?
		WHERE state_key = ? AND owner = ?`, time.Now().UnixNano()-1, t.key, t.id)
	t.mu.Lock()
	t.leaseActive = false
	t.mu.Unlock()
}

// ReleaseRefresh releases this token store's current refresh/sign-in lease.
func (t *TokenStore) ReleaseRefresh(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := t.store.db.ExecContext(ctx, `UPDATE oauth_refresh_lock SET expires_at = ?
		WHERE state_key = ? AND owner = ?`, time.Now().UnixNano()-1, t.key, t.id)
	if err != nil {
		return fmt.Errorf("release OAuth refresh lock: %w", err)
	}
	t.mu.Lock()
	t.leaseActive = false
	t.mu.Unlock()
	return nil
}

// ExtendRefresh keeps an in-flight SDK refresh fenced while it exchanges a
// token. It refuses to revive a lease that has already expired or changed owner.
func (t *TokenStore) ExtendRefresh(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	now := time.Now().UnixNano()
	result, err := t.store.db.ExecContext(ctx, `UPDATE oauth_refresh_lock
		SET expires_at = ? WHERE state_key = ? AND owner = ? AND expires_at > ?`,
		now+int64(refreshLease), t.key, t.id, now)
	if err != nil {
		return fmt.Errorf("extend OAuth refresh lock: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check OAuth refresh lock extension: %w", err)
	}
	if updated != 1 {
		return errors.New("OAuth refresh lock expired or was superseded")
	}
	return nil
}

// ReleaseLoginLock releases the exclusive login lease.
func (t *TokenStore) ReleaseLoginLock(ctx context.Context) error {
	err := t.ReleaseRefresh(ctx)
	t.mu.Lock()
	t.holdLock = false
	t.mu.Unlock()
	return err
}

func stateKey(server, resource string) string {
	sum := sha256.Sum256([]byte(server + "\x00" + resource))
	return hex.EncodeToString(sum[:])
}

func newOwnerID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// rand.Read is expected to succeed on supported systems. A process
		// identifier plus timestamp still avoids a fixed shared lock owner.
		return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func ensureColumn(db *sql.DB, name, statement string) error {
	rows, err := db.Query(`PRAGMA table_info(oauth_state)`)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, notNull, primaryKey int
		var column, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &column, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		if column == name {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if found {
		return nil
	}
	_, err = db.Exec(statement)
	return err
}
