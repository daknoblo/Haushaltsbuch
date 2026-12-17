package bankimport

import (
	"strings"
	"time"
)

// chatProfiles lists the OpenAI models known to serve plain chat completions.
// ARM reports capability metadata for new models incompletely, so a model is
// selectable only when it is listed here. An unknown model is never guessed.
var chatProfiles = map[string]bool{
	"model-router": true, "gpt-chat-latest": true,
	"gpt-35-turbo": true, "gpt-3.5-turbo": true,
	"gpt-4": true, "gpt-4-32k": true, "gpt-4-turbo": true, "gpt-4-turbo-preview": true,
	"gpt-4o": true, "gpt-4o-mini": true,
	"gpt-4.1": true, "gpt-4.1-mini": true, "gpt-4.1-nano": true,
	"gpt-4.5-preview": true,
	"gpt-5":           true, "gpt-5-mini": true, "gpt-5-nano": true,
	"gpt-5-chat": true, "gpt-5-chat-latest": true,
	"gpt-5.1": true, "gpt-5.1-chat": true,
	"gpt-5.2": true, "gpt-5.2-chat": true,
	"gpt-5.4": true, "gpt-5.4-mini": true, "gpt-5.4-nano": true,
	"gpt-5.5":     true,
	"gpt-5.6-sol": true, "gpt-5.6-terra": true, "gpt-5.6-luna": true,
	"gpt-6-astra": true, "gpt-6.2-astra": true, "gpt-6.3-astra": true,
	"o1": true, "o1-mini": true, "o1-preview": true,
	"o3": true, "o3-mini": true, "o4-mini": true,
}

// Reason explains why a deployment is not selectable. The values are stable
// keys for the settings page.
type Reason string

// Reasons a deployment is not offered for selection.
const (
	ReasonState     Reason = "state"
	ReasonFormat    Reason = "format"
	ReasonBatch     Reason = "batch"
	ReasonResponses Reason = "responses"
	ReasonNotChat   Reason = "notchat"
	ReasonChatOff   Reason = "chatoff"
	ReasonUnknown   Reason = "unknown"
)

// Deployment is the ARM metadata needed to decide whether it can serve chat.
type Deployment struct {
	Name         string
	Model        string
	Version      string
	Format       string
	State        string
	SKU          string
	Capabilities map[string]string
}

// UnsupportedDeployment names a discovered deployment that was not offered.
type UnsupportedDeployment struct {
	Account string
	Name    string
	Model   string
	Reason  Reason
}

// canonicalModel strips a trailing release date so dated model names map onto
// their profile.
func canonicalModel(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if len(name) > 11 && name[len(name)-11] == '-' {
		if _, err := time.Parse("2006-01-02", name[len(name)-10:]); err == nil {
			return name[:len(name)-11]
		}
	}
	return name
}

func capabilityKey(s string) string {
	return strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(s)))
}

// Unsupported returns the empty reason when the deployment can serve
// synchronous chat completions.
func (d Deployment) Unsupported() Reason {
	if !strings.EqualFold(d.State, "Succeeded") {
		return ReasonState
	}
	if !strings.EqualFold(strings.TrimSpace(d.Format), "OpenAI") {
		return ReasonFormat
	}
	if strings.Contains(strings.ToLower(d.SKU), "batch") {
		return ReasonBatch
	}
	chatCompletion, chatPresent := true, false
	for key, value := range d.Capabilities {
		switch capabilityKey(key) {
		case "chatcompletion", "chatcompletions":
			chatPresent = true
			chatCompletion = chatCompletion && strings.EqualFold(strings.TrimSpace(value), "true")
		case "batchonly":
			if !strings.EqualFold(strings.TrimSpace(value), "false") {
				return ReasonBatch
			}
		case "responsesonly":
			if !strings.EqualFold(strings.TrimSpace(value), "false") {
				return ReasonResponses
			}
		}
	}
	model := canonicalModel(d.Model)
	tokens := strings.FieldsFunc(model+"-"+strings.ToLower(d.Version), func(r rune) bool { return r == '-' || r == '_' })
	for _, token := range tokens {
		switch token {
		case "pro", "codex":
			return ReasonResponses
		case "batch":
			return ReasonBatch
		}
	}
	for _, excluded := range []string{"embed", "image", "dall-e", "audio", "realtime", "transcri", "whisper", "tts", "sora", "instruct"} {
		if strings.Contains(model, excluded) {
			return ReasonNotChat
		}
	}
	if !chatProfiles[model] {
		return ReasonUnknown
	}
	if chatPresent && !chatCompletion {
		return ReasonChatOff
	}
	return ""
}
