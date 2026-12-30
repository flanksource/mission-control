package clientcmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/flanksource/incident-commander/auth/oidcclient"
	"github.com/flanksource/incident-commander/clientcmd/mccontext"
)

// OIDCLoginTimeout is how long a person has to finish a login.
const OIDCLoginTimeout = 5 * time.Minute

// OIDCLogin is a login under way: a person finishes it in a browser on this
// machine at URL, and Wait then has its tokens.
type OIDCLogin struct {
	URL       string
	ExpiresAt time.Time

	endpoints   *oidcclient.Discovery
	redirectURI string
	verifier    string
	state       string
	nonce       string
	page        string
	server      *http.Server
	returned    chan callback
}

type callback struct {
	code string
	err  error
}

// StartContextLogin begins a login to the server a context names, which may be
// the frontend's /api path.
func StartContextLogin(server string) (*OIDCLogin, error) {
	var problems []error
	for _, candidate := range mccontext.OIDCLoginServerCandidates(server) {
		login, err := startOIDCLogin(candidate)
		if err == nil {
			return login, nil
		}
		problems = append(problems, err)
	}
	return nil, fmt.Errorf("start a login to %s: %w", server, errors.Join(problems...))
}

func startOIDCLogin(serverURL string) (*OIDCLogin, error) {
	endpoints, err := oidcclient.Discover(serverURL + "/.well-known/openid-configuration")
	if err != nil {
		return nil, fmt.Errorf("OIDC discovery failed: %w", err)
	}
	verifier, challenge, err := oidcclient.GeneratePKCE()
	if err != nil {
		return nil, fmt.Errorf("PKCE generation failed: %w", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("failed to start local server: %w", err)
	}
	login := &OIDCLogin{
		ExpiresAt: time.Now().Add(OIDCLoginTimeout), endpoints: endpoints, verifier: verifier,
		state: oidcclient.RandomBase64(16), nonce: oidcclient.RandomBase64(16),
		redirectURI: fmt.Sprintf("http://127.0.0.1:%d/callback", listener.Addr().(*net.TCPAddr).Port),
		// The success page loads the server's own static assets.
		page: renderCallbackSuccessHTML(serverURL), returned: make(chan callback, 1),
	}
	login.URL = fmt.Sprintf("%s?client_id=mc-cli&response_type=code&scope=%s&redirect_uri=%s&state=%s&nonce=%s&code_challenge=%s&code_challenge_method=S256",
		endpoints.AuthorizationEndpoint,
		url.QueryEscape("openid profile email offline_access"),
		url.QueryEscape(login.redirectURI),
		url.QueryEscape(login.state),
		url.QueryEscape(login.nonce),
		url.QueryEscape(challenge),
	)
	login.server = &http.Server{Handler: http.HandlerFunc(login.callback), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := login.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			login.finish(callback{err: err})
		}
	}()
	return login, nil
}

// callback is where the browser comes back to. A request with another state is
// not this login's, and leaves it waiting.
func (l *OIDCLogin) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case r.URL.Path != "/callback":
		http.NotFound(w, r)
	case q.Get("state") != l.state:
		http.Error(w, "invalid state", http.StatusBadRequest)
	case q.Get("error") != "":
		http.Error(w, fmt.Sprintf("%s: %s", q.Get("error"), q.Get("error_description")), http.StatusBadRequest)
		l.finish(callback{err: fmt.Errorf("auth error: %s: %s", q.Get("error"), q.Get("error_description"))})
	case q.Get("code") == "":
		http.Error(w, "missing code", http.StatusBadRequest)
		l.finish(callback{err: errors.New("missing authorization code")})
	default:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, l.page)
		l.finish(callback{code: q.Get("code")})
	}
}

// finish keeps the first outcome.
func (l *OIDCLogin) finish(outcome callback) {
	select {
	case l.returned <- outcome:
	default:
	}
}

// Wait is the tokens of the login once it is finished, and the metadata of the
// provider they are from. It ends the login, whatever the outcome.
func (l *OIDCLogin) Wait(ctx context.Context) (*oidcclient.Tokens, *oidcclient.Discovery, error) {
	ctx, cancel := context.WithDeadline(ctx, l.ExpiresAt)
	defer cancel()
	defer func() { _ = l.server.Shutdown(context.Background()) }()

	var outcome callback
	select {
	case outcome = <-l.returned:
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, nil, errors.New("login timed out")
		}
		return nil, nil, ctx.Err()
	}
	if outcome.err != nil {
		return nil, nil, outcome.err
	}
	tokens, err := oidcclient.ExchangeCode(l.endpoints.TokenEndpoint, outcome.code, l.redirectURI, l.verifier)
	if err != nil {
		return nil, nil, fmt.Errorf("token exchange failed: %w", err)
	}
	if err := oidcclient.ValidateNonce(tokens.IDToken, l.nonce); err != nil {
		return nil, nil, fmt.Errorf("nonce validation failed: %w", err)
	}
	return tokens, l.endpoints, nil
}
