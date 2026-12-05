package ui

// =============================================================================
// ESSENTIAL PROCESS:
// Handles operator Reply Keyboard conversation routing, scoped pending-input state
// machine transitions, revision checks, and gRPC command dispatch per ConversationKey.
// Failure Policy: Bounded 3s interactive dispatch timeout; Expire stale prompts + ERROR reply on disconnect.
//
// DATA FLOW:
// 1. HandleDynamicText resolves emergency triggers, cancellations, confirmations, and PendingInputs.
// 2. Navigation tokens ("main menu", "back", "refresh", component entry) update UserStates/UserPaths.
// 3. Leaf button presses execute directly or arm a 5-minute PendingInput prompt bound to clientID + MenuRevision.
//
// KEY PARAMETERS:
// - pendingInputTTL: 5-minute TTL for interactive text input prompts.
// - interactiveTimeout: 3s bounded timeout per single-component PublishCommand/RequestRefresh RPC.
// =============================================================================

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Bastien-Antigravity/tele-remote/src/models"
	tele_bot "github.com/Bastien-Antigravity/tele-remote/src/telegram/bot"

	tb "gopkg.in/telebot.v3"
)

// -----------------------------------------------------------------------------

const (
	pendingInputTTL    = 5 * time.Minute
	interactiveTimeout = 3 * time.Second
)

// -----------------------------------------------------------------------------

func executeButtonAction(bot *tele_bot.Bot, c tb.Context, convKey models.ConversationKey, clientID string, currentPath []string, btn *models.CommandButton) error {
	bot.Mu.RLock()
	pub, ok := bot.Publishers[clientID]
	var compRev uint64
	if comp, exists := bot.DynamicMenus[clientID]; exists && comp != nil {
		compRev = comp.Revision
	}
	bot.Mu.RUnlock()

	if !ok || pub == nil {
		return bot.Send(c, "❌ Component disconnected.")
	}

	if btn.InputPrompt != "" {
		bot.Mu.Lock()
		bot.PendingInputs[convKey] = models.PendingInput{
			ClientID:     clientID,
			MenuRevision: compRev,
			Button:       *btn,
			Path:         clonePath(currentPath),
			ExpiresAt:    time.Now().Add(pendingInputTTL),
		}
		bot.Mu.Unlock()
		return bot.Send(c, btn.InputPrompt, &tb.ReplyMarkup{RemoveKeyboard: true})
	}

	bot.Log.Info("UI : Executing component command (client=%s, type=%d, label=%s)", clientID, btn.CommandType, btn.Label)

	dispatchCtx, cancel := context.WithTimeout(context.Background(), interactiveTimeout)
	defer cancel()

	if err := pub.PublishCommand(dispatchCtx, btn.CommandType, btn.Payload, ""); err != nil {
		return bot.Send(c, fmt.Sprintf("⚠️ Failed to send command: %v", err))
	}

	err := bot.Send(c, fmt.Sprintf("✅ Sent: %s", btn.Label))
	_ = pub.RequestRefresh(dispatchCtx)
	return err
}

// -----------------------------------------------------------------------------

// HandleDynamicText routes text messages from Reply buttons and user prompts back to actions.
func HandleDynamicText(bot *tele_bot.Bot, c tb.Context) error {
	text := c.Text()
	convKey := tele_bot.GetConvKey(c)
	now := time.Now()

	// 0a. Emergency command triggers via text fallback (if routed through OnText)
	if text == models.BtnPowerOff {
		return RequestEmergencyConfirmation(bot, c, models.CmdPowerOff)
	}

	// 0b. Handle 2-Step Emergency Confirmation buttons & cancellation
	if text == models.BtnCancel {
		bot.Mu.Lock()
		_, hadConfirm := bot.PendingConfirmations[convKey]
		delete(bot.PendingConfirmations, convKey)
		delete(bot.PendingInputs, convKey)
		bot.Mu.Unlock()
		if hadConfirm {
			_ = bot.Send(c, "❌ Emergency command cancelled.")
		}
		return ShowMainMenu(bot, c)
	}

	if text == models.BtnConfirmPowerOff {
		expectedCmd := models.CmdPowerOff

		bot.Mu.Lock()
		pendingConf, hasConf := bot.PendingConfirmations[convKey]
		if hasConf {
			delete(bot.PendingConfirmations, convKey)
		}
		bot.Mu.Unlock()

		if !hasConf || pendingConf.CommandType != expectedCmd {
			_ = bot.Send(c, "⚠️ No matching pending confirmation found.")
			return ShowMainMenu(bot, c)
		}
		if now.After(pendingConf.ExpiresAt) {
			_ = bot.Send(c, "⏰ Confirmation expired. Command aborted.")
			return ShowMainMenu(bot, c)
		}

		return executeEmergencyBroadcast(bot, c, expectedCmd)
	}

	// 0c. Atomically clear unconfirmed PendingConfirmation, evict expired entries, and check/extract PendingInput
	bot.Mu.Lock()
	delete(bot.PendingConfirmations, convKey)
	for k, pc := range bot.PendingConfirmations {
		if !pc.ExpiresAt.IsZero() && now.After(pc.ExpiresAt) {
			delete(bot.PendingConfirmations, k)
		}
	}
	pending, hasPending := bot.PendingInputs[convKey]
	if hasPending {
		delete(bot.PendingInputs, convKey)
	}
	for k, pi := range bot.PendingInputs {
		if !pi.ExpiresAt.IsZero() && now.After(pi.ExpiresAt) {
			delete(bot.PendingInputs, k)
		}
	}
	bot.Mu.Unlock()

	if hasPending {
		if !pending.ExpiresAt.IsZero() && now.After(pending.ExpiresAt) {
			_ = bot.Send(c, "⏰ Input prompt expired. Please select the action again.")
			return ShowMainMenu(bot, c)
		}

		bot.Mu.RLock()
		pub := bot.Publishers[pending.ClientID]
		comp := bot.DynamicMenus[pending.ClientID]
		bot.Mu.RUnlock()

		if comp != nil && pending.MenuRevision != 0 && comp.Revision != pending.MenuRevision {
			_ = bot.Send(c, "⚠️ Component menu was updated; please select the action again.")
			return ShowMainMenu(bot, c)
		}

		if pub != nil {
			dispatchCtx, cancel := context.WithTimeout(context.Background(), interactiveTimeout)
			defer cancel()

			if err := pub.PublishCommand(dispatchCtx, pending.Button.CommandType, pending.Button.Payload, text); err != nil {
				return bot.Send(c, fmt.Sprintf("⚠️ Failed to send input: %v", err))
			}
			_ = pub.RequestRefresh(dispatchCtx)

			if comp != nil {
				return renderResolvedMenu(bot, c, convKey, comp.Root, pending.Path)
			}
			return ShowMainMenu(bot, c)
		}
		return bot.Send(c, "❌ Error: Service disconnected.")
	}

	// 1. Navigation: Main Menu
	if text == "📱 main menu" {
		bot.Mu.Lock()
		delete(bot.UserStates, convKey)
		delete(bot.UserPaths, convKey)
		bot.Mu.Unlock()
		return ShowMainMenu(bot, c)
	}

	// 2. Navigation: Back
	if strings.HasPrefix(text, "🔙 ") {
		bot.Mu.Lock()
		path := bot.UserPaths[convKey]
		if len(path) > 0 {
			newPath := clonePath(path[:len(path)-1])
			bot.UserPaths[convKey] = newPath
			clientID := bot.UserStates[convKey]
			comp := bot.DynamicMenus[clientID]
			bot.Mu.Unlock()

			if comp != nil {
				return renderResolvedMenu(bot, c, convKey, comp.Root, newPath)
			}
		} else {
			delete(bot.UserStates, convKey)
			delete(bot.UserPaths, convKey)
			bot.Mu.Unlock()
		}
		return ShowMainMenu(bot, c)
	}

	// 3. Navigation: Manual Refresh (no blocking time.Sleep)
	if text == "🔄 refresh" {
		bot.Mu.RLock()
		clientID, inComp := bot.UserStates[convKey]
		path := clonePath(bot.UserPaths[convKey])
		pub := bot.Publishers[clientID]
		updatedComp := bot.DynamicMenus[clientID]
		bot.Mu.RUnlock()

		if inComp && pub != nil {
			dispatchCtx, cancel := context.WithTimeout(context.Background(), interactiveTimeout)
			defer cancel()
			_ = pub.RequestRefresh(dispatchCtx)

			if updatedComp != nil {
				return renderResolvedMenu(bot, c, convKey, updatedComp.Root, path)
			}
		}
		return ShowMainMenu(bot, c)
	}

	// 4. Navigation: Entry Points (Microservices)
	if strings.HasPrefix(text, "📂 ") || strings.HasPrefix(text, "⚙️ ") {
		parts := strings.SplitN(text, " ", 2)
		if len(parts) < 2 {
			return nil
		}
		compName := parts[1]

		bot.Mu.RLock()
		var found *models.ComponentMenu
		var targetID string
		for id, m := range bot.DynamicMenus {
			if m.Name == compName {
				found = m
				targetID = id
				break
			}
		}
		bot.Mu.RUnlock()

		if found != nil {
			bot.Mu.Lock()
			bot.UserStates[convKey] = targetID
			bot.UserPaths[convKey] = []string{}
			bot.Mu.Unlock()
			return RenderMenu(bot, c, found.Root)
		}
	}

	// 5. Navigation & Direct Action Dispatch: In-Menu Buttons
	bot.Mu.RLock()
	clientID, inComp := bot.UserStates[convKey]
	path := clonePath(bot.UserPaths[convKey])
	comp, ok := bot.DynamicMenus[clientID]
	bot.Mu.RUnlock()

	if inComp && ok && comp != nil {
		currentMenu := getMenuByPath(comp.Root, path)
		if currentMenu == nil {
			return renderResolvedMenu(bot, c, convKey, comp.Root, path)
		}
		btn := findButtonInMenu(currentMenu, text)
		if btn != nil {
			if btn.NextMenu != nil {
				newPath := append(clonePath(path), text)
				nextMenu := getMenuByPath(comp.Root, newPath)
				if nextMenu == nil {
					return renderResolvedMenu(bot, c, convKey, comp.Root, newPath)
				}
				bot.Mu.Lock()
				bot.UserPaths[convKey] = newPath
				bot.Mu.Unlock()

				return RenderMenu(bot, c, nextMenu)
			}

			return executeButtonAction(bot, c, convKey, clientID, path, btn)
		}
	}

	// 6. Fallback: If a user clicks a stale ReplyKeyboard button after a tele-remote restart
	// (when in-memory UserStates is empty) or sends unrecognized text, re-render Main Menu.
	return ShowMainMenu(bot, c)
}
