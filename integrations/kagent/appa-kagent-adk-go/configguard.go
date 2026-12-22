// The compiled-config guard for kagent 1.0.
//
// kagent's own decoder is strict: it refuses a key outside its schema.
// This guard therefore reads the decoded config only. It refuses every
// feature that would move data past the tool gate, or that this image
// does not wire, so no agent runs with less protection than declared.
package appakagentadk

import (
	"fmt"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

// UnsupportedFeature is the guard's refusal of a declared feature.
type UnsupportedFeature struct {
	Path   string
	Reason string
}

func (e *UnsupportedFeature) Error() string {
	return fmt.Sprintf("the agent config sets %s, and a gated agent cannot run it: %s", e.Path, e.Reason)
}

// GuardConfig refuses a config this image cannot gate and returns the
// inventory of every tool the agent can dispatch.
func GuardConfig(config *configv1.ADKConfig, guide bool) (Inventory, error) {
	agent := config.GetAgent()
	if agent == nil {
		return Inventory{}, fmt.Errorf("agent config is required")
	}
	const noDelegation = "delegation is not ported to kagent 1.0 yet"
	for _, feature := range []struct {
		set    bool
		path   string
		reason string
	}{
		{len(agent.SubAgents) > 0, "agent.sub_agents", noDelegation},
		{len(agent.RemoteAgents) > 0, "agent.remote_agents", noDelegation},
		{len(agent.StdioTools) > 0, "agent.stdio_tools", "the gate connects to MCP servers over HTTP only"},
		{len(agent.GetAgentPlugins().GetSkills()) > 0, "agent.agent_plugins.skills", "skill tools are outside the gated inventory"},
		{len(agent.GetAgentPlugins().GetPlugins()) > 0, "agent.agent_plugins.plugins", "plugin tools are outside the gated inventory"},
		{agent.SkillsDirectory != "", "agent.skills_directory", "skill tools are outside the gated inventory"},
		{agent.Memory != nil, "agent.memory", "memory moves data between conversations past the gate"},
		{agent.GetContextConfig().GetCompaction() != nil, "agent.context_config.compaction", "a summary leaves the conversation past the gate"},
		{agent.Output != nil, "agent.output", "the structured result tool is outside the gated inventory"},
	} {
		if feature.set {
			return Inventory{}, &UnsupportedFeature{Path: feature.path, Reason: feature.reason}
		}
	}

	entries, err := mcpEntries(agent, false, nil)
	if err != nil {
		return Inventory{}, err
	}
	builtin := config.GetRuntime().GetBuiltinTools()
	spec := InventorySpec{Guide: guide, Builtins: BuiltinGroups{
		AskUser:    !builtin.GetDisableAskUser(),
		Files:      true,
		FileSearch: !builtin.GetDisableFileSearch(),
		Shell:      !builtin.GetDisableBash(),
	}}
	for _, entry := range entries {
		for _, name := range entry.tools {
			if isReservedToolName(name) {
				return Inventory{}, fmt.Errorf("%s declares a tool named %s, and OpenAPPA owns that name", entry.path, name)
			}
		}
		spec.MCPServers = append(spec.MCPServers, MCPServerSpec{Path: entry.path, URL: entry.params.URL, Tools: entry.tools})
	}
	return BuildInventory(spec)
}

// isReservedToolName reports whether a declared tool takes a name the
// plugin or the runtime-owned toolset serves.
func isReservedToolName(name string) bool {
	if name == ReturnTool {
		return true
	}
	for _, runtimeTool := range RuntimeTools {
		if name == runtimeTool {
			return true
		}
	}
	return false
}
