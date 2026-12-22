package appakagentadk

import (
	"testing"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"google.golang.org/protobuf/proto"
)

func TestTheAgentIsBuiltWithoutStockMCPToolsetsAndTheSourceStays(t *testing.T) {
	config := &configv1.ADKConfig{Agent: &configv1.ADKAgentConfig{
		Name:      "analyst",
		HttpTools: []*configv1.ADKHTTPMCPServerConfig{httpServer("http://erp:5000/mcp", false, "read")},
		SseTools:  []*configv1.ADKSSEMCPServerConfig{{Params: &configv1.ADKSSEConnectionParams{Url: "http://sse:1/sse"}}},
	}}
	before := proto.CloneOf(config)
	plain := withoutMCPServers(config)
	if !proto.Equal(config, before) {
		t.Fatal("the assembly changed the source config")
	}
	if plain.Agent.HttpTools != nil || plain.Agent.SseTools != nil || plain.Agent.Name != "analyst" {
		t.Fatal("a stock MCP toolset would reach the model past the gate")
	}
}
