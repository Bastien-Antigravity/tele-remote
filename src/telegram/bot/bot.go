package bot

// =============================================================================
// ESSENTIAL PROCESS:
// Manages the Telegram Bot lifecycle, non-blocking telemetry broadcast worker,
// and session-safe in-memory state registry for connected microservices.
// Failure Policy: Drop-Newest + throttled aggregated WARNING on telemetry queue saturation; deterministic drain on Stop.
//
// DATA FLOW:
// 1. NewBot initializes the Telebot instance, state maps, and background telemetry worker.
// 2. OnTelemetry enqueues incoming component messages into a bounded channel (cap 256) for asynchronous Telegram delivery.
// 3. OnDisconnect verifies publisher identity before removing component sessions and purges stale user navigation/input state.
// 4. Stop synchronously halts polling, signals the telemetry worker to drain remaining messages, and awaits completion.
//
// KEY PARAMETERS:
// - Cfg.ChatID: Authorized Telegram chat/user ID permitted to interact with the bot.
// - telemetryChan: Bounded 256-slot channel decoupling gRPC stream reads from Telegram HTTP calls.
// - UserStates / UserPaths / PendingInputs / PendingConfirmations: Per-models.ConversationKey interactive state maps.
// =============================================================================

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tele_interfaces "github.com/Bastien-Antigravity/tele-remote/src/interfaces"
	"github.com/Bastien-Antigravity/tele-remote/src/models"

	unilog_ifaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"

	tb "gopkg.in/telebot.v3"
)

// -----------------------------------------------------------------------------

const (
	defaultTelegramRequestTimeout  = 10 * time.Second
	defaultTelegramLongPollTimeout = 25 * time.Second
	telemetryDropWarnCooldown      = 5 * time.Second
)

var (
	testTransportMu    sync.RWMutex
	testTransport      http.RoundTripper
	testRequestTimeout time.Duration
)

// SetTestRoundTripper overrides the base HTTP RoundTripper used by NewBot during unit tests.
func SetTestRoundTripper(rt http.RoundTripper) {
	testTransportMu.Lock()
	testTransport = rt
	testTransportMu.Unlock()
}

// SetTestRequestTimeout overrides the per-call unary Telegram HTTP request timeout during unit tests.
func SetTestRequestTimeout(d time.Duration) {
	testTransportMu.Lock()
	testRequestTimeout = d
	testTransportMu.Unlock()
}

// -----------------------------------------------------------------------------

func redactBotToken(msg, token string) string {
	if token == "" || msg == "" {
		return msg
	}
	return strings.ReplaceAll(msg, token, "[REDACTED_BOT_TOKEN]")
}

// RedactErr returns a sanitized error string with the configured Telegram bot token stripped.
func (bot *Bot) RedactErr(err error) string {
	if err == nil {
		return ""
	}
	token := ""
	if bot != nil && bot.Cfg != nil {
		token = bot.Cfg.TelegramToken
	}
	return redactBotToken(err.Error(), token)
}

// -----------------------------------------------------------------------------

// GetConvKey builds a scoped models.ConversationKey{ChatID, UserID} from a Telebot context,
// falling back to UserID: 0 when c.Sender() is nil.
func GetConvKey(c tb.Context) models.ConversationKey {
	if c == nil {
		return models.ConversationKey{}
	}
	var chatID, userID int64
	if c.Chat() != nil {
		chatID = c.Chat().ID
	}
	if c.Sender() != nil {
		userID = c.Sender().ID
	}
	return models.ConversationKey{
		ChatID: chatID,
		UserID: userID,
	}
}

// -----------------------------------------------------------------------------

// MaskChatID returns a sanitized representation of a Telegram Chat/User ID
// (e.g. "...3982") to prevent plaintext credential leakage in logs and telemetry.
func MaskChatID(id int64) string {
	if id == 0 {
		return "0"
	}
	s := strconv.FormatInt(id, 10)
	if len(s) <= 4 {
		return "***"
	}
	return "..." + s[len(s)-4:]
}

// -----------------------------------------------------------------------------

// Config holds the Telegram bot connection and authorization settings.
type Config struct {
	TelegramToken string
	TelegramURL   string
	ChatID        string
	AllowedUsers  string
	AuthorizedIDs map[int64]struct{}
	BroadcastIDs  []int64
}

// -----------------------------------------------------------------------------

// parseAuthorizedIDs extracts unique numeric IDs from chatID and allowedUsers inputs on the cold path.
func parseAuthorizedIDs(chatID string, allowedUsers ...string) (map[int64]struct{}, []int64) {
	idSet := make(map[int64]struct{})
	var broadcastList []int64

	allSources := append([]string{chatID}, allowedUsers...)
	for _, src := range allSources {
		tokens := strings.FieldsFunc(src, func(r rune) bool {
			return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n'
		})
		for _, tok := range tokens {
			trimmed := strings.TrimSpace(tok)
			if trimmed == "" {
				continue
			}
			if id, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
				if _, exists := idSet[id]; !exists {
					idSet[id] = struct{}{}
					broadcastList = append(broadcastList, id)
				}
			}
		}
	}
	return idSet, broadcastList
}

// -----------------------------------------------------------------------------

// Bot holds the Telegram connection, config, non-blocking telemetry queue, and live state registry.
type Bot struct {
	B       *tb.Bot
	Log     unilog_ifaces.Logger
	Cfg     *Config
	Limiter *RateLimiter

	Mu                   sync.RWMutex
	DynamicMenus         map[string]*models.ComponentMenu
	Publishers           map[string]tele_interfaces.Publisher
	UserStates           map[models.ConversationKey]string
	PendingInputs        map[models.ConversationKey]models.PendingInput
	PendingConfirmations map[models.ConversationKey]models.PendingConfirmation
	UserPaths            map[models.ConversationKey][]string

	telemetryMu      sync.RWMutex
	telemetryChan    chan string
	telemetryWg      sync.WaitGroup
	droppedTelemetry atomic.Uint64
	lastDropWarnNano atomic.Int64
	started          atomic.Bool
	stopped          atomic.Bool
	stopOnce         sync.Once
}

// -----------------------------------------------------------------------------

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

// keepAliveTransport wraps a base RoundTripper to enforce per-call Telegram request deadlines,
// strip bot tokens from transport errors, and return a shallow copy of the response so
// third-party callers (such as telebot.v3) mutating resp.Close do not drop warm keep-alive conns.
type keepAliveTransport struct {
	base           http.RoundTripper
	token          string
	requestTimeout time.Duration
	pollTimeout    time.Duration
}

func (t *keepAliveTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	timeout := t.requestTimeout
	if req.URL != nil && strings.HasSuffix(req.URL.Path, "/getUpdates") {
		timeout = t.pollTimeout
	}

	var cancel context.CancelFunc
	if timeout > 0 {
		deadline, hasDeadline := req.Context().Deadline()
		if !hasDeadline || time.Until(deadline) > timeout {
			var ctx context.Context
			ctx, cancel = context.WithTimeout(req.Context(), timeout)
			req = req.Clone(ctx)
		}
	}

	resp, err := t.base.RoundTrip(req)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, errors.New(redactBotToken(err.Error(), t.token))
	}

	shallow := *resp
	if cancel != nil {
		if shallow.Body != nil {
			shallow.Body = &cancelOnCloseBody{
				ReadCloser: shallow.Body,
				cancel:     cancel,
			}
		} else {
			cancel()
		}
	}
	return &shallow, nil
}

// -----------------------------------------------------------------------------

// NewBot registers Telebot settings, initializes memory maps, and starts the background telemetry worker.
func NewBot(token, url, chatID string, log unilog_ifaces.Logger, allowedUsers ...string) (*Bot, error) {
	testTransportMu.RLock()
	baseRT := testTransport
	customTimeout := testRequestTimeout
	testTransportMu.RUnlock()

	if baseRT == nil {
		baseRT = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   30,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}

	reqTimeout := defaultTelegramRequestTimeout
	if customTimeout > 0 {
		reqTimeout = customTimeout
	}

	httpClient := &http.Client{
		Transport: &keepAliveTransport{
			base:           baseRT,
			token:          token,
			requestTimeout: reqTimeout,
			pollTimeout:    defaultTelegramLongPollTimeout,
		},
	}

	pref := tb.Settings{
		Token:  token,
		Poller: &tb.LongPoller{Timeout: 10 * time.Second},
		Client: httpClient,
	}

	if url != "" {
		pref.URL = url
	} else {
		pref.URL = "https://api.telegram.org"
	}

	b, err := tb.NewBot(pref)
	if err != nil {
		return nil, fmt.Errorf("failed to init bot: %s", redactBotToken(err.Error(), token))
	}

	allowedStr := ""
	if len(allowedUsers) > 0 {
		allowedStr = strings.Join(allowedUsers, ",")
	}

	authIDs, broadcastIDs := parseAuthorizedIDs(chatID, allowedUsers...)
	if b != nil && b.Me != nil && b.Me.ID != 0 {
		delete(authIDs, b.Me.ID)
		filteredBroadcast := make([]int64, 0, len(broadcastIDs))
		for _, id := range broadcastIDs {
			if id != b.Me.ID {
				filteredBroadcast = append(filteredBroadcast, id)
			}
		}
		broadcastIDs = filteredBroadcast
	}

	cfg := &Config{
		TelegramToken: token,
		TelegramURL:   pref.URL,
		ChatID:        chatID,
		AllowedUsers:  allowedStr,
		AuthorizedIDs: authIDs,
		BroadcastIDs:  broadcastIDs,
	}

	bot := &Bot{
		B:                    b,
		Log:                  log,
		Cfg:                  cfg,
		Limiter:              NewRateLimiter(DefaultBurstLimit, DefaultRateWindow, DefaultRateCooldown),
		DynamicMenus:         make(map[string]*models.ComponentMenu),
		Publishers:           make(map[string]tele_interfaces.Publisher),
		UserStates:           make(map[models.ConversationKey]string),
		PendingInputs:        make(map[models.ConversationKey]models.PendingInput),
		PendingConfirmations: make(map[models.ConversationKey]models.PendingConfirmation),
		UserPaths:            make(map[models.ConversationKey][]string),
		telemetryChan:        make(chan string, 256),
	}

	bot.telemetryWg.Add(1)
	go bot.runTelemetryWorker()

	return bot, nil
}

// -----------------------------------------------------------------------------

// IsStopped reports whether Bot.Stop has initiated shutdown.
func (bot *Bot) IsStopped() bool {
	return bot == nil || bot.stopped.Load()
}

// -----------------------------------------------------------------------------

func (bot *Bot) flushDroppedTelemetryWarning(force bool) {
	if bot.droppedTelemetry.Load() == 0 {
		return
	}
	nowNano := time.Now().UnixNano()
	if !force {
		lastNano := bot.lastDropWarnNano.Load()
		if lastNano != 0 && nowNano-lastNano < int64(telemetryDropWarnCooldown) {
			return
		}
		if !bot.lastDropWarnNano.CompareAndSwap(lastNano, nowNano) {
			return
		}
	}
	if dropped := bot.droppedTelemetry.Swap(0); dropped > 0 {
		bot.Log.Warning("Bot : Telemetry queue full; dropped %d message(s)", dropped)
	}
}

// -----------------------------------------------------------------------------

func (bot *Bot) runTelemetryWorker() {
	defer bot.telemetryWg.Done()
	for msg := range bot.telemetryChan {
		bot.flushDroppedTelemetryWarning(false)
		bot.Broadcast(msg)
	}
	bot.flushDroppedTelemetryWarning(true)
}

// -----------------------------------------------------------------------------

// Start begins polling and shuts down cleanly when ctx is cancelled.
func (bot *Bot) Start(ctx context.Context) {
	bot.started.Store(true)
	go func() {
		<-ctx.Done()
		_ = bot.Stop()
	}()

	bot.Log.Info("Bot : Telebot starting polling...")
	if err := bot.B.SetCommands([]tb.Command{
		{Text: "menu", Description: "Open Antigravity Remote main menu"},
		{Text: "start", Description: "Reset session and open main menu"},
	}); err != nil {
		bot.Log.Warning("Bot : Failed to register Telegram bot menu commands: %s", bot.RedactErr(err))
	}
	bot.B.Start()
}

// -----------------------------------------------------------------------------

// Stop gracefully halts Telegram polling, drains the telemetry worker queue, and awaits worker completion.
func (bot *Bot) Stop() error {
	if bot == nil {
		return nil
	}
	bot.stopOnce.Do(func() {
		bot.Log.Info("Bot : Shutting down Telebot gracefully...")
		bot.telemetryMu.Lock()
		bot.stopped.Store(true)
		close(bot.telemetryChan)
		bot.telemetryMu.Unlock()
		if bot.started.Load() && bot.B != nil {
			bot.B.Stop()
		}
	})
	bot.telemetryWg.Wait()
	return nil
}

// -----------------------------------------------------------------------------

const maxTelegramMessageLen = 4000

// splitTelegramMessage splits a message into chunks of at most maxLen runes,
// preferring newline boundaries in the second half of each window.
func splitTelegramMessage(msg string, maxLen int) []string {
	if msg == "" || maxLen <= 0 {
		return []string{msg}
	}

	runes := []rune(msg)
	if len(runes) <= maxLen {
		return []string{msg}
	}

	var chunks []string
	for len(runes) > maxLen {
		splitAt := maxLen
		for i := maxLen - 1; i > maxLen/2; i-- {
			if runes[i] == '\n' {
				splitAt = i + 1
				break
			}
		}
		chunks = append(chunks, string(runes[:splitAt]))
		runes = runes[splitAt:]
	}
	if len(runes) > 0 {
		chunks = append(chunks, string(runes))
	}
	return chunks
}

// -----------------------------------------------------------------------------

// SetBurstLimit dynamically updates the RateLimiter's maximum burst threshold in-place.
func (bot *Bot) SetBurstLimit(limit int) {
	if bot != nil && bot.Limiter != nil && limit > 0 {
		bot.Limiter.SetMaxRequests(limit)
	}
}

// -----------------------------------------------------------------------------

// Broadcast sends a plain text message to all pre-configured ChatIDs in parallel, chunking long payloads.
func (bot *Bot) Broadcast(msg string) {
	if bot.Cfg == nil || len(bot.Cfg.BroadcastIDs) == 0 {
		bot.Log.Warning("Bot : Broadcast failed (no authorized broadcast chat IDs configured)")
		return
	}

	chunks := splitTelegramMessage(msg, maxTelegramMessageLen)
	var wg sync.WaitGroup
	for _, id := range bot.Cfg.BroadcastIDs {
		wg.Add(1)
		go func(chatID int64) {
			defer wg.Done()
			chat := &tb.Chat{ID: chatID}
			for _, chunk := range chunks {
				if _, err := bot.B.Send(chat, chunk); err != nil {
					bot.Log.Error("Bot : Failed to broadcast telemetry to chat %s: %s", MaskChatID(chatID), bot.RedactErr(err))
				}
			}
		}(id)
	}
	wg.Wait()
}

// -----------------------------------------------------------------------------

// OnTelemetry enqueues incoming logs or events non-blockingly for asynchronous delivery to the admin chat.
func (bot *Bot) OnTelemetry(msg string) {
	bot.telemetryMu.RLock()
	if bot.stopped.Load() {
		bot.telemetryMu.RUnlock()
		return
	}
	enqueued := false
	select {
	case bot.telemetryChan <- msg:
		enqueued = true
	default:
	}
	bot.telemetryMu.RUnlock()

	if !enqueued {
		bot.droppedTelemetry.Add(1)
		nowNano := time.Now().UnixNano()
		lastNano := bot.lastDropWarnNano.Load()
		if lastNano == 0 || nowNano-lastNano >= int64(telemetryDropWarnCooldown) {
			if bot.lastDropWarnNano.CompareAndSwap(lastNano, nowNano) {
				if dropped := bot.droppedTelemetry.Swap(0); dropped > 0 {
					bot.Log.Warning("Bot : Telemetry queue full; dropped %d message(s)", dropped)
				}
			}
		}
	}
}

// -----------------------------------------------------------------------------

// OnDisconnect cleans up a component's state when it loses connection.
// If pub is provided, the session is only removed if pub still matches the active publisher for clientID,
// preventing a late disconnect from an older stream from deleting a newly reconnected session.
func (bot *Bot) OnDisconnect(clientID string, pub ...tele_interfaces.Publisher) {
	bot.Mu.Lock()
	defer bot.Mu.Unlock()

	if len(pub) > 0 && pub[0] != nil {
		activePub, exists := bot.Publishers[clientID]
		if !exists || activePub != pub[0] {
			bot.Log.Info("Bot : Ignoring stale disconnect for superseded component session (client=%s)", clientID)
			return
		}
	}

	_, hasMenu := bot.DynamicMenus[clientID]
	_, hasPub := bot.Publishers[clientID]
	if hasMenu || hasPub {
		bot.Log.Logout("Bot : Removing session for disconnected component (client=%s)", clientID)
		delete(bot.DynamicMenus, clientID)
		delete(bot.Publishers, clientID)
	}

	// Clean up any UserStates, UserPaths, and PendingInputs pointing to the disconnected clientID
	for key, stateClientID := range bot.UserStates {
		if stateClientID == clientID {
			delete(bot.UserStates, key)
			delete(bot.UserPaths, key)
		}
	}
	for key, pending := range bot.PendingInputs {
		if pending.ClientID == clientID {
			delete(bot.PendingInputs, key)
		}
	}
}

// -----------------------------------------------------------------------------

// Send wraps tb.Context.Send to intercept and log all outgoing responses without dumping raw binary structs.
func (bot *Bot) Send(c tb.Context, what interface{}, opts ...interface{}) error {
	var chatID int64
	if c != nil && c.Chat() != nil {
		chatID = c.Chat().ID
	}
	summary := "[media]"
	if s, ok := what.(string); ok {
		summary = s
	}
	bot.Log.Info("Bot : Sending response (chat_id=%s, content=%s)", MaskChatID(chatID), summary)
	return c.Send(what, opts...)
}
