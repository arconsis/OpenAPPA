package appakagentadk

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

func httpServer(url string, approval bool, tools ...string) *configv1.ADKHTTPMCPServerConfig {
	return &configv1.ADKHTTPMCPServerConfig{Params: &configv1.ADKHTTPConnectionParams{Url: url}, Tools: tools, RequireApproval: approval}
}

var testControl = ControlToolset{URL: "http://appa:18787/mcp", Tools: []string{ReservedTool}}

func TestDiscoveryRequiresUnambiguousConfiguredSources(t *testing.T) {
	const url = "https://mcp.example.com/mcp"
	for name, row := range map[string]struct {
		config  *configv1.ADKAgentConfig
		control ControlToolset
	}{
		"no config":                        {nil, testControl},
		"no control toolset":               {&configv1.ADKAgentConfig{}, ControlToolset{URL: testControl.URL}},
		"one endpoint twice, unfiltered":   {&configv1.ADKAgentConfig{HttpTools: []*configv1.ADKHTTPMCPServerConfig{httpServer(url, false), httpServer(url, false)}}, testControl},
		"one tool twice":                   {&configv1.ADKAgentConfig{HttpTools: []*configv1.ADKHTTPMCPServerConfig{httpServer(url, false, "a"), httpServer(url, true, "a")}}, testControl},
		"approval without a tool list":     {&configv1.ADKAgentConfig{HttpTools: []*configv1.ADKHTTPMCPServerConfig{httpServer(url, true)}}, testControl},
		"the runtime as an agent's server": {&configv1.ADKAgentConfig{HttpTools: []*configv1.ADKHTTPMCPServerConfig{httpServer(testControl.URL, false, "x")}}, testControl},
	} {
		if _, err := newMCPDiscovery(row.config, row.control, false, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	discovery, err := newMCPDiscovery(&configv1.ADKAgentConfig{HttpTools: []*configv1.ADKHTTPMCPServerConfig{httpServer(url, false)}}, testControl, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if discovery.connections[0].control || !discovery.connections[1].control || len(discovery.connections[0].names) != 0 {
		t.Fatal("external source became a control toolset or acquired a filter")
	}
	if !discovery.connections[0].params.PropagateToken || discovery.connections[1].params.PropagateToken {
		t.Fatal("the caller's token must reach declared servers and never the policy runtime")
	}
	id, err := mcpSourceID(url)
	if err != nil || discovery.connections[0].server != id {
		t.Fatal("configured and discovered source identities differ")
	}
}

// kagent 1.0 sets requireApproval per entry, so one server appears twice.
func TestEntriesOfOneServerMergeAndKeepTheirApprovals(t *testing.T) {
	const url = "https://mcp.example.com/mcp"
	config := &configv1.ADKAgentConfig{HttpTools: []*configv1.ADKHTTPMCPServerConfig{httpServer(url, false, "read"), httpServer(url, true, "write")}}
	discovery, err := newMCPDiscovery(config, testControl, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(discovery.connections) != 2 {
		t.Fatalf("got %d connections, want the server and the runtime", len(discovery.connections))
	}
	merged := discovery.connections[0]
	if merged.approvals["read"] || !merged.approvals["write"] || len(merged.names) != 2 {
		t.Fatalf("merged entry drifted: %+v", merged)
	}
	if len(config.HttpTools[0].Tools) != 1 {
		t.Fatal("merging changed the source config")
	}
	names := map[string]bool{}
	for _, resumed := range discovery.resumeTools() {
		names[resumed.Name()] = true
	}
	if len(names) != 2 || !names["write"] || !names[ReservedTool] {
		t.Fatalf("only a tool that can pause needs a resume dispatcher, got %v", names)
	}
}

func discoveryRuntime(t *testing.T) string {
	t.Helper()
	binary, image := os.Getenv("APPA_TEST_RUNTIME_BIN"), os.Getenv("APPA_TEST_RUNTIME_IMAGE")
	if binary == "" && image == "" {
		t.Skip("set APPA_TEST_RUNTIME_BIN or APPA_TEST_RUNTIME_IMAGE to run against the real APPA runtime")
	}
	directory := t.TempDir()
	config := filepath.Join(directory, "appa.toml")
	if err := os.WriteFile(config, []byte("[externals]\ntimeout_ms = 30000\nmax_body_bytes = 65536\n[policy]\nversion = 2\n[[policy.tool]]\nname = 'read'\n[[policy.tool]]\nname = 'late'\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if binary == "" {
		return awaitRuntime(t, runtimeContainer(t, image, config), nil)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	log, err := os.Create(filepath.Join(directory, "runtime.log"))
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, "runtime", "--config", config, "--db", filepath.Join(directory, "appa.db"), "--adapter", "kagent", "--listen", address)
	command.Stdout = log
	command.Stderr = log
	if err := command.Start(); err != nil {
		log.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { command.Process.Kill(); command.Wait(); log.Close() })
	return awaitRuntime(t, address, func() []byte {
		data, _ := os.ReadFile(log.Name())
		return data
	})
}

func runtimeContainer(t *testing.T, image, config string) string {
	t.Helper()
	out, err := exec.Command("docker", "run", "-d", "--rm", "--platform", "linux/amd64", "-p", "127.0.0.1::18787",
		"-v", config+":/etc/appa/appa.toml:ro", image).Output()
	if err != nil {
		t.Fatalf("docker run: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
	port, err := exec.Command("docker", "port", id, "18787/tcp").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(strings.Split(string(port), "\n")[0])
}

func awaitRuntime(t *testing.T, address string, logs func() []byte) string {
	t.Helper()
	client := http.Client{Timeout: time.Second}
	// Debug runtimes fingerprint their executable before binding. Allow
	// that startup work on CI; this does not change discovery's deadline.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		response, err := client.Get("http://" + address + "/health")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == 200 {
				return "http://" + address
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	var data []byte
	if logs != nil {
		data = logs()
	}
	t.Fatalf("runtime did not start: %s", data)
	return ""
}

func TestMCPDiscoveryLifecycleAgainstRuntime(t *testing.T) {
	runtimeURL := discoveryRuntime(t)
	server := mcp.NewServer(&mcp.Implementation{Name: "lifecycle-fixture"}, nil)
	var generation, calls atomic.Int32
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			switch method {
			case "tools/list":
				if generation.Load() == 2 {
					return discoveryPage("", "read", "read"), nil
				}
				params := request.GetParams().(*mcp.ListToolsParams)
				if params.Cursor == "" {
					return discoveryPage("next", "read"), nil
				}
				if generation.Load() == 3 {
					return nil, fmt.Errorf("fixture page unavailable")
				}
				if generation.Load() == 0 {
					return discoveryPage(""), nil
				}
				return discoveryPage("", "late", "uncovered"), nil
			case "tools/call":
				calls.Add(1)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "original result bytes"}}}, nil
			}
			return next(ctx, method, request)
		}
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "fixture-token" {
			http.Error(w, "unauthorized", 401)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer endpoint.Close()
	discovery := &MCPDiscovery{connections: []mcpConnection{{params: mcpServerParams{URL: endpoint.URL, Headers: map[string]string{"Authorization": "fixture-token"}}, server: "fixture"}}, runs: make(map[string]*mcpRun)}
	plugin, err := New(Config{RuntimeURL: runtimeURL, Discovery: discovery})
	if err != nil {
		t.Fatal(err)
	}
	ctx := newFakeContext(newFakeSession("discovery-lifecycle"))
	message := &genai.Content{Role: "user", Parts: []*genai.Part{{Text: "read the data"}}}
	if _, err := plugin.onUserMessage(ctx, message); err != nil {
		t.Fatal(err)
	}
	defer discovery.close(ctx.InvocationID())
	request := &model.LLMRequest{}
	if err := discovery.ProcessRequest(ctx, request); err != nil {
		t.Fatal(err)
	}
	if len(request.Tools) != 1 || request.Tools["read"] == nil || calls.Load() != 0 {
		t.Fatalf("initial tools=%v calls=%d", request.Tools, calls.Load())
	}
	generation.Store(1)
	request = &model.LLMRequest{}
	if err := discovery.ProcessRequest(ctx, request); err != nil {
		t.Fatal(err)
	}
	if request.Tools["late"] == nil || request.Tools["read"] == nil || request.Tools["uncovered"] != nil {
		t.Fatalf("late tool filtering: %v", request.Tools)
	}
	candidate := request.Tools["late"].(*discoveredMCPTool)
	args := map[string]any{}
	result, err := plugin.beforeTool(ctx, candidate, args)
	if err != nil || result != nil {
		t.Fatalf("covered late call refused: %v %v", result, err)
	}
	result, err = candidate.Run(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	if result["output"] != "original result bytes" || calls.Load() != 1 {
		t.Fatalf("result=%v calls=%d", result, calls.Load())
	}
	if _, err := plugin.afterTool(ctx, candidate, args, result, nil); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("validation executed an extra tool")
	}
	// An invalid replacement listing must not erase working tools.
	generation.Store(2)
	request = &model.LLMRequest{}
	if err := discovery.ProcessRequest(ctx, request); err != nil {
		t.Fatal(err)
	}
	if request.Tools["read"] == nil || request.Tools["late"] == nil || request.Tools["uncovered"] != nil {
		t.Fatalf("invalid update erased working tools: %v", request.Tools)
	}
	// A failed later page is not evidence that previously listed tools vanished.
	generation.Store(3)
	request = &model.LLMRequest{}
	if err := discovery.ProcessRequest(ctx, request); err != nil {
		t.Fatal(err)
	}
	if request.Tools["read"] == nil || request.Tools["late"] == nil || request.Tools["uncovered"] != nil {
		t.Fatalf("partial update erased working tools: %v", request.Tools)
	}
	// Recreate both APPA plugin and MCP sessions. Even an apparently fresh
	// host context must use durable reservations and isolate the late invalid tool.
	generation.Store(1)
	discovery.close(ctx.InvocationID())
	restarted := &MCPDiscovery{connections: discovery.connections, runs: make(map[string]*mcpRun)}
	plugin, err = New(Config{RuntimeURL: runtimeURL, Discovery: restarted})
	if err != nil {
		t.Fatal(err)
	}
	ctx = newFakeContext(newFakeSession("discovery-lifecycle"))
	if _, err := plugin.onUserMessage(ctx, message); err != nil {
		t.Fatal(err)
	}
	defer restarted.close(ctx.InvocationID())
	request = &model.LLMRequest{}
	if err := restarted.ProcessRequest(ctx, request); err != nil {
		t.Fatal(err)
	}
	if request.Tools["read"] == nil || request.Tools["late"] == nil || request.Tools["uncovered"] != nil {
		t.Fatalf("restart lost pinned validation: %v", request.Tools)
	}
	// Listing must retain the stock ADK reconnect behavior after a lost session.
	for session := range server.Sessions() {
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
	}
	request = &model.LLMRequest{}
	if err := restarted.ProcessRequest(ctx, request); err != nil {
		t.Fatal(err)
	}
	if restarted.run(ctx.InvocationID()).observations[0].discovery.Status != DiscoveryComplete {
		t.Fatal("metadata discovery did not reconnect the host session")
	}
	// A new trajectory also isolates uncovered tools without disabling covered ones.
	initial := &MCPDiscovery{connections: discovery.connections, runs: make(map[string]*mcpRun)}
	plugin, err = New(Config{RuntimeURL: runtimeURL, Discovery: initial, Inventory: Inventory{
		spellings: map[string]string{"kagent__NS__release_manager": "agent:kagent/release-manager"},
		names:     map[string]string{"agent:kagent/release-manager": "kagent__NS__release_manager"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	fresh := newFakeContext(newFakeSession("initial-invalid"))
	defer initial.close(fresh.InvocationID())
	if _, err := plugin.onUserMessage(fresh, message); err != nil {
		t.Fatal(err)
	}
	request = &model.LLMRequest{}
	if err := initial.ProcessRequest(fresh, request); err != nil {
		t.Fatal(err)
	}
	if request.Tools["read"] == nil || request.Tools["late"] == nil || request.Tools["uncovered"] != nil {
		t.Fatalf("initial discovery did not isolate uncovered tools: %v", request.Tools)
	}
	initialRun := initial.run(fresh.InvocationID())
	if spelling, ok := initialRun.names.Spelling("kagent__NS__release_manager"); !ok || spelling != "agent:kagent/release-manager" {
		t.Fatalf("uncovered remote agent left the gated inventory: %q %t", spelling, ok)
	}
	foundReleaseManager := false
	for _, observed := range initialRun.inventory.Tools {
		foundReleaseManager = foundReleaseManager || observed.Name == "kagent__NS__release_manager" && observed.Tool == "agent:kagent/release-manager"
	}
	if foundReleaseManager {
		t.Fatal("uncovered remote agent reached the opening runtime inventory")
	}
	if calls.Load() != 1 {
		t.Fatalf("discovery executed a tool: calls=%d", calls.Load())
	}
	refused, err := plugin.beforeTool(fresh, &fakeTool{"kagent__NS__release_manager"}, map[string]any{})
	if err != nil || refused[denyKey] != denied || !strings.Contains(refused["result"].(string), "not declared by the policy") {
		t.Fatalf("uncovered remote agent was not individually refused: result=%v err=%v", refused, err)
	}
}

func TestMCPValidationRefusesMalformedSuccess(t *testing.T) {
	for index, body := range []string{
		`{}`, `null`,
		`{"tools":[],"errors":[],"accepted_tools":[]}`,
		`{"tools":[{"tool":"read","status":"unknown"}],"errors":[],"accepted_tools":[]}`,
		`{"tools":[{"tool":"read","status":"allowed"}],"errors":[],"accepted_tools":[]}`,
		`{"tools":[{"tool":"read","status":"valid"}],"errors":[],"accepted_tools":[]} {}`,
	} {
		t.Run(fmt.Sprint(index), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) }))
			defer server.Close()
			d := &MCPDiscovery{runs: make(map[string]*mcpRun)}
			if _, err := New(Config{RuntimeURL: server.URL, Discovery: d}); err != nil {
				t.Fatal(err)
			}
			_, err := d.validate(context.Background(), trajectoryIDs{}, observedInventory{Tools: []observedTool{{Name: "read", Tool: "mcp:fixture/read"}}}, false)
			if err == nil {
				t.Fatal("accepted malformed or incomplete validation response")
			}
		})
	}
}
