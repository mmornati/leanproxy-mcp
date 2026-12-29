package cmd

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthstore"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthutil"
	"github.com/spf13/cobra"
)

var serverLoginCmd = &cobra.Command{
	Use:   "login <server-name>",
	Short: "Sign in to an OAuth-protected upstream server",
	Long: `Complete OAuth authorization for a configured HTTP upstream.

The command opens a loopback-only callback listener and prints the provider's
authorization URL. Open that URL in a browser and complete sign-in there.`,
	Args: cobra.ExactArgs(1),
	RunE: runServerLogin,
}

func init() {
	serverCmd.AddCommand(serverLoginCmd)
}

func runServerLogin(cmd *cobra.Command, args []string) error {
	configPath := GlobalConfigPath
	if configPath == "" {
		configPath = userConfigPath()
	}
	cfg, err := migrate.LoadConfig(cmd.Context(), configPath)
	if err != nil {
		return fmt.Errorf("load server config: %w", err)
	}
	var srv *migrate.ServerConfig
	for _, candidate := range cfg.Servers {
		if candidate != nil && candidate.Name == args[0] {
			srv = candidate
			break
		}
	}
	if srv == nil {
		return fmt.Errorf("server %q is not configured in %s", args[0], configPath)
	}
	if srv.HTTP == nil || srv.Transport != "http" {
		return errors.New("OAuth sign-in is supported only for HTTP upstreams")
	}
	if srv.HTTP.Auth == nil || !strings.EqualFold(strings.TrimSpace(srv.HTTP.Auth.Type), "oauth2") {
		return errors.New("server is not configured with http.auth.type: oauth2")
	}
	// An interrupted sign-in must still release its lock: left behind, the
	// lock makes the next sign-in wait for the whole lease to expire.
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runOAuthLogin(ctx, cmd.OutOrStdout(), srv)
}

func runOAuthLogin(ctx context.Context, out io.Writer, srv *migrate.ServerConfig) (resultErr error) {
	authCfg := srv.HTTP.Auth
	storePath, err := oauthstore.ResolvePath(authCfg.TokenStorePath)
	if err != nil {
		return fmt.Errorf("resolve OAuth token store: %w", err)
	}
	store, err := oauthstore.Open(storePath)
	if err != nil {
		return fmt.Errorf("open OAuth token store: %w", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close OAuth token store: %w", err))
		}
	}()
	tokenStore, err := store.LockLogin(ctx, srv.Name, srv.HTTP.URL)
	if err != nil {
		return err
	}
	defer func() {
		if err := tokenStore.ReleaseLoginLock(context.Background()); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("release OAuth sign-in lock: %w", err))
		}
	}()

	credentials := oauthstore.Credentials{
		ClientID:                authCfg.ClientID,
		ClientSecret:            authCfg.ClientSecret,
		Issuer:                  authCfg.CredentialsIssuer,
		TokenEndpointAuthMethod: authCfg.TokenEndpointAuthMethod,
		AuthServerMetadataURL:   authCfg.AuthServerMetadataURL,
		ProtectedResourceURL:    authCfg.ProtectedResourceMetadataURL,
		RedirectURI:             authCfg.RedirectURI,
	}
	saved, found, err := store.GetCredentials(ctx, srv.Name, srv.HTTP.URL)
	if err != nil {
		return fmt.Errorf("load OAuth credentials: %w", err)
	}
	if found && (credentials.ClientID == "" || credentials.ClientID == saved.ClientID) {
		credentials = oauthstore.MergeCredentials(credentials, saved)
	}

	advertised, err := oauthutil.ProbeResource(ctx, srv.HTTP.URL, srv.HTTP.Headers)
	if err != nil {
		return err
	}
	resource, err := oauthutil.DiscoverProtectedResource(ctx, srv.HTTP.URL, credentials.ProtectedResourceURL, advertised)
	if err != nil {
		return fmt.Errorf("discover protected resource metadata: %w", err)
	}
	if credentials.Resource != "" && credentials.Resource != resource.Resource {
		return fmt.Errorf("discovered OAuth resource %q differs from saved audience %q; configure a new private http.auth.token_store_path and sign in again after verifying the provider", resource.Resource, credentials.Resource)
	}
	credentials.Resource = resource.Resource
	credentials.ProtectedResourceURL = resource.MetadataURL
	authorizationServer := resource.AuthorizationServer
	if credentials.Issuer != "" {
		if authorizationServer != "" && authorizationServer != credentials.Issuer {
			return fmt.Errorf("saved OAuth issuer %q does not match protected resource authorization server %q", credentials.Issuer, authorizationServer)
		}
		authorizationServer = credentials.Issuer
	}
	if authorizationServer == "" && credentials.AuthServerMetadataURL == "" {
		// Without protected-resource metadata, the authorization server is
		// the origin of the MCP endpoint, not the endpoint itself.
		authorizationServer = oauthutil.Origin(srv.HTTP.URL)
	}
	// Endpoints named by the server's own metadata must suit where the
	// resource lives; what the operator configured is trusted as written.
	endpointPolicy := oauthutil.EndpointPolicy{
		ResourceURL:    srv.HTTP.URL,
		TrustedOrigins: []string{authCfg.AuthServerMetadataURL, authCfg.CredentialsIssuer},
	}
	metadataURL, metadata, err := oauthutil.DiscoverAuthorizationMetadataFor(ctx, endpointPolicy, credentials.AuthServerMetadataURL, authorizationServer)
	if err != nil {
		return fmt.Errorf("discover OAuth provider: %w", err)
	}
	credentials.AuthServerMetadataURL = metadataURL

	configuredRedirect := credentials.RedirectURI
	listener, redirectURI, err := listenOAuthCallback(configuredRedirect)
	if err != nil {
		if credentials.DynamicClient && authCfg.RedirectURI == "" && errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("saved dynamic OAuth callback %q is already in use; stop the process using that port and retry. Alternatively, configure a new private http.auth.token_store_path and sign in again to request a new client registration; revoke the old client if appropriate", configuredRedirect)
		}
		if errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("OAuth callback %q is already in use; stop the process using that port or configure another loopback redirect URI registered with the provider", configuredRedirect)
		}
		return fmt.Errorf("start OAuth loopback callback: %w", err)
	}
	defer listener.Close()
	credentials.RedirectURI = redirectURI
	callbackURL, _ := url.Parse(redirectURI)
	callbackHost := callbackURL.Host

	tokenStore.SetClientID(credentials.ClientID)
	handler := transport.NewOAuthHandler(transport.OAuthConfig{
		ClientID:                     credentials.ClientID,
		ClientSecret:                 credentials.ClientSecret,
		CredentialsIssuer:            credentials.Issuer,
		TokenEndpointAuthMethod:      credentials.TokenEndpointAuthMethod,
		RedirectURI:                  redirectURI,
		Scopes:                       authCfg.Scopes,
		AuthServerMetadataURL:        metadataURL,
		ProtectedResourceMetadataURL: resource.MetadataURL,
		TokenStore:                   tokenStore,
		PKCEEnabled:                  true,
		HTTPClient:                   oauthutil.NewValidatedOAuthHTTPClient(resource.Resource, metadataURL, metadata, endpointPolicy.TrustedOrigins...),
	})
	handler.SetBaseURL(srv.HTTP.URL)
	if err := oauthutil.ValidateAuthorizationMetadataFor(endpointPolicy, metadata); err != nil {
		return err
	}
	if credentials.ClientID == "" {
		if metadata.RegistrationEndpoint == "" {
			return errors.New("OAuth provider does not support dynamic client registration; configure http.auth.client_id and sign in again")
		}
		if err := handler.RegisterClient(ctx, "LeanProxy"); err != nil {
			return fmt.Errorf("register OAuth client: %w", err)
		}
		credentials = oauthstore.Credentials{
			ClientID:                handler.GetClientID(),
			ClientSecret:            handler.GetClientSecret(),
			Issuer:                  handler.GetCredentialsIssuer(),
			TokenEndpointAuthMethod: handler.GetTokenEndpointAuthMethod(),
			AuthServerMetadataURL:   metadataURL,
			ProtectedResourceURL:    resource.MetadataURL,
			Resource:                resource.Resource,
			RedirectURI:             redirectURI,
			DynamicClient:           true,
		}
		tokenStore.SetClientID(credentials.ClientID)
	}
	if credentials.Issuer == "" {
		credentials.Issuer = metadata.Issuer
	}
	if credentials.TokenEndpointAuthMethod == "" {
		credentials.TokenEndpointAuthMethod = handler.GetTokenEndpointAuthMethod()
	}
	if credentials.ClientID == "" {
		return errors.New("OAuth provider did not issue a client ID")
	}
	if err := store.SaveCredentials(ctx, srv.Name, srv.HTTP.URL, credentials); err != nil {
		return fmt.Errorf("save OAuth client credentials: %w", err)
	}

	state, err := randomURLSafe(32)
	if err != nil {
		return fmt.Errorf("generate OAuth state: %w", err)
	}
	verifier, err := randomURLSafe(32)
	if err != nil {
		return fmt.Errorf("generate PKCE verifier: %w", err)
	}
	challengeSum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])
	authorizationURL, err := handler.GetAuthorizationURL(ctx, state, challenge)
	if err != nil {
		return fmt.Errorf("create OAuth authorization URL: %w", err)
	}
	authorizationURL, err = oauthutil.FixAuthorizationURLQuery(metadata.AuthorizationEndpoint, authorizationURL, resource.Resource)
	if err != nil {
		return fmt.Errorf("fix OAuth authorization URL: %w", err)
	}

	loginCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// The code can be exchanged once. Bind the exchange to the sign-in,
	// not to the browser request: a tab closed early would cancel it and
	// spend the code for nothing.
	callbackHandler, callbackResult := newOAuthCallbackHandler(callbackHost, state, func(query url.Values) error {
		return handler.ProcessAuthorizationCallback(loginCtx, query, verifier)
	})
	httpServer := newOAuthCallbackServer(callbackHandler)
	serveDone := make(chan error, 1)
	go func() { serveDone <- httpServer.Serve(listener) }()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	if _, err := fmt.Fprintf(out, "Open this URL to authorize %s:\n%s\n\nWaiting up to 5 minutes for the loopback callback…\n", srv.Name, authorizationURL); err != nil {
		return fmt.Errorf("write sign-in instructions: %w", err)
	}
	select {
	case err := <-callbackResult:
		if err != nil {
			return fmt.Errorf("OAuth callback rejected or token exchange failed: %w", err)
		}
	case err := <-serveDone:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("OAuth callback listener failed: %w", err)
		}
		return errors.New("OAuth callback listener stopped before authorization completed")
	case <-loginCtx.Done():
		return fmt.Errorf("OAuth sign-in did not complete: %w", loginCtx.Err())
	}

	token, err := tokenStore.GetToken(ctx)
	if err != nil || token == nil || token.AccessToken == "" {
		if err == nil {
			err = errors.New("authorization server returned an empty access token")
		}
		return fmt.Errorf("OAuth sign-in did not produce a usable access token: %w", err)
	}
	credentials.ClientID = handler.GetClientID()
	credentials.ClientSecret = handler.GetClientSecret()
	if issuer := handler.GetCredentialsIssuer(); issuer != "" {
		credentials.Issuer = issuer
	}
	if authMethod := handler.GetTokenEndpointAuthMethod(); authMethod != "" {
		credentials.TokenEndpointAuthMethod = authMethod
	}
	if err := store.SaveCredentials(ctx, srv.Name, srv.HTTP.URL, credentials); err != nil {
		return fmt.Errorf("persist OAuth client credentials: %w", err)
	}
	_, err = fmt.Fprintln(out, "OAuth sign-in completed. Restart or reconnect the running LeanProxy gateway to use the new token.")
	if err != nil {
		return fmt.Errorf("write sign-in result: %w", err)
	}
	return nil
}

// oauthCallbackMaxHeaderBytes bounds the request headers of the callback:
// an authorization response is a short query string.
const oauthCallbackMaxHeaderBytes = 16 << 10

// newOAuthCallbackServer returns the loopback callback server. It answers
// one short GET: every phase is bounded, so a local process cannot hold
// connections open on it for the whole sign-in.
func newOAuthCallbackServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// The handler exchanges the code with the provider before it
		// answers (its HTTP client gives up after 30 s).
		WriteTimeout:   45 * time.Second,
		IdleTimeout:    10 * time.Second,
		MaxHeaderBytes: oauthCallbackMaxHeaderBytes,
	}
}

// newOAuthCallbackHandler returns the handler of the loopback callback and
// the channel that receives the outcome of the one authorization response
// it accepts.
//
// Only a request carrying the state of this sign-in is an authorization
// response. Anything else — a web page or a local process requesting
// /oauth/callback?code=x&state=y — is answered 400 and changes nothing: it
// must not use up the single exchange and make the real response fail.
// The state is compared in constant time.
func newOAuthCallbackHandler(callbackHost, state string, process func(url.Values) error) (http.Handler, <-chan error) {
	result := make(chan error, 1)
	var once sync.Once
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/oauth/callback" ||
			r.Host != callbackHost || !remoteIsLoopback(r.RemoteAddr) {
			http.NotFound(w, r)
			return
		}
		query := r.URL.Query()
		if state == "" || subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state)) != 1 {
			http.Error(w, "This is not the authorization response LeanProxy is waiting for (unknown state).", http.StatusBadRequest)
			return
		}
		accepted := false
		var callbackErr error
		once.Do(func() {
			accepted = true
			callbackErr = process(query)
			result <- callbackErr
		})
		if !accepted {
			http.Error(w, "This authorization response was already received.", http.StatusGone)
			return
		}
		if callbackErr != nil {
			http.Error(w, "Authorization failed. Return to the LeanProxy command for details.", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, "Authorization complete. You can close this browser tab.")
	}), result
}

func randomURLSafe(size int) (string, error) {
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func remoteIsLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func listenOAuthCallback(configuredURI string) (net.Listener, string, error) {
	if configuredURI == "" {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, "", err
		}
		return listener, "http://" + listener.Addr().String() + "/oauth/callback", nil
	}
	u, err := url.Parse(configuredURI)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || u.Path != "/oauth/callback" || u.Port() == "" ||
		!oauthutil.IsLoopbackHost(u.Hostname()) {
		return nil, "", errors.New("redirect_uri must be an http loopback URL with an explicit port and /oauth/callback path")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return nil, "", errors.New("redirect_uri must use a valid TCP port")
	}
	bindHost := u.Hostname()
	if strings.EqualFold(bindHost, "localhost") {
		bindHost = "127.0.0.1"
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(bindHost, u.Port()))
	if err != nil {
		return nil, "", err
	}
	return listener, u.String(), nil
}
