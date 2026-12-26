package core

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Bastien-Antigravity/tele-remote/src/models"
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
	mu     sync.Mutex
	infos  []string
	errors []string
}

func (m *mockCtrlLogger) Debug(f string, a ...any) {}
func (m *mockCtrlLogger) Info(f string, a ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.infos = append(m.infos, fmt.Sprintf(f, a...))
}
func (m *mockCtrlLogger) Logon(f string, a ...any)   {}
func (m *mockCtrlLogger) Logout(f string, a ...any)  {}
func (m *mockCtrlLogger) Warning(f string, a ...any) {}
func (m *mockCtrlLogger) Error(f string, a ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.errors = append(m.errors, fmt.Sprintf(f, a...))
}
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

// -----------------------------------------------------------------------------

func TestNewController_FailClosedOnInsecureRemoteBind(t *testing.T) {
	tele_bot.SetTestRoundTripper(&mockCtrlRoundTripper{})
	defer tele_bot.SetTestRoundTripper(nil)

	t.Setenv("DOCKER_ENV", "false")
	t.Setenv("BASTIEN_TLS_MODE", "")

	// 1. Non-loopback bind without TLS or auth_token must fail closed
	port := allocateFreePort(t)
	insecureCfg := writeTestConfigYAML(t, fmt.Sprintf(`common:
  name: tele-remote
capabilities:
  tele_remote:
    ip: 192.168.1.50
    port: "%d"
    token: "12345:TEST_TOKEN"
    chat_id: "12345678"
    url: "http://mock.telegram.local"
    tls_enabled: false
    tls_mode: "auto"
`, port))

	if _, err := NewController(insecureCfg, &mockCtrlLogger{}); err == nil {
		t.Fatal("expected NewController to fail closed on insecure non-loopback bind")
	} else if !strings.Contains(err.Error(), "insecure non-loopback bind") {
		t.Fatalf("unexpected error for insecure remote bind: %v", err)
	}

	// 2. Non-loopback bind (0.0.0.0) WITH auth_token succeeds, and live reload removing auth_token is rejected
	securedCfg := writeTestConfigYAML(t, fmt.Sprintf(`common:
  name: tele-remote
capabilities:
  tele_remote:
    ip: 0.0.0.0
    port: "%d"
    token: "12345:TEST_TOKEN"
    chat_id: "12345678"
    url: "http://mock.telegram.local"
    tls_enabled: false
    tls_mode: "auto"
    auth_token: "fleet-remote-token"
`, port))

	logger := &mockCtrlLogger{}
	ctrl, err := NewController(securedCfg, logger)
	if err != nil {
		t.Fatalf("expected NewController with auth_token on 0.0.0.0 to succeed, got: %v", err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	securedCfg.Config.ReplaceLive(map[string]map[string]string{
		"tele_remote": {
			"auth_token":  "",
			"tls_enabled": "false",
			"tls_mode":    "auto",
		},
	})
	ctrl.handleLiveConfUpdate(nil)

	logger.mu.Lock()
	errs := append([]string(nil), logger.errors...)
	logger.mu.Unlock()

	foundRejection := false
	for _, e := range errs {
		if strings.Contains(e, "Live security reload rejected") {
			foundRejection = true
			break
		}
	}
	if !foundRejection {
		t.Fatalf("expected live insecure downgrade to be rejected with ERROR log, got: %v", errs)
	}

	// 3. Docker mode: loopback public_ip (127.0.0.2) allows 0.0.0.0 container bind; remote public_ip fails closed
	t.Setenv("DOCKER_ENV", "true")
	dockerLocalCfg := writeTestConfigYAML(t, `common:
  name: tele-remote
  public_ip: 127.0.0.2
capabilities:
  tele_remote:
    ip: 0.0.0.0
    port: "1863"
`)
	if err := validateRemoteTransportSecurity("0.0.0.0", buildTLSPolicy(dockerLocalCfg, models.TeleRemoteCap{}), "", dockerLocalCfg); err != nil {
		t.Fatalf("expected loopback-isolated Docker bind (public_ip=127.0.0.2) to be allowed, got: %v", err)
	}

	dockerRemoteCfg := writeTestConfigYAML(t, `common:
  name: tele-remote
  public_ip: 192.168.1.50
capabilities:
  tele_remote:
    ip: 0.0.0.0
    port: "1863"
`)
	if err := validateRemoteTransportSecurity("0.0.0.0", buildTLSPolicy(dockerRemoteCfg, models.TeleRemoteCap{}), "", dockerRemoteCfg); err == nil {
		t.Fatal("expected remotely exposed Docker bind (public_ip=192.168.1.50) without TLS or auth_token to fail closed")
	}
}

// -----------------------------------------------------------------------------

func TestController_LifecycleStopsIngressBeforeBot(t *testing.T) {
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

	logger := &mockCtrlLogger{}
	ctrl, err := NewController(cfg, logger)
	if err != nil {
		t.Fatalf("NewController failed: %v", err)
	}

	lm := toolbox_lifecycle.NewManagerWithLogger(logger)
	ctrl.RegisterLifecycle(lm)
	lm.ExecuteCleanups()

	if !ctrl.bot.IsStopped() {
		t.Fatal("expected Telegram bot to be stopped after lifecycle ExecuteCleanups")
	}

	// Listener must be closed
	if conn, dialErr := net.DialTimeout("tcp", ctrl.GRPCAddr(), 100*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatal("expected gRPC listener to be closed after lifecycle cleanup")
	}

	logger.mu.Lock()
	infos := append([]string(nil), logger.infos...)
	logger.mu.Unlock()

	grpcIdx, botIdx := -1, -1
	for i, line := range infos {
		if grpcIdx == -1 && strings.Contains(line, "gRPC_Subscriber") {
			grpcIdx = i
		}
		if botIdx == -1 && strings.Contains(line, "Telegram_Bot") {
			botIdx = i
		}
	}
	if grpcIdx == -1 || botIdx == -1 || grpcIdx >= botIdx {
		t.Fatalf("expected gRPC_Subscriber to stop before Telegram_Bot in LIFO order (grpcIdx=%d, botIdx=%d, logs=%v)", grpcIdx, botIdx, infos)
	}
}

// -----------------------------------------------------------------------------

func TestNewController_DockerSliceStringBurstLimit(t *testing.T) {
	tele_bot.SetTestRoundTripper(&mockCtrlRoundTripper{})
	defer tele_bot.SetTestRoundTripper(nil)

	t.Setenv("TR_BURST_LIMIT", "")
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
    burst_limit: ${TR_BURST_LIMIT:-60}
    tls_enabled: ${TR_TLS_ENABLED:-false}
    tls_mode: ${TR_TLS_MODE:-auto}
`, port))

	var cap models.TeleRemoteCap
	if err := cfg.Config.GetCapability("tele_remote", &cap); err != nil {
		t.Fatalf("expected GetCapability with YAML string burst_limit to succeed, got: %v", err)
	}
	if cap.BurstLimit != 60 {
		t.Fatalf("expected parsed BurstLimit=60, got %d", cap.BurstLimit)
	}

	ctrl, err := NewController(cfg, &mockCtrlLogger{})
	if err != nil {
		t.Fatalf("expected NewController with Docker-style burst_limit to succeed, got: %v", err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	// Adversarial: malformed non-numeric burst_limit must fail fast on the cold path
	badPort := allocateFreePort(t)
	badCfg := writeTestConfigYAML(t, fmt.Sprintf(`common:
  name: tele-remote
capabilities:
  tele_remote:
    ip: 127.0.0.1
    port: "%d"
    token: "12345:TEST_TOKEN"
    chat_id: "12345678"
    url: "http://mock.telegram.local"
    burst_limit: "not-a-number"
`, badPort))
	if _, err := NewController(badCfg, &mockCtrlLogger{}); err == nil {
		t.Fatal("expected NewController to fail fast on malformed burst_limit string")
	}
}

// -----------------------------------------------------------------------------

func TestNewController_PollingDisabledSkipsTelegramPolling(t *testing.T) {
	tele_bot.SetTestRoundTripper(&mockCtrlRoundTripper{})
	defer tele_bot.SetTestRoundTripper(nil)

	t.Run("PollingDisabledViaStringFalse", func(t *testing.T) {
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
    polling_enabled: "false"
`, port))
		ctrl, err := NewController(cfg, &mockCtrlLogger{})
		if err != nil {
			t.Fatalf("NewController failed: %v", err)
		}
		t.Cleanup(func() { _ = ctrl.Close() })
		if ctrl.PollingEnabled() {
			t.Fatal("expected PollingEnabled() == false when polling_enabled is 'false'")
		}
	})

	t.Run("PollingEnabledExplicitlyAndByDefault", func(t *testing.T) {
		for _, field := range []string{"    polling_enabled: \"true\"\n", ""} {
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
%s`, port, field))
			ctrl, err := NewController(cfg, &mockCtrlLogger{})
			if err != nil {
				t.Fatalf("NewController failed: %v", err)
			}
			t.Cleanup(func() { _ = ctrl.Close() })
			if !ctrl.PollingEnabled() {
				t.Fatalf("expected PollingEnabled() == true for field %q", field)
			}
		}
	})
}
