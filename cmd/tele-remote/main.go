package main

// =============================================================================
// ESSENTIAL PROCESS:
// Minimal cold-path entrypoint for Tele-Remote: bootstraps AppConfig and logger,
// constructs the core Controller, publishes ServiceSpec contracts, starts ingress/bot
// workers, and awaits coordinated graceful shutdown.
// Failure Policy: Fail-Fast with CRITICAL log and os.Exit(1) on initialization error.
//
// DATA FLOW:
// 1. BootstrapService loads AppConfig (version via GetVersion) and universal logger.
// 2. core.NewController decrypts secrets, binds gRPC TLS listener, and mounts bot routes.
// 3. toolbox_spec.PublishWithLifecycle registers Tele-Remote contracts with web-interface.
// 4. Controller.Start runs background gRPC and Telegram loops until lifecycle.Manager exits.
//
// KEY PARAMETERS:
// - appConfig.GetVersion(): Canonical service version resolved strictly from VERSION.txt.
// - ctrl: core.Controller encapsulating Telegram bot, gRPC subscriber, and hot-reload hooks.
// =============================================================================

import (
	"context"
	"fmt"
	"os"

	"github.com/Bastien-Antigravity/tele-remote/src/core"

	toolbox_bootstrap "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/bootstrap"
	toolbox_lifecycle "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/lifecycle"
	toolbox_spec "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/spec"
)

// -----------------------------------------------------------------------------

func main() {
	appConfig, log := toolbox_bootstrap.BootstrapService("tele-remote")
	defer log.Close()

	version := appConfig.GetVersion()
	log.Info("Tele-Remote (version %s) starting with profile: %s", version, appConfig.Profile)

	ctrl, err := core.NewController(appConfig, log)
	if err != nil {
		log.Critical("Failed to initialize Tele-Remote controller: %v", err)
		os.Exit(1)
	}

	lm := toolbox_lifecycle.NewManagerWithLogger(log)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ctrl.RegisterLifecycle(lm)

	if err := toolbox_spec.PublishWithLifecycle(appConfig, log, lm, "tele_remote", toolbox_spec.ServiceSpec{
		Name:        "Tele Remote",
		Tag:         "tele-remote",
		URL:         toolbox_spec.ResolveMFEURL(appConfig, fmt.Sprintf("http://%s", ctrl.GRPCAddr())),
		NavTitle:    "Tele Remote",
		Layer:       "L1",
		Category:    "Base Fleet",
		Priority:    40,
		Icon:        "fa-paper-plane",
		Description: "Bidirectional Telegram bridge connecting distributed microservices and worker daemons to interactive bot menus.",
		Protocol:    "gRPC Stream",
		Framing:     fmt.Sprintf("Port %d gRPC Stream", ctrl.BindPort()),
		DocLink:     "obsidian-brain/06-Microservices/Tele-Remote-Hub.md",
		Contracts:   ctrl.Contracts(),
	}); err != nil {
		log.Critical("Failed to publish Tele-Remote ServiceSpec: %v", err)
		_ = ctrl.Close()
		os.Exit(1)
	}

	ctrl.Start(ctx, cancel)

	log.Info("Service is ready and listening for commands on %s", ctrl.GRPCAddr())
	lm.Wait(ctx)

	log.Info("Tele-Remote shutdown complete")
}
