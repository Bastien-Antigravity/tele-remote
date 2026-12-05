package core

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tele_bot "github.com/Bastien-Antigravity/tele-remote/src/telegram/bot"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	toolbox_lifecycle "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/lifecycle"
	unilog_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
)

// -----------------------------------------------------------------------------

type mockCtrlRoundTripper struct{}

func (m *mockCtrlRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	body := `{"ok":true,"result":{"message_id":1}}`
	if strings.HasSuffix(r.URL.Path, "/getMe") {
		body = `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"TestBot","username":"test_bot"}}`
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

type mockCtrlLogger struct {
	unilog_interfaces.Logger
}

func (m *mockCtrlLogger) Debug(f string, a ...any)    {}
func (m *mockCtrlLogger) Info(f string, a ...any)     {}
func (m *mockCtrlLogger) Logon(f string, a ...any)    {}
func (m *mockCtrlLogger) Logout(f string, a ...any)   {}
func (m *mockCtrlLogger) Warning(f string, a ...any)  {}
func (m *mockCtrlLogger) Error(f string, a ...any)    {}
func (m *mockCtrlLogger) Critical(f string, a ...any) {}

func allocateFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to allocate ephemeral port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func writeTestConfigYAML(t *testing.T, yamlContent string) *toolbox_config.AppConfig {
	t.Helper()
	yamlPath := filepath.Join(t.TempDir(), "tele-remote-test.yaml")
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write test yaml: %v", err)
	}
	t.Setenv("CONFIG_PATH", yamlPath)
	t.Setenv("SHARED_CONFIG_PATH", "")
	cfg, err := toolbox_config.LoadConfig("standalone", nil)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	return cfg
}

// -----------------------------------------------------------------------------

func TestNewController_FailFastOnMissingRequiredFields(t *testing.T) {
	cfg := writeTestConfigYAML(t, `common:
  name: tele-remote
capabilities:
  tele_remote:
    ip: 127.0.0.1
    port: "1863"
    token: ""
    chat_id: "123456"
    url: "http://mock.telegram.local"
`)

	_, err := NewController(cfg, &mockCtrlLogger{})
	if err == nil {
		t.Fatal("expected NewController to fail fast when tele_remote token is empty")
	}
}

// -----------------------------------------------------------------------------

func TestNewController_InitContractsAndLifecycle(t *testing.T) {
	tele_bot.SetTestRoundTripper(&mockCtrlRoundTripper{})
	defer tele_bot.SetTestRoundTripper(nil)

	port := allocateFreePort(t)
	cfg := writeTestConfigYAML(t, fmt.Sprintf(`common:
  name: tele-remote
capabilities:
  tele_remote:
    ip: 127.0.0.1
    port: "%d"
    token: "12345:TEST_TOKEN"
    chat_id: "12345678"
    url: "http://mock.telegram.local"
`, port))

	ctrl, err := NewController(cfg, &mockCtrlLogger{})
	if err != nil {
		t.Fatalf("expected NewController to succeed, got: %v", err)
	}

	lm := toolbox_lifecycle.NewManagerWithLogger(&mockCtrlLogger{})
	ctrl.RegisterLifecycle(lm)
	t.Cleanup(func() {
		_ = ctrl.grpcSub.Close()
		_ = ctrl.bot.Stop()
	})

	if ctrl.BindPort() != port {
		t.Fatalf("expected bindPort %d, got %d", port, ctrl.BindPort())
	}
	if ctrl.GRPCAddr() != fmt.Sprintf("127.0.0.1:%d", port) {
		t.Fatalf("unexpected GRPCAddr: %s", ctrl.GRPCAddr())
	}
	if len(ctrl.Contracts()) != 2 {
		t.Fatalf("expected 2 exchange contracts, got %d", len(ctrl.Contracts()))
	}
}
