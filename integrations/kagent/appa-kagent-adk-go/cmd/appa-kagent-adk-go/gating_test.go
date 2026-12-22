package main

import (
	"log/slog"
	"testing"

	appakagentadk "github.com/archestra-ai/OpenAPPA/integrations/kagent/appa-kagent-adk-go"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

func TestTheKnobIsAClosedSet(t *testing.T) {
	for _, row := range []struct {
		enabled, url string
		gated, fails bool
	}{
		{"", "", false, false},
		{"false", "http://appa", false, false},
		{" TRUE ", "http://appa/", true, false},
		{"true", "", false, true},
		{"yes", "http://appa", false, true},
	} {
		t.Setenv(appaEnabledEnv, row.enabled)
		t.Setenv(runtimeURLEnv, row.url)
		g, err := gateFromEnv()
		if (err != nil) != row.fails || (g != nil) != row.gated {
			t.Errorf("%q %q: got %v, %v", row.enabled, row.url, g, err)
		}
		if g != nil && (g.control.URL != "http://appa/mcp" || len(g.control.Tools) != 1 || g.control.Tools[0] != appakagentadk.ReservedTool) {
			t.Errorf("the control toolset drifted: %+v", g.control)
		}
	}
}

func TestTheReasoningEffortFillsOnlyAnUnsetValue(t *testing.T) {
	t.Setenv(reasoningEffortEnv, "none")
	set := "high"
	for _, row := range []struct {
		have *string
		want string
	}{{nil, "none"}, {&set, "high"}} {
		openai := &configv1.ADKOpenAI{ReasoningEffort: row.have}
		config := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{Model: &configv1.ADKModelConfig{Provider: &configv1.ADKModelConfig_Openai{Openai: openai}}}}
		if err := (&gate{}).admit(config, slog.Default()); err != nil {
			t.Fatal(err)
		}
		if openai.GetReasoningEffort() != row.want {
			t.Errorf("got %q, want %q", openai.GetReasoningEffort(), row.want)
		}
	}
}

func TestThePrincipalKnobIsAClosedSet(t *testing.T) {
	t.Setenv(appaEnabledEnv, "true")
	t.Setenv(runtimeURLEnv, "http://appa")
	for value, want := range map[string]bool{"": false, "none": false, "wire": true} {
		t.Setenv(principalEnv, value)
		if g, err := gateFromEnv(); err != nil || g.principal != want {
			t.Errorf("%q: got %+v, %v", value, g, err)
		}
	}
	t.Setenv(principalEnv, "yes")
	if _, err := gateFromEnv(); err == nil {
		t.Error("an unknown value was accepted")
	}
}
