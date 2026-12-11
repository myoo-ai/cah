package config

import (
	"strings"
	"testing"
)

func TestCheckModels(t *testing.T) {
	tests := []struct {
		model Model
		err   string
	}{
		{Model{Provider: "openai", Model: "m", KeyEnv: "KEY"}, ""},
		{Model{Provider: "codex", Model: "gpt-codex"}, ""},
		{Model{Provider: "openai", Model: "m"}, "needs model and key_env"},
		{Model{Provider: "claude-code", Model: "m", KeyEnv: "KEY"}, "uses the sign-in of cah login"},
		{Model{Provider: "antigravity"}, "needs model"},
		{Model{Provider: "gemini", Model: "m"}, `provider "gemini" is not`},
	}
	for _, tt := range tests {
		h := &Hub{Sandbox: "auto", Models: map[string]Model{"default": tt.model}}
		err := h.check()
		if (tt.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.err)) {
			t.Errorf("check(%+v) = %v; want %q", tt.model, err, tt.err)
		}
	}
}
