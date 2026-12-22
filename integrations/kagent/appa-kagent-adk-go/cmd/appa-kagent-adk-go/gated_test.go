package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kagent-dev/kagent/go/adk/pkg/a2a"
	kagentsession "github.com/kagent-dev/kagent/go/adk/pkg/session"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"

	appakagentadk "github.com/archestra-ai/OpenAPPA/integrations/kagent/appa-kagent-adk-go"
)

// These cases run kagent's real executor and the real gate against a
// real appa-runtime. Only the model and the MCP server are scripted.
//
//	APPA_TEST_RUNTIME_IMAGE=ghcr.io/archestra-ai/appa-runtime:v0.50.0 go test ./cmd/...
const gatedPolicy = `
[externals]
timeout_ms = 30000
max_body_bytes = 262144

[externals.authorities.reviewer]
builtin = "hitl"

[aliases.mcp]
elsewhere = ["server-0000000000000000000000000000000000000000000000000000000000000000"]

[policy]
version = 2

# Another agent's server has a tool of the same name
[[policy.tool]]
name = "read_public"
server = "elsewhere"
delta = {}

[[policy.tool]]
name = "read_public"
delta = {}

[[policy.tool]]
name = "broken"
delta = {}

[[policy.tool]]
name = "read_salary"
delta = { audience = ["hr"] }

[[policy.tool]]
name = "publish"
delta = {}

[policy.tool.requires]
audience = { contains = ["public"] }

[[policy.tool]]
name = "restart"
delta = {}

[policy.tool.requires]
attention = ["human-approval"]

[[policy.authority]]
name = "reviewer"
hint = "Ask the person in the chat."

[policy.authority.permits]
attention = ["human-approval"]
`

func startRuntime(t *testing.T) string {
	t.Helper()
	image := os.Getenv("APPA_TEST_RUNTIME_IMAGE")
	if image == "" {
		t.Skip("set APPA_TEST_RUNTIME_IMAGE to run against a real appa-runtime")
	}
	policy := filepath.Join(t.TempDir(), "appa.toml")
	if err := os.WriteFile(policy, []byte(gatedPolicy), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("docker", "run", "-d", "--rm", "--platform", "linux/amd64", "-p", "127.0.0.1::18787",
		"-v", policy+":/etc/appa/appa.toml:ro", image).CombinedOutput()
	if err != nil {
		t.Fatalf("docker run: %v: %s", err, out)
	}
	lines := strings.Fields(string(out))
	id := lines[len(lines)-1]
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := exec.Command("docker", "logs", "--tail", "40", id).CombinedOutput()
			t.Logf("appa-runtime:\n%s", logs)
		}
		_ = exec.Command("docker", "rm", "-f", id).Run()
	})
	port, err := exec.Command("docker", "port", id, "18787/tcp").Output()
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + strings.TrimSpace(strings.Split(string(port), "\n")[0])
	for deadline := time.Now().Add(40 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if resp, err := http.Get(url + "/health"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return url
			}
		}
	}
	logs, _ := exec.Command("docker", "logs", id).CombinedOutput()
	t.Fatalf("appa-runtime did not start:\n%s", logs)
	return ""
}

// ranTools is an MCP server that records which calls reached it, and
// the credential of every request.
type ranTools struct {
	mu     sync.Mutex
	calls  []string
	tokens []string
	url    string
	// overlap holds every call back until that many are running at once.
	overlap, running int
	full             chan struct{}
}

// expectOverlap makes the next n calls wait for each other.
func (r *ranTools) expectOverlap(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.overlap, r.running, r.full = n, 0, make(chan struct{})
}

func (r *ranTools) enter(name string) {
	r.mu.Lock()
	r.calls = append(r.calls, name)
	full := r.full
	if r.running++; r.overlap > 0 && r.running == r.overlap {
		close(full)
		r.overlap, r.full = 0, nil
	}
	r.mu.Unlock()
	if full != nil {
		select {
		case <-full:
		case <-time.After(5 * time.Second):
		}
	}
}

func (r *ranTools) count(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, call := range r.calls {
		if call == name {
			n++
		}
	}
	return n
}

func startTools(t *testing.T) *ranTools {
	r := &ranTools{}
	server := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	for _, name := range []string{"read_public", "read_salary", "publish", "restart", "broken", "not_in_policy"} {
		mcp.AddTool(server, &mcp.Tool{Name: name, Description: name}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			r.enter(name)
			if name == "broken" {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "disk quota exceeded"}}}, nil, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "output of " + name}}}, nil, nil
		})
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.tokens = append(r.tokens, req.Header.Get("Authorization"))
		r.mu.Unlock()
		handler.ServeHTTP(w, req)
	}))
	t.Cleanup(endpoint.Close)
	r.url = endpoint.URL
	return r
}

var offerPattern = regexp.MustCompile(`offer_id[^A-Za-z0-9]+([A-Za-z0-9_-]+)`)

// startModel is an OpenAI endpoint that plays the last user message: a
// list of tool names, called one per turn. "remedy" takes the last
// offer the runtime quoted. "a+b" calls both in one turn. After "sameids"
// every turn numbers its calls from zero again, as some models do.
func startModel(t *testing.T) (string, *[]string) {
	var mu sync.Mutex
	offered := &[]string{}
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var request struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		*offered = nil
		for _, tool := range request.Tools {
			*offered = append(*offered, tool.Function.Name)
		}
		mu.Unlock()
		var script []string
		answered, last, offer, turns, sameIDs := 0, "", "", 0, false
		for _, message := range request.Messages {
			content, _ := json.Marshal(message.Content)
			var plain string
			if json.Unmarshal(content, &plain) != nil {
				var parts []struct {
					Text string `json:"text"`
				}
				_ = json.Unmarshal(content, &parts)
				for _, part := range parts {
					plain += part.Text
				}
			}
			switch message.Role {
			case "user":
				if after, found := strings.CutPrefix(plain, "run: "); found {
					script, answered, turns = strings.Fields(after), 0, 0
					if sameIDs = script[0] == "sameids"; sameIDs {
						script = script[1:]
					}
				}
			case "tool":
				answered++
				last = plain
				if found := offerPattern.FindAllStringSubmatch(plain, -1); found != nil {
					offer = found[len(found)-1][1]
				}
			}
		}
		reply := map[string]any{"role": "assistant", "content": "final: " + last}
		finish := "stop"
		for done := 0; turns < len(script); turns++ {
			if done += strings.Count(script[turns], "+") + 1; done > answered {
				break
			}
		}
		if turns < len(script) {
			var calls []any
			for i, name := range strings.Split(script[turns], "+") {
				args := "{}"
				switch name {
				case "remedy":
					name, args = appakagentadk.ReservedTool, fmt.Sprintf(`{"offer_id":%q}`, offer)
				case "bash":
					args = `{"command":"touch ` + os.Getenv("APPA_TEST_MARKER") + `"}`
				}
				id := fmt.Sprintf("call_%d_%d", len(request.Messages), i)
				if sameIDs {
					id = fmt.Sprintf("call_%d", i)
				}
				calls = append(calls, map[string]any{"id": id, "type": "function",
					"function": map[string]any{"name": name, "arguments": args}})
			}
			finish = "tool_calls"
			reply = map[string]any{"role": "assistant", "content": nil, "tool_calls": calls}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "x", "object": "chat.completion", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "message": reply, "finish_reason": finish}},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}})
	}))
	t.Cleanup(endpoint.Close)
	return endpoint.URL + "/v1", offered
}

type actor struct {
	t      *testing.T
	client *a2aclient.Client
}

// startActor assembles one agent as run() does, up to the task store:
// kagent 1.0 keeps tasks in its controller, the test in memory. edit
// changes the compiled config before the gate reads it.
func startActor(t *testing.T, runtimeURL, modelURL, toolsURL string, edit ...func(*configv1.ADKConfig)) actor {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "unused")
	t.Setenv(appaEnabledEnv, "true")
	t.Setenv(runtimeURLEnv, runtimeURL)
	g, err := gateFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	config := &configv1.ADKConfig{Runtime: &configv1.ADKRuntimeConfig{}, Agent: &configv1.ADKAgentConfig{
		Name: "fixture", Instruction: "Follow the script.",
		Model:     &configv1.ADKModelConfig{Model: "m", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: modelURL}}},
		HttpTools: []*configv1.ADKHTTPMCPServerConfig{{Params: &configv1.ADKHTTPConnectionParams{Url: toolsURL}}},
	}}
	for _, change := range edit {
		change(config)
	}
	if err := g.admit(config, slog.Default()); err != nil {
		t.Fatal(err)
	}
	local, err := kagentsession.NewLocalSessionService("sqlite:///" + filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	sessions := appakagentadk.WithRequestHeaders(local)
	runnerConfig, err := g.runnerConfig(t.Context(), config, sessions, "kagent__NS__fixture")
	if err != nil {
		t.Fatal(err)
	}
	executor, err := a2a.NewKAgentExecutor(a2a.KAgentExecutorConfig{RunnerConfig: runnerConfig, SessionService: sessions, AppName: "kagent__NS__fixture", Logger: slog.Default(), AgentName: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	card := &a2atype.AgentCard{Name: "fixture", Version: "1", Capabilities: a2atype.AgentCapabilities{Streaming: true}}
	a2a.EnsureHITLExtension(card)
	handler := a2asrv.NewHandler(executor, a2asrv.WithCallInterceptors(a2a.HITLActivationInterceptor(), a2a.UserIDCallInterceptor()))
	server := httptest.NewServer(a2asrv.NewJSONRPCHandler(handler))
	t.Cleanup(server.Close)
	client, err := a2aclient.NewFromEndpoints(t.Context(), []*a2atype.AgentInterface{a2atype.NewAgentInterface(server.URL, a2atype.TransportProtocolJSONRPC)})
	if err != nil {
		t.Fatal(err)
	}
	return actor{t, client}
}

func (a actor) send(message *a2atype.Message) *a2atype.Task {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(a2aclient.AttachServiceParams(a.t.Context(), a2aclient.ServiceParams{
		a2atype.SvcParamExtensions: {apia2a.HITLExtensionURI}, "x-user-id": {"ana@example.com"}, "authorization": {"Bearer caller"},
	}), 50*time.Second)
	defer cancel()
	result, err := a.client.SendMessage(ctx, &a2atype.SendMessageRequest{Message: message})
	if err != nil {
		a.t.Fatal(err)
	}
	task, ok := result.(*a2atype.Task)
	if !ok {
		a.t.Fatalf("got %T, want a task", result)
	}
	return task
}

func (a actor) run(contextID, script string) *a2atype.Task {
	message := a2atype.NewMessage(a2atype.MessageRoleUser, a2atype.NewTextPart("run: "+script))
	message.ContextID = contextID
	return a.send(message)
}

func rule(task *a2atype.Task, approved bool) *a2atype.Message {
	request := a2a.GetToolApprovalRequest(task.Status.Message)
	if request == nil {
		return nil
	}
	response := apia2a.ToolApprovalResponse{Type: a2a.HITLTypeToolApprovalResponse}
	for _, tool := range request.Tools {
		response.Approvals = append(response.Approvals, apia2a.ToolApproval{ID: tool.ID, Approved: approved})
	}
	message := a2atype.NewMessageForTask(a2atype.MessageRoleUser, task, a2atype.NewTextPart("ruling"))
	return a2a.AttachHitlExtension(message, response)
}

func text(task *a2atype.Task) string {
	raw, _ := json.Marshal(task)
	return string(raw)
}

func TestAGatedAgentOnKagent1(t *testing.T) {
	runtimeURL := startRuntime(t)
	modelURL, offered := startModel(t)
	tools := startTools(t)
	marker := filepath.Join(t.TempDir(), "bash-ran")
	t.Setenv("APPA_TEST_MARKER", marker)

	hr := startActor(t, runtimeURL, modelURL, tools.url)
	other := startActor(t, runtimeURL, modelURL, tools.url)

	// An allowed call runs, and its result reaches the model.
	task := hr.run("ctx-hr", "read_public publish")
	if task.Status.State != a2atype.TaskStateCompleted || tools.count("read_public") != 1 || tools.count("publish") != 1 {
		t.Fatalf("allowed calls: state %s, calls %v\n%s", task.Status.State, tools.calls, text(task))
	}
	if !strings.Contains(text(task), "final: output of publish") && !strings.Contains(text(task), "output of publish") {
		t.Errorf("the result did not reach the answer: %s", text(task))
	}

	// A tool without a rule is neither offered nor run; the shell is
	// offered by kagent itself, and the runtime refuses it.
	for _, name := range *offered {
		if name == "not_in_policy" {
			t.Error("a tool without a rule was offered to the model")
		}
	}
	hr.run("ctx-hr", "not_in_policy bash")
	if tools.count("not_in_policy") != 0 {
		t.Error("a tool without a rule ran")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the shell ran without a rule")
	}

	// Reading salary data narrows the conversation. The read needs the
	// agent to accept that, and publishing is then blocked.
	hr.run("ctx-hr", "read_salary remedy read_salary publish")
	if tools.count("read_salary") != 1 {
		t.Errorf("the accepted read ran %d times, want 1", tools.count("read_salary"))
	}
	if tools.count("publish") != 1 {
		t.Errorf("publish ran after the salary read: %v", tools.calls)
	}

	// Another agent's conversation stays unaffected, although kagent
	// gives both the same native session id.
	other.run("ctx-other", "publish")
	if tools.count("publish") != 2 {
		t.Errorf("one agent's data blocked another agent: %v", tools.calls)
	}

	// A person rules on a restart. Nothing runs before the ruling, and
	// a rejection runs nothing.
	for _, approved := range []bool{false, true} {
		before := tools.count("restart")
		paused := other.run("ctx-other", "restart remedy restart")
		if paused.Status.State != a2atype.TaskStateInputRequired || tools.count("restart") != before {
			t.Fatalf("approve=%v: state %s, restarts %d\n%s", approved, paused.Status.State, tools.count("restart"), text(paused))
		}
		ruling := rule(paused, approved)
		if ruling == nil {
			t.Fatalf("the pause carries no approval request: %s", text(paused))
		}
		done := other.send(ruling)
		want := before
		if approved {
			want++
		}
		if done.Status.State != a2atype.TaskStateCompleted || tools.count("restart") != want {
			t.Errorf("approve=%v: state %s, restarts %d, want %d\n%s", approved, done.Status.State, tools.count("restart"), want, text(done))
		}
	}
}

// Calls of one turn run at the same time, and each result reaches the
// runtime under its own call. The policy still decides about each of them.
func TestCallsOfOneTurnRunInParallel(t *testing.T) {
	runtimeURL := startRuntime(t)
	modelURL, _ := startModel(t)
	tools := startTools(t)
	marker := filepath.Join(t.TempDir(), "bash-ran")
	t.Setenv("APPA_TEST_MARKER", marker)
	agent := startActor(t, runtimeURL, modelURL, tools.url)

	started := time.Now()
	tools.expectOverlap(3)
	task := agent.run("ctx-parallel", "read_public+read_public+publish")
	if tools.count("read_public") != 2 || tools.count("publish") != 1 || time.Since(started) > 5*time.Second {
		t.Fatalf("calls %v after %s\n%s", tools.calls, time.Since(started), text(task))
	}
	for _, refused := range []string{"outstanding", "withheld"} {
		if strings.Contains(text(task), refused) {
			t.Errorf("a parallel call was refused (%s): %s", refused, text(task))
		}
	}

	// A failing and a forbidden call leave their neighbours alone.
	task = agent.run("ctx-parallel", "read_public+broken+bash")
	if tools.count("read_public") != 3 || !strings.Contains(text(task), "disk quota exceeded") {
		t.Errorf("calls %v\n%s", tools.calls, text(task))
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the shell ran without a rule")
	}

	// Salary data read next to another call still blocks publishing.
	agent.run("ctx-parallel", "read_salary remedy read_salary+read_public publish")
	if tools.count("read_salary") != 1 || tools.count("read_public") != 4 || tools.count("publish") != 1 {
		t.Errorf("after the salary read: %v", tools.calls)
	}
}

// The runtime accepts a call id once per conversation.
func TestAModelMayReuseItsCallIDsInALaterTurn(t *testing.T) {
	runtimeURL := startRuntime(t)
	modelURL, _ := startModel(t)
	tools := startTools(t)
	agent := startActor(t, runtimeURL, modelURL, tools.url)
	agent.run("ctx-ids", "sameids read_public+publish read_public+publish read_public")
	if tools.count("read_public") != 3 || tools.count("publish") != 2 {
		t.Errorf("calls %v", tools.calls)
	}
}

// A call that waits for a person doesn't hold up the call next to it.
func TestAnApprovalNextToAnotherCall(t *testing.T) {
	runtimeURL := startRuntime(t)
	modelURL, _ := startModel(t)
	tools := startTools(t)
	agent := startActor(t, runtimeURL, modelURL, tools.url)
	paused := agent.run("ctx-approve", "restart remedy+read_public restart")
	if paused.Status.State != a2atype.TaskStateInputRequired || tools.count("restart") != 0 || tools.count("read_public") != 1 {
		t.Fatalf("state %s, calls %v\n%s", paused.Status.State, tools.calls, text(paused))
	}
	done := agent.send(rule(paused, true))
	if done.Status.State != a2atype.TaskStateCompleted || tools.count("restart") != 1 || tools.count("read_public") != 1 {
		t.Errorf("state %s, calls %v\n%s", done.Status.State, tools.calls, text(done))
	}
}

func TestAGatedAgentFailsClosedWithoutItsRuntime(t *testing.T) {
	modelURL, _ := startModel(t)
	tools := startTools(t)
	agent := startActor(t, "http://127.0.0.1:1", modelURL, tools.url)
	if task := agent.run("ctx", "read_public"); task.Status.State != a2atype.TaskStateFailed || len(tools.calls) != 0 {
		t.Errorf("state %s, calls %v", task.Status.State, tools.calls)
	}
}

// kagent 1.0 answers a tool error with a result map. The gate must not
// report that map as the success of the call it already reported.
func TestAFailedToolCallReachesTheModelAsItsError(t *testing.T) {
	runtimeURL := startRuntime(t)
	modelURL, _ := startModel(t)
	tools := startTools(t)
	task := startActor(t, runtimeURL, modelURL, tools.url).run("ctx-broken", "broken")
	if answer := text(task); !strings.Contains(answer, "disk quota exceeded") || strings.Contains(answer, "withheld") {
		t.Errorf("the model did not read the tool's own error: %s", answer)
	}
}

// requireApproval on the Agent and a human approval in the policy both
// ask. A one-time release of the policy must outlive the Agent's pause.
func TestAnAgentApprovalAndAPolicyApprovalBothHold(t *testing.T) {
	runtimeURL := startRuntime(t)
	modelURL, _ := startModel(t)
	tools := startTools(t)
	agent := startActor(t, runtimeURL, modelURL, tools.url, func(config *configv1.ADKConfig) {
		config.Agent.HttpTools[0].Tools, config.Agent.HttpTools[0].RequireApproval = []string{"restart"}, true
	})
	task := agent.run("ctx-both", "restart remedy restart")
	for pause := 1; pause <= 3; pause++ {
		if task.Status.State != a2atype.TaskStateInputRequired || tools.count("restart") != 0 {
			t.Fatalf("pause %d: state %s, restarts %d\n%s", pause, task.Status.State, tools.count("restart"), text(task))
		}
		task = agent.send(rule(task, true))
	}
	if task.Status.State != a2atype.TaskStateCompleted || tools.count("restart") != 1 {
		t.Errorf("state %s, restarts %d, want 1\n%s", task.Status.State, tools.count("restart"), text(task))
	}
}

// With an STS configured, an MCP server gets the exchanged token on
// every request and never the caller's own.
func TestAnMCPServerGetsTheExchangedTokenOnly(t *testing.T) {
	runtimeURL := startRuntime(t)
	modelURL, _ := startModel(t)
	tools := startTools(t)
	var issuer string
	exchange := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Path == "/token" {
			_, _ = io.WriteString(w, `{"access_token":"exchanged","issued_token_type":"urn:ietf:params:oauth:token-type:jwt","token_type":"Bearer","expires_in":3600}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"issuer":%q,"token_endpoint":%q}`, issuer, issuer+"/token")
	}))
	t.Cleanup(exchange.Close)
	issuer = exchange.URL
	wellKnown := issuer + "/.well-known/oauth-authorization-server"
	agent := startActor(t, runtimeURL, modelURL, tools.url, func(config *configv1.ADKConfig) {
		config.Runtime.TokenPropagation = &configv1.TokenPropagationConfig{Enabled: true, StsWellKnownUri: &wellKnown}
	})
	if task := agent.run("ctx-sts", "publish"); task.Status.State != a2atype.TaskStateCompleted || tools.count("publish") != 1 {
		t.Fatalf("state %s, calls %v\n%s", task.Status.State, tools.calls, text(task))
	}
	tools.mu.Lock()
	defer tools.mu.Unlock()
	for _, token := range tools.tokens {
		if token != "Bearer exchanged" {
			t.Fatalf("an MCP request carried %q; all: %q", token, tools.tokens)
		}
	}
}
