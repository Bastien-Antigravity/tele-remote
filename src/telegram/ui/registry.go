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
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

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

var buttonLabelWhitespaceReplacer = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")

func hasBinaryControlChars(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return true
		}
	}
	return false
}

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
			rawVal, exists := wrapperMap[key]
			if !exists || rawVal == nil {
				continue
			}
			arr, ok := rawVal.([]interface{})
			if !ok {
				bot.Log.Error("UI : Invalid component menu JSON field '%s': expected array (id=%s)", key, clientID)
				return
			}
			for _, elem := range arr {
				itemMap, ok := elem.(map[string]interface{})
				if !ok || itemMap == nil {
					bot.Log.Error("UI : Invalid component menu JSON row entry in '%s': expected object (id=%s)", key, clientID)
					return
				}
				rawItems = append(rawItems, itemMap)
			}
			break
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
	if compPriority <= 0 && len(rawItems) > 0 && rawItems[0] != nil {
		first := rawItems[0]
		_, hasLabel := first["label"]
		_, hasCmdType := first["cmd_type"]
		_, hasPayload := first["payload"]
		_, hasInputPrompt := first["input_prompt"]
		_, hasBtns := first["buttons"]
		_, hasMenu := first["menu"]

		if rawCP, hasCP := first["component_priority"]; hasCP {
			compPriority = extractNumericOrder(map[string]interface{}{"priority": rawCP})
		}

		metaOrder := extractNumericOrder(first)
		isMetadataOnly := !hasLabel && !hasCmdType && !hasPayload && !hasInputPrompt && !hasBtns && !hasMenu && (compPriority > 0 || metaOrder > 0)
		if isMetadataOnly {
			if compPriority <= 0 {
				compPriority = metaOrder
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
		if item == nil {
			bot.Log.Error("UI : Failed to parse component menu tree (id=%s, err=nil row object)", clientID)
			return
		}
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
	if existingPub, hasExistingPub := bot.Publishers[clientID]; hasExistingPub && existingPub != nil && existingPub != pub {
		_ = existingPub.Close()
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
	if data == nil {
		return models.CommandRow{}, fmt.Errorf("menu row must be a JSON object")
	}
	row := models.CommandRow{
		Order:   extractNumericOrder(data),
		Buttons: []models.CommandButton{},
	}
	if rawBtns, exists := data["buttons"]; exists && rawBtns != nil {
		btns, ok := rawBtns.([]interface{})
		if !ok {
			return models.CommandRow{}, fmt.Errorf("invalid buttons field: expected JSON array")
		}
		for _, b := range btns {
			bMap, ok := b.(map[string]interface{})
			if !ok || bMap == nil {
				return models.CommandRow{}, fmt.Errorf("invalid button definition: expected JSON object")
			}
			btn, err := parseButton(bMap, depth)
			if err != nil {
				return models.CommandRow{}, err
			}
			row.Buttons = append(row.Buttons, btn)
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
	rawLabel, hasLabel := data["label"].(string)
	if !hasLabel {
		return models.CommandButton{}, fmt.Errorf("menu button label must be a non-empty string")
	}
	if hasBinaryControlChars(rawLabel) {
		return models.CommandButton{}, fmt.Errorf("menu button label must not contain control characters")
	}
	label := buttonLabelWhitespaceReplacer.Replace(rawLabel)
	if strings.TrimSpace(label) == "" {
		return models.CommandButton{}, fmt.Errorf("menu button label must be a non-empty string")
	}
	order := extractNumericOrder(data)

	if rawSub, hasSub := data["menu"]; hasSub && rawSub != nil {
		sub, ok := rawSub.([]interface{})
		if !ok {
			return models.CommandButton{}, fmt.Errorf("invalid submenu field for button %q: expected JSON array", label)
		}
		subMenu := &models.CommandMenu{Title: label, Rows: []models.CommandRow{}}
		for _, s := range sub {
			sMap, ok := s.(map[string]interface{})
			if !ok || sMap == nil {
				return models.CommandButton{}, fmt.Errorf("invalid submenu entry for button %q: expected JSON object", label)
			}
			subRow, err := parseMenuRow(sMap, depth+1)
			if err != nil {
				return models.CommandButton{}, err
			}
			if len(subRow.Buttons) > 0 {
				subMenu.Rows = append(subMenu.Rows, subRow)
			}
		}
		sortByOrder(subMenu.Rows, func(r models.CommandRow) int { return r.Order })
		return models.CommandButton{Label: label, Order: order, NextMenu: subMenu}, nil
	}

	cmdType := int32(0)
	if rawCmd, exists := data["cmd_type"]; exists && rawCmd != nil {
		val, ok := rawCmd.(float64)
		if !ok || math.IsNaN(val) || math.IsInf(val, 0) || math.Trunc(val) != val || val < 0 || val > math.MaxInt32 {
			return models.CommandButton{}, fmt.Errorf("invalid cmd_type for button %q: must be an integer in [0, %d]", label, math.MaxInt32)
		}
		cmdType = int32(val)
	}
	payload := ""
	if rawPayload, exists := data["payload"]; exists && rawPayload != nil {
		p, ok := rawPayload.(string)
		if !ok {
			return models.CommandButton{}, fmt.Errorf("invalid payload for button %q: expected string", label)
		}
		payload = p
	}
	inputPrompt := ""
	if rawPrompt, exists := data["input_prompt"]; exists && rawPrompt != nil {
		ip, ok := rawPrompt.(string)
		if !ok {
			return models.CommandButton{}, fmt.Errorf("invalid input_prompt for button %q: expected string", label)
		}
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
