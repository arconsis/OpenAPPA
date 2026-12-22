package appakagentadk

import (
	"errors"
	"testing"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

func TestTheGuardRefusesEveryFeatureTheGateDoesNotCover(t *testing.T) {
	for path, agent := range map[string]*configv1.ADKAgentConfig{
		"agent.sub_agents":                {SubAgents: []*configv1.ADKAgentConfig{{Name: "child"}}},
		"agent.remote_agents":             {RemoteAgents: []*configv1.ADKRemoteAgentConfig{{Name: "a"}}},
		"agent.stdio_tools":               {StdioTools: []*configv1.ADKStdioMCPServerConfig{{Command: "x"}}},
		"agent.agent_plugins.skills":      {AgentPlugins: &configv1.ADKAgentPlugins{Skills: []*configv1.ADKSkill{{Name: "s"}}}},
		"agent.agent_plugins.plugins":     {AgentPlugins: &configv1.ADKAgentPlugins{Plugins: []*configv1.ADKPluginBundle{{}}}},
		"agent.skills_directory":          {SkillsDirectory: "/skills"},
		"agent.memory":                    {Memory: &configv1.ADKMemoryConfig{}},
		"agent.context_config.compaction": {ContextConfig: &configv1.ADKContextConfig{Compaction: &configv1.ADKCompressionConfig{}}},
		"agent.output":                    {Output: &configv1.ADKOutputConfig{}},
	} {
		_, err := GuardConfig(&configv1.ADKConfig{Agent: agent}, false)
		var refusal *UnsupportedFeature
		if !errors.As(err, &refusal) || refusal.Path != path {
			t.Errorf("%s: got %v", path, err)
		}
	}
	if _, err := GuardConfig(&configv1.ADKConfig{}, false); err == nil {
		t.Error("a config without an agent passed")
	}
}

func TestTheGuardRefusesNamesOpenAPPAOwns(t *testing.T) {
	for _, name := range append([]string{ReturnTool}, RuntimeTools...) {
		config := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{HttpTools: []*configv1.ADKHTTPMCPServerConfig{httpServer("http://erp:5000/mcp", false, name)}}}
		if _, err := GuardConfig(config, false); err == nil {
			t.Errorf("%s passed", name)
		}
	}
}

// The shell and file tools are on in every kagent 1.0 agent, so they
// must be in the inventory whether or not the Agent names a tool.
func TestTheInventoryCarriesWhatKagentAddsByItself(t *testing.T) {
	config := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{HttpTools: []*configv1.ADKHTTPMCPServerConfig{httpServer("http://erp:5000/mcp", false, "read")}}}
	inventory, err := GuardConfig(config, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"read", "bash", "read_file", "write_file", "edit_file", "list_files", "grep_file", "ask_user", ReservedTool} {
		if _, known := inventory.Spelling(name); !known {
			t.Errorf("%s is missing", name)
		}
	}
	config.Runtime = &configv1.ADKRuntimeConfig{BuiltinTools: &configv1.BuiltinToolsConfig{DisableBash: true, DisableFileSearch: true, DisableAskUser: true}}
	if inventory, err = GuardConfig(config, false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bash", "list_files", "grep_file", "ask_user"} {
		if _, known := inventory.Spelling(name); known {
			t.Errorf("%s is disabled and still in the inventory", name)
		}
	}
}
