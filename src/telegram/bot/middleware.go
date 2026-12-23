package bot

// =============================================================================
// ESSENTIAL PROCESS:
// Implements Telebot global middleware layers enforcing ChatID authorization,
// sliding-window flood throttling, and privacy-redacted audit logging.
// Failure Policy: Reject + WARNING on unauthorized sender; Drop flooded updates after single cooldown alert.
//
// DATA FLOW:
// 1. AuthMiddleware verifies incoming ChatID/Sender ID against Bot.Cfg.AuthorizedIDs (with isolated unauthorized-reply throttling).
// 2. RateLimitMiddleware checks per-ConversationKey sliding-window quotas via Bot.Limiter for authorized operators.
// 3. LoggingMiddleware audits message/callback metadata while redacting active PendingInputs.
//
// KEY PARAMETERS:
// - AuthorizedIDs: Set of permitted operator Telegram chat/user IDs.
// - PendingInputs: Map checked by LoggingMiddleware to redact sensitive user replies.
// =============================================================================

import (
	tb "gopkg.in/telebot.v3"
)

// -----------------------------------------------------------------------------

// IsAuthorized checks whether the incoming Telegram sender (or private chat when sender is nil)
// matches any configured ChatID or AllowedUsers.
func (bot *Bot) IsAuthorized(c tb.Context) bool {
	if bot == nil || bot.Cfg == nil || len(bot.Cfg.AuthorizedIDs) == 0 || c == nil {
		return false
	}
	if c.Sender() != nil {
		_, ok := bot.Cfg.AuthorizedIDs[c.Sender().ID]
		return ok
	}
	if c.Chat() != nil && c.Chat().ID > 0 {
		_, ok := bot.Cfg.AuthorizedIDs[c.Chat().ID]
		return ok
	}
	return false
}

// -----------------------------------------------------------------------------

// AuthMiddleware rejects any Telegram update from an unauthorized ChatID/Sender.
func (bot *Bot) AuthMiddleware() tb.MiddlewareFunc {
	return func(next tb.HandlerFunc) tb.HandlerFunc {
		return func(c tb.Context) error {
			if !bot.IsAuthorized(c) {
				convKey := GetConvKey(c)
				if bot.Limiter != nil && !bot.Limiter.AllowUnauthorizedNotice(convKey) {
					return nil
				}
				var chatID, userID int64
				var username string
				if c != nil && c.Chat() != nil {
					chatID = c.Chat().ID
				}
				if c != nil && c.Sender() != nil {
					userID = c.Sender().ID
					username = c.Sender().Username
				}
				bot.Log.Warning("Bot : Unauthorized Telegram access attempt rejected (chat_id=%s, user_id=%s, username=%s)",
					MaskChatID(chatID), MaskChatID(userID), username)
				return bot.Send(c, "⛔ Unauthorized access.")
			}
			return next(c)
		}
	}
}

// -----------------------------------------------------------------------------

// LoggingMiddleware intercepts all incoming messages for auditing.
func (bot *Bot) LoggingMiddleware() tb.MiddlewareFunc {
	return func(next tb.HandlerFunc) tb.HandlerFunc {
		return func(c tb.Context) error {
			var chatID, userID int64
			if c != nil && c.Chat() != nil {
				chatID = c.Chat().ID
			}
			if c != nil && c.Sender() != nil {
				userID = c.Sender().ID
			}
			if c != nil && c.Message() != nil {
				convKey := GetConvKey(c)
				bot.Mu.RLock()
				_, hasPending := bot.PendingInputs[convKey]
				bot.Mu.RUnlock()

				loggedText := c.Text()
				if hasPending {
					loggedText = "[REDACTED_PENDING_INPUT]"
				}
				bot.Log.Info("Bot : Received message (chat_id=%s, user=%s, text=%s)", MaskChatID(chatID), MaskChatID(userID), loggedText)
			} else if c != nil && c.Callback() != nil {
				bot.Log.Info("Bot : Received callback (chat_id=%s, user=%s, data=%s)", MaskChatID(chatID), MaskChatID(userID), c.Callback().Data)
			}
			return next(c)
		}
	}
}

// -----------------------------------------------------------------------------

// RateLimitMiddleware drops rapid updates per models.ConversationKey before executing handlers.
func (bot *Bot) RateLimitMiddleware() tb.MiddlewareFunc {
	return func(next tb.HandlerFunc) tb.HandlerFunc {
		return func(c tb.Context) error {
			if bot == nil || bot.Limiter == nil {
				return next(c)
			}

			convKey := GetConvKey(c)
			allowed, sendWarning := bot.Limiter.Allow(convKey)
			if !allowed {
				if sendWarning {
					bot.Log.Warning("RateLimiter : Rate limit exceeded; throttling client (chat_id=%s, user_id=%s)",
						MaskChatID(convKey.ChatID), MaskChatID(convKey.UserID))
					if c.Callback() != nil {
						_ = c.Respond(&tb.CallbackResponse{
							Text:      "⏳ Slow down: too many requests.",
							ShowAlert: true,
						})
					} else {
						_ = bot.Send(c, "⏳ Slow down: too many requests. Please wait a moment.")
					}
				}
				// Drop the flooded update silently
				return nil
			}
			return next(c)
		}
	}
}
