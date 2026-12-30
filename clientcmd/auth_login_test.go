package clientcmd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/flanksource/incident-commander/auth/oidcclient"
	"github.com/flanksource/incident-commander/clientcmd/mccontext"
	ginkgo "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"
)

var _ = ginkgo.Describe("auth login", func() {
	var oldOIDCLogin func(*cobra.Command, string, io.Writer) (*oidcclient.Tokens, *oidcclient.Discovery, error)

	ginkgo.BeforeEach(func() {
		oldOIDCLogin = oidcLogin
		dir := ginkgo.GinkgoT().TempDir()
		ginkgo.GinkgoT().Setenv("HOME", dir)
		ginkgo.GinkgoT().Setenv("XDG_CONFIG_HOME", dir)
	})

	ginkgo.AfterEach(func() {
		oidcLogin = oldOIDCLogin
		loginServer = ""
		loginToken = ""
		loginName = ""
	})

	ginkgo.It("stores token contexts with the resolved frontend /api base", func() {
		server := authHealthServer(true)
		defer server.Close()
		loginServer = server.URL
		loginToken = "my-access-token"

		cmd := &cobra.Command{}
		cmd.SetOut(io.Discard)
		Expect(runAuthLogin(cmd, nil)).To(Succeed())

		expectTokenContext(server.URL+"/api", "my-access-token")
	})

	ginkgo.It("stores token contexts with the direct backend base", func() {
		server := authHealthServer(false)
		defer server.Close()
		loginServer = server.URL + "/"
		loginToken = "tok2"

		cmd := &cobra.Command{}
		cmd.SetOut(io.Discard)
		Expect(runAuthLogin(cmd, nil)).To(Succeed())

		expectTokenContext(server.URL, "tok2")
	})

	ginkgo.It("runs OIDC login against the frontend URL for resolved /api contexts", func() {
		server := authHealthServer(true)
		defer server.Close()
		loginServer = server.URL

		var gotLoginServer string
		oidcLogin = func(_ *cobra.Command, server string, _ io.Writer) (*oidcclient.Tokens, *oidcclient.Discovery, error) {
			gotLoginServer = server
			return &oidcclient.Tokens{AccessToken: "oauth-token", ExpiresAt: time.Now().Add(time.Hour)}, nil, nil
		}

		cmd := &cobra.Command{}
		cmd.SetOut(io.Discard)
		Expect(runAuthLogin(cmd, nil)).To(Succeed())

		Expect(gotLoginServer).To(Equal(server.URL))
		expectOIDCContext(server.URL+"/api", "oauth-token")
	})

	ginkgo.It("gives a login to the context named, and leaves the current one", func() {
		server := authHealthServer(true)
		defer server.Close()
		Expect(mccontext.SaveConfig(&mccontext.MCConfig{CurrentContext: "production", Contexts: []mccontext.MCContext{
			{Name: "production", Server: "https://production.example.com", Token: "production-token"},
			{Name: "my-beta", Server: server.URL + "/api", NeedsReauth: "refresh token rejected"},
		}})).To(Succeed())
		oidcLogin = func(*cobra.Command, string, io.Writer) (*oidcclient.Tokens, *oidcclient.Discovery, error) {
			return &oidcclient.Tokens{AccessToken: "oauth-token", ExpiresAt: time.Now().Add(time.Hour)}, nil, nil
		}
		loginServer, loginName = server.URL, "my-beta"
		cmd := &cobra.Command{}
		cmd.SetOut(io.Discard)
		Expect(runAuthLogin(cmd, nil)).To(Succeed())

		cfg, err := mccontext.LoadConfig()
		Expect(err).ToNot(HaveOccurred())
		Expect(cfg.CurrentContext).To(Equal("production"))
		Expect(cfg.Contexts).To(HaveLen(2))
		Expect(cfg.GetContext("my-beta").AccessToken()).To(Equal("oauth-token"))

		loginName = "gone"
		Expect(runAuthLogin(cmd, nil)).To(MatchError(ContainSubstring(`context "gone" is no longer saved`)))
	})

	ginkgo.It("ends a login nobody finishes, and stops listening for it", func() {
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/.well-known/openid-configuration" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"authorization_endpoint":"`+server.URL+`/authorize","token_endpoint":"`+server.URL+`/token"}`)
		}))
		defer server.Close()
		login, err := StartContextLogin(server.URL + "/api")
		Expect(err).ToNot(HaveOccurred())
		Expect(login.URL).To(HavePrefix(server.URL + "/authorize?"))
		login.ExpiresAt = time.Now().Add(20 * time.Millisecond)
		_, _, err = login.Wait(context.Background())
		Expect(err).To(MatchError("login timed out"))
		_, err = http.Get(login.redirectURI)
		Expect(err).To(HaveOccurred())
	})

	ginkgo.It("escapes the server URL in the callback page", func() {
		rendered := renderCallbackSuccessHTML(`https://example.com/"><script>alert(1)</script>`)

		Expect(rendered).To(ContainSubstring(`https://example.com/&#34;&gt;&lt;script&gt;alert(1)&lt;/script&gt;/oidc/static/tailwind.min.js`))
		Expect(rendered).ToNot(ContainSubstring(`<script>alert(1)</script>`))
	})
})

func authHealthServer(frontend bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			if frontend {
				_, _ = w.Write([]byte("OK"))
				return
			}
			http.NotFound(w, r)
		case "/health":
			_, _ = w.Write([]byte("OK"))
		default:
			http.NotFound(w, r)
		}
	}))
}

func expectTokenContext(serverURL, token string) {
	ctx := expectContext(serverURL)
	Expect(ctx.Token).To(Equal(token))
	Expect(ctx.OIDC).To(BeNil())
}

func expectOIDCContext(serverURL, token string) {
	ctx := expectContext(serverURL)
	Expect(ctx.Token).To(BeEmpty())
	Expect(ctx.OIDC).ToNot(BeNil())
	Expect(ctx.OIDC.AccessToken).To(Equal(token))
}

func expectContext(serverURL string) *mccontext.MCContext {
	cfg, err := mccontext.LoadConfig()
	Expect(err).ToNot(HaveOccurred())
	name := mccontext.ServerToContextName(serverURL)
	Expect(cfg.CurrentContext).To(Equal(name))
	ctx := cfg.GetContext(name)
	Expect(ctx).ToNot(BeNil())
	Expect(ctx.Server).To(Equal(serverURL))
	return ctx
}
