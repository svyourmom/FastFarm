package plugins

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

func validRegisterRequest() core.RegisterPluginRequest {
	return core.RegisterPluginRequest{
		Name:        "farmhand",
		Version:     "1.0.0",
		CallbackURL: "http://127.0.0.1:8081",
		Capabilities: []core.PluginCapabilityDTO{
			{
				ID: "power.reboot", Label: "Reboot", Scope: core.PluginScopeNode,
				Params: []core.PluginParamDTO{
					{Name: "url", Label: "Image", Type: core.PluginParamURL, Required: true},
					{Name: "retries", Label: "Retries", Type: core.PluginParamNumber, Default: float64(3)},
					{Name: "force", Label: "Force", Type: core.PluginParamBoolean, Default: false},
					{Name: "mode", Label: "Mode", Type: core.PluginParamSelect, Options: []string{"safe", "fast"}, Default: "safe"},
				},
			},
		},
		Hooks: []string{HookNodeUpdated, HookImageReady},
	}
}

func TestValidateManifestAcceptsValidManifest(t *testing.T) {
	if err := ValidateManifest(validRegisterRequest()); err != nil {
		t.Fatalf("ValidateManifest(valid): %v", err)
	}

	req := validRegisterRequest()
	req.Capabilities = []core.PluginCapabilityDTO{}
	req.Hooks = nil
	if err := ValidateManifest(req); err != nil {
		t.Fatalf("ValidateManifest(hook-free empty capabilities): %v", err)
	}
}

func TestValidateManifestRejectsInvalidManifests(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*core.RegisterPluginRequest)
	}{
		{"empty name", func(r *core.RegisterPluginRequest) { r.Name = "" }},
		{"uppercase name", func(r *core.RegisterPluginRequest) { r.Name = "Farmhand" }},
		{"leading dash name", func(r *core.RegisterPluginRequest) { r.Name = "-farmhand" }},
		{"long name", func(r *core.RegisterPluginRequest) { r.Name = strings.Repeat("a", 65) }},
		{"empty version", func(r *core.RegisterPluginRequest) { r.Version = " \t" }},
		{"empty callback", func(r *core.RegisterPluginRequest) { r.CallbackURL = "" }},
		{"callback scheme", func(r *core.RegisterPluginRequest) { r.CallbackURL = "ftp://example.test" }},
		{"callback host", func(r *core.RegisterPluginRequest) { r.CallbackURL = "http:///callback" }},
		{"callback trailing slash", func(r *core.RegisterPluginRequest) { r.CallbackURL = "http://example.test/" }},
		{"callback userinfo", func(r *core.RegisterPluginRequest) { r.CallbackURL = "http://user@example.test" }},
		{"callback query", func(r *core.RegisterPluginRequest) { r.CallbackURL = "http://example.test?x=1" }},
		{"callback fragment", func(r *core.RegisterPluginRequest) { r.CallbackURL = "http://example.test#hook" }},
		{"nil capabilities", func(r *core.RegisterPluginRequest) { r.Capabilities = nil }},
		{"empty capability id", func(r *core.RegisterPluginRequest) { r.Capabilities[0].ID = "" }},
		{"invalid capability id", func(r *core.RegisterPluginRequest) { r.Capabilities[0].ID = "power/reboot" }},
		{"duplicate capability id", func(r *core.RegisterPluginRequest) {
			r.Capabilities = append(r.Capabilities, r.Capabilities[0])
		}},
		{"empty capability label", func(r *core.RegisterPluginRequest) { r.Capabilities[0].Label = " " }},
		{"invalid capability scope", func(r *core.RegisterPluginRequest) { r.Capabilities[0].Scope = "everywhere" }},
		{"invalid parameter name", func(r *core.RegisterPluginRequest) { r.Capabilities[0].Params[0].Name = "bad.name" }},
		{"duplicate parameter name", func(r *core.RegisterPluginRequest) {
			r.Capabilities[0].Params = append(r.Capabilities[0].Params, r.Capabilities[0].Params[0])
		}},
		{"empty parameter label", func(r *core.RegisterPluginRequest) { r.Capabilities[0].Params[0].Label = "" }},
		{"invalid parameter type", func(r *core.RegisterPluginRequest) { r.Capabilities[0].Params[0].Type = "object" }},
		{"select options required", func(r *core.RegisterPluginRequest) { r.Capabilities[0].Params[3].Options = nil }},
		{"wrong default type", func(r *core.RegisterPluginRequest) { r.Capabilities[0].Params[0].Default = 42 }},
		{"wrong default URL", func(r *core.RegisterPluginRequest) {
			r.Capabilities[0].Params[0].Default = "file:///tmp/image"
		}},
		{"wrong default number", func(r *core.RegisterPluginRequest) { r.Capabilities[0].Params[1].Default = "three" }},
		{"wrong default boolean", func(r *core.RegisterPluginRequest) { r.Capabilities[0].Params[2].Default = "false" }},
		{"default outside options", func(r *core.RegisterPluginRequest) { r.Capabilities[0].Params[3].Default = "other" }},
		{"unknown hook", func(r *core.RegisterPluginRequest) { r.Hooks = []string{"node.unknown"} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validRegisterRequest()
			tt.mutate(&req)
			if err := ValidateManifest(req); err == nil {
				t.Fatal("ValidateManifest() error = nil, want validation error")
			}
		})
	}
}

func TestValidateManifestRejectsEmptyFragmentAndQueryMarkers(t *testing.T) {
	for _, callback := range []string{"http://example.test#", "http://example.test?"} {
		req := validRegisterRequest()
		req.CallbackURL = callback
		if err := ValidateManifest(req); err == nil {
			t.Errorf("ValidateManifest callback_url %q: error = nil, want error", callback)
		}
	}
}

func TestValidateActionParams(t *testing.T) {
	capability := core.PluginCapability{Params: []core.PluginParam{
		{Name: "text", Type: core.PluginParamString, Required: true},
		{Name: "url", Type: core.PluginParamURL},
		{Name: "count", Type: core.PluginParamNumber},
		{Name: "enabled", Type: core.PluginParamBoolean},
		{Name: "mode", Type: core.PluginParamSelect, Options: []string{"safe", "fast"}},
	}}
	tests := []struct {
		name    string
		extra   map[string]any
		wantErr bool
	}{
		{"valid values and undeclared keys", map[string]any{"text": "hello", "url": "https://example.test/image", "count": float64(2), "enabled": false, "mode": "safe", "other": map[string]any{"x": 1}}, false},
		{"json number", map[string]any{"text": "hello", "count": json.Number("2.5")}, false},
		{"zero number and false boolean are present", map[string]any{"text": "hello", "count": 0, "enabled": false}, false},
		{"missing required", map[string]any{}, true},
		{"empty required", map[string]any{"text": ""}, true},
		{"null required", map[string]any{"text": nil}, true},
		{"wrong string type", map[string]any{"text": 1}, true},
		{"invalid URL", map[string]any{"text": "hello", "url": "ftp://example.test/image"}, true},
		{"URL without host", map[string]any{"text": "hello", "url": "https:///image"}, true},
		{"URL with port but no hostname", map[string]any{"text": "hello", "url": "https://:443/image"}, true},
		{"wrong number type", map[string]any{"text": "hello", "count": "2"}, true},
		{"NaN number", map[string]any{"text": "hello", "count": math.NaN()}, true},
		{"wrong boolean type", map[string]any{"text": "hello", "enabled": "false"}, true},
		{"wrong select type", map[string]any{"text": "hello", "mode": 1}, true},
		{"select option outside list", map[string]any{"text": "hello", "mode": "other"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateActionParams(capability, tt.extra)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateActionParams() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
