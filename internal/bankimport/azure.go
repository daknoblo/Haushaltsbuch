package bankimport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/daknoblo/Haushaltsbuch/internal/store"
)

// Identity selects one Azure resource and one explicit application credential.
type Identity struct {
	ResourceID   string
	TenantID     string
	ClientID     string
	ClientSecret string
}

// EnvironmentVariable exposes only presence, never an identity value or secret.
type EnvironmentVariable struct {
	Name string
	Set  bool
}

// Environment lists the four configured identity variables in a stable order.
func (i Identity) Environment() []EnvironmentVariable {
	return []EnvironmentVariable{
		{Name: "AZURE_RESOURCE_ID", Set: strings.TrimSpace(i.ResourceID) != ""},
		{Name: "AZURE_TENANT_ID", Set: strings.TrimSpace(i.TenantID) != ""},
		{Name: "AZURE_CLIENT_ID", Set: strings.TrimSpace(i.ClientID) != ""},
		{Name: "AZURE_CLIENT_SECRET", Set: strings.TrimSpace(i.ClientSecret) != ""},
	}
}

// Enabled distinguishes disabled configuration from a partially entered identity.
func (i Identity) Enabled() bool {
	return i.ResourceID != "" || i.TenantID != "" || i.ClientID != "" || i.ClientSecret != ""
}

var (
	uuid    = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	segment = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,89}$`)
)

// Validate rejects partial identities and malformed resource identifiers.
func (i Identity) Validate() error {
	if !i.Enabled() {
		return nil
	}
	p := strings.Split(i.ResourceID, "/")
	if len(p) != 9 || !strings.EqualFold(p[1], "subscriptions") || !uuid.MatchString(p[2]) ||
		!strings.EqualFold(p[3], "resourceGroups") || !segment.MatchString(p[4]) ||
		!strings.EqualFold(p[5], "providers") || !strings.EqualFold(p[6], "Microsoft.CognitiveServices") ||
		!strings.EqualFold(p[7], "accounts") || !segment.MatchString(p[8]) ||
		!uuid.MatchString(i.TenantID) || !uuid.MatchString(i.ClientID) || strings.TrimSpace(i.ClientSecret) == "" {
		return ErrConfiguration
	}
	return nil
}

// Azure retains the SDK token cache and a short-lived verified deployment list.
type Azure struct {
	identity   Identity
	credential azcore.TokenCredential
	http       *http.Client
	gate       chan struct{}
	retryDelay time.Duration
	mu         sync.RWMutex
	accounts   []account
	choices    []Choice
	warnings   []Warning
	refreshed  time.Time
	// known keeps each account's last verified state; only used while gate is held.
	known map[string]account
}

// Environment reports the configuration captured at startup without disclosing it.
func (c *Azure) Environment() []EnvironmentVariable { return c.identity.Environment() }

// NewAzure returns nil when the optional integration is disabled.
func NewAzure(i Identity) (*Azure, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	if !i.Enabled() {
		return nil, nil
	}
	client := &http.Client{Timeout: 150 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	cred, err := azidentity.NewClientSecretCredential(i.TenantID, i.ClientID, i.ClientSecret,
		&azidentity.ClientSecretCredentialOptions{
			DisableInstanceDiscovery: true,
			ClientOptions: azcore.ClientOptions{
				Transport: identityTransport{client: client, tenant: i.TenantID},
				Retry:     policy.RetryOptions{MaxRetries: 2, TryTimeout: 10 * time.Second},
			},
		})
	if err != nil {
		return nil, ErrConfiguration
	}
	return &Azure{identity: i, credential: cred, http: client, gate: make(chan struct{}, 1), retryDelay: 400 * time.Millisecond}, nil
}

// Keep client credentials on this tenant's official token and discovery paths.
type identityTransport struct {
	client *http.Client
	tenant string
}

func (t identityTransport) Do(r *http.Request) (*http.Response, error) {
	u := r.URL
	if u.Scheme != "https" || u.Host != "login.microsoftonline.com" || u.User != nil ||
		(r.Host != "" && r.Host != u.Host) ||
		(u.Path != "/"+t.tenant+"/oauth2/v2.0/token" && u.Path != "/"+t.tenant+"/v2.0/.well-known/openid-configuration") {
		return nil, ErrConfiguration
	}
	resp, err := t.client.Do(r) // #nosec G704 -- HTTPS host and tenant-specific paths are pinned above; redirects are refused.
	if err != nil {
		return nil, ErrUpstream
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, ErrUpstream
	}
	body, err := boundedBody(resp)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

func boundedBody(resp *http.Response) ([]byte, error) {
	const maxBytes = 4 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || len(b) > maxBytes {
		return nil, ErrUpstream
	}
	return b, nil
}

func verifiedEndpoint(raw, account, custom string) string {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.Port() != "" ||
		(u.Path != "" && u.Path != "/openai/v1") {
		return ""
	}
	for _, name := range []string{account, custom} {
		if !segment.MatchString(name) {
			continue
		}
		for _, suffix := range []string{".openai.azure.com", ".cognitiveservices.azure.com", ".services.ai.azure.com"} {
			if strings.EqualFold(u.Host, name+suffix) {
				return "https://" + strings.ToLower(u.Host) + "/openai/v1"
			}
		}
	}
	return ""
}

// Extract returns validated suggestions, rejecting truncated model responses.
func (c *Azure) Extract(ctx context.Context, deployment, text string) ([]store.BankTransaction, error) {
	if text == "" || len(text) > MaxTextBytes {
		return nil, ErrResult
	}
	content, err := c.chat(ctx, deployment, extractionPrompt, "<statement>\n"+text+"\n</statement>")
	if err != nil {
		return nil, err
	}
	return ParseResult(content)
}

func (c *Azure) chat(ctx context.Context, selection, prompt, text string) (string, error) {
	if _, err := c.Deployments(ctx); err != nil {
		return "", err
	}
	choice, endpoint, ok := c.target(selection)
	if !ok {
		return "", ErrDeployment
	}
	if endpoint == "" {
		return "", ErrUpstream
	}
	payload, err := json.Marshal(struct {
		Model     string              `json:"model"`
		Messages  []map[string]string `json:"messages"`
		MaxTokens int                 `json:"max_completion_tokens"`
	}{choice.Name, []map[string]string{
		{"role": "system", "content": prompt},
		{"role": "user", "content": text},
	}, 24000})
	if err != nil {
		return "", ErrResult
	}
	var response struct {
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	if err := c.request(ctx, http.MethodPost, endpoint+"/chat/completions",
		cognitiveScope, payload, &response); err != nil {
		return "", err
	}
	if len(response.Choices) != 1 || response.Choices[0].Finish != "stop" {
		return "", ErrResult
	}
	return response.Choices[0].Message.Content, nil
}

var _ policy.Transporter = identityTransport{}
