package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/flanksource/commons-db/plugin"
	"github.com/flanksource/commons-db/plugin/datasource"
	"github.com/flanksource/commons-db/plugin/datasource/datasourcetest"
	"github.com/flanksource/incident-commander/auth/oidcclient"
	"github.com/flanksource/incident-commander/clientcmd/mccontext"
	ginkgo "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = ginkgo.Describe("faro as plugins", func() {
	// The catalog answers each table with its exact row count, as PostgREST does.
	catalog := func(name string, tables map[string]string) mccontext.MCContext {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, ok := tables[strings.TrimPrefix(r.URL.Path, "/db/")]
			if !ok {
				http.Error(w, "unexpected request: "+r.URL.Path, http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			var rows []any
			if json.Unmarshal([]byte(body), &rows) == nil {
				w.Header().Set("Content-Range", fmt.Sprintf("0-%d/%d", len(rows), len(rows)))
			}
			_, _ = w.Write([]byte(body))
		}))
		ginkgo.DeferCleanup(server.Close)
		return mccontext.MCContext{Name: name, Server: server.URL, Token: "secret-token"}
	}
	save := func(contexts ...mccontext.MCContext) {
		Expect(mccontext.SaveConfig(&mccontext.MCConfig{CurrentContext: contexts[0].Name, Contexts: contexts})).To(Succeed())
	}
	installed := func(role string) plugin.Binary {
		path := filepath.Join(ginkgo.GinkgoT().TempDir(), role)
		script := fmt.Sprintf("#!/bin/sh\nexec '%s' -test.run='^TestFaro$' %s\n", os.Args[0], role)
		Expect(os.WriteFile(path, []byte(script), 0o700)).To(Succeed())
		return plugin.Binary{Type: "faro", Path: path}
	}
	through := func(name string) *datasource.Connection {
		return &datasource.Connection{Name: name, Type: "faro"}
	}
	changes := func(name string) string {
		return fmt.Sprintf(`[{"id":"1","config_id":%q,"change_type":"diff","summary":%q,"details":{"n":1}},{"id":"2","config_id":%q,"change_type":"diff"}]`, testConfig1, name, testConfig1)
	}

	ginkgo.BeforeEach(func() {
		dir := ginkgo.GinkgoT().TempDir()
		ginkgo.GinkgoT().Setenv("HOME", dir)
		ginkgo.GinkgoT().Setenv("XDG_CONFIG_HOME", dir)
	})

	ginkgo.Describe("datasource-faro", func() {
		var registry *datasource.Registry
		read := func(ctx context.Context, request datasource.ReadRequest) (datasource.ReadResponse, error) {
			if request.Limit == 0 {
				request.Limit = 100
			}
			return registry.Read(ctx, "faro", request)
		}
		ginkgo.BeforeEach(func() {
			registry = datasource.Open(datasource.Options{Host: "test", Binaries: []plugin.Binary{installed(dataSourceRole)}})
			ginkgo.DeferCleanup(registry.Close)
		})

		ginkgo.It("declares its tables with the options of faro's queries as arguments", func(ctx ginkgo.SpecContext) {
			info, err := registry.Info(ctx, "faro")
			Expect(err).ToNot(HaveOccurred())
			Expect(info.ConnectionTypes).To(Equal([]string{"faro"}))
			required := map[string][]string{}
			for _, table := range info.Tables {
				required[table.Name] = []string{}
				for _, argument := range table.Arguments {
					if argument.Required {
						required[table.Name] = append(required[table.Name], argument.Name)
					}
				}
			}
			Expect(required).To(Equal(map[string][]string{
				"configs": {"limit"}, "insights": {}, "changes": {"limit"}, "identity_access": {"limit", "principalTypes"},
			}))
			configs, err := info.Table("configs")
			Expect(err).ToNot(HaveOccurred())
			Expect(configs.Columns).To(ContainElements(
				datasource.Column{Name: "id", Type: datasource.TypeText},
				datasource.Column{Name: "ready", Type: datasource.TypeBoolean},
				datasource.Column{Name: "created_at", Type: datasource.TypeTime},
				datasource.Column{Name: "config", Type: datasource.TypeJSON},
				HaveField("Name", "properties_by_name"),
			))
		})

		ginkgo.It("keeps the data source contract", func(ctx ginkgo.SpecContext) {
			save(catalog("beta", map[string]string{"catalog_changes": changes("beta")}))
			Expect(datasourcetest.Check(ctx, datasourcetest.Options{Binary: installed(dataSourceRole), Reads: []datasource.ReadRequest{
				{Table: "changes", Limit: 1, Connection: through("beta"), Arguments: map[string]any{"limit": 10, "changeTypes": []string{"diff"}, "lookback": "24h"}},
			}})).To(Succeed())
		})

		ginkgo.It("reads the context its connection names, whichever is current", func(ctx ginkgo.SpecContext) {
			save(catalog("beta", map[string]string{"catalog_changes": changes("beta")}), catalog("production", map[string]string{"catalog_changes": changes("production")}))
			for _, name := range []string{"production", "beta"} {
				page, err := read(ctx, datasource.ReadRequest{Table: "changes", Connection: through(name), Arguments: map[string]any{"limit": 10}})
				Expect(err).ToNot(HaveOccurred())
				Expect(page.Rows).To(HaveLen(2))
				Expect(page.Rows[0]).To(And(HaveKeyWithValue("summary", name), HaveKeyWithValue("details", map[string]any{"n": int64(1)})))
			}
		})

		ginkgo.It("answers the rows faro's own queries do", func(ctx ginkgo.SpecContext) {
			save(catalog("beta", map[string]string{
				"/resources/search": fmt.Sprintf(`{"configs":[{"id":%q,"name":"api","type":"Github::Repository"}],"config_analysis":[{"id":%q,"type":"security","status":"open"}]}`, testConfig1, testConfig2),
				"config_items": fmt.Sprintf(`[{"id":%q,"name":"api","type":"Github::Repository","config":"{\"stars\":3,\"language\":\"Go\"}","tags":{"team":"sre"},
					"properties":[{"name":"visibility","text":"public"}],"created_at":"2026-01-02T03:04:05Z"}]`, testConfig1),
				"config_analysis": fmt.Sprintf(`[{"id":%q,"config_id":%q,"analyzer":"scanner","analysis_type":"security","status":"open","severity":"high",
					"analysis":{"rule":{"id":"r1"},"score":7.5},"properties":[{"name":"cve","text":"CVE-1"}],"first_observed":"2026-01-02T03:04:05Z"}]`, testConfig2, testConfig1),
				"catalog_changes":        changes("beta"),
				"external_users":         fmt.Sprintf(`[{"id":%q,"name":"jane","email":"jane@example.com","user_type":"Human","created_at":"2026-01-02T03:04:05Z"}]`, testUserID),
				"config_access_summary":  fmt.Sprintf(`[{"config_id":%q,"config_name":"prod-app","config_type":"Azure::EnterpriseApplication","external_user_id":%q,"user":"jane","role":"Owner"}]`, testConfig1, testUserID),
				"external_group_summary": `[]`,
				"external_user_groups":   `[]`,
			}))
			rules := defaultIdentityTypeRules()
			for table, compared := range map[string]struct {
				own       func() ([]map[string]any, error)
				arguments map[string]any
			}{
				"configs": {func() ([]map[string]any, error) { return queryConfigProjection(ctx, ProjectionConfigsQuery{Limit: 10}) }, map[string]any{"limit": 10}},
				"insights": {func() ([]map[string]any, error) {
					return queryInsightProjection(ctx, ProjectionInsightsQuery{Search: "status=open"})
				}, map[string]any{"search": "status=open"}},
				"changes": {func() ([]map[string]any, error) {
					return queryChangeProjection(ctx, ProjectionChangesQuery{Limit: 10}, time.Now())
				}, map[string]any{"limit": 10}},
				"identity_access": {func() ([]map[string]any, error) {
					rows, _, err := queryIdentityAccessProjection(ctx, ProjectionIdentityAccessQuery{Limit: 10, PrincipalTypes: []string{"users"}, UserTypes: rules}, map[string]any{"name": "beta"})
					return rows, err
				}, map[string]any{"limit": 10, "principalTypes": []string{"users"}, "userTypes": rules}},
			} {
				own, err := compared.own()
				Expect(err).ToNot(HaveOccurred(), table)
				Expect(own).ToNot(BeEmpty(), table)
				page, err := read(ctx, datasource.ReadRequest{Table: table, Connection: through("beta"), Arguments: compared.arguments})
				Expect(err).ToNot(HaveOccurred(), table)
				expected, err := json.Marshal(own)
				Expect(err).ToNot(HaveOccurred())
				answered, err := json.Marshal(page.Rows)
				Expect(err).ToNot(HaveOccurred())
				Expect(answered).To(MatchJSON(expected), table)

				declared, err := registry.Info(ctx, "faro")
				Expect(err).ToNot(HaveOccurred())
				described, err := declared.Table(table)
				Expect(err).ToNot(HaveOccurred())
				for column := range page.Rows[0] {
					Expect(described.Columns).To(ContainElement(HaveField("Name", column)), table)
				}
			}
		})

		ginkgo.It("warns of an identity it could not name, and records the context of each grant", func(ctx ginkgo.SpecContext) {
			save(catalog("beta", map[string]string{
				"external_users": fmt.Sprintf(`[{"id":%q,"name":"jane","email":"jane@example.com","user_type":"Human"},
					{"id":%q,"name":"gadget","user_type":"ServiceAccount","aliases":["kubernetes/prod/serviceaccount//gadget"]}]`, testUserID, testUser2ID),
				"config_access_summary": fmt.Sprintf(`[{"config_id":%q,"config_name":"prod-app","config_type":"Azure::EnterpriseApplication","external_user_id":%q,"user":"jane","role":"Owner"},
					{"config_id":%q,"config_name":"prod","config_type":"Kubernetes::Namespace","external_user_id":%q,"user":"gadget","role":"view"}]`, testConfig1, testUserID, testConfig2, testUser2ID),
				"external_group_summary": `[]`,
				"external_user_groups":   `[]`,
			}))
			page, err := read(ctx, datasource.ReadRequest{Table: "identity_access", Connection: through("beta"), Arguments: map[string]any{
				"limit": 10, "principalTypes": []string{"users"}, "userTypes": []map[string]any{
					{"when": `source.user_type == "Human"`, "identityType": "person"}, {"when": `source.user_type == "ServiceAccount"`, "identityType": "workload_identity"},
				},
			}})
			Expect(err).ToNot(HaveOccurred())
			Expect(page.Rows).To(HaveLen(1))
			Expect(page.Rows[0]).To(HaveKeyWithValue("identity_type", "person"))
			Expect(page.Rows[0]["config_access"]).To(ConsistOf(HaveKeyWithValue("context", "beta")))
			Expect(page.Warnings).To(HaveExactElements(And(HaveField("Source", "external-user-"+testUser2ID), HaveField("Message", ContainSubstring("no namespace")), HaveField("Count", 1))))
		})

		ginkgo.It("asks for a login on the first read whose renewal the server refuses", func(ctx ginkgo.SpecContext) {
			save(mccontext.MCContext{Name: "beta", Server: loginServer().URL, OIDC: &oidcclient.Tokens{AccessToken: "old", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(-time.Hour)}})
			_, err := read(ctx, datasource.ReadRequest{Table: "changes", Connection: through("beta"), Arguments: map[string]any{"limit": 1}})
			Expect(plugin.ReasonOf(err)).To(Equal(plugin.ReasonAuthRequired))
		})

		ginkgo.It("stops a cancelled read, and one waiting for it, without holding up the next", func(ctx ginkgo.SpecContext) {
			asked := make(chan struct{}, 1)
			stalled := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				asked <- struct{}{}
				<-r.Context().Done()
			}))
			ginkgo.DeferCleanup(stalled.Close)
			save(catalog("beta", map[string]string{"catalog_changes": changes("beta")}), mccontext.MCContext{Name: "stalled", Server: stalled.URL, Token: "secret-token"})
			selected := mccontext.ContextFlag
			ginkgo.DeferCleanup(func() { mccontext.ContextFlag = selected })
			source := &missionControlSource{reading: make(chan struct{}, 1)}
			readOf := func(ctx context.Context, name string) error {
				_, err := source.Read(ctx, datasource.ReadRequest{Table: "changes", Limit: 10, Connection: through(name), Arguments: map[string]any{"limit": 10}})
				return err
			}
			first, stop := context.WithCancel(ctx)
			stopped := make(chan error, 1)
			go func() { stopped <- readOf(first, "stalled") }()
			Eventually(asked).Should(Receive())
			waiting, giveUp := context.WithTimeout(ctx, 50*time.Millisecond)
			defer giveUp()
			Expect(readOf(waiting, "beta")).To(MatchError(context.DeadlineExceeded))
			stop()
			Eventually(stopped, 5*time.Second).Should(Receive(MatchError(context.Canceled)))
			Expect(readOf(ctx, "beta")).To(Succeed())
		})

		ginkgo.DescribeTable("refuses", func(ctx ginkgo.SpecContext, request datasource.ReadRequest, message string) {
			expired := catalog("expired", nil)
			expired.Token = ""
			save(catalog("beta", map[string]string{"catalog_changes": changes("beta")}), expired)
			_, err := read(ctx, request)
			Expect(err).To(MatchError(ContainSubstring(message)))
		},
			ginkgo.Entry("a context that is not saved", datasource.ReadRequest{Table: "changes", Connection: through("gone"), Arguments: map[string]any{"limit": 1}}, `no saved context "gone" (there are: beta, expired)`),
			ginkgo.Entry("a context without a login", datasource.ReadRequest{Table: "changes", Connection: through("expired"), Arguments: map[string]any{"limit": 1}}, "faro auth login --server http"),
			ginkgo.Entry("no limit where a read must have one", datasource.ReadRequest{Table: "changes", Connection: through("beta")}, `requires the argument "limit"`),
			ginkgo.Entry("a limit that is not positive", datasource.ReadRequest{Table: "changes", Connection: through("beta"), Arguments: map[string]any{"limit": -1}}, "limit must be greater than zero"),
			ginkgo.Entry("a lookback that is not a duration", datasource.ReadRequest{Table: "changes", Connection: through("beta"), Arguments: map[string]any{"limit": 5, "lookback": "a while"}}, "lookback"),
			ginkgo.Entry("users without rules to classify them", datasource.ReadRequest{Table: "identity_access", Connection: through("beta"), Arguments: map[string]any{"limit": 5, "principalTypes": []string{"users"}}}, "userTypes must contain at least one rule"),
		)
	})

	ginkgo.Describe("connection-faro", func() {
		var client *plugin.Client
		ginkgo.BeforeEach(func() {
			client = plugin.NewClient(plugin.ClientOptions{Binary: installed(connectionRole), Protocol: connectionProtocol, Host: "test"})
			ginkgo.DeferCleanup(client.Close)
			save(mccontext.MCContext{Name: "beta.example.com", Server: "https://beta.example.com/api", Token: "secret-token"}, mccontext.MCContext{Name: "local", DB: "postgres://localhost"})
		})

		ginkgo.It("lists and resolves saved servers, never with a token", func(ctx ginkgo.SpecContext) {
			for method, expected := range map[string]string{
				"connections/list":     `{"items":[{"ref":"connection://faro/beta.example.com","name":"beta.example.com","type":"faro","label":"https://beta.example.com/api","url":"https://beta.example.com/api"}]}`,
				"connections/describe": `{"ref":"connection://faro/beta.example.com","name":"beta.example.com","type":"faro","label":"https://beta.example.com/api","url":"https://beta.example.com/api"}`,
				"connections/resolve":  `{"connection":{"type":"faro","url":{"value":"https://beta.example.com/api"}}}`,
			} {
				var answer json.RawMessage
				Expect(client.Call(ctx, method, map[string]any{"ref": "connection://faro/beta.example.com"}, &answer)).To(Succeed(), method)
				Expect(string(answer)).To(MatchJSON(expected), method)
			}
		})

		ginkgo.It("keeps the servers whose name or address holds the text", func(ctx ginkgo.SpecContext) {
			var answer struct{ Items []connectionEntry }
			Expect(client.Call(ctx, "connections/list", map[string]any{"text": "BETA"}, &answer)).To(Succeed())
			Expect(answer.Items).To(HaveLen(1))
			Expect(client.Call(ctx, "connections/list", map[string]any{"text": "production"}, &answer)).To(Succeed())
			Expect(answer.Items).To(BeEmpty())
		})

		ginkgo.It("refuses a context that is not saved, and what it does not support", func(ctx ginkgo.SpecContext) {
			err := client.Call(ctx, "connections/resolve", map[string]any{"ref": "connection://faro/gone"}, nil)
			Expect(plugin.ReasonOf(err)).To(Equal(plugin.ReasonNotFound))
			err = client.Call(ctx, "connections/inject", map[string]any{"ref": "connection://faro/beta.example.com"}, nil)
			Expect(plugin.ReasonOf(err)).To(Equal(plugin.ReasonUnsupported))
		})
	})
})
