package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	adkrunner "google.golang.org/adk/v2/runner"
	adksession "google.golang.org/adk/v2/session"

	appakagentadk "github.com/archestra-ai/OpenAPPA/integrations/kagent/appa-kagent-adk-go"
	"github.com/kagent-dev/kagent/go/adk/pkg/a2a"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

const (
	// appaEnabledEnv turns the gate on. Unset, empty and "false" serve
	// the stock kagent runtime. Any value but "true" and "false" refuses
	// the start: a typo must never switch the gate off in silence.
	appaEnabledEnv = "APPA_ENABLED"
	// runtimeURLEnv names the OpenAPPA runtime of a gated agent.
	runtimeURLEnv = "APPA_RUNTIME_URL"
	// reasoningEffortEnv fills an OpenAI model's reasoning_effort when
	// the ModelConfig leaves it unset.
	reasoningEffortEnv = "APPA_KAGENT_OPENAI_REASONING_EFFORT"
	// principalEnv mirrors the runtime's variable of the same name:
	// "wire" names the kagent user as the session's principal, which
	// must then be an email address. Unset and "none" keep it off.
	principalEnv       = "APPA_SESSION_PRINCIPAL"
	appaGuideEnv       = "APPA_GUIDE"
	appaGuideMCPURLEnv = "APPA_GUIDE_MCP_URL"
)

// gate is the one choice of this image, made once at startup. A nil
// gate serves the stock runtime.
type gate struct {
	runtimeURL string
	guide      bool
	principal  bool
	control    appakagentadk.ControlToolset
	inventory  appakagentadk.Inventory
}

func flagEnv(name string) (bool, error) {
	switch value := os.Getenv(name); strings.ToLower(strings.TrimSpace(value)) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("%s is %q; set it to true or false, or leave it unset", name, value)
	}
}

// gateFromEnv reads the choice. A gated agent without a runtime URL is
// refused, because a gate that reaches no runtime must fail closed.
func gateFromEnv() (*gate, error) {
	enabled, err := flagEnv(appaEnabledEnv)
	if err != nil || !enabled {
		return nil, err
	}
	g := &gate{runtimeURL: strings.TrimRight(strings.TrimSpace(os.Getenv(runtimeURLEnv)), "/")}
	if g.runtimeURL == "" {
		return nil, fmt.Errorf("%s is true but %s is not set", appaEnabledEnv, runtimeURLEnv)
	}
	switch value := strings.TrimSpace(os.Getenv(principalEnv)); value {
	case "", "none":
	case "wire":
		g.principal = true
	default:
		return nil, fmt.Errorf("%s is %q; set it to none or wire, or leave it unset", principalEnv, value)
	}
	if g.guide, err = flagEnv(appaGuideEnv); err != nil {
		return nil, err
	}
	g.control = appakagentadk.ControlToolset{URL: g.runtimeURL + "/mcp", Tools: []string{appakagentadk.ReservedTool}}
	if g.guide {
		url := strings.TrimSpace(os.Getenv(appaGuideMCPURLEnv))
		if url == "" {
			return nil, fmt.Errorf("%s=true requires a nonempty %s", appaGuideEnv, appaGuideMCPURLEnv)
		}
		g.control = appakagentadk.ControlToolset{URL: url, Tools: append([]string(nil), appakagentadk.RuntimeTools...)}
	}
	return g, nil
}

// admit refuses a config the gate cannot cover and keeps its inventory.
func (g *gate) admit(config *configv1.ADKConfig, logger *slog.Logger) error {
	inventory, err := appakagentadk.GuardConfig(config, g.guide)
	if err != nil {
		return err
	}
	g.inventory = inventory
	if effort := strings.TrimSpace(os.Getenv(reasoningEffortEnv)); effort != "" {
		if openai := config.GetAgent().GetModel().GetOpenai(); openai != nil && openai.ReasoningEffort == nil {
			openai.ReasoningEffort = &effort
		}
	}
	logger.Info("this agent runs gated by the OpenAPPA runtime", "runtime_url", g.runtimeURL, "inventory", inventory.Len())
	return nil
}

// runnerConfig builds the gated runner. The plugin goes last: ADK stops
// a callback chain at the first answer, and no stock plugin answers a
// gated callback.
func (g *gate) runnerConfig(ctx context.Context, config *configv1.ADKConfig, sessions adksession.Service, appName string) (adkrunner.Config, error) {
	runnerConfig, discovery, err := appakagentadk.CreateDiscoveryRunnerConfig(ctx, config, g.control, sessions, appName)
	if err != nil {
		return adkrunner.Config{}, err
	}
	appa, err := appakagentadk.New(appakagentadk.Config{
		RuntimeURL:    g.runtimeURL,
		Inventory:     g.inventory,
		Discovery:     discovery,
		ContextID:     a2a.ContextIDFromContext,
		OmitPrincipal: !g.principal,
	})
	if err != nil {
		return adkrunner.Config{}, err
	}
	plugin, err := appa.ADKPlugin()
	if err != nil {
		return adkrunner.Config{}, err
	}
	runnerConfig.PluginConfig.Plugins = append(runnerConfig.PluginConfig.Plugins, plugin)
	return runnerConfig, nil
}
