package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Bastien-Antigravity/tele-remote/src/models"

	unilog_ifaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"

	tb "gopkg.in/telebot.v3"
)

// -----------------------------------------------------------------------------
// Mocks
// -----------------------------------------------------------------------------

type mockRoundTripper struct {
	fn func(*http.Request) (*http.Response, error)
}

func (m *mockRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return m.fn(req)
}

type mockTelegramServer struct {
	URL         string
	receivedMsg string
	messages    []string
	mu          sync.Mutex
}

func newMockTelegramServer() *mockTelegramServer {
	ms := &mockTelegramServer{
		URL: "http://mock.telegram.local",
	}
	SetTestRoundTripper(&mockRoundTripper{
		fn: func(r *http.Request) (*http.Response, error) {
			ms.mu.Lock()
			defer ms.mu.Unlock()

			var respBody string
			if strings.HasSuffix(r.URL.Path, "/getMe") {
				respBody = `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"TestBot","username":"test_bot"}}`
			} else if strings.HasSuffix(r.URL.Path, "/sendMessage") {
				text := r.URL.Query().Get("text")
				if text == "" && r.Body != nil {
					var body struct {
						Text string `json:"text"`
					}
					if data, err := io.ReadAll(r.Body); err == nil {
						_ = json.Unmarshal(data, &body)
						text = body.Text
					}
				}
				ms.receivedMsg = text
				ms.messages = append(ms.messages, text)
				respBody = `{"ok":true,"result":{"message_id":1}}`
			} else {
				respBody = `{"ok":true}`
			}

			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(respBody)),
				Request:    r,
			}, nil
		},
	})
	return ms
}

func (ms *mockTelegramServer) Close() {
	SetTestRoundTripper(nil)
}

func (ms *mockTelegramServer) lastMessage() string {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.receivedMsg
}

type MockLogger struct {
	unilog_ifaces.Logger
	mu       sync.Mutex
	warnings []string
	infos    []string
	errors   []string
}

func (m *MockLogger) Debug(f string, a ...any) {}
func (m *MockLogger) Info(f string, a ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.infos = append(m.infos, fmt.Sprintf(f, a...))
}
func (m *MockLogger) Logon(f string, a ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.infos = append(m.infos, fmt.Sprintf(f, a...))
}
func (m *MockLogger) Logout(f string, a ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.infos = append(m.infos, fmt.Sprintf(f, a...))
}
func (m *MockLogger) Warning(f string, a ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.warnings = append(m.warnings, fmt.Sprintf(f, a...))
}
func (m *MockLogger) Error(f string, a ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.errors = append(m.errors, fmt.Sprintf(f, a...))
}
func (m *MockLogger) Critical(f string, a ...any) {}

// -----------------------------------------------------------------------------

type MockPublisher struct {
	LastCmdType int32
	LastPayload string
	LastInput   string
	Calls       int
}

func (m *MockPublisher) PublishCommand(ctx context.Context, cmdType int32, payload, input string) error {
	m.LastCmdType = cmdType
	m.LastPayload = payload
	m.LastInput = input
	m.Calls++
	return nil
}

func (m *MockPublisher) RequestRefresh(ctx context.Context) error {
	return nil
}

func (m *MockPublisher) Close() error { return nil }

// -----------------------------------------------------------------------------

type fakeContext struct {
	tb.Context
	chatID   int64
	userID   int64
	text     string
	sentMsgs []string
}

func newFakeContext(chatID, userID int64, text string) *fakeContext {
	return &fakeContext{
		chatID: chatID,
		userID: userID,
		text:   text,
	}
}

func (f *fakeContext) Chat() *tb.Chat {
	return &tb.Chat{ID: f.chatID}
}

func (f *fakeContext) Sender() *tb.User {
	if f.userID == 0 {
		return nil
	}
	return &tb.User{ID: f.userID}
}

func (f *fakeContext) Message() *tb.Message {
	return &tb.Message{
		Text:   f.text,
		Chat:   f.Chat(),
		Sender: f.Sender(),
	}
}

func (f *fakeContext) Callback() *tb.Callback {
	return nil
}

func (f *fakeContext) Text() string {
	return f.text
}

func (f *fakeContext) Send(what interface{}, opts ...interface{}) error {
	if s, ok := what.(string); ok {
		f.sentMsgs = append(f.sentMsgs, s)
	}
	return nil
}

// -----------------------------------------------------------------------------
// Tests
// -----------------------------------------------------------------------------

func TestBot_Broadcast(t *testing.T) {
	ms := newMockTelegramServer()
	defer ms.Close()

	bot, err := NewBot("12345:TEST_TOKEN", ms.URL, "12345678", &MockLogger{})
	if err != nil {
		t.Fatalf("Failed to init bot: %v", err)
	}
	defer func() { _ = bot.Stop() }()

	bot.Broadcast("Hello Telemetry")

	if got := ms.lastMessage(); got != "Hello Telemetry" {
		t.Errorf("Expected 'Hello Telemetry', got '%s'", got)
	}
}

// -----------------------------------------------------------------------------

func TestBot_OnTelemetryNonBlocking(t *testing.T) {
	ms := newMockTelegramServer()
	defer ms.Close()

	bot, err := NewBot("12345:TEST_TOKEN", ms.URL, "12345678", &MockLogger{})
	if err != nil {
		t.Fatalf("Failed to init bot: %v", err)
	}
	defer func() { _ = bot.Stop() }()

	bot.OnTelemetry("Async Telemetry Message")

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if ms.lastMessage() == "Async Telemetry Message" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("Expected async telemetry broadcast to deliver 'Async Telemetry Message', got '%s'", ms.lastMessage())
}

// -----------------------------------------------------------------------------

func TestBot_AuthMiddlewareRejectsUnauthorizedChatID(t *testing.T) {
	ms := newMockTelegramServer()
	defer ms.Close()

	logger := &MockLogger{}
	bot, err := NewBot("12345:TEST_TOKEN", ms.URL, "12345678, 87654321, -10099999", logger, "99990000")
	if err != nil {
		t.Fatalf("Failed to init bot: %v", err)
	}
	defer func() { _ = bot.Stop() }()

	handlerCalled := false
	mw := bot.AuthMiddleware()
	protectedHandler := mw(func(c tb.Context) error {
		handlerCalled = true
		return nil
	})

	// 1. Unauthorized ChatID & Sender must be rejected with "⛔ Unauthorized access."
	unauthCtx := newFakeContext(99999999, 88888888, "/start")
	if err := protectedHandler(unauthCtx); err != nil {
		t.Fatalf("Unexpected error from AuthMiddleware: %v", err)
	}
	if handlerCalled {
		t.Fatal("Protected handler must NOT be executed for unauthorized ChatID")
	}
	if len(unauthCtx.sentMsgs) != 1 || unauthCtx.sentMsgs[0] != "⛔ Unauthorized access." {
		t.Fatalf("Expected unauthorized response '⛔ Unauthorized access.', got %v", unauthCtx.sentMsgs)
	}

	// 2. Authorized private user (chatID=12345678, userID=12345678) must pass
	handlerCalled = false
	authCtx1 := newFakeContext(12345678, 12345678, "/start")
	if err := protectedHandler(authCtx1); err != nil {
		t.Fatalf("Unexpected error for authorized private user: %v", err)
	}
	if !handlerCalled {
		t.Fatal("Protected handler must be executed for authorized private user 12345678")
	}

	// 3. Authorized sender in a group (chatID=-10055555, userID=87654321) must pass
	handlerCalled = false
	authCtx2 := newFakeContext(-10055555, 87654321, "/start")
	if err := protectedHandler(authCtx2); err != nil {
		t.Fatalf("Unexpected error for authorized group sender: %v", err)
	}
	if !handlerCalled {
		t.Fatal("Protected handler must be executed for authorized Sender 87654321 in group -10055555")
	}

	// 4. Unauthorized sender (userID=111) inside an authorized group chat (chatID=-10099999) must be REJECTED
	handlerCalled = false
	unauthGroupCtx := newFakeContext(-10099999, 111, "/start")
	if err := protectedHandler(unauthGroupCtx); err != nil {
		t.Fatalf("Unexpected error for unauthorized group sender: %v", err)
	}
	if handlerCalled {
		t.Fatal("Protected handler must NOT be executed for unauthorized sender inside authorized group chat")
	}
	if len(unauthGroupCtx.sentMsgs) != 1 || unauthGroupCtx.sentMsgs[0] != "⛔ Unauthorized access." {
		t.Fatalf("Expected unauthorized response '⛔ Unauthorized access.', got %v", unauthGroupCtx.sentMsgs)
	}

	// 5. Authorized private chat when userID=0 (Sender() == nil, chatID=12345678) must pass
	handlerCalled = false
	authNilSenderCtx := newFakeContext(12345678, 0, "/start")
	if err := protectedHandler(authNilSenderCtx); err != nil {
		t.Fatalf("Unexpected error for authorized private chat with nil Sender: %v", err)
	}
	if !handlerCalled {
		t.Fatal("Protected handler must be executed for authorized private chat 12345678 with nil Sender")
	}

	// 6. Authorized ID from AllowedUsers
	handlerCalled = false
	authCtx3 := newFakeContext(999, 99990000, "/start")
	if err := protectedHandler(authCtx3); err != nil {
		t.Fatalf("Unexpected error for allowed user: %v", err)
	}
	if !handlerCalled {
		t.Fatal("Protected handler must be executed for AllowedUsers ID 99990000")
	}
}

// -----------------------------------------------------------------------------

func TestBot_RateLimitMiddleware(t *testing.T) {
	ms := newMockTelegramServer()
	defer ms.Close()

	logger := &MockLogger{}
	bot, err := NewBot("12345:TEST_TOKEN", ms.URL, "12345678", logger)
	if err != nil {
		t.Fatalf("Failed to init bot: %v", err)
	}
	defer func() { _ = bot.Stop() }()
	bot.Limiter = NewRateLimiter(2, 500*time.Millisecond, 1*time.Second)

	callCount := 0
	rlMw := bot.RateLimitMiddleware()
	handler := rlMw(func(c tb.Context) error {
		callCount++
		return nil
	})

	ctx := newFakeContext(12345678, 12345678, "hello")

	// 1st request -> allowed
	if err := handler(ctx); err != nil {
		t.Fatalf("Request 1 error: %v", err)
	}
	// 2nd request -> allowed
	if err := handler(ctx); err != nil {
		t.Fatalf("Request 2 error: %v", err)
	}
	if callCount != 2 {
		t.Fatalf("Expected callCount=2, got %d", callCount)
	}

	// 3rd request -> throttled, sends warning
	if err := handler(ctx); err != nil {
		t.Fatalf("Request 3 error: %v", err)
	}
	if callCount != 2 {
		t.Fatalf("Throttled request should not increment handler callCount, got %d", callCount)
	}
	if len(ctx.sentMsgs) == 0 || !strings.Contains(ctx.sentMsgs[0], "Slow down") {
		t.Fatalf("Expected 'Slow down' warning message, got %v", ctx.sentMsgs)
	}

	// 4th request -> throttled, silent (cooldown)
	msgCountBefore := len(ctx.sentMsgs)
	if err := handler(ctx); err != nil {
		t.Fatalf("Request 4 error: %v", err)
	}
	if len(ctx.sentMsgs) != msgCountBefore {
		t.Fatalf("Flooded request in cooldown should not send another warning message")
	}
}

// -----------------------------------------------------------------------------

func TestBot_LoggingMiddlewareRedactsPendingInput(t *testing.T) {
	ms := newMockTelegramServer()
	defer ms.Close()

	logger := &MockLogger{}
	bot, err := NewBot("12345:TEST_TOKEN", ms.URL, "12345678", logger)
	if err != nil {
		t.Fatalf("Failed to init bot: %v", err)
	}
	defer func() { _ = bot.Stop() }()

	convKey := models.ConversationKey{ChatID: 12345678, UserID: 12345678}
	bot.Mu.Lock()
	bot.PendingInputs[convKey] = models.PendingInput{ClientID: "auth-service"}
	bot.Mu.Unlock()

	mw := bot.LoggingMiddleware()
	handler := mw(func(c tb.Context) error { return nil })

	secretText := "super-secret-api-key-123"
	if err := handler(newFakeContext(12345678, 12345678, secretText)); err != nil {
		t.Fatalf("Unexpected error from LoggingMiddleware (pending): %v", err)
	}

	bot.Mu.Lock()
	delete(bot.PendingInputs, convKey)
	bot.Mu.Unlock()

	if err := handler(newFakeContext(12345678, 12345678, "/status")); err != nil {
		t.Fatalf("Unexpected error from LoggingMiddleware (normal): %v", err)
	}

	logger.mu.Lock()
	defer logger.mu.Unlock()
	if len(logger.infos) != 2 {
		t.Fatalf("Expected 2 info logs, got %d", len(logger.infos))
	}
	if strings.Contains(logger.infos[0], secretText) {
		t.Fatalf("Pending input secret must NOT be logged, got %q", logger.infos[0])
	}
	if !strings.Contains(logger.infos[0], "[REDACTED_PENDING_INPUT]") {
		t.Fatalf("Expected [REDACTED_PENDING_INPUT] in log, got %q", logger.infos[0])
	}
	if !strings.Contains(logger.infos[1], "/status") {
		t.Fatalf("Expected normal command '/status' in log, got %q", logger.infos[1])
	}
}

// -----------------------------------------------------------------------------

func TestSplitTelegramMessage_ChunksLongMessages(t *testing.T) {
	if got := splitTelegramMessage("", 10); len(got) != 1 || got[0] != "" {
		t.Fatalf("Expected single empty string for empty input, got %v", got)
	}

	if got := splitTelegramMessage("short", 10); len(got) != 1 || got[0] != "short" {
		t.Fatalf("Expected single chunk for short input, got %v", got)
	}

	// Should split on newline when newline is after maxLen/2
	nlMsg := "line12\nline2-ext"
	nlChunks := splitTelegramMessage(nlMsg, 10)
	if len(nlChunks) != 2 || nlChunks[0] != "line12\n" || nlChunks[1] != "line2-ext" {
		t.Fatalf("Expected newline-aligned split [\"line12\\n\", \"line2-ext\"], got %q", nlChunks)
	}

	// Long message without newlines should split cleanly at maxLen runes
	longMsg := strings.Repeat("a", maxTelegramMessageLen*2+123)
	chunks := splitTelegramMessage(longMsg, maxTelegramMessageLen)
	if len(chunks) != 3 {
		t.Fatalf("Expected 3 chunks, got %d", len(chunks))
	}
	for i, chunk := range chunks {
		if len([]rune(chunk)) > maxTelegramMessageLen {
			t.Fatalf("Chunk %d exceeded max length %d: got %d", i, maxTelegramMessageLen, len([]rune(chunk)))
		}
	}
	if strings.Join(chunks, "") != longMsg {
		t.Fatal("Rejoined chunks do not match original message")
	}
}

// -----------------------------------------------------------------------------

func TestBot_SetBurstLimit_ConcurrentWithMiddleware(t *testing.T) {
	ms := newMockTelegramServer()
	defer ms.Close()

	bot, err := NewBot("12345:TEST_TOKEN", ms.URL, "12345678", &MockLogger{})
	if err != nil {
		t.Fatalf("Failed to init bot: %v", err)
	}
	defer func() { _ = bot.Stop() }()

	rlMw := bot.RateLimitMiddleware()
	handler := rlMw(func(c tb.Context) error { return nil })

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 80; i++ {
				if id%2 == 0 {
					bot.SetBurstLimit(10 + (i % 40))
				} else {
					_ = handler(newFakeContext(12345678, 12345678, "ping"))
				}
			}
		}(g)
	}
	wg.Wait()
}

// -----------------------------------------------------------------------------

func TestBot_AuthBeforeRateLimit_IsolatesAuthorizedBucketsAndThrottlesUnauth(t *testing.T) {
	ms := newMockTelegramServer()
	defer ms.Close()

	logger := &MockLogger{}
	bot, err := NewBot("12345:TEST_TOKEN", ms.URL, "12345678", logger)
	if err != nil {
		t.Fatalf("Failed to init bot: %v", err)
	}
	defer func() { _ = bot.Stop() }()

	chain := bot.AuthMiddleware()(bot.RateLimitMiddleware()(func(c tb.Context) error {
		return nil
	}))

	// 1. Seed an authorized operator in bot.Limiter.clients
	authCtx := newFakeContext(12345678, 12345678, "/menu")
	if err := chain(authCtx); err != nil {
		t.Fatalf("Authorized request failed: %v", err)
	}

	// 2. Flood from MaxTrackedClients+20 unauthorized senders -> authorized bucket must NOT be evicted
	for i := 0; i < MaxTrackedClients+20; i++ {
		uid := int64(900000 + i)
		_ = chain(newFakeContext(uid, uid, "/start"))
	}

	bot.Limiter.mu.Lock()
	trackedAuthorized := len(bot.Limiter.clients)
	_, hasAuthOperator := bot.Limiter.clients[models.ConversationKey{ChatID: 12345678, UserID: 12345678}]
	bot.Limiter.mu.Unlock()

	if trackedAuthorized != 1 || !hasAuthOperator {
		t.Fatalf("Expected only the 1 authorized operator in Limiter.clients, got count=%d hasAuth=%v", trackedAuthorized, hasAuthOperator)
	}

	// 3. Repeated unauthorized hits from the same ConversationKey within cooldown must suppress duplicate replies
	spamCtx := newFakeContext(7777777, 7777777, "spam")
	_ = chain(spamCtx)
	_ = chain(spamCtx)
	_ = chain(spamCtx)
	if len(spamCtx.sentMsgs) != 1 {
		t.Fatalf("Expected exactly 1 unauthorized reply within cooldown, got %d (%v)", len(spamCtx.sentMsgs), spamCtx.sentMsgs)
	}
}

// -----------------------------------------------------------------------------

func TestBot_RedactsBotTokenOnHTTPTransportError(t *testing.T) {
	const secretToken = "987654:SECRET_API_TOKEN_DO_NOT_LEAK"
	SetTestRoundTripper(&mockRoundTripper{
		fn: func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/getMe") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"TestBot","username":"test_bot"}}`)),
					Request:    r,
				}, nil
			}
			return nil, fmt.Errorf("dial tcp failed for %s", r.URL.String())
		},
	})
	defer SetTestRoundTripper(nil)

	logger := &MockLogger{}
	bot, err := NewBot(secretToken, "http://mock.telegram.local", "12345678", logger)
	if err != nil {
		t.Fatalf("Failed to init bot: %v", err)
	}
	defer func() { _ = bot.Stop() }()

	bot.Broadcast("telemetry alert")

	logger.mu.Lock()
	errLogs := append([]string(nil), logger.errors...)
	logger.mu.Unlock()

	if len(errLogs) == 0 {
		t.Fatal("Expected broadcast error to be logged")
	}
	for _, entry := range errLogs {
		if strings.Contains(entry, secretToken) {
			t.Fatalf("Plaintext Telegram bot token leaked in error log: %q", entry)
		}
		if !strings.Contains(entry, "[REDACTED_BOT_TOKEN]") {
			t.Fatalf("Expected [REDACTED_BOT_TOKEN] marker in error log, got %q", entry)
		}
	}

	wrapped := &url.Error{
		Op:  "Post",
		URL: "https://api.telegram.org/bot" + secretToken + "/sendMessage",
		Err: errors.New("connection reset"),
	}
	sanitized := bot.RedactErr(wrapped)
	if strings.Contains(sanitized, secretToken) || !strings.Contains(sanitized, "[REDACTED_BOT_TOKEN]") {
		t.Fatalf("RedactErr failed to scrub url.Error token: %q", sanitized)
	}
}

// -----------------------------------------------------------------------------

func TestBot_TelemetrySaturationAggregatesWarningsAndSlowDeliveryTimeout(t *testing.T) {
	var gateClosed atomic.Bool
	blockSend := make(chan struct{})
	var getUpdatesDeadlineOK atomic.Bool

	SetTestRequestTimeout(60 * time.Millisecond)
	defer SetTestRequestTimeout(0)
	SetTestRoundTripper(&mockRoundTripper{
		fn: func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/getMe") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"TestBot","username":"test_bot"}}`)),
					Request:    r,
				}, nil
			}
			if strings.HasSuffix(r.URL.Path, "/getUpdates") {
				if dl, ok := r.Context().Deadline(); ok && time.Until(dl) > 5*time.Second {
					getUpdatesDeadlineOK.Store(true)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":[]}`)),
					Request:    r,
				}, nil
			}
			// Slow /sendMessage waits until context timeout or gate release
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-blockSend:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`)),
					Request:    r,
				}, nil
			}
		},
	})
	defer SetTestRoundTripper(nil)

	logger := &MockLogger{}
	bot, err := NewBot("12345:TEST_TOKEN", "http://mock.telegram.local", "12345678", logger)
	if err != nil {
		t.Fatalf("Failed to init bot: %v", err)
	}

	// 1. Verify /getUpdates receives the long-poll deadline (~25s), not the 60ms unary timeout
	if _, err := bot.B.Raw("getUpdates", nil); err != nil {
		t.Fatalf("getUpdates request failed: %v", err)
	}
	if !getUpdatesDeadlineOK.Load() {
		t.Fatal("Expected /getUpdates to preserve long-poll timeout headroom (>5s)")
	}

	// 2. Verify slow /sendMessage unblocks via the 60ms per-call request timeout rather than 60s
	start := time.Now()
	bot.Broadcast("slow-delivery-test")
	if elapsed := time.Since(start); elapsed > 1*time.Second {
		t.Fatalf("Broadcast blocked too long on slow Telegram API (%v)", elapsed)
	}

	// 3. Saturate telemetryChan (>256 messages) while delivery is blocked, then release & stop concurrently
	var prodWg sync.WaitGroup
	prodWg.Add(1)
	go func() {
		defer prodWg.Done()
		for i := 0; i < 400; i++ {
			bot.OnTelemetry(fmt.Sprintf("burst-%d", i))
		}
	}()
	prodWg.Wait()

	if gateClosed.CompareAndSwap(false, true) {
		close(blockSend)
	}

	// Concurrent producer + Stop() must drain cleanly with zero panics or races
	var stopRaceWg sync.WaitGroup
	stopRaceWg.Add(1)
	go func() {
		defer stopRaceWg.Done()
		for i := 0; i < 50; i++ {
			bot.OnTelemetry(fmt.Sprintf("shutdown-msg-%d", i))
		}
	}()
	_ = bot.Stop()
	stopRaceWg.Wait()

	logger.mu.Lock()
	warnings := append([]string(nil), logger.warnings...)
	logger.mu.Unlock()

	overflowWarnings := 0
	for _, w := range warnings {
		if strings.Contains(w, "Telemetry queue full") {
			overflowWarnings++
		}
	}
	if overflowWarnings == 0 {
		t.Fatal("Expected aggregated telemetry overflow warning when pushing 400 messages into 256-slot queue")
	}
	if overflowWarnings > 5 {
		t.Fatalf("Expected throttled aggregated overflow warnings (<=5), got %d log spam entries", overflowWarnings)
	}
}
