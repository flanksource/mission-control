package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/flanksource/commons-db/plugin"
	"github.com/flanksource/incident-commander/auth/oidcclient"
	"github.com/flanksource/incident-commander/clientcmd/mccontext"
	ginkgo "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const freshToken = "fresh-access-token"

// loginServer is a Mission Control whose only working login is the one its
// login page gives. The page signs in whoever opens it.
func loginServer() *httptest.Server {
	var server *httptest.Server
	var nonce string
	answer := func(w http.ResponseWriter, body any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			answer(w, map[string]string{"authorization_endpoint": server.URL + "/authorize", "token_endpoint": server.URL + "/token"})
		case "/authorize":
			nonce = r.URL.Query().Get("nonce")
			back := url.Values{"state": {r.URL.Query().Get("state")}, "code": {"the-code"}}
			http.Redirect(w, r, r.URL.Query().Get("redirect_uri")+"?"+back.Encode(), http.StatusFound)
		case "/token":
			if r.FormValue("grant_type") == "refresh_token" {
				w.WriteHeader(http.StatusBadRequest)
				answer(w, map[string]string{"error": "invalid_grant"})
				return
			}
			claims := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"nonce":%q}`, nonce))
			answer(w, map[string]any{"access_token": freshToken, "refresh_token": "fresh-refresh-token", "id_token": "e30." + claims + ".sig", "expires_in": 3600})
		case "/auth/whoami":
			if r.Header.Get("Authorization") != "Bearer "+freshToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			answer(w, map[string]any{"payload": map[string]any{"user": map[string]string{"email": "ada@example.com"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	ginkgo.DeferCleanup(server.Close)
	return server
}

var _ = ginkgo.Describe("signing in to a saved context", func() {
	const ref = "connection://faro/my-beta"
	var client *plugin.Client
	var server *httptest.Server
	call := func(ctx ginkgo.SpecContext, method string, params map[string]any) (map[string]any, error) {
		var answer map[string]any
		err := client.Call(ctx, method, params, &answer)
		encoded, encodeErr := json.Marshal(answer)
		Expect(encodeErr).ToNot(HaveOccurred())
		Expect(string(encoded)).ToNot(Or(ContainSubstring(freshToken), ContainSubstring("fresh-refresh-token"), ContainSubstring("old-token")))
		return answer, err
	}
	saved := func(name string) mccontext.MCContext {
		config, err := mccontext.LoadConfig()
		Expect(err).ToNot(HaveOccurred())
		Expect(config.CurrentContext).To(Equal("production"))
		Expect(config.Contexts).To(HaveLen(2))
		return *config.GetContext(name)
	}

	ginkgo.BeforeEach(func() {
		dir := ginkgo.GinkgoT().TempDir()
		ginkgo.GinkgoT().Setenv("HOME", dir)
		ginkgo.GinkgoT().Setenv("XDG_CONFIG_HOME", dir)
		server = loginServer()
		Expect(mccontext.SaveConfig(&mccontext.MCConfig{CurrentContext: "production", Contexts: []mccontext.MCContext{
			{Name: "production", Server: "https://production.example.com", Token: "old-token-production"},
			{Name: "my-beta", Server: server.URL, OIDC: &oidcclient.Tokens{AccessToken: "old-token", RefreshToken: "old-token-refresh", ExpiresAt: time.Now().Add(-time.Hour)}},
		}})).To(Succeed())
		path := filepath.Join(ginkgo.GinkgoT().TempDir(), connectionRole)
		Expect(os.WriteFile(path, fmt.Appendf(nil, "#!/bin/sh\nexec '%s' -test.run='^TestFaro$' %s\n", os.Args[0], connectionRole), 0o700)).To(Succeed())
		client = plugin.NewClient(plugin.ClientOptions{Binary: plugin.Binary{Type: "faro", Path: path}, Protocol: connectionProtocol, Host: "test"})
		ginkgo.DeferCleanup(client.Close)
	})

	ginkgo.It("replaces a login that no longer works, in that context alone", func(ctx ginkgo.SpecContext) {
		Expect(call(ctx, "signin/status", map[string]any{"ref": ref})).To(And(HaveKeyWithValue("state", "required"),
			HaveKeyWithValue("message", ContainSubstring("expired")), HaveKeyWithValue("command", "faro auth login --server "+server.URL+" --name my-beta")))

		started, err := call(ctx, "signin/start", map[string]any{"ref": ref})
		Expect(err).ToNot(HaveOccurred())
		again, err := call(ctx, "signin/start", map[string]any{"ref": ref})
		Expect(err).ToNot(HaveOccurred())
		Expect(again).To(Equal(started), "a login already waiting is used again")
		poll := map[string]any{"ref": ref, "id": started["id"]}
		Expect(call(ctx, "signin/poll", poll)).To(HaveKeyWithValue("state", "pending"))

		authorize, err := url.Parse(started["url"].(string))
		Expect(err).ToNot(HaveOccurred())
		stray, err := http.Get(authorize.Query().Get("redirect_uri") + "?state=another&code=x")
		Expect(err).ToNot(HaveOccurred())
		Expect(stray.Body.Close()).To(Succeed())
		Expect(stray.StatusCode).To(Equal(http.StatusBadRequest))
		Expect(call(ctx, "signin/poll", poll)).To(HaveKeyWithValue("state", "pending"))

		page, err := http.Get(started["url"].(string))
		Expect(err).ToNot(HaveOccurred())
		Expect(page.Body.Close()).To(Succeed())
		Expect(page.StatusCode).To(Equal(http.StatusOK))
		Eventually(func() (map[string]any, error) { return call(ctx, "signin/poll", poll) }).Should(HaveKeyWithValue("state", "signed_in"))
		Expect(call(ctx, "signin/status", map[string]any{"ref": ref})).To(Equal(map[string]any{"state": "signed_in", "user": "ada@example.com"}))
		Expect(saved("my-beta").OIDC.AccessToken).To(Equal(freshToken))
		Expect(saved("production").Token).To(Equal("old-token-production"))
	})

	ginkgo.It("says why a login was refused, and can start another", func(ctx ginkgo.SpecContext) {
		started, err := call(ctx, "signin/start", map[string]any{"ref": ref})
		Expect(err).ToNot(HaveOccurred())
		authorize, err := url.Parse(started["url"].(string))
		Expect(err).ToNot(HaveOccurred())
		back := url.Values{"state": {authorize.Query().Get("state")}, "error": {"access_denied"}, "error_description": {"not you"}}
		page, err := http.Get(authorize.Query().Get("redirect_uri") + "?" + back.Encode())
		Expect(err).ToNot(HaveOccurred())
		Expect(page.Body.Close()).To(Succeed())
		Eventually(func() (map[string]any, error) {
			return call(ctx, "signin/poll", map[string]any{"ref": ref, "id": started["id"]})
		}).Should(And(HaveKeyWithValue("state", "failed"), HaveKeyWithValue("message", ContainSubstring("not you"))))
		Expect(call(ctx, "signin/start", map[string]any{"ref": ref})).ToNot(HaveKeyWithValue("id", started["id"]))
	})

	ginkgo.It("asks for a login when the server refuses to renew one that has not run out yet", func(ctx ginkgo.SpecContext) {
		config, err := mccontext.LoadConfig()
		Expect(err).ToNot(HaveOccurred())
		beta := *config.GetContext("my-beta")
		beta.OIDC = &oidcclient.Tokens{AccessToken: freshToken, RefreshToken: "old-token-refresh", ExpiresAt: time.Now().Add(5 * time.Second)}
		config.SetContext(beta)
		Expect(mccontext.SaveConfig(config)).To(Succeed())
		Expect(call(ctx, "signin/status", map[string]any{"ref": ref})).To(HaveKeyWithValue("state", "required"))
	})

	ginkgo.It("does not give a login to a context that has moved to another server", func(ctx ginkgo.SpecContext) {
		started, err := call(ctx, "signin/start", map[string]any{"ref": ref})
		Expect(err).ToNot(HaveOccurred())
		config, err := mccontext.LoadConfig()
		Expect(err).ToNot(HaveOccurred())
		other := loginServer()
		config.SetContext(mccontext.MCContext{Name: "my-beta", Server: other.URL, Token: "old-token-other"})
		Expect(mccontext.SaveConfig(config)).To(Succeed())

		page, err := http.Get(started["url"].(string))
		Expect(err).ToNot(HaveOccurred())
		Expect(page.Body.Close()).To(Succeed())
		Eventually(func() (map[string]any, error) {
			return call(ctx, "signin/poll", map[string]any{"ref": ref, "id": started["id"]})
		}).Should(And(HaveKeyWithValue("state", "failed"), HaveKeyWithValue("message", ContainSubstring(other.URL))))
		Expect(saved("my-beta").Token).To(Equal("old-token-other"))
	})

	ginkgo.It("starts another login when the context has moved to another server", func(ctx ginkgo.SpecContext) {
		started, err := call(ctx, "signin/start", map[string]any{"ref": ref})
		Expect(err).ToNot(HaveOccurred())
		config, err := mccontext.LoadConfig()
		Expect(err).ToNot(HaveOccurred())
		other := loginServer()
		config.SetContext(mccontext.MCContext{Name: "my-beta", Server: other.URL, Token: "old-token-other"})
		Expect(mccontext.SaveConfig(config)).To(Succeed())
		again, err := call(ctx, "signin/start", map[string]any{"ref": ref})
		Expect(err).ToNot(HaveOccurred())
		Expect(again).ToNot(HaveKeyWithValue("id", started["id"]))
		Expect(again).To(HaveKeyWithValue("url", HavePrefix(other.URL)))
	})

	ginkgo.It("does not ask for a login when the server does not answer", func(ctx ginkgo.SpecContext) {
		config, err := mccontext.LoadConfig()
		Expect(err).ToNot(HaveOccurred())
		beta := *config.GetContext("my-beta")
		beta.OIDC, beta.Token = nil, "old-token"
		config.SetContext(beta)
		Expect(mccontext.SaveConfig(config)).To(Succeed())
		server.Close()
		Expect(call(ctx, "signin/status", map[string]any{"ref": ref})).To(HaveKeyWithValue("state", "unknown"))
		_, err = call(ctx, "signin/start", map[string]any{"ref": ref})
		Expect(plugin.ReasonOf(err)).To(Equal(plugin.ReasonUnavailable))
	})

	ginkgo.It("refuses a context or sign-in there is none of", func(ctx ginkgo.SpecContext) {
		_, err := call(ctx, "signin/status", map[string]any{"ref": "connection://faro/gone"})
		Expect(plugin.ReasonOf(err)).To(Equal(plugin.ReasonNotFound))
		_, err = call(ctx, "signin/poll", map[string]any{"ref": ref, "id": "none"})
		Expect(plugin.ReasonOf(err)).To(Equal(plugin.ReasonNotFound))
	})
})
