package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/kagent-dev/kagent/go/api/bootstrap"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

// TestTheImageStartsFromKagentsBootstrap starts the built image the way
// Substrate does: a verified bundle in the actor's data directory and
// its descriptor in the environment.
//
//	APPA_TEST_IMAGE=appa-kagent-adk-go:test go test ./cmd/...
func TestTheImageStartsFromKagentsBootstrap(t *testing.T) {
	image := os.Getenv("APPA_TEST_IMAGE")
	if image == "" {
		t.Skip("set APPA_TEST_IMAGE to start a built image")
	}
	agent := func() *configv1.ADKAgentConfig {
		return &configv1.ADKAgentConfig{
			Name: "fixture", Instruction: "x", SessionDbUrl: "sqlite+aiosqlite:////data/sessions.db",
			Model: &configv1.ADKModelConfig{Model: "m", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: "http://127.0.0.1:1/v1"}}},
		}
	}
	remembering := agent()
	remembering.Memory = &configv1.ADKMemoryConfig{TtlDays: 1}
	for name, row := range map[string]struct {
		agent *configv1.ADKAgentConfig
		env   []string
		ready bool
		log   string
	}{
		"gated":               {agent(), []string{"APPA_ENABLED=true", "APPA_RUNTIME_URL=http://127.0.0.1:1"}, true, "runs gated"},
		"stock":               {agent(), nil, true, "UNGATED"},
		"no runtime URL":      {agent(), []string{"APPA_ENABLED=true"}, false, "APPA_RUNTIME_URL is not set"},
		"unsupported feature": {remembering, []string{"APPA_ENABLED=true", "APPA_RUNTIME_URL=http://127.0.0.1:1"}, false, "agent.memory"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ready, logs := startImage(t, image, row.agent, row.env)
			if ready != row.ready || !strings.Contains(logs, row.log) {
				t.Errorf("ready %v, want %v with %q in the log:\n%s", ready, row.ready, row.log, logs)
			}
		})
	}
}

func startImage(t *testing.T, image string, agent *configv1.ADKAgentConfig, env []string) (bool, string) {
	t.Helper()
	port := uint32(8080)
	config, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(&configv1.ADKConfig{Agent: agent, Runtime: &configv1.ADKRuntimeConfig{
		Name: "fixture", Namespace: "test", Host: "0.0.0.0", Port: &port, ControlPlaneUrl: "http://127.0.0.1:1",
	}})
	if err != nil {
		t.Fatal(err)
	}
	card := `{"name":"fixture","description":"","version":"1","capabilities":{"streaming":true},"defaultInputModes":["text"],"defaultOutputModes":["text"],"skills":[],"supportedInterfaces":[{"url":"/","protocolBinding":"JSONRPC","protocolVersion":"1.0"}]}`
	revision := strings.Repeat("a", 64)
	bundle, err := bootstrap.NewBundle(revision, config, []byte(card))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := proto.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bundle.pb"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	descriptor, _ := json.Marshal(bootstrap.Descriptor{FormatVersion: bootstrap.FormatVersion, ControlPlaneURL: "http://127.0.0.1:1", Revision: revision, SHA256: bundle.Sha256})
	args := []string{"run", "-d", "-p", "127.0.0.1::8080", "-v", dir + ":" + bootstrap.Directory, "-e", bootstrap.Environment + "=" + string(descriptor), "-e", "OPENAI_API_KEY=unused"}
	for _, value := range env {
		args = append(args, "-e", value)
	}
	out, err := exec.Command("docker", append(args, image)...).Output()
	if err != nil {
		t.Fatalf("docker run: %v", err)
	}
	id := strings.TrimSpace(string(out))
	defer func() { _ = exec.Command("docker", "rm", "-f", id).Run() }()
	logs := func() string {
		out, _ := exec.Command("docker", "logs", id).CombinedOutput()
		return string(out)
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		running, _ := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", id).Output()
		if strings.TrimSpace(string(running)) != "true" {
			return false, logs()
		}
		address, _ := exec.Command("docker", "port", id, "8080/tcp").Output()
		if resp, err := http.Get("http://" + strings.TrimSpace(strings.Split(string(address), "\n")[0]) + "/readyz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true, logs()
			}
		}
	}
	return false, logs()
}
