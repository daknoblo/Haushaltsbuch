package bankimport

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testGroup = "/subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/test"

type fakeDeployment struct{ name, model, format string }

type fakeAccount struct {
	name, kind                      string
	deployments                     []fakeDeployment
	accountStatus, deploymentStatus int
	deploymentNext                  string
	transientFailures               int
}

type fakeARM struct {
	mu         sync.Mutex
	accounts   []*fakeAccount
	listStatus int
	listNext   string
	listExtra  string
	requests   []string
	chat       []string
	t          *testing.T
}

func (f *fakeARM) id(name string) string {
	return testGroup + "/providers/Microsoft.CognitiveServices/accounts/" + name
}

func (f *fakeARM) client() *Azure {
	return &Azure{
		identity: Identity{ResourceID: f.id("synthetic")}, credential: fixedCredential{}, gate: make(chan struct{}, 1),
		http: &http.Client{Transport: transportFunc(f.serve)},
	}
}

func reply(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
}

func (f *fakeARM) serve(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer synthetic-token" {
		f.t.Error("missing bearer token")
	}
	f.requests = append(f.requests, r.URL.Host+r.URL.Path)
	if strings.HasSuffix(r.URL.Host, ".openai.azure.com") {
		var body struct{ Model string }
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		f.chat = append(f.chat, strings.TrimSuffix(r.URL.Host, ".openai.azure.com")+"/"+body.Model)
		content, _ := json.Marshal(validResult)
		return reply(200, fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"content":%s}}]}`, content))
	}
	if r.URL.Host != "management.azure.com" {
		f.t.Errorf("token sent to unexpected host %s", r.URL.Host)
		return reply(500, "")
	}
	if r.URL.Path == testGroup+"/providers/Microsoft.CognitiveServices/accounts" {
		if f.listStatus != 0 {
			return reply(f.listStatus, "{}")
		}
		var items []string
		for _, a := range f.accounts {
			items = append(items, fmt.Sprintf(`{"id":%q,"kind":%q}`, f.id(a.name), a.kind))
		}
		if f.listExtra != "" {
			items = append(items, f.listExtra)
		}
		return reply(200, fmt.Sprintf(`{"value":[%s],"nextLink":%q}`, strings.Join(items, ","), f.listNext))
	}
	for _, a := range f.accounts {
		switch r.URL.Path {
		case f.id(a.name):
			if a.accountStatus != 0 {
				return reply(a.accountStatus, "{}")
			}
			return reply(200, fmt.Sprintf(`{"id":%q,"properties":{"endpoint":"https://%s.openai.azure.com/"}}`, f.id(a.name), a.name))
		case f.id(a.name) + "/deployments":
			if a.transientFailures > 0 {
				a.transientFailures--
				return reply(503, "{}")
			}
			if a.deploymentStatus != 0 {
				return reply(a.deploymentStatus, "{}")
			}
			var items []string
			for _, d := range a.deployments {
				items = append(items, fmt.Sprintf(`{"id":%q,"name":%q,"properties":{"provisioningState":"Succeeded","model":{"name":%q,"format":%q}}}`,
					f.id(a.name)+"/deployments/"+d.name, d.name, d.model, d.format))
			}
			return reply(200, fmt.Sprintf(`{"value":[%s],"nextLink":%q}`, strings.Join(items, ","), a.deploymentNext))
		}
	}
	return reply(404, "{}")
}

func (f *fakeARM) touched(host string) bool {
	return slices.ContainsFunc(f.requests, func(r string) bool { return strings.Contains(r, host) })
}

func chatModel(name, model string) fakeDeployment { return fakeDeployment{name, model, "OpenAI"} }

// ownerGroup mirrors a group whose anchor holds only an embedding model.
func ownerGroup(t *testing.T) *fakeARM {
	return &fakeARM{t: t, accounts: []*fakeAccount{
		{name: "synthetic", kind: "AIServices", deployments: []fakeDeployment{chatModel("embed", "text-embedding-3-large")}},
		{name: "chatpl", kind: "AIServices", deployments: []fakeDeployment{
			chatModel("gpt-6.3-astra", "gpt-6.3-astra"), {"flux", "FLUX.2-pro", "Black Forest Labs"}}},
		{name: "imagespl", kind: "OpenAI", deployments: []fakeDeployment{chatModel("img", "gpt-image-2.5-sunburst")}},
		{name: "documents", kind: "FormRecognizer"},
	}}
}

func TestChatDeploymentInNeighborAccountIsDiscoveredAndCalledThere(t *testing.T) {
	arm := ownerGroup(t)
	c := arm.client()
	choices, err := c.Deployments(t.Context())
	if err != nil || len(choices) != 1 || choices[0] != (Choice{Account: "chatpl", Name: "gpt-6.3-astra"}) {
		t.Fatalf("choices: %+v %v", choices, err)
	}
	if got := choices[0].Label(); got != "gpt-6.3-astra · chatpl" {
		t.Fatalf("label: %q", got)
	}
	if arm.touched("documents") {
		t.Fatal("an account of another kind was read")
	}
	unsupported := c.Unsupported()
	reasons := make([]string, 0, len(unsupported))
	for _, u := range unsupported {
		reasons = append(reasons, fmt.Sprintf("%s/%s:%s", u.Account, u.Name, u.Reason))
	}
	if want := []string{"chatpl/flux:format", "imagespl/img:notchat", "synthetic/embed:notchat"}; !slices.Equal(reasons, want) {
		t.Fatalf("unsupported: %v", reasons)
	}
	if len(c.Warnings()) != 0 {
		t.Fatalf("warnings: %+v", c.Warnings())
	}
	for _, selection := range []string{"chatpl/gpt-6.3-astra", "gpt-6.3-astra"} {
		if _, err := c.Extract(t.Context(), selection, "Synthetic statement text"); err != nil {
			t.Fatalf("%s: %v", selection, err)
		}
	}
	if want := []string{"chatpl/gpt-6.3-astra", "chatpl/gpt-6.3-astra"}; !slices.Equal(arm.chat, want) {
		t.Fatalf("inference went to %v", arm.chat)
	}
	if _, err := c.Extract(t.Context(), "synthetic/gpt-6.3-astra", "text"); !errors.Is(err, ErrDeployment) {
		t.Fatalf("deployment of another account accepted: %v", err)
	}
	if _, err := c.Extract(t.Context(), "chatpl/flux", "text"); !errors.Is(err, ErrDeployment) {
		t.Fatalf("unsupported deployment accepted: %v", err)
	}
}

func TestSameDeploymentNameInTwoAccounts(t *testing.T) {
	arm := &fakeARM{t: t, accounts: []*fakeAccount{
		{name: "synthetic", kind: "AIServices", deployments: []fakeDeployment{chatModel("router", "gpt-4o")}},
		{name: "alpha", kind: "OpenAI", deployments: []fakeDeployment{chatModel("router", "gpt-4o"), chatModel("only-alpha", "gpt-4o")}},
		{name: "beta", kind: "OpenAI", deployments: []fakeDeployment{chatModel("only-alpha", "gpt-4o")}},
	}}
	c := arm.client()
	choices, err := c.Deployments(t.Context())
	if err != nil || len(choices) != 4 {
		t.Fatalf("choices: %+v %v", choices, err)
	}
	for _, account := range []string{"alpha", "synthetic"} {
		if _, err := c.Extract(t.Context(), account+"/router", "text"); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"alpha/router", "synthetic/router"}; !slices.Equal(arm.chat, want) {
		t.Fatalf("inference went to %v", arm.chat)
	}
	if choice, ok := c.Select("router"); !ok || choice.Account != "synthetic" {
		t.Fatalf("legacy selection must belong to the anchor: %+v %v", choice, ok)
	}
	if _, ok := c.Select("only-alpha"); ok {
		t.Fatal("ambiguous legacy name resolved")
	}
	if _, ok := c.Select("missing"); ok {
		t.Fatal("unknown name resolved")
	}
}

func TestLegacySelectionFindsUniqueNeighbor(t *testing.T) {
	c := ownerGroup(t).client()
	if _, err := c.Deployments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if choice, ok := c.Select("gpt-6.3-astra"); !ok || choice.Key() != "chatpl/gpt-6.3-astra" {
		t.Fatalf("legacy selection: %+v %v", choice, ok)
	}
}

func TestDeniedGroupListingKeepsAnchorAndLastGoodAccounts(t *testing.T) {
	arm := ownerGroup(t)
	arm.accounts[0].deployments = append(arm.accounts[0].deployments, chatModel("anchor-chat", "gpt-4o"))
	c := arm.client()
	if choices, err := c.Deployments(t.Context()); err != nil || len(choices) != 2 {
		t.Fatalf("first discovery: %+v %v", choices, err)
	}
	arm.listStatus = http.StatusForbidden
	c.refreshed = c.refreshed.Add(-time.Hour)
	choices, err := c.Deployments(t.Context())
	if err != nil || len(choices) != 2 {
		t.Fatalf("last good data lost: %+v %v", choices, err)
	}
	if w := c.Warnings(); len(w) != 1 || w[0].Code != WarningGroupDenied {
		t.Fatalf("warnings: %+v", w)
	}

	fresh := arm.client()
	choices, err = fresh.Deployments(t.Context())
	if err != nil || len(choices) != 1 || choices[0].Account != "synthetic" {
		t.Fatalf("anchor must stay usable without Reader: %+v %v", choices, err)
	}
	if w := fresh.Warnings(); len(w) != 1 || w[0].Code != WarningGroupDenied {
		t.Fatalf("warnings: %+v", w)
	}
	arm.listStatus = http.StatusInternalServerError
	other := arm.client()
	if _, err := other.Deployments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w := other.Warnings(); len(w) != 1 || w[0].Code != WarningGroup {
		t.Fatalf("warnings: %+v", w)
	}
}

func TestFailingAccountDoesNotHideTheOthers(t *testing.T) {
	arm := ownerGroup(t)
	c := arm.client()
	if _, err := c.Deployments(t.Context()); err != nil {
		t.Fatal(err)
	}
	arm.accounts[1].deploymentStatus = http.StatusForbidden
	arm.accounts[2].deployments = append(arm.accounts[2].deployments, chatModel("chat-images", "gpt-4o"))
	c.refreshed = c.refreshed.Add(-time.Hour)
	choices, err := c.Deployments(t.Context())
	if err != nil || len(choices) != 2 {
		t.Fatalf("choices: %+v %v", choices, err)
	}
	if w := c.Warnings(); len(w) != 1 || w[0].Code != WarningAccount || w[0].Account != "chatpl" {
		t.Fatalf("warnings: %+v", w)
	}
	if _, ok := c.Select("chatpl/gpt-6.3-astra"); !ok {
		t.Fatal("last good deployments of the failing account were dropped")
	}

	fresh := arm.client()
	choices, err = fresh.Deployments(t.Context())
	if err != nil || len(choices) != 1 || choices[0].Name != "chat-images" {
		t.Fatalf("choices: %+v %v", choices, err)
	}
}

func TestTransientErrorsAreRetried(t *testing.T) {
	arm := ownerGroup(t)
	arm.accounts[1].transientFailures = maxGETAttempts - 1
	c := arm.client()
	if choices, err := c.Deployments(t.Context()); err != nil || len(choices) != 1 || len(c.Warnings()) != 0 {
		t.Fatalf("retry failed: %+v %v %+v", choices, err, c.Warnings())
	}
	arm = ownerGroup(t)
	arm.accounts[1].transientFailures = maxGETAttempts
	c = arm.client()
	if choices, err := c.Deployments(t.Context()); err != nil || len(choices) != 0 || len(c.Warnings()) != 1 {
		t.Fatalf("unbounded retry: %+v %v %+v", choices, err, c.Warnings())
	}
}

func TestAnchorFailureIsNotMasked(t *testing.T) {
	arm := ownerGroup(t)
	arm.accounts[0].accountStatus = http.StatusForbidden
	if _, err := arm.client().Deployments(t.Context()); !errors.Is(err, ErrUpstream) {
		t.Fatalf("anchor failure: %v", err)
	}
}

func TestPaginationNeverLeavesTheAccountPath(t *testing.T) {
	for _, next := range []string{
		"https://attacker.invalid" + testGroup + "/providers/Microsoft.CognitiveServices/accounts?api-version=2024-10-01",
		"https://management.azure.com" + testGroup + "/providers/Microsoft.CognitiveServices/accounts/other?api-version=2024-10-01",
		"https://management.azure.com:8443" + testGroup + "/providers/Microsoft.CognitiveServices/accounts?api-version=2024-10-01",
		"http://management.azure.com" + testGroup + "/providers/Microsoft.CognitiveServices/accounts?api-version=2024-10-01",
		"https://management.azure.com" + testGroup + "/providers/Microsoft.CognitiveServices/accounts?api-version=1999-01-01",
	} {
		arm := ownerGroup(t)
		arm.listNext = next
		c := arm.client()
		choices, err := c.Deployments(t.Context())
		if err != nil || len(choices) != 0 || len(c.Warnings()) != 1 || c.Warnings()[0].Code != WarningGroup {
			t.Fatalf("%s: %+v %v %+v", next, choices, err, c.Warnings())
		}
		if arm.touched("attacker") || arm.touched("8443") {
			t.Fatal("token followed a foreign link")
		}
	}

	arm := ownerGroup(t)
	arm.accounts[1].deploymentNext = "https://attacker.invalid" + arm.id("chatpl") + "/deployments?api-version=2024-10-01"
	c := arm.client()
	if _, err := c.Deployments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w := c.Warnings(); len(w) != 1 || w[0].Account != "chatpl" || arm.touched("attacker") {
		t.Fatalf("foreign deployment link: %+v", w)
	}
	if _, ok := c.Select("gpt-6.3-astra"); ok {
		t.Fatal("deployments of a tampered listing were offered")
	}
}

func TestGroupListingRejectsOutOfScopeAndRepeatedAccounts(t *testing.T) {
	for _, extra := range []string{
		`{"id":"/subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/other/providers/Microsoft.CognitiveServices/accounts/foreign","kind":"OpenAI"}`,
		`{"id":"/subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/test/providers/Microsoft.CognitiveServices/accounts/CHATPL","kind":"OpenAI"}`,
		`{"id":"/subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/test/providers/Microsoft.Storage/accounts/x","kind":"OpenAI"}`,
	} {
		arm := ownerGroup(t)
		arm.listExtra = extra
		c := arm.client()
		if choices, err := c.Deployments(t.Context()); err != nil || len(choices) != 0 || len(c.Warnings()) != 1 {
			t.Fatalf("%s: %+v %v %+v", extra, choices, err, c.Warnings())
		}
		if arm.touched("foreign") {
			t.Fatal("out-of-scope account was read")
		}
	}
}

func TestChoiceKeys(t *testing.T) {
	if c := ParseChoice("acct/model"); c != (Choice{Account: "acct", Name: "model"}) || c.Key() != "acct/model" {
		t.Fatalf("%+v", c)
	}
	if c := ParseChoice("model"); c != (Choice{Name: "model"}) {
		t.Fatalf("%+v", c)
	}
}
