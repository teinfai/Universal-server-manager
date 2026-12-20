package bot

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/teinfai/Universal-server-manager/internal/notify"
	"github.com/teinfai/Universal-server-manager/internal/release"
)

type telegramUser struct {
	ID       int64  `json:"id"`
	IsBot    bool   `json:"is_bot"`
	Username string `json:"username"`
}

type telegramMessage struct {
	ID       int64        `json:"message_id"`
	From     telegramUser `json:"from"`
	Date     int64        `json:"date"`
	Text     string       `json:"text"`
	ThreadID int64        `json:"message_thread_id"`
	Chat     struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
}

type telegramUpdate struct {
	ID       int64            `json:"update_id"`
	Message  *telegramMessage `json:"message"`
	Callback *struct {
		ID      string           `json:"id"`
		From    telegramUser     `json:"from"`
		Message *telegramMessage `json:"message"`
		Data    string           `json:"data"`
	} `json:"callback_query"`
}

func (b *controller) telegram(ctx context.Context, api notify.Telegram) error {
	group, err := strconv.ParseInt(api.ChatID, 10, 64)
	if err != nil || group == 0 {
		return fmt.Errorf("invalid Telegram chat ID")
	}
	if group > 0 {
		b.report(fmt.Errorf("Telegram chat commands require a group or supergroup; the configured private chat can receive alerts"))
		return nil
	}
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var me telegramUser
	if err := api.Call(startup, "getMe", nil, &me); err != nil {
		return err
	}
	var list []map[string]string
	for _, item := range b.commands {
		list = append(list, map[string]string{"command": item.name, "description": item.description})
	}
	if err := api.Call(startup, "setMyCommands", map[string]any{
		"scope":    map[string]any{"type": "chat", "chat_id": group},
		"commands": list,
	}, nil); err != nil {
		return err
	}
	started := time.Now()
	var offset int64
	var backlog []telegramUpdate
	if err := api.Call(startup, "getUpdates", map[string]any{
		"offset": -1, "limit": 1, "allowed_updates": []string{"message", "callback_query"},
	}, &backlog); err != nil {
		return err
	}
	if len(backlog) > 0 {
		offset = backlog[0].ID + 1
	}
	for ctx.Err() == nil {
		var updates []telegramUpdate
		err := api.Call(ctx, "getUpdates", map[string]any{
			"offset": offset, "timeout": 25, "limit": 25,
			"allowed_updates": []string{"message", "callback_query"},
		}, &updates)
		if err != nil {
			if ctx.Err() == nil {
				return err
			}
			break
		}
		for _, update := range updates {
			if update.ID < offset {
				continue
			}
			offset = update.ID + 1
			b.telegramUpdate(ctx, api, group, me.Username, started, update)
		}
	}
	return nil
}

func (b *controller) telegramUpdate(ctx context.Context, api notify.Telegram, group int64, username string, started time.Time, update telegramUpdate) {
	allowed := func(message *telegramMessage) bool {
		return message != nil && message.Chat.ID == group && (message.Chat.Type == "group" || message.Chat.Type == "supergroup")
	}
	message := update.Message
	if update.Callback != nil {
		message = update.Callback.Message
	}
	if !allowed(message) {
		return
	}
	deliver := func(edit bool, text string, rows [][]button) error {
		var keyboard [][]map[string]string
		for _, row := range rows {
			var buttons []map[string]string
			for _, choice := range row {
				buttons = append(buttons, map[string]string{"text": choice.label, "callback_data": choice.id})
			}
			keyboard = append(keyboard, buttons)
		}
		request := map[string]any{"chat_id": group, "text": notify.Clip(text, 4096)}
		method := "sendMessage"
		if edit {
			method = "editMessageText"
			request["message_id"] = message.ID
		} else if message.ThreadID != 0 {
			request["message_thread_id"] = message.ThreadID
		}
		if len(keyboard) > 0 {
			request["reply_markup"] = map[string]any{"inline_keyboard": keyboard}
		}
		sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return api.Call(sendCtx, method, request, nil)
	}
	send := func(text string, rows [][]button) error {
		return deliver(false, text, rows)
	}
	reviewUpdate := func(user int64, actor, tag string) {
		b.telegramApproval(ctx, api, group, user, actor, "self-update", tag, "Confirm USM update", send)
	}
	if callback := update.Callback; callback != nil {
		if callback.From.ID == 0 || callback.From.IsBot || !strings.HasPrefix(callback.Data, "usm:") {
			return
		}
		answer := func(text string) {
			answerCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			if err := api.Call(answerCtx, "answerCallbackQuery", map[string]string{"callback_query_id": callback.ID, "text": text}, nil); err != nil {
				b.report(err)
			}
		}
		actor := "telegram:" + strconv.FormatInt(callback.From.ID, 10)
		if !b.start(func() {
			if data, ok := strings.CutPrefix(callback.Data, "usm:edit:"); ok {
				token, action, _ := strings.Cut(data, ":")
				item, warning := b.takePending(actor, token, true)
				answer(warning)
				if warning != "" {
					return
				}
				b.editSchedule(ctx, actor, item.draft, action, func(text string, rows [][]button) error {
					err := deliver(true, text, rows)
					if errors.Is(err, notify.ErrMessageUnchanged) {
						return nil
					}
					if err != nil {
						return send(text, rows)
					}
					return nil
				})
				return
			}
			answer("")
			if callback.Data == "usm:recheck:upgrade" {
				b.telegramApproval(ctx, api, group, callback.From.ID, actor, "retry", "", "Retry once", send)
				return
			}
			if tag, ok := strings.CutPrefix(callback.Data, "usm:self-update:"); ok && release.Valid(tag) {
				reviewUpdate(callback.From.ID, actor, tag)
				return
			}
			if callback.Data == "usm:menu:usm_update" {
				reviewUpdate(callback.From.ID, actor, "")
				return
			}
			b.button(ctx, actor, callback.Data, send, send)
		}) {
			answer("USM is busy. Try again shortly.")
		}
		return
	}
	if message.From.ID == 0 || message.From.IsBot || message.Date < started.Unix() {
		return
	}
	text, ok := strings.CutPrefix(message.Text, "/")
	if !ok {
		return
	}
	name, argument := text, ""
	if i := strings.IndexFunc(text, unicode.IsSpace); i >= 0 {
		name, argument = text[:i], text[i:]
	}
	if command, mention, hasMention := strings.Cut(name, "@"); hasMention {
		if !strings.EqualFold(username, mention) {
			return
		}
		name = command
	}
	if _, ok := b.findCommand(name); !ok {
		return
	}
	actor := "telegram:" + strconv.FormatInt(message.From.ID, 10)
	if !b.start(func() {
		if name == "usm_update" && strings.TrimSpace(argument) == "" {
			reviewUpdate(message.From.ID, actor, "")
			return
		}
		b.prepare(ctx, actor, name, argument, send)
	}) {
		b.reply(send, "USM is busy. Try again shortly.", nil)
	}
}

func (b *controller) telegramApproval(ctx context.Context, api notify.Telegram, group, user int64, actor, command, argument, label string, send reply) {
	authorize := func(ctx context.Context) error {
		if command == "self-update" {
			return nil
		}
		var admins []struct {
			User   telegramUser `json:"user"`
			Status string       `json:"status"`
		}
		lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := api.Call(lookup, "getChatAdministrators", map[string]int64{"chat_id": group}, &admins); err != nil {
			return fmt.Errorf("Cannot verify Telegram group administrators. Try again later.")
		}
		for _, admin := range admins {
			if admin.User.ID == user && !admin.User.IsBot && (admin.Status == "creator" || admin.Status == "administrator") {
				return nil
			}
		}
		return fmt.Errorf("Only a Telegram group administrator can approve this action.")
	}
	if err := authorize(ctx); err != nil {
		b.reply(send, chatError(err), nil)
		return
	}
	text, apply, err := b.action(ctx, command, argument)
	if err != nil {
		b.reply(send, chatError(err), nil)
		return
	}
	if apply == nil {
		b.reply(send, text, nil)
		return
	}
	b.offerConfirmation(actor, text, label, func(ctx context.Context, actor string) (string, error) {
		if err := authorize(ctx); err != nil {
			return "", err
		}
		return apply(ctx, actor)
	}, send)
}
