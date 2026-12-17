package bankimport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

const (
	armBase               = "https://management.azure.com"
	armHost               = "management.azure.com"
	armScope              = armBase + "/.default"
	armAPIVersion         = "2024-10-01"
	cognitiveScope        = "https://cognitiveservices.azure.com/.default"
	maxPages              = 20
	maxGroupAccounts      = 256
	maxDeployments        = 1000
	maxConcurrentAccounts = 4
	maxGETAttempts        = 3
)

// Choice identifies a deployment. Names are only unique within one account.
type Choice struct {
	Account string
	Name    string
}

// Key is the stored selection. Neither part can contain a slash.
func (c Choice) Key() string { return c.Account + "/" + c.Name }

// Label names the account next to the deployment.
func (c Choice) Label() string { return c.Name + " · " + c.Account }

// ParseChoice splits a stored selection. A selection without an account is a
// legacy value that predates resource-group discovery.
func ParseChoice(selection string) Choice {
	if account, name, ok := strings.Cut(selection, "/"); ok {
		return Choice{Account: account, Name: name}
	}
	return Choice{Name: selection}
}

// WarningCode keys a non-fatal discovery problem for the settings page.
type WarningCode string

// Non-fatal discovery problems.
const (
	WarningGroupDenied WarningCode = "groupdenied"
	WarningGroup       WarningCode = "group"
	WarningAccount     WarningCode = "account"
)

// Warning reports a partial discovery. Details never include upstream text.
type Warning struct {
	Code    WarningCode
	Account string
}

type account struct {
	ID          string
	Name        string
	Endpoint    string
	Choices     []Choice
	Unsupported []UnsupportedDeployment
}

// upstreamError is ErrUpstream that remembers the status for retry and warning decisions.
type upstreamError struct {
	status    int
	transient bool
}

func (e upstreamError) Error() string        { return ErrUpstream.Error() }
func (e upstreamError) Is(target error) bool { return target == ErrUpstream }

func (c *Azure) request(ctx context.Context, method, target, scope string, payload []byte, out any) error {
	attempts := 1
	if method == http.MethodGet {
		attempts = maxGETAttempts
	}
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 && c.retryDelay > 0 {
			select {
			case <-time.After(c.retryDelay * time.Duration(attempt)):
			case <-ctx.Done():
				return ErrUpstream
			}
		}
		if err = c.requestOnce(ctx, method, target, scope, payload, out); err == nil {
			return nil
		}
		var upstream upstreamError
		if !errors.As(err, &upstream) || !upstream.transient {
			return err
		}
	}
	return err
}

func (c *Azure) requestOnce(ctx context.Context, method, target, scope string, payload []byte, out any) error {
	token, err := c.credential.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{scope}})
	if err != nil {
		return ErrUpstream
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
	if err != nil {
		return ErrUpstream
	}
	req.Header.Set("Authorization", "Bearer "+token.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return upstreamError{transient: ctx.Err() == nil}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := boundedBody(resp)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return upstreamError{status: resp.StatusCode,
			transient: resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return ErrUpstream
	}
	return nil
}

func lastSegment(id string) string { return id[strings.LastIndex(id, "/")+1:] }

func (i Identity) groupPrefix() string {
	return strings.Join(strings.Split(i.ResourceID, "/")[:5], "/")
}

// inGroup accepts only well-formed accounts of the anchor's subscription and resource group.
func (i Identity) inGroup(id string) bool {
	p := strings.Split(id, "/")
	return len(p) == 9 && strings.EqualFold(strings.Join(p[:5], "/"), i.groupPrefix()) &&
		strings.EqualFold(p[5], "providers") && strings.EqualFold(p[6], "Microsoft.CognitiveServices") &&
		strings.EqualFold(p[7], "accounts") && segment.MatchString(p[8])
}

// pages walks an ARM collection. Every next link must stay on the same host,
// path and API version, so the bearer token cannot be sent anywhere else.
func (c *Azure) pages(path string, fetch func(target string) (string, error)) error {
	next := armBase + path + "?api-version=" + armAPIVersion
	seen := map[string]bool{}
	for page := 0; next != ""; page++ {
		u, err := url.Parse(next)
		if err != nil || page >= maxPages || seen[next] || u.Scheme != "https" || u.Host != armHost ||
			u.User != nil || u.Fragment != "" || u.Opaque != "" || !strings.EqualFold(u.Path, path) ||
			strings.Contains(u.EscapedPath(), "%") || u.Query().Get("api-version") != armAPIVersion {
			return ErrUpstream
		}
		seen[next] = true
		if next, err = fetch(next); err != nil {
			return err
		}
	}
	return nil
}

// readAccount verifies one account, its inference endpoint and its deployments.
func (c *Azure) readAccount(ctx context.Context, id string) (account, error) {
	var meta struct {
		ID         string `json:"id"`
		Properties struct {
			Endpoint  string            `json:"endpoint"`
			Endpoints map[string]string `json:"endpoints"`
			Custom    string            `json:"customSubDomainName"`
		} `json:"properties"`
	}
	if err := c.request(ctx, http.MethodGet, armBase+id+"?api-version="+armAPIVersion, armScope, nil, &meta); err != nil {
		return account{}, err
	}
	if !strings.EqualFold(meta.ID, id) {
		return account{}, ErrUpstream
	}
	result := account{ID: id, Name: lastSegment(meta.ID)}
	for _, raw := range []string{meta.Properties.Endpoints["Azure OpenAI Legacy API - Latest moniker"], meta.Properties.Endpoint} {
		if result.Endpoint = verifiedEndpoint(raw, result.Name, meta.Properties.Custom); result.Endpoint != "" {
			break
		}
	}
	if result.Endpoint == "" {
		return account{}, ErrUpstream
	}
	seen := map[string]bool{}
	err := c.pages(id+"/deployments", func(target string) (string, error) {
		var response struct {
			Value *[]struct {
				ID   string `json:"id"`
				Name string `json:"name"`
				SKU  struct {
					Name string `json:"name"`
				} `json:"sku"`
				Properties struct {
					State string `json:"provisioningState"`
					Model struct {
						Name    string `json:"name"`
						Version string `json:"version"`
						Format  string `json:"format"`
					} `json:"model"`
					Capabilities map[string]string `json:"capabilities"`
				} `json:"properties"`
			} `json:"value"`
			Next string `json:"nextLink"`
		}
		if err := c.request(ctx, http.MethodGet, target, armScope, nil, &response); err != nil {
			return "", err
		}
		if response.Value == nil {
			return "", ErrUpstream
		}
		for _, d := range *response.Value {
			if !segment.MatchString(d.Name) || seen[d.Name] || !strings.EqualFold(d.ID, id+"/deployments/"+d.Name) {
				return "", ErrUpstream
			}
			seen[d.Name] = true
			if len(seen) > maxDeployments {
				return "", ErrUpstream
			}
			deployment := Deployment{
				Name: d.Name, Model: d.Properties.Model.Name, Version: d.Properties.Model.Version,
				Format: d.Properties.Model.Format, State: d.Properties.State, SKU: d.SKU.Name,
				Capabilities: d.Properties.Capabilities,
			}
			if reason := deployment.Unsupported(); reason != "" {
				result.Unsupported = append(result.Unsupported, UnsupportedDeployment{Account: result.Name, Name: d.Name, Model: deployment.Model, Reason: reason})
			} else {
				result.Choices = append(result.Choices, Choice{Account: result.Name, Name: d.Name})
			}
		}
		return response.Next, nil
	})
	if err != nil {
		return account{}, err
	}
	return result, nil
}

// groupAccounts lists the OpenAI and AIServices accounts of the anchor's resource
// group. Accounts of other kinds, such as document readers, are ignored.
func (c *Azure) groupAccounts(ctx context.Context) ([]string, error) {
	path := c.identity.groupPrefix() + "/providers/Microsoft.CognitiveServices/accounts"
	var ids []string
	listed := map[string]bool{}
	err := c.pages(path, func(target string) (string, error) {
		var response struct {
			Value *[]struct {
				ID   string `json:"id"`
				Kind string `json:"kind"`
			} `json:"value"`
			Next string `json:"nextLink"`
		}
		if err := c.request(ctx, http.MethodGet, target, armScope, nil, &response); err != nil {
			return "", err
		}
		if response.Value == nil {
			return "", ErrUpstream
		}
		for _, a := range *response.Value {
			key := strings.ToLower(a.ID)
			if !c.identity.inGroup(a.ID) || listed[key] || len(listed) >= maxGroupAccounts {
				return "", ErrUpstream
			}
			listed[key] = true
			if (strings.EqualFold(a.Kind, "OpenAI") || strings.EqualFold(a.Kind, "AIServices")) &&
				!strings.EqualFold(a.ID, c.identity.ResourceID) {
				ids = append(ids, a.ID)
			}
		}
		return response.Next, nil
	})
	slices.Sort(ids)
	return ids, err
}

func (c *Azure) readAccounts(ctx context.Context, ids []string) ([]account, []error) {
	accounts, errs := make([]account, len(ids)), make([]error, len(ids))
	jobs := make(chan int, len(ids))
	for i := range ids {
		jobs <- i
	}
	close(jobs)
	var workers sync.WaitGroup
	for range min(maxConcurrentAccounts, len(ids)) {
		workers.Go(func() {
			for i := range jobs {
				if err := ctx.Err(); err != nil {
					errs[i] = err
					continue
				}
				accountCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
				accounts[i], errs[i] = c.readAccount(accountCtx, ids[i])
				cancel()
			}
		})
	}
	workers.Wait()
	return accounts, errs
}

func (c *Azure) reset() {
	c.mu.Lock()
	c.accounts, c.choices, c.warnings, c.refreshed = nil, nil, nil, time.Time{}
	c.mu.Unlock()
}

// Deployments discovers chat-capable deployments of the anchor account and of
// the OpenAI and AIServices accounts in its resource group, without accepting
// caller-supplied hosts. A failing neighbor never hides the other accounts.
func (c *Azure) Deployments(ctx context.Context) ([]Choice, error) {
	select {
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	c.mu.RLock()
	if time.Since(c.refreshed) < 5*time.Minute {
		choices := slices.Clone(c.choices)
		c.mu.RUnlock()
		return choices, nil
	}
	c.mu.RUnlock()
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	// A failed anchor refresh invalidates trust rather than retaining stale endpoints.
	c.reset()
	anchorCtx, anchorCancel := context.WithTimeout(ctx, 25*time.Second)
	anchor, err := c.readAccount(anchorCtx, c.identity.ResourceID)
	anchorCancel()
	if err != nil {
		return nil, err
	}
	var warnings []Warning
	accounts := []account{anchor}
	known := map[string]account{}
	ids, listErr := c.groupAccounts(ctx)
	if listErr != nil {
		code := WarningGroup
		var upstream upstreamError
		if errors.As(listErr, &upstream) && (upstream.status == http.StatusUnauthorized || upstream.status == http.StatusForbidden) {
			code = WarningGroupDenied
		}
		warnings = append(warnings, Warning{Code: code})
		for key, a := range c.known {
			if key != strings.ToLower(anchor.ID) {
				accounts, known[key] = append(accounts, a), a
			}
		}
	} else {
		read, errs := c.readAccounts(ctx, ids)
		for i, id := range ids {
			key := strings.ToLower(id)
			if errs[i] == nil {
				accounts, known[key] = append(accounts, read[i]), read[i]
				continue
			}
			warnings = append(warnings, Warning{Code: WarningAccount, Account: lastSegment(id)})
			if previous, ok := c.known[key]; ok {
				accounts, known[key] = append(accounts, previous), previous
			}
		}
	}
	if err := caller.Err(); err != nil {
		return nil, err
	}
	c.known = known
	slices.SortFunc(accounts[1:], func(a, b account) int { return strings.Compare(a.Name, b.Name) })
	var choices []Choice
	for _, a := range accounts {
		choices = append(choices, a.Choices...)
	}
	slices.SortFunc(choices, func(a, b Choice) int {
		return strings.Compare(a.Name+"/"+a.Account, b.Name+"/"+b.Account)
	})
	slices.SortFunc(warnings, func(a, b Warning) int {
		return strings.Compare(string(a.Code)+a.Account, string(b.Code)+b.Account)
	})
	c.mu.Lock()
	c.accounts, c.choices, c.warnings, c.refreshed = accounts, choices, warnings, time.Now()
	c.mu.Unlock()
	return slices.Clone(choices), nil
}

// Unsupported lists the deployments of the last discovery that were not offered.
func (c *Azure) Unsupported() []UnsupportedDeployment {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []UnsupportedDeployment
	for _, a := range c.accounts {
		out = append(out, a.Unsupported...)
	}
	slices.SortFunc(out, func(a, b UnsupportedDeployment) int {
		return strings.Compare(a.Account+"/"+a.Name, b.Account+"/"+b.Name)
	})
	return out
}

// Warnings lists the partial failures of the last discovery.
func (c *Azure) Warnings() []Warning {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.warnings)
}

// Select resolves a stored selection against the last discovery. A legacy
// selection without an account belongs to the anchor account when it has that
// deployment, and otherwise to the only account that does.
func (c *Azure) Select(selection string) (Choice, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	choice, _, ok := c.selectLocked(selection)
	return choice, ok
}

func (c *Azure) target(selection string) (Choice, string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.selectLocked(selection)
}

func (c *Azure) selectLocked(selection string) (Choice, string, bool) {
	want := ParseChoice(selection)
	var matches []Choice
	for _, choice := range c.choices {
		if choice.Name == want.Name && (want.Account == "" || strings.EqualFold(choice.Account, want.Account)) {
			matches = append(matches, choice)
		}
	}
	if want.Account == "" && len(matches) > 1 {
		matches = slices.DeleteFunc(matches, func(m Choice) bool {
			return len(c.accounts) == 0 || m.Account != c.accounts[0].Name
		})
	}
	if len(matches) != 1 {
		return Choice{}, "", false
	}
	for _, a := range c.accounts {
		if a.Name == matches[0].Account {
			return matches[0], a.Endpoint, true
		}
	}
	return Choice{}, "", false
}
