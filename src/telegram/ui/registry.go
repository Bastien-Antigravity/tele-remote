package ui

// =============================================================================
// ESSENTIAL PROCESS:
// Handles atomic dynamic menu registration, JSON tree parsing, priority ordering,
// and safe session migration when microservices connect or refresh menus over gRPC.
// Failure Policy: Reject + ERROR on malformed/oversized menu JSON while preserving any active session.
//
// DATA FLOW:
// 1. OnComponentConnected validates payload size (max 64KB) and recursion depth (max 8).
// 2. JSON parses and sorts rows/buttons outside locks into a fresh CommandMenu tree.
// 3. Acquires bot.Mu.Lock() only for atomic session swap and stale state migration.
//
// KEY PARAMETERS:
// - maxMenuJSONBytes: Hard ceiling (65536 bytes) enforced prior to JSON unmarshaling.
// - maxMenuDepth: Maximum nested submenu depth (8 levels).
// - menuJSON: Raw JSON array or priority envelope defining a component's interactive menu tree.
// =============================================================================

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Bastien-Antigravity/tele-remote/src/interfaces"
	"github.com/Bastien-Antigravity/tele-remote/src/models"
	tele_bot "github.com/Bastien-Antigravity/tele-remote/src/telegram/bot"
)

// -----------------------------------------------------------------------------

const (
	maxMenuJSONBytes = 65536
	maxMenuDepth     = 8
)

// -----------------------------------------------------------------------------

func defaultComponentPriority(name string) int {
	n := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(n, "web"):
		return 5
	case strings.Contains(n, "squad"):
		return 10
	case strings.Contains(n, "watchdog"):
		return 15
	case strings.Contains(n, "config"):
		return 20
	case strings.Contains(n, "log"):
		return 30
	case strings.Contains(n, "notif"):
		return 35
	case strings.Contains(n, "tele"):
		return 40
	case strings.Contains(n, "rag"):
		return 45
	default:
		return 100
	}
}

// -----------------------------------------------------------------------------

func extractNumericOrder(data map[string]interface{}) int {
	if data == nil {
		return 0
	}
	for _, key := range []string{"priority", "order", "id"} {
		raw, exists := data[key]
		if !exists || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			if int(v) > 0 {
				return int(v)
			}
		case int:
			if v > 0 {
				return v
			}
		case string:
			if parsed, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && parsed > 0 {
				return parsed
			}
		}
	}
	return 0
}

// -----------------------------------------------------------------------------

func normalizeOrder(order int) int {
	if order <= 0 {
		return 1000
	}
	return order
}

// -----------------------------------------------------------------------------

func sortByOrder[T any](items []T, getOrder func(T) int) {
	hasOrder := false
	for _, item := range items {
		if getOrder(item) > 0 {
			hasOrder = true
			break
		}
	}
	if !hasOrder {
		return
	}
	sort.SliceStable(items, func(i, j int) bool {
		return normalizeOrder(getOrder(items[i])) < normalizeOrder(getOrder(items[j]))
	})
}

// -----------------------------------------------------------------------------

// OnComponentConnected is triggered when a client connects via gRPC.
// It unmarshals and validates menuJSON BEFORE locking bot.Mu so malformed payloads
// never wipe out an existing valid component session.
func OnComponentConnected(bot *tele_bot.Bot, clientID, componentName, menuJSON string, pub interfaces.Publisher) {
	bot.Log.Info("UI : Component connection handshake starting (id=%s, name=%s)", clientID, componentName)
	trimmedJSON := strings.TrimSpace(menuJSON)
	if trimmedJSON == "" {
		bot.Log.Warning("UI : Component connected with empty menu (id=%s)", clientID)
		return
	}
	if len(menuJSON) > maxMenuJSONBytes {
		bot.Log.Error("UI : Component menu JSON exceeds maximum allowed size (id=%s, bytes=%d)", clientID, len(menuJSON))
		return
	}

	var rawItems []map[string]interface{}
	var wrapperMap map[string]interface{}

	if trimmedJSON[0] == '{' {
		if objErr := json.Unmarshal([]byte(trimmedJSON), &wrapperMap); objErr != nil {
			bot.Log.Error("UI : Failed to parse component menu JSON object (id=%s, err=%v)", clientID, objErr)
			return
		}
		for _, key := range []string{"rows", "menu", "buttons"} {
			if arr, ok := wrapperMap[key].([]interface{}); ok {
				for _, elem := range arr {
					if itemMap, ok := elem.(map[string]interface{}); ok {
						rawItems = append(rawItems, itemMap)
					}
				}
				break
			}
		}
	} else {
		if err := json.Unmarshal([]byte(trimmedJSON), &rawItems); err != nil {
			bot.Log.Error("UI : Failed to parse component menu JSON array (id=%s, err=%v)", clientID, err)
			return
		}
	}

	compPriority := 0
	if wrapperMap != nil {
		compPriority = extractNumericOrder(wrapperMap)
	}

	startIdx := 0
	if compPriority <= 0 && len(rawItems) > 0 {
		first := rawItems[0]
		labelVal, _ := first["label"].(string)
		btnsVal, hasBtns := first["buttons"].([]interface{})
		menuVal, hasMenu := first["menu"].([]interface{})
		isMetadataOnly := strings.TrimSpace(labelVal) == "" && (!hasBtns || len(btnsVal) == 0) && (!hasMenu || len(menuVal) == 0)

		if rawCP, hasCP := first["component_priority"]; hasCP {
			compPriority = extractNumericOrder(map[string]interface{}{"priority": rawCP})
		}
		if isMetadataOnly {
			if compPriority <= 0 {
				compPriority = extractNumericOrder(first)
			}
			startIdx = 1
		}
	}
	if compPriority <= 0 {
		compPriority = defaultComponentPriority(componentName)
	}

	root := &models.CommandMenu{
		Title: fmt.Sprintf("📦 %s", componentName),
		Rows:  []models.CommandRow{},
	}

	for _, item := range rawItems[startIdx:] {
		row, err := parseMenuRow(item, 0)
		if err != nil {
			bot.Log.Error("UI : Failed to parse component menu tree (id=%s, err=%v)", clientID, err)
			return
		}
		if len(row.Buttons) > 0 {
			root.Rows = append(root.Rows, row)
		}
	}
	sortByOrder(root.Rows, func(r models.CommandRow) int { return r.Order })

	now := time.Now().UTC()
	compMenu := &models.ComponentMenu{
		Name:         componentName,
		ClientID:     clientID,
		Priority:     compPriority,
		RegisteredAt: now,
		Root:         root,
	}

	bot.Mu.Lock()
	nextRev := uint64(1)
	registeredAt := now
	if existing, ok := bot.DynamicMenus[clientID]; ok && existing != nil {
		nextRev = existing.Revision + 1
		if !existing.RegisteredAt.IsZero() {
			registeredAt = existing.RegisteredAt
		}
	}

	// Clean up old sessions with the same name to prevent duplicates
	for id, m := range bot.DynamicMenus {
		if m != nil && m.Name == componentName && id != clientID {
			if m.Revision >= nextRev {
				nextRev = m.Revision + 1
			}
			if registeredAt.Equal(now) && !m.RegisteredAt.IsZero() {
				registeredAt = m.RegisteredAt
			}
			if oldPub, hasOldPub := bot.Publishers[id]; hasOldPub && oldPub != nil && oldPub != pub {
				_ = oldPub.Close()
			}
			delete(bot.DynamicMenus, id)
			delete(bot.Publishers, id)
			// Migrate or clean up user states pointing to the old session ID
			for key, activeID := range bot.UserStates {
				if activeID == id {
					bot.UserStates[key] = clientID
					bot.UserPaths[key] = []string{}
				}
			}
			for key, pending := range bot.PendingInputs {
				if pending.ClientID == id {
					delete(bot.PendingInputs, key)
				}
			}
		}
	}

	// Clean up stale state for the same clientID on re-registration or menu refresh
	for key, pending := range bot.PendingInputs {
		if pending.ClientID == clientID {
			delete(bot.PendingInputs, key)
		}
	}
	for key, activeID := range bot.UserStates {
		if activeID == clientID {
			if getMenuByPath(root, bot.UserPaths[key]) == nil {
				bot.UserPaths[key] = []string{}
			}
		}
	}

	compMenu.Revision = nextRev
	compMenu.RegisteredAt = registeredAt
	bot.Publishers[clientID] = pub
	bot.DynamicMenus[clientID] = compMenu
	bot.Mu.Unlock()

	bot.Log.Logon("UI : Dynamic menu registered (client=%s, rows=%d, revision=%d, priority=%d)", clientID, len(root.Rows), nextRev, compPriority)
}

// -----------------------------------------------------------------------------

func parseMenuRow(data map[string]interface{}, depth int) (models.CommandRow, error) {
	if depth > maxMenuDepth {
		return models.CommandRow{}, fmt.Errorf("menu recursion depth exceeds limit of %d", maxMenuDepth)
	}
	row := models.CommandRow{
		Order:   extractNumericOrder(data),
		Buttons: []models.CommandButton{},
	}
	if btns, ok := data["buttons"].([]interface{}); ok {
		for _, b := range btns {
			if bMap, ok := b.(map[string]interface{}); ok {
				btn, err := parseButton(bMap, depth)
				if err != nil {
					return models.CommandRow{}, err
				}
				row.Buttons = append(row.Buttons, btn)
			}
		}
	} else {
		btn, err := parseButton(data, depth)
		if err != nil {
			return models.CommandRow{}, err
		}
		row.Buttons = append(row.Buttons, btn)
	}
	sortByOrder(row.Buttons, func(b models.CommandButton) int { return b.Order })
	return row, nil
}

// -----------------------------------------------------------------------------

func parseButton(data map[string]interface{}, depth int) (models.CommandButton, error) {
	if depth > maxMenuDepth {
		return models.CommandButton{}, fmt.Errorf("menu recursion depth exceeds limit of %d", maxMenuDepth)
	}
	label, _ := data["label"].(string)
	order := extractNumericOrder(data)

	if sub, ok := data["menu"].([]interface{}); ok {
		subMenu := &models.CommandMenu{Title: label, Rows: []models.CommandRow{}}
		for _, s := range sub {
			if sMap, ok := s.(map[string]interface{}); ok {
				subRow, err := parseMenuRow(sMap, depth+1)
				if err != nil {
					return models.CommandButton{}, err
				}
				if len(subRow.Buttons) > 0 {
					subMenu.Rows = append(subMenu.Rows, subRow)
				}
			}
		}
		sortByOrder(subMenu.Rows, func(r models.CommandRow) int { return r.Order })
		return models.CommandButton{Label: label, Order: order, NextMenu: subMenu}, nil
	}

	cmdType := int32(0)
	if val, ok := data["cmd_type"].(float64); ok {
		cmdType = int32(val)
	}
	payload := ""
	if p, ok := data["payload"].(string); ok {
		payload = p
	}
	inputPrompt := ""
	if ip, ok := data["input_prompt"].(string); ok {
		inputPrompt = ip
	}

	return models.CommandButton{
		Label:       label,
		Order:       order,
		CommandType: cmdType,
		Payload:     payload,
		InputPrompt: inputPrompt,
	}, nil
}
