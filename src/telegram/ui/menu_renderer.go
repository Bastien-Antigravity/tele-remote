package ui

// =============================================================================
// ESSENTIAL PROCESS:
// Resolves hierarchical CommandMenu paths, renders Reply Keyboards for Telebot,
// sorts top-level component buttons by OpenMFE priority order, and pushes initial menus.
//
// DATA FLOW:
// 1. BuildMainMenuMarkup reads active DynamicMenus and sorts components deterministically.
// 2. RenderMenu constructs vertical row keyboards plus contextual Back/Refresh/Main footer buttons.
// 3. PushMainMenuToAdmins proactively dispatches top-level ReplyKeyboards to configured BroadcastIDs.
//
// KEY PARAMETERS:
// - bot: Initialized tele_bot.Bot instance holding registered DynamicMenus and UserStates.
// - convKey: Scoped models.ConversationKey{ChatID, UserID} used to resolve current submenu path.
// =============================================================================

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Bastien-Antigravity/tele-remote/src/models"
	tele_bot "github.com/Bastien-Antigravity/tele-remote/src/telegram/bot"

	tb "gopkg.in/telebot.v3"
)

// -----------------------------------------------------------------------------

func clonePath(path []string) []string {
	if len(path) == 0 {
		return []string{}
	}
	cp := make([]string, len(path))
	copy(cp, path)
	return cp
}

// -----------------------------------------------------------------------------

func getMenuByPath(root *models.CommandMenu, path []string) *models.CommandMenu {
	if root == nil {
		return nil
	}
	current := root
	for _, step := range path {
		var next *models.CommandMenu
		for _, row := range current.Rows {
			for _, b := range row.Buttons {
				if b.Label == step && b.NextMenu != nil {
					next = b.NextMenu
					break
				}
			}
			if next != nil {
				break
			}
		}
		if next == nil {
			return nil
		}
		current = next
	}
	return current
}

// -----------------------------------------------------------------------------

func renderResolvedMenu(bot *tele_bot.Bot, c tb.Context, convKey models.ConversationKey, root *models.CommandMenu, path []string) error {
	target := getMenuByPath(root, path)
	if target == nil {
		bot.Mu.Lock()
		bot.UserPaths[convKey] = []string{}
		bot.Mu.Unlock()
		target = root
	}
	if target == nil {
		return ShowMainMenu(bot, c)
	}
	return RenderMenu(bot, c, target)
}

// -----------------------------------------------------------------------------

func findButtonInMenu(m *models.CommandMenu, label string) *models.CommandButton {
	if m == nil {
		return nil
	}
	for _, row := range m.Rows {
		for i := range row.Buttons {
			if row.Buttons[i].Label == label {
				btnCopy := row.Buttons[i]
				return &btnCopy
			}
		}
	}
	return nil
}

// -----------------------------------------------------------------------------

// RenderMenu builds and displays a CommandMenu as a Reply Keyboard.
func RenderMenu(bot *tele_bot.Bot, c tb.Context, m *models.CommandMenu) error {
	if m == nil {
		return bot.Send(c, "❌ Menu data unavailable. Please return to the main menu.")
	}

	convKey := tele_bot.GetConvKey(c)
	menuMarkup := &tb.ReplyMarkup{ResizeKeyboard: true}
	var finalRows []tb.Row

	// Create ONE button per row (vertical stack)
	for _, row := range m.Rows {
		for _, b := range row.Buttons {
			finalRows = append(finalRows, menuMarkup.Row(menuMarkup.Text(b.Label)))
		}
	}

	// Calculate Dynamic Back Label
	backLabel := "🔙 back"
	bot.Mu.RLock()
	if clientID, ok := bot.UserStates[convKey]; ok {
		if comp, exists := bot.DynamicMenus[clientID]; exists && comp != nil && comp.Name != "" {
			backLabel = fmt.Sprintf("🔙 %s", comp.Name)
		}
	}
	bot.Mu.RUnlock()

	// Add Navigation Footer (grouped horizontally on ONE line)
	finalRows = append(finalRows, menuMarkup.Row(
		menuMarkup.Text(backLabel),
		menuMarkup.Text("🔄 refresh"),
		menuMarkup.Text("📱 main menu"),
	))

	menuMarkup.Reply(finalRows...)
	return bot.Send(c, fmt.Sprintf("📍 %s", m.Title), menuMarkup)
}

// -----------------------------------------------------------------------------

// BuildMainMenuMarkup constructs the sorted top-level ReplyKeyboard markup for all registered components.
func BuildMainMenuMarkup(bot *tele_bot.Bot) (*tb.ReplyMarkup, int) {
	menuStart := &tb.ReplyMarkup{ResizeKeyboard: true}
	var finalRows []tb.Row

	// A. Microservices (stacked vertically in OpenMFE priority order with deterministic tie-breaking)
	bot.Mu.RLock()
	menus := make([]*models.ComponentMenu, 0, len(bot.DynamicMenus))
	for _, m := range bot.DynamicMenus {
		if m != nil {
			menus = append(menus, m)
		}
	}
	bot.Mu.RUnlock()

	sort.SliceStable(menus, func(i, j int) bool {
		pi := menus[i].Priority
		if pi <= 0 {
			pi = 100
		}
		pj := menus[j].Priority
		if pj <= 0 {
			pj = 100
		}
		if pi != pj {
			return pi < pj
		}
		nameI := strings.ToLower(strings.TrimSpace(menus[i].Name))
		nameJ := strings.ToLower(strings.TrimSpace(menus[j].Name))
		if nameI != nameJ {
			return nameI < nameJ
		}
		if !menus[i].RegisteredAt.Equal(menus[j].RegisteredAt) {
			return menus[i].RegisteredAt.Before(menus[j].RegisteredAt)
		}
		return menus[i].ClientID < menus[j].ClientID
	})

	for _, m := range menus {
		icon := "📂 "
		if strings.Contains(m.Name, "Config") {
			icon = "⚙️ "
		}
		finalRows = append(finalRows, menuStart.Row(menuStart.Text(fmt.Sprintf("%s%s", icon, m.Name))))
	}

	// B. Emergency Controls + refresh (grouped horizontally on ONE line)
	finalRows = append(finalRows, menuStart.Row(
		menuStart.Text(models.BtnPowerOff),
		menuStart.Text("🔄 refresh"),
	))

	menuStart.Reply(finalRows...)
	return menuStart, len(menus)
}

// -----------------------------------------------------------------------------

// PushMainMenuToAdmins proactively pushes the top-level ReplyKeyboard to all configured human admin chats.
func PushMainMenuToAdmins(bot *tele_bot.Bot) {
	if bot == nil || bot.B == nil || bot.Cfg == nil || len(bot.Cfg.BroadcastIDs) == 0 {
		return
	}
	markup, count := BuildMainMenuMarkup(bot)
	caption := fmt.Sprintf("🟢 Antigravity Remote ready (%d services connected).", count)
	for _, id := range bot.Cfg.BroadcastIDs {
		chat := &tb.Chat{ID: id}
		if _, err := bot.B.Send(chat, caption, markup); err != nil {
			bot.Log.Warning("UI : Failed to push main menu keyboard to chat %s: %s", tele_bot.MaskChatID(id), bot.RedactErr(err))
		}
	}
}

// -----------------------------------------------------------------------------

// ShowMainMenu displays the dynamic top-level menu.
func ShowMainMenu(bot *tele_bot.Bot, c tb.Context) error {
	menuStart, _ := BuildMainMenuMarkup(bot)
	return bot.Send(c, "Welcome to Antigravity Remote.", menuStart)
}
