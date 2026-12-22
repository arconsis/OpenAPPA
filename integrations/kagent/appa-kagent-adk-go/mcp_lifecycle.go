package appakagentadk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/kagent-dev/kagent/go/adk/pkg/models"
	"github.com/kagent-dev/kagent/go/adk/pkg/sts"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolutils"
	"google.golang.org/genai"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

type observedTool struct {
	Name string `json:"name"`
	Tool string `json:"tool"`
}
type inventorySource struct {
	Server  string          `json:"server"`
	Status  DiscoveryStatus `json:"status"`
	Dynamic bool            `json:"dynamic"`
	Detail  string          `json:"detail,omitempty"`
}
type observedInventory struct {
	Tools   []observedTool    `json:"tools"`
	Sources []inventorySource `json:"sources"`
}
type toolCheck struct {
	Tool   string `json:"tool"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}
type validationReport struct {
	Tools       []toolCheck    `json:"tools"`
	Errors      []string       `json:"errors"`
	Accepted    []observedTool `json:"accepted_tools"`
	ActorOpened bool           `json:"actor_opened"`
}

type mcpConnection struct {
	params    mcpServerParams
	names     []string
	approvals map[string]bool
	server    string
	control   bool
}
type mcpRun struct {
	mu           sync.Mutex
	sets         []*discoveredToolset
	observations []toolsetObservation
	tools        [][]tool.Tool
	inventory    observedInventory
	names        Inventory
	opened       bool
	selected     map[string]*discoveredMCPTool
}

// MCPDiscovery is the invocation-owned MCP tool source installed by the gated
// runner. It is not callable and does not add a model-visible command.
type MCPDiscovery struct {
	connections []mcpConnection
	mu          sync.Mutex
	runs        map[string]*mcpRun
	plugin      *AppaPluginKagent
}

func (*MCPDiscovery) Name() string        { return "appa_mcp_tools" }
func (*MCPDiscovery) Description() string { return "" }
func (*MCPDiscovery) IsLongRunning() bool { return false }

// mcpEntry is one MCP server entry of the rendered config, whichever
// transport it uses.
type mcpEntry struct {
	path      string
	params    mcpServerParams
	tools     []string
	approvals map[string]bool
	// shape is the entry without its tools and approval switch. Two
	// entries of one endpoint merge only while their shapes are equal.
	shape proto.Message
}

// mcpEntries reads the MCP servers off the config and merges entries of
// one endpoint. kagent 1.0 puts requireApproval on a whole entry, so an
// Agent names a server twice to pause some of its tools only. The gate
// identifies a source by its endpoint and needs one connection to it.
func mcpEntries(config *configv1.ADKAgentConfig, propagate bool, provider DynamicHeaderProvider) ([]mcpEntry, error) {
	var entries []mcpEntry
	byURL := map[string]int{}
	add := func(entry mcpEntry, requireApproval bool) error {
		if _, err := mcpSourceID(entry.params.URL); err != nil {
			return fmt.Errorf("%s: %w", entry.path, err)
		}
		if requireApproval && len(entry.tools) == 0 {
			return failClosed("%s requires approval but lists no tools; name the tools that need approval", entry.path)
		}
		entry.approvals = map[string]bool{}
		for _, name := range entry.tools {
			entry.approvals[name] = requireApproval
		}
		at, seen := byURL[entry.params.URL]
		if !seen {
			byURL[entry.params.URL] = len(entries)
			entries = append(entries, entry)
			return nil
		}
		first := &entries[at]
		if len(first.tools) == 0 || len(entry.tools) == 0 || !proto.Equal(first.shape, entry.shape) {
			return failClosed("%s and %s name one MCP endpoint; both must list their tools and share all other settings", first.path, entry.path)
		}
		for _, name := range entry.tools {
			if _, twice := first.approvals[name]; twice {
				return failClosed("%s and %s both list the tool %s", first.path, entry.path, name)
			}
			first.approvals[name] = requireApproval
		}
		first.tools = append(slices.Clone(first.tools), entry.tools...)
		return nil
	}
	for index, c := range config.GetHttpTools() {
		shape := proto.CloneOf(c)
		shape.Tools, shape.RequireApproval = nil, false
		p := c.GetParams()
		if err := add(mcpEntry{path: fmt.Sprintf("http_tools[%d]", index), tools: c.Tools, shape: shape, params: mcpServerParams{
			URL: p.GetUrl(), Headers: p.GetHeaders(), AllowedHeaders: c.AllowedHeaders, PropagateToken: propagate, HeaderProvider: provider,
			ServerType: "http", TokenPassthrough: c.TokenPassthrough, Timeout: p.GetTimeout(), SseReadTimeout: p.GetSseReadTimeout(),
			TLSInsecureSkipVerify: p.TlsInsecureSkipVerify, TLSCACertPath: p.TlsCaCertPath, TLSDisableSystemCAs: p.TlsDisableSystemCas,
		}}, c.RequireApproval); err != nil {
			return nil, err
		}
	}
	for index, c := range config.GetSseTools() {
		shape := proto.CloneOf(c)
		shape.Tools, shape.RequireApproval = nil, false
		p := c.GetParams()
		if err := add(mcpEntry{path: fmt.Sprintf("sse_tools[%d]", index), tools: c.Tools, shape: shape, params: mcpServerParams{
			URL: p.GetUrl(), Headers: p.GetHeaders(), AllowedHeaders: c.AllowedHeaders, PropagateToken: propagate, HeaderProvider: provider,
			ServerType: "sse", TokenPassthrough: c.TokenPassthrough, Timeout: p.GetTimeout(), SseReadTimeout: p.GetSseReadTimeout(),
			TLSInsecureSkipVerify: p.TlsInsecureSkipVerify, TLSCACertPath: p.TlsCaCertPath, TLSDisableSystemCAs: p.TlsDisableSystemCas,
		}}, c.RequireApproval); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// newMCPDiscovery builds the invocation-owned tool source. control is
// the runtime-owned toolset, which the entrypoint builds itself; the
// config carries only what the Agent declares.
func newMCPDiscovery(config *configv1.ADKAgentConfig, control ControlToolset, propagate bool, stsPlugin *sts.TokenPropagationPlugin) (*MCPDiscovery, error) {
	if config == nil {
		return nil, failClosed("gated runner requires an agent config")
	}
	if !slices.Equal(control.Tools, []string{ReservedTool}) && !slices.Equal(control.Tools, RuntimeTools) {
		return nil, failClosed("gated runner has no reserved runtime toolset")
	}
	controlID, err := mcpSourceID(control.URL)
	if err != nil {
		return nil, err
	}
	var provider DynamicHeaderProvider
	if stsPlugin != nil {
		provider = stsPlugin.HeaderProvider
	}
	entries, err := mcpEntries(config, propagate, provider)
	if err != nil {
		return nil, err
	}
	result := &MCPDiscovery{runs: make(map[string]*mcpRun)}
	for _, entry := range entries {
		server, _ := mcpSourceID(entry.params.URL) // mcpEntries checked every endpoint.
		if server == controlID {
			return nil, failClosed("%s names the OpenAPPA runtime, which only the gate may call", entry.path)
		}
		result.connections = append(result.connections, mcpConnection{params: entry.params, names: entry.tools, approvals: entry.approvals, server: server})
	}
	// The caller's credentials never go to the policy runtime.
	result.connections = append(result.connections, mcpConnection{
		params: mcpServerParams{URL: control.URL, ServerType: "http", Timeout: durationpb.New(remedyTimeout)},
		names:  control.Tools, approvals: map[string]bool{}, server: controlID, control: true,
	})
	return result, nil
}

func (d *MCPDiscovery) run(id string) *mcpRun {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.runs[id] == nil {
		d.runs[id] = &mcpRun{sets: make([]*discoveredToolset, len(d.connections)), observations: make([]toolsetObservation, len(d.connections)), tools: make([][]tool.Tool, len(d.connections))}
	}
	return d.runs[id]
}

func (d *MCPDiscovery) close(id string) {
	d.mu.Lock()
	run := d.runs[id]
	delete(d.runs, id)
	d.mu.Unlock()
	if run == nil {
		return
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	run.opened = false
	for _, observation := range run.observations {
		if observation.session != nil {
			observation.session.Close()
		}
	}
}

var errFamilyNotOpened = errors.New("APPA family has not opened")

func (d *MCPDiscovery) validate(ctx context.Context, ids trajectoryIDs, inventory observedInventory, pinned bool) (validationReport, error) {
	ctx, cancel := context.WithTimeout(ctx, gatedTimeout)
	defer cancel()
	request := map[string]any{"protocol": Protocol, "adapter": Adapter, "inventory": inventory}
	if pinned {
		request["root_id"] = ids.rootID
		if ids.childID != "" {
			request["child_id"] = ids.childID
		}
	}
	body, err := json.Marshal(request)
	if err != nil {
		return validationReport{}, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimSuffix(d.plugin.hookURL, "/hook")+"/validate", strings.NewReader(string(body)))
	if err != nil {
		return validationReport{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := d.plugin.client.Do(req)
	if err != nil {
		return validationReport{}, failClosed("MCP inventory validation is unavailable")
	}
	defer response.Body.Close()
	if pinned && response.StatusCode == http.StatusNotFound {
		return validationReport{}, errFamilyNotOpened
	}
	if response.StatusCode != http.StatusOK {
		return validationReport{}, failClosed("MCP inventory validation returned HTTP %d", response.StatusCode)
	}
	var report validationReport
	data, err := io.ReadAll(io.LimitReader(response.Body, discoveryMaxBytes+1))
	if err != nil || len(data) > discoveryMaxBytes || json.Unmarshal(data, &report) != nil || report.Tools == nil || report.Errors == nil || report.Accepted == nil {
		return report, failClosed("invalid MCP inventory validation response")
	}
	checked := make(map[string]string)
	for _, check := range report.Tools {
		if check.Tool == "" || (check.Status != "valid" && check.Status != "invalid" && check.Status != "unknown") {
			return report, failClosed("invalid MCP inventory validation status")
		}
		// The runtime reports the observed tools, and then every rule that
		// matched none of them, under the rule's bare name. A rule for the
		// same tool name on another server says nothing about this tool.
		if _, known := checked[check.Tool]; !known || check.Status != "unknown" {
			checked[check.Tool] = check.Status
		}
	}
	for _, observed := range inventory.Tools {
		if observed.Tool == ControlTool {
			continue // Runtime control is not an authored policy contract.
		}
		if checked[observed.Name] != "valid" && checked[observed.Name] != "invalid" {
			return report, failClosed("MCP inventory validation omitted a known tool")
		}
	}
	return report, nil
}

// prepare is called before the opening prompt and on each model request. A
// configured source failing to enumerate is unknown; invalid new tools are
// isolated after opening. Runtime admission still reserves every accepted name.
func (d *MCPDiscovery) prepare(ctx agent.ReadonlyContext, ids trajectoryIDs, pinned bool) (*mcpRun, error) {
	run := d.run(ctx.InvocationID())
	run.mu.Lock()
	defer run.mu.Unlock()
	// A fresh host process may be continuing an existing APPA trajectory. Only
	// an explicit missing-family response permits using the serving policy.
	previous, err := d.validate(ctx, ids, observedInventory{Tools: []observedTool{}, Sources: []inventorySource{}}, true)
	if errors.Is(err, errFamilyNotOpened) && !pinned && ids.childID == "" {
		previous, err = d.validate(ctx, ids, observedInventory{Tools: []observedTool{}, Sources: []inventorySource{}}, false)
	} else if err == nil {
		pinned = true
		if previous.ActorOpened {
			run.opened = true
		}
	}
	if err != nil {
		return nil, err
	}
	limit := make(chan struct{}, 4)
	errors := make([]error, len(d.connections))
	var workers sync.WaitGroup
	for index, connection := range d.connections {
		workers.Add(1)
		go func(index int, connection mcpConnection) {
			defer workers.Done()
			select {
			case limit <- struct{}{}:
				defer func() { <-limit }()
			case <-ctx.Done():
				errors[index] = ctx.Err()
				return
			}
			if run.sets[index] == nil {
				transport, err := createTransport(ctx, connection.params)
				if err != nil {
					errors[index] = fmt.Errorf("MCP source %s has invalid transport configuration", connection.server)
					return
				}
				set, err := newDiscoveredToolset(transport, connection.names)
				if err != nil {
					errors[index] = err
					return
				}
				run.sets[index] = set
			}
			found, observation, err := run.sets[index].discover(ctx)
			if observation.session != nil {
				run.observations[index].session = observation.session
			}
			if err != nil {
				errors[index] = err
				run.observations[index].discovery = Discovery{Status: DiscoveryUnavailable, Detail: "MCP metadata update is invalid; previous tools retained"}
				return
			}
			run.observations[index] = observation
			if observation.discovery.Status != DiscoveryUnavailable {
				if observation.discovery.Status == DiscoveryPartial {
					retained := make(map[string]tool.Tool)
					for _, candidate := range run.tools[index] {
						retained[candidate.Name()] = candidate
					}
					for _, candidate := range found {
						retained[candidate.Name()] = candidate
					}
					if len(retained) > discoveryMaxTools {
						errors[index] = failClosed("MCP partial inventory exceeds its tool limit")
						return
					}
					found = make([]tool.Tool, 0, len(retained))
					for _, candidate := range retained {
						found = append(found, candidate)
					}
				}
				run.tools[index] = found
			}
		}(index, connection)
	}
	workers.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !run.opened {
		for _, err := range errors {
			if err != nil {
				return nil, err
			}
		}
	}
	for index, err := range errors {
		if err != nil {
			log.Printf("appa: MCP source %s metadata update refused; previous tools retained", d.connections[index].server)
		}
	}
	inventory := observedInventory{Tools: []observedTool{}, Sources: []inventorySource{}}
	for name, spelling := range d.plugin.inventory.spellings {
		inventory.Tools = append(inventory.Tools, observedTool{Name: name, Tool: spelling})
	}
	candidates := make(map[string][]*discoveredMCPTool)
	for index, connection := range d.connections {
		observation := run.observations[index].discovery
		if observation.Status == "" {
			observation.Status = DiscoveryUnavailable
		}
		if !connection.control {
			inventory.Sources = append(inventory.Sources, inventorySource{Server: connection.server, Status: observation.Status, Dynamic: true, Detail: observation.Detail})
		}
		for _, candidate := range run.tools[index] {
			spelling := MCPSpelling(connection.server, candidate.Name())
			if connection.control {
				var ok bool
				spelling, ok = d.plugin.inventory.Spelling(candidate.Name())
				if !ok {
					return nil, failClosed("unregistered runtime control tool")
				}
			}
			runnable, ok := candidate.(mcpRunnable)
			if !ok {
				return nil, failClosed("MCP tool has no executable declaration")
			}
			candidates[candidate.Name()] = append(candidates[candidate.Name()], &discoveredMCPTool{mcpRunnable: runnable, spelling: spelling, approvals: connection.approvals})
		}
	}
	// Fetch durable reservations first: a restarted plugin cannot let a new
	// source claim a name already owned by another source in this actor.
	accepted := make(map[string]string)
	for _, tool := range previous.Accepted {
		accepted[tool.Name] = tool.Tool
	}
	selected := make(map[string]*discoveredMCPTool)
	for name, choices := range candidates {
		static, isStatic := d.plugin.inventory.Spelling(name)
		for _, candidate := range choices {
			if isStatic && candidate.spelling != static {
				continue
			}
			if old, exists := accepted[name]; exists && old != candidate.spelling {
				continue
			}
			if selected[name] != nil {
				if !run.opened {
					return nil, failClosed("MCP tool name %s is ambiguous", name)
				}
				delete(selected, name)
				break
			}
			selected[name] = candidate
		}
		if !run.opened && selected[name] == nil {
			return nil, failClosed("MCP tool name %s conflicts with an existing identity", name)
		}
	}
	for name, candidate := range selected {
		if _, static := d.plugin.inventory.Spelling(name); !static {
			inventory.Tools = append(inventory.Tools, observedTool{Name: name, Tool: candidate.spelling})
		}
	}
	sort.Slice(inventory.Tools, func(i, j int) bool { return inventory.Tools[i].Name < inventory.Tools[j].Name })
	report, err := d.validate(ctx, ids, inventory, pinned)
	if err != nil {
		return nil, err
	}
	if len(report.Errors) > 0 {
		return nil, failClosed("MCP inventory is invalid: %s", strings.Join(report.Errors, "; "))
	}
	invalidDynamic := make(map[string]bool)
	uncovered := make(map[string]bool)
	for _, check := range report.Tools {
		if check.Status == "invalid" {
			uncovered[check.Tool] = true
			if selected[check.Tool] != nil {
				// Only dynamic MCP tools can be removed from model exposure.
				// Static builtins and remote agents remain callable so the runtime,
				// not a local fallback, denies their uncovered calls.
				invalidDynamic[check.Tool] = true
				delete(selected, check.Tool)
			}
		}
	}
	filtered := inventory.Tools[:0]
	run.names = Inventory{spellings: make(map[string]string), names: make(map[string]string)}
	for _, tool := range inventory.Tools {
		if !invalidDynamic[tool.Name] {
			run.names.spellings[tool.Name] = tool.Tool
			run.names.names[tool.Tool] = tool.Name
		}
		if !uncovered[tool.Name] {
			filtered = append(filtered, tool)
		}
	}
	inventory.Tools = filtered
	run.inventory = inventory
	run.selected = selected
	return run, nil
}

type mcpRunnable interface {
	tool.Tool
	Declaration() *genai.FunctionDeclaration
	Run(agent.Context, any) (map[string]any, error)
}
type discoveredMCPTool struct {
	mcpRunnable
	spelling  string
	approvals map[string]bool
}

func (t *discoveredMCPTool) ProcessRequest(ctx agent.Context, req *model.LLMRequest) error {
	return toolutils.PackTool(req, t)
}
func (t *discoveredMCPTool) Run(ctx agent.Context, args any) (map[string]any, error) {
	values, ok := args.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("MCP arguments must be an object")
	}
	if t.approvals[t.Name()] {
		if result, err := awaitApproval(ctx, t.Name()); result != nil || err != nil {
			return result, err
		}
	}
	return t.mcpRunnable.Run(sessionContext{Context: ctx, values: models.WithSessionID(ctx, ctx.SessionID())}, values)
}

// sessionContext carries the native session id as a context value. The
// MCP client hides ADK's methods from the HTTP transport, and kagent's
// STS header provider finds the exchanged token by that id.
type sessionContext struct {
	agent.Context
	values context.Context
}

func (ctx sessionContext) Value(key any) any { return ctx.values.Value(key) }

// requiresApproval reports whether the Agent marks this tool
// requireApproval.
func requiresApproval(ctx agent.Context, t tool.Tool) bool {
	if resumed, ok := t.(*mcpResumeTool); ok {
		selected, available := resumed.selected(ctx)
		return available && selected.approvals[selected.Name()]
	}
	discovered, ok := t.(*discoveredMCPTool)
	return ok && discovered.approvals[discovered.Name()]
}

// awaitApproval pauses a tool the Agent marks requireApproval. It
// returns nil, nil once a person approved the call. Adapted from kagent
// go/adk/pkg/agent/approval.go at af84a618cb6b (Apache-2.0); kagent 1.0
// moved the pause into its own toolsets, which the gate replaces.
func awaitApproval(ctx agent.Context, name string) (map[string]any, error) {
	if confirmation := ctx.ToolConfirmation(); confirmation != nil {
		if confirmation.Confirmed {
			return nil, nil
		}
		payload, _ := confirmation.Payload.(map[string]any)
		if reason, _ := payload["rejection_reason"].(string); reason != "" {
			return map[string]any{"result": "Tool call was rejected by user. Reason: " + reason}, nil
		}
		return map[string]any{"result": "Tool call was rejected by user."}, nil
	}
	if err := ctx.RequestConfirmation(fmt.Sprintf("Tool '%s' requires approval before execution.", name), nil); err != nil {
		return nil, fmt.Errorf("failed to request confirmation for tool %s: %w", name, err)
	}
	return map[string]any{"status": "confirmation_requested", "tool": name}, nil
}

func (d *MCPDiscovery) ProcessRequest(ctx agent.Context, req *model.LLMRequest) error {
	if d.plugin == nil {
		return failClosed("MCP discovery is not attached to the APPA plugin")
	}
	ids, ok := d.plugin.idsFor(ctx)
	if !ok {
		return failClosed("MCP discovery has no trajectory scope")
	}
	run, err := d.prepare(ctx, ids, true)
	if err != nil {
		return err
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	names := make([]string, 0, len(run.selected))
	for name := range run.selected {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := toolutils.PackTool(req, run.selected[name]); err != nil {
			return err
		}
	}
	return nil
}
