package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/notify"
	"github.com/teinfai/Universal-server-manager/internal/release"
	"github.com/teinfai/Universal-server-manager/internal/state"
)

func (j *Job) noticeInstalled(installed string) bool {
	n := j.state.USMNotice
	return n != nil && (installed == n.Tag || release.Newer(installed, n.Tag))
}

func (j *Job) updateReleaseNotice(installed string, discover bool) error {
	if j.config.Alerts.Provider != "telegram" || !release.Valid(installed) {
		return nil
	}
	if _, err := os.Stat("/etc/usm/.install-pending"); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	api := notify.Telegram{BotToken: j.config.Telegram.BotToken, ChatID: j.config.Telegram.ChatID}
	n := j.state.USMNotice
	if n != nil && n.Chat != api.ChatID {
		j.state.USMNotice = nil
		if err := j.save(); err != nil {
			return err
		}
		n = nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	retire := func(text string) error {
		request := map[string]any{"chat_id": api.ChatID, "message_id": n.MessageID}
		if err := api.Call(ctx, "deleteMessage", request, nil); err != nil && !errors.Is(err, notify.ErrMessageGone) {
			request["text"] = text
			request["reply_markup"] = map[string]any{"inline_keyboard": [][]any{}}
			if err := api.Call(ctx, "editMessageText", request, nil); err != nil && !errors.Is(err, notify.ErrMessageGone) && !errors.Is(err, notify.ErrMessageUnchanged) {
				return err
			}
		}
		j.state.USMNotice = nil
		return j.save()
	}
	if j.noticeInstalled(installed) {
		if err := retire(j.config.ServerName + ": USM " + installed + " is installed."); err != nil {
			return err
		}
		n = nil
	}
	if !discover {
		return nil
	}
	tag, err := release.Latest(ctx)
	if err != nil {
		return err
	}
	if n != nil && n.Tag != tag {
		if err := retire(j.config.ServerName + ": This USM release notice is out of date."); err != nil {
			return err
		}
	}
	if !release.Newer(tag, installed) || j.state.USMNotice != nil {
		return nil
	}
	text := fmt.Sprintf("%s: USM %s → %s is available.", j.config.ServerName, installed, tag)
	request := map[string]any{"chat_id": api.ChatID, "text": text}
	if strings.HasPrefix(api.ChatID, "-") {
		request["reply_markup"] = map[string]any{"inline_keyboard": [][]map[string]string{{{"text": "Update USM", "callback_data": "usm:self-update:" + tag}}}}
	} else {
		request["text"] = text + " To install it on the host, run sudo usm update."
	}
	var message struct {
		ID int64 `json:"message_id"`
	}
	if err := api.Call(ctx, "sendMessage", request, &message); err != nil {
		return err
	}
	if message.ID <= 0 {
		return errors.New("Telegram did not return a message ID")
	}
	j.state.USMNotice = &state.ReleaseNotice{Tag: tag, Chat: api.ChatID, MessageID: message.ID}
	return j.save()
}
