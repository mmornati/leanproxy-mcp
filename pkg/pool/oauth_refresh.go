package pool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthstore"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthutil"
)

// managedOAuthTokens keeps refresh ownership from the initial read through
// the SDK's exchange and the durable token write. Closing fences SDK listener
// calls as well as foreground requests.
type managedOAuthTokens struct {
	store    *oauthstore.TokenStore
	config   transport.OAuthConfig
	baseURL  string
	resource string
	// trustedOrigins are the operator-configured OAuth URLs (see
	// oauthutil.EndpointPolicy.TrustedOrigins).
	trustedOrigins []string
	mu             sync.Mutex
	closed         bool
	active         int
	changed        chan struct{}
	flight         *oauthTokenFlight
	closeCtx       context.Context
	cancel         context.CancelFunc
}

type oauthTokenFlight struct {
	done  chan struct{}
	token *transport.Token
	err   error
}

func newManagedOAuthTokens(store *oauthstore.TokenStore, config transport.OAuthConfig, baseURL, resource string) *managedOAuthTokens {
	closeCtx, cancel := context.WithCancel(context.Background())
	return &managedOAuthTokens{store: store, config: config, baseURL: baseURL, resource: resource, closeCtx: closeCtx, cancel: cancel, changed: make(chan struct{})}
}

func (t *managedOAuthTokens) GetToken(ctx context.Context) (*transport.Token, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, errors.New("OAuth token store is closing")
	}
	flight := t.flight
	if flight == nil {
		flight = &oauthTokenFlight{done: make(chan struct{})}
		t.flight = flight
		t.active++
		go t.runFlight(context.WithoutCancel(ctx), flight)
	}
	t.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.closeCtx.Done():
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, errors.New("OAuth token store is closing")
	case <-flight.done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if flight.token == nil {
			return nil, flight.err
		}
		token := *flight.token
		return &token, flight.err
	}
}

func (t *managedOAuthTokens) runFlight(ctx context.Context, flight *oauthTokenFlight) {
	token, err := t.readAndRefresh(ctx)
	t.mu.Lock()
	flight.token, flight.err = token, err
	t.flight = nil
	t.active--
	close(flight.done)
	close(t.changed)
	t.changed = make(chan struct{})
	t.mu.Unlock()
}

func (t *managedOAuthTokens) readAndRefresh(ctx context.Context) (_ *transport.Token, resultErr error) {
	readCtx, cancel := context.WithTimeout(ctx, 70*time.Second)
	stop := context.AfterFunc(t.closeCtx, cancel)
	defer func() { stop(); cancel() }()
	token, err := t.store.GetToken(readCtx)
	if err != nil {
		return token, err
	}
	expired := token != nil && token.IsExpired()
	if expired && token.RefreshToken != "" && !t.store.OwnsRefreshLease() {
		token, err = t.store.GetToken(readCtx)
		if err != nil {
			return nil, err
		}
		expired = token != nil && token.IsExpired()
	}
	if expired && token.RefreshToken != "" {
		defer func() {
			if err := t.store.ReleaseRefresh(context.Background()); err != nil {
				resultErr = errors.Join(resultErr, err)
			}
		}()
	}
	if token == nil || token.AccessToken == "" {
		return nil, errors.New("saved OAuth token has no access token")
	}
	if t.config.CredentialsIssuer != "" && token.Issuer != t.config.CredentialsIssuer {
		return nil, errors.New("saved OAuth token issuer does not match the client credentials")
	}
	if !expired {
		// Expiry can cross between this read and the SDK's next check.
		// Hide it only in the returned copy so the SDK cannot start its
		// detached refresh; every later request re-reads the persisted token.
		copy := *token
		copy.ExpiresAt = time.Time{}
		return &copy, nil
	}
	if token.RefreshToken == "" {
		return token, nil
	}
	// Once a provider may rotate a refresh token, caller cancellation must
	// not interrupt persistence of the replacement.
	// Discovery and exchange each have a 30-second HTTP timeout. Leave time
	// for the SDK to decode and save its response before this context ends.
	refreshCtx, refreshCancel := context.WithTimeout(ctx, 70*time.Second)
	defer refreshCancel()
	if err := t.store.ExtendRefresh(refreshCtx); err != nil {
		return nil, fmt.Errorf("renew OAuth refresh lease: %w", err)
	}
	memory := transport.NewMemoryTokenStore()
	if err := memory.SaveToken(refreshCtx, token); err != nil {
		return nil, err
	}
	cfg := t.config
	cfg.TokenStore = memory
	cfg.HTTPClient = oauthutil.NewOAuthHTTPClientForMetadata(t.resource, cfg.AuthServerMetadataURL, t.trustedOrigins...)
	handler := transport.NewOAuthHandler(cfg)
	handler.SetBaseURL(t.baseURL)
	replacement, err := handler.RefreshToken(refreshCtx, token.RefreshToken)
	if err != nil {
		return nil, fmt.Errorf("refresh OAuth token: %w", err)
	}
	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer saveCancel()
	if err := t.store.SaveToken(saveCtx, replacement); err != nil {
		return nil, fmt.Errorf("persist refreshed OAuth token: %w", err)
	}
	if replacement.IsExpired() {
		return nil, errors.New("OAuth provider returned an expired refreshed token")
	}
	copy := *replacement
	copy.ExpiresAt = time.Time{}
	return &copy, nil
}

func (t *managedOAuthTokens) SaveToken(ctx context.Context, token *transport.Token) error {
	return t.store.SaveToken(ctx, token)
}

func (t *managedOAuthTokens) Stop() {
	t.mu.Lock()
	t.closed = true
	t.cancel()
	t.mu.Unlock()
}

func (t *managedOAuthTokens) Close(ctx context.Context) error {
	t.Stop()
	t.mu.Lock()
	defer t.mu.Unlock()
	for t.active > 0 {
		changed := t.changed
		t.mu.Unlock()
		select {
		case <-ctx.Done():
			t.mu.Lock()
			return ctx.Err()
		case <-changed:
		}
		t.mu.Lock()
	}
	return nil
}
