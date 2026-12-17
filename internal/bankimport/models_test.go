package bankimport

import "testing"

func TestDeploymentProfiles(t *testing.T) {
	dep := func(model string) Deployment {
		return Deployment{Name: "d", Model: model, Format: "OpenAI", State: "Succeeded"}
	}
	with := func(d Deployment, f func(*Deployment)) Deployment {
		d.Capabilities = map[string]string{}
		f(&d)
		return d
	}
	tests := []struct {
		name string
		d    Deployment
		want Reason
	}{
		{"gpt-5.5", dep("gpt-5.5"), ""},
		{"gpt-5.6-sol", dep("gpt-5.6-sol"), ""},
		{"gpt-5.6-terra", dep("gpt-5.6-terra"), ""},
		{"gpt-5.6-luna", dep("gpt-5.6-luna"), ""},
		{"gpt-6-astra", dep("gpt-6-astra"), ""},
		{"gpt-6.2-astra", dep("gpt-6.2-astra"), ""},
		{"gpt-6.3-astra with version", with(dep("GPT-6.3-Astra"), func(d *Deployment) { d.Version = "2026-12-11" }), ""},
		{"dated name", dep("gpt-4o-mini-2024-07-18"), ""},
		{"router", dep("model-router"), ""},
		{"capability true", with(dep("gpt-6.3-astra"), func(d *Deployment) { d.Capabilities["chatCompletion"] = "true" }), ""},
		{"chatCompletion false", with(dep("gpt-6.3-astra"), func(d *Deployment) { d.Capabilities["chatCompletion"] = "false" }), ReasonChatOff},
		{"chat_completions false", with(dep("gpt-5.5"), func(d *Deployment) { d.Capabilities["chat_completions"] = "false" }), ReasonChatOff},
		{"unknown gpt", dep("gpt-9-nova"), ReasonUnknown},
		{"unknown gpt advertising chat", with(dep("gpt-9-nova"), func(d *Deployment) { d.Capabilities["chatCompletion"] = "true" }), ReasonUnknown},
		{"embedding", dep("text-embedding-3-large"), ReasonNotChat},
		{"image", dep("gpt-image-1"), ReasonNotChat},
		{"audio", dep("gpt-4o-audio-preview"), ReasonNotChat},
		{"realtime", dep("gpt-4o-realtime-preview"), ReasonNotChat},
		{"pro", dep("gpt-5.5-pro"), ReasonResponses},
		{"dated pro", dep("gpt-5.4-pro-2026-03-05"), ReasonResponses},
		{"codex", dep("gpt-5.1-codex"), ReasonResponses},
		{"responses only", with(dep("gpt-5.5"), func(d *Deployment) { d.Capabilities["responsesOnly"] = "true" }), ReasonResponses},
		{"batch sku", with(dep("gpt-5.5"), func(d *Deployment) { d.SKU = "GlobalBatch" }), ReasonBatch},
		{"batch only", with(dep("gpt-5.5"), func(d *Deployment) { d.Capabilities["batchOnly"] = "true" }), ReasonBatch},
		{"other format", with(dep("gpt-5.5"), func(d *Deployment) { d.Format = "Anthropic" }), ReasonFormat},
		{"provisioning", with(dep("gpt-5.5"), func(d *Deployment) { d.State = "Creating" }), ReasonState},
	}
	for _, tc := range tests {
		if got := tc.d.Unsupported(); got != tc.want {
			t.Errorf("%s: Unsupported() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
