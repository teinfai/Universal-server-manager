package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

var ErrMessageGone = errors.New("Telegram message no longer exists")
var ErrMessageUnchanged = errors.New("Telegram message already updated")

type Telegram struct {
	BotToken string
	ChatID   string
}

func (t Telegram) Call(ctx context.Context, method string, input, output any) error {
	if input == nil {
		input = struct{}{}
	}
	body, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("encode Telegram %s request", method)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+t.BotToken+"/"+method, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build Telegram %s request", method)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("Telegram %s could not connect", method)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		if res.StatusCode == http.StatusBadRequest && (method == "deleteMessage" || method == "editMessageText") {
			var failure struct{ Description string }
			if json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&failure) == nil {
				switch {
				case strings.Contains(failure.Description, "message to delete not found"), strings.Contains(failure.Description, "message to edit not found"):
					return ErrMessageGone
				case strings.Contains(failure.Description, "message is not modified"):
					return ErrMessageUnchanged
				}
			}
		}
		return fmt.Errorf("Telegram %s HTTP %d", method, res.StatusCode)
	}
	var result struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&result); err != nil || !result.OK {
		return fmt.Errorf("Telegram %s returned an invalid response", method)
	}
	if output != nil {
		if err := json.Unmarshal(result.Result, output); err != nil {
			return fmt.Errorf("Telegram %s returned an invalid result", method)
		}
	}
	return nil
}

func (t Telegram) Send(ctx context.Context, text string) error {
	_, err := t.Update(ctx, 0, text)
	return err
}

func (t Telegram) Update(ctx context.Context, id int64, text string) (int64, error) {
	request := map[string]any{"chat_id": t.ChatID, "text": Clip(text, 4096)}
	if id > 0 {
		request["message_id"] = id
		err := t.Call(ctx, "editMessageText", request, nil)
		if errors.Is(err, ErrMessageUnchanged) {
			return id, nil
		}
		if !errors.Is(err, ErrMessageGone) {
			return id, err
		}
		delete(request, "message_id")
	}
	var message struct {
		ID int64 `json:"message_id"`
	}
	if err := t.Call(ctx, "sendMessage", request, &message); err != nil {
		return 0, err
	}
	return message.ID, nil
}
