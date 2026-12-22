// Runner assembly adapted from kagent go/adk/pkg/runner/adapter.go at
// v1.0.1, commit 558e3d761d8e (Apache-2.0). The gate owns the MCP
// connections, so it builds the agent without the stock toolsets and
// adds its own tool source instead.
package appakagentadk

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	adkagent "google.golang.org/adk/v2/agent"
	adkplugin "google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	adksession "google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
	"google.golang.org/protobuf/proto"

	"github.com/kagent-dev/kagent/go/adk/pkg/agent"
	runtimeconfig "github.com/kagent-dev/kagent/go/adk/pkg/config"
	"github.com/kagent-dev/kagent/go/adk/pkg/sts"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/pkg/logging"
)

// ControlToolset is the runtime-owned MCP toolset: execute_remedy_plan,
// and for appa-guide its management tools.
type ControlToolset struct {
	URL   string
	Tools []string
}

func agentNameFromAppName(appName string) string {
	if idx := strings.LastIndex(appName, "__NS__"); idx >= 0 {
		return appName[idx+len("__NS__"):]
	}
	return appName
}

// CreateDiscoveryRunnerConfig builds the runner of a gated agent. The
// caller has refused every config feature the gate does not cover
// (configguard.go), so no memory, sub-agent, remote agent or compaction
// is wired here.
func CreateDiscoveryRunnerConfig(
	ctx context.Context,
	config *configv1.ADKConfig,
	control ControlToolset,
	sessionService adksession.Service,
	appName string,
) (runner.Config, *MCPDiscovery, error) {
	log := logging.FromContext(ctx)
	propagation := runtimeconfig.ProcessConfig(config).GetTokenPropagation()

	stsPlugin, err := buildTokenPropagationPlugin(ctx, log, propagation)
	if err != nil {
		return runner.Config{}, nil, err
	}
	discovery, err := newMCPDiscovery(config.GetAgent(), control, propagation.GetEnabled(), stsPlugin)
	if err != nil {
		return runner.Config{}, nil, err
	}
	extraTools := append([]adktool.Tool{discovery}, discovery.resumeTools()...)
	adkAgent, err := agent.CreateGoogleADKAgent(ctx, withoutMCPServers(config), agentNameFromAppName(appName), stsPlugin, extraTools...)
	if err != nil {
		return runner.Config{}, nil, fmt.Errorf("failed to create agent: %w", err)
	}
	if sessionService == nil {
		sessionService = adksession.InMemoryService()
	}
	if appName == "" {
		appName = "kagent-app"
	}
	var adkPlugins []*adkplugin.Plugin
	if stsPlugin != nil {
		// The gate lists the MCP tools at the user message, before ADK's
		// before-run point. The exchange has to be done by then, or that
		// listing carries the caller's own token.
		p, err := adkplugin.New(adkplugin.Config{
			Name: "kagent-sts-token-propagation",
			OnUserMessageCallback: func(ctx adkagent.InvocationContext, _ *genai.Content) (*genai.Content, error) {
				return stsPlugin.BeforeRunCallback(ctx)
			},
			BeforeRunCallback: stsPlugin.BeforeRunCallback,
			AfterRunCallback:  stsPlugin.AfterRunCallback,
		})
		if err != nil {
			return runner.Config{}, nil, fmt.Errorf("failed to create STS ADK plugin: %w", err)
		}
		adkPlugins = append(adkPlugins, p)
	}
	return runner.Config{
		AppName:        appName,
		Agent:          adkAgent,
		SessionService: sessionService,
		PluginConfig:   runner.PluginConfig{Plugins: adkPlugins},
	}, discovery, nil
}

// withoutMCPServers leaves MCP wiring to discovery. It copies the
// config, so the source stays as kagent compiled it.
func withoutMCPServers(config *configv1.ADKConfig) *configv1.ADKConfig {
	plain := proto.CloneOf(config)
	plain.Agent.HttpTools, plain.Agent.SseTools = nil, nil
	return plain
}

func buildTokenPropagationPlugin(ctx context.Context, log *slog.Logger, config *configv1.TokenPropagationConfig) (*sts.TokenPropagationPlugin, error) {
	stsWellKnownURI := config.GetStsWellKnownUri()
	if !config.GetEnabled() && stsWellKnownURI == "" {
		return nil, nil
	}
	if stsWellKnownURI == "" {
		log.InfoContext(ctx, "enabling token propagation plugin without STS exchange")
		return sts.NewTokenPropagationPlugin(nil, log, nil, nil), nil
	}
	defaults := sts.DefaultSTSConfig(stsWellKnownURI)
	integration, err := sts.NewSTSIntegration(stsWellKnownURI, "", nil, nil, defaults.Timeout, *defaults.VerifySSL, defaults.UseIssuerHost)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize STS integration: %w", err)
	}
	log.InfoContext(ctx, "enabling STS token propagation plugin", "well_known_uri", stsWellKnownURI)
	return sts.NewTokenPropagationPlugin(integration, log, config.GetResources(), config.GetAudiences()), nil
}
