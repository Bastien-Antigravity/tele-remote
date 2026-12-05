package ui

// =============================================================================
// ESSENTIAL PROCESS:
// Enforces 2-step confirmation workflows and parallel emergency command fan-out
// across all currently connected gRPC microservice publishers.
// Failure Policy: Bounded 10s broadcast timeout + partial failure summary report.
//
// DATA FLOW:
// 1. RequestEmergencyConfirmation records a 60s models.PendingConfirmation per ConversationKey.
// 2. Operator confirms or cancels via dedicated Reply Keyboard buttons.
// 3. executeEmergencyBroadcast snaps active Publishers under RLock and dispatches concurrently.
//
// KEY PARAMETERS:
// - emergencyConfirmTTL: 60s expiration deadline for critical command confirmation.
// - emergencyTimeout: 10s bounded timeout per emergency gRPC broadcast batch.
// =============================================================================

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Bastien-Antigravity/tele-remote/src/interfaces"
	"github.com/Bastien-Antigravity/tele-remote/src/models"
	tele_bot "github.com/Bastien-Antigravity/tele-remote/src/telegram/bot"

	tb "gopkg.in/telebot.v3"
)

// -----------------------------------------------------------------------------

const (
	emergencyConfirmTTL = 60 * time.Second
	emergencyTimeout    = 10 * time.Second
)

// -----------------------------------------------------------------------------

type broadcastTarget struct {
	clientID string
	name     string
	pub      interfaces.Publisher
}

// -----------------------------------------------------------------------------

// RequestEmergencyConfirmation initiates a 2-step confirmation workflow for CmdPowerOff.
func RequestEmergencyConfirmation(bot *tele_bot.Bot, c tb.Context, cmdType int32) error {
	convKey := tele_bot.GetConvKey(c)

	var confirmLabel, promptText string
	switch cmdType {
	case models.CmdPowerOff:
		confirmLabel = models.BtnConfirmPowerOff
		promptText = "⚠️ Are you sure you want to POWER OFF all connected components? Please confirm within 60s."
	default:
		return fmt.Errorf("unsupported emergency command type: %d", cmdType)
	}

	bot.Mu.Lock()
	bot.PendingConfirmations[convKey] = models.PendingConfirmation{
		CommandType: cmdType,
		ExpiresAt:   time.Now().Add(emergencyConfirmTTL),
	}
	bot.Mu.Unlock()

	markup := &tb.ReplyMarkup{ResizeKeyboard: true}
	markup.Reply(
		markup.Row(markup.Text(confirmLabel)),
		markup.Row(markup.Text(models.BtnCancel)),
	)

	return bot.Send(c, promptText, markup)
}

// -----------------------------------------------------------------------------

func executeEmergencyBroadcast(bot *tele_bot.Bot, c tb.Context, cmdType int32) error {
	bot.Mu.RLock()
	targets := make([]broadcastTarget, 0, len(bot.Publishers))
	for clientID, pub := range bot.Publishers {
		if pub == nil {
			continue
		}
		name := clientID
		if comp, exists := bot.DynamicMenus[clientID]; exists && comp != nil && comp.Name != "" {
			name = comp.Name
		}
		targets = append(targets, broadcastTarget{
			clientID: clientID,
			name:     name,
			pub:      pub,
		})
	}
	bot.Mu.RUnlock()

	if len(targets) == 0 {
		_ = bot.Send(c, "ℹ️ No components currently connected.")
		return ShowMainMenu(bot, c)
	}

	dispatchCtx, cancel := context.WithTimeout(context.Background(), emergencyTimeout)
	defer cancel()

	var wg sync.WaitGroup
	var mu sync.Mutex
	succeeded := 0
	var failed []string

	for _, t := range targets {
		wg.Add(1)
		go func(target broadcastTarget) {
			defer wg.Done()
			if err := target.pub.PublishCommand(dispatchCtx, cmdType, "", ""); err != nil {
				mu.Lock()
				failed = append(failed, fmt.Sprintf("%s (%v)", target.name, err))
				mu.Unlock()
				return
			}
			mu.Lock()
			succeeded++
			mu.Unlock()
		}(t)
	}
	wg.Wait()
	sort.Strings(failed)

	if len(failed) == 0 {
		_ = bot.Send(c, fmt.Sprintf("🆘 Power-off command delivered to all %d connected components.", succeeded))
	} else {
		_ = bot.Send(c, fmt.Sprintf("⚠️ Power-off delivered to %d/%d components. Failed: %s", succeeded, len(targets), strings.Join(failed, ", ")))
	}

	return ShowMainMenu(bot, c)
}
