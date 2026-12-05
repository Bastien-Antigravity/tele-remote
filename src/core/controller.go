package core

// =============================================================================
// ESSENTIAL PROCESS:
// Core orchestration controller for Tele-Remote, managing cold-path capability
// decryption, Option A X.509 TLS/mTLS gRPC binding, Telegram Bot initialization,
// live security/rate-limit hot-reloads, and graceful lifecycle orchestration.
// Failure Policy: Fail-Fast error return on cold boot config/decrypt/bind errors;
// retain previous active security policy + ERROR on invalid live config updates.
//
// DATA FLOW:
// 1. NewController extracts TeleRemoteCap, decrypts secrets, mounts Telebot routes, and binds GrpcSubscriber.
// 2. handleLiveConfUpdate validates and applies live TLS/AuthToken/BurstLimit updates atomically.
// 3. RegisterLifecycle hooks gRPC_Subscriber and Telegram_Bot shutdown into microservice-toolbox lifecycle.Manager.
// 4. Start binds subscriber callbacks (OnTelemetry, OnRegistration, OnDisconnect) and runs ingress/bot workers.
//
// KEY PARAMETERS:
// - appConfig: Validated AppConfig carrying tele_remote capability, secrets, and local TLS settings.
// - grpcAddr / bindPort / botURL: Resolved network endpoints exposed to Spec publication.
// =============================================================================

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/Bastien-Antigravity/tele-remote/src/contracts"
	tele_interfaces "github.com/Bastien-Antigravity/tele-remote/src/interfaces"
	"github.com/Bastien-Antigravity/tele-remote/src/models"
	"github.com/Bastien-Antigravity/tele-remote/src/subscribers"
	tele_bot "github.com/Bastien-Antigravity/tele-remote/src/telegram/bot"
	"github.com/Bastien-Antigravity/tele-remote/src/telegram/routes"
	"github.com/Bastien-Antigravity/tele-remote/src/telegram/ui"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	toolbox_lifecycle "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/lifecycle"
	toolbox_network "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/network"
	toolbox_spec "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/spec"
	unilog_ifaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
)

// -----------------------------------------------------------------------------

// Controller orchestrates Tele-Remote's bot gateway, gRPC subscriber, and live reload lifecycle.
type Controller struct {
	appConfig       *toolbox_config.AppConfig
	log             unilog_ifaces.Logger
	bot             *tele_bot.Bot
	grpcSub         *subscribers.GrpcSubscriber
	grpcAddr        string
	botURL          string
	bindPort        int
	initialMenuPush sync.Once
}

// -----------------------------------------------------------------------------

func decryptOptionalSecret(appConfig *toolbox_config.AppConfig, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	return appConfig.DecryptSecret(trimmed)
}

// -----------------------------------------------------------------------------

func buildTLSPolicy(appConfig *toolbox_config.AppConfig, tr models.TeleRemoteCap) toolbox_network.TLSPolicy {
	return toolbox_network.TLSPolicy{
		Enabled:  models.ParseCapBool(tr.TLSEnabled),
		Mode:     strings.TrimSpace(tr.TLSMode),
		LocalTLS: appConfig.GetLocalTLSConfig("tele_remote"),
	}
}

// -----------------------------------------------------------------------------

// NewController validates capabilities, decrypts secrets, binds gRPC security synchronously,
// and wires Telegram bot routes on the cold path.
func NewController(appConfig *toolbox_config.AppConfig, log unilog_ifaces.Logger) (*Controller, error) {
	if appConfig == nil || appConfig.Config == nil {
		return nil, errors.New("appConfig is required to initialize Tele-Remote controller")
	}
	if log == nil {
		return nil, errors.New("logger is required to initialize Tele-Remote controller")
	}

	var tr models.TeleRemoteCap
	if err := appConfig.Config.GetCapability("tele_remote", &tr); err != nil {
		return nil, fmt.Errorf("tele_remote capability missing: %w", err)
	}

	rawToken := strings.TrimSpace(tr.Token)
	rawChatID := strings.TrimSpace(tr.ChatID)
	rawAllowedUsers := strings.TrimSpace(tr.AllowedUsers)
	botURL := strings.TrimRight(strings.TrimSpace(tr.URL), "/")

	token, err := appConfig.DecryptSecret(rawToken)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt Tele-Remote token: %w", err)
	}
	chatID, err := appConfig.DecryptSecret(rawChatID)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt Tele-Remote chat_id: %w", err)
	}
	authToken, err := decryptOptionalSecret(appConfig, tr.AuthToken)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt Tele-Remote auth_token: %w", err)
	}

	var decryptedAllowedUsers []string
	if rawAllowedUsers != "" {
		tokens := strings.FieldsFunc(rawAllowedUsers, func(r rune) bool {
			return r == ',' || r == ';'
		})
		for _, tok := range tokens {
			t := strings.TrimSpace(tok)
			if t == "" {
				continue
			}
			dec, decErr := appConfig.DecryptSecret(t)
			if decErr != nil {
				log.Warning("Failed to decrypt allowed user token '%s': %v (skipping)", t, decErr)
				continue
			}
			decryptedAllowedUsers = append(decryptedAllowedUsers, dec)
		}
	}
	resolvedAllowedUsers := strings.Join(decryptedAllowedUsers, ",")

	if token == "" {
		return nil, errors.New("tele_remote token is missing or empty")
	}
	if chatID == "" {
		return nil, errors.New("tele_remote chat_id is missing or empty")
	}
	if botURL == "" {
		return nil, errors.New("tele_remote url is missing or empty")
	}

	grpcAddr, err := appConfig.GetListenAddr("tele_remote")
	if err != nil {
		return nil, fmt.Errorf("failed to resolve bind address for tele_remote: %w", err)
	}
	bindIP, bindPortStr, err := net.SplitHostPort(grpcAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to parse bind address '%s': %w", grpcAddr, err)
	}
	var bindPort int
	if _, err := fmt.Sscanf(bindPortStr, "%d", &bindPort); err != nil {
		return nil, fmt.Errorf("invalid bind port '%s': %w", bindPortStr, err)
	}

	bot, err := tele_bot.NewBot(token, botURL, chatID, log, resolvedAllowedUsers)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Bot: %w", err)
	}
	if tr.BurstLimit > 0 {
		bot.SetBurstLimit(tr.BurstLimit)
	}

	routes.SetupRoutes(bot)

	grpcSub := subscribers.NewGrpcSubscriber(log, bindIP, bindPort)
	initialPolicy := buildTLSPolicy(appConfig, tr)
	if secErr := grpcSub.ConfigureSecurity(initialPolicy, authToken); secErr != nil {
		_ = bot.Stop()
		return nil, fmt.Errorf("failed to initialize Tele-Remote gRPC TLS security: %w", secErr)
	}
	if bindErr := grpcSub.Bind(); bindErr != nil {
		_ = bot.Stop()
		return nil, fmt.Errorf("failed to bind Tele-Remote gRPC listener on %s: %w", grpcAddr, bindErr)
	}

	ctrl := &Controller{
		appConfig: appConfig,
		log:       log,
		bot:       bot,
		grpcSub:   grpcSub,
		grpcAddr:  grpcAddr,
		botURL:    botURL,
		bindPort:  bindPort,
	}

	appConfig.OnLiveConfUpdate(ctrl.handleLiveConfUpdate)
	return ctrl, nil
}

// -----------------------------------------------------------------------------

func (c *Controller) handleLiveConfUpdate(_ map[string]interface{}) {
	var updatedTr models.TeleRemoteCap
	if capErr := c.appConfig.Config.GetCapability("tele_remote", &updatedTr); capErr != nil {
		c.log.Warning("Live config update: failed to reload tele_remote capability: %v", capErr)
		return
	}

	updatedAuthToken, decErr := decryptOptionalSecret(c.appConfig, updatedTr.AuthToken)
	if decErr != nil {
		c.log.Warning("Live config update: failed to decrypt tele_remote auth_token: %v", decErr)
		return
	}

	updatedPolicy := buildTLSPolicy(c.appConfig, updatedTr)
	if updErr := c.grpcSub.UpdateRuntimeSecurity(updatedPolicy, updatedAuthToken); updErr != nil {
		c.log.Error("Live TLS security reload rejected (retaining previous policy): %v", updErr)
		return
	}

	if updatedTr.BurstLimit > 0 {
		c.bot.SetBurstLimit(updatedTr.BurstLimit)
	}

	c.log.Info("Live config update applied to gRPC subscriber (tls_enabled=%v, tls_mode=%s, verify_client=%v)",
		updatedPolicy.Enabled, updatedPolicy.Mode, updatedPolicy.LocalTLS.ShouldVerifyClient())
}

// -----------------------------------------------------------------------------

// GRPCAddr returns the resolved gRPC listen address (host:port).
func (c *Controller) GRPCAddr() string {
	return c.grpcAddr
}

// -----------------------------------------------------------------------------

// BotURL returns the configured Telegram Bot API endpoint URL.
func (c *Controller) BotURL() string {
	return c.botURL
}

// -----------------------------------------------------------------------------

// BindPort returns the bound gRPC subscriber TCP port.
func (c *Controller) BindPort() int {
	return c.bindPort
}

// -----------------------------------------------------------------------------

// Contracts returns Tele-Remote's ExchangeContract metadata for ServiceSpec registration.
func (c *Controller) Contracts() []toolbox_spec.ExchangeContract {
	return contracts.BuildExchangeContracts(c.grpcAddr, c.botURL, c.bindPort)
}

// -----------------------------------------------------------------------------

// RegisterLifecycle hooks gRPC subscriber and Telegram bot teardown into the lifecycle manager.
func (c *Controller) RegisterLifecycle(lm *toolbox_lifecycle.Manager) {
	lm.Register("gRPC_Subscriber", c.grpcSub.Close)
	lm.Register("Telegram_Bot", c.bot.Stop)
}

// -----------------------------------------------------------------------------

// Start launches the gRPC subscriber serve loop and Telegram bot polling goroutines.
func (c *Controller) Start(ctx context.Context, cancel context.CancelFunc) {
	botCallbacks := tele_interfaces.SubscriberCallbacks{
		OnTelemetry: c.bot.OnTelemetry,
		OnRegistration: func(clientID, componentName, menuJSON string, pub tele_interfaces.Publisher) {
			ui.OnComponentConnected(c.bot, clientID, componentName, menuJSON, pub)
			c.initialMenuPush.Do(func() {
				time.AfterFunc(2500*time.Millisecond, func() {
					if ctx.Err() == nil {
						ui.PushMainMenuToAdmins(c.bot)
					}
				})
			})
		},
		OnDisconnect: c.bot.OnDisconnect,
	}

	go func() {
		if err := c.grpcSub.StartListen(ctx, botCallbacks); err != nil && ctx.Err() == nil {
			c.log.Error("gRPC Subscriber serve loop terminated with error: %v", err)
			cancel()
		}
	}()

	go c.bot.Start(ctx)
}
