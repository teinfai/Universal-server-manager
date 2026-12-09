package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/config"
)

var client = &http.Client{
	Timeout: 40 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type Sender struct {
	provider string
	telegram Telegram
	discord  Discord
}

func FromConfig(c *config.Config) Sender {
	return Sender{
		provider: c.Alerts.Provider,
		telegram: Telegram{BotToken: c.Telegram.BotToken, ChatID: c.Telegram.ChatID},
		discord:  Discord{BotToken: c.Discord.BotToken, ChannelID: c.Discord.ChannelID},
	}
}

func (s Sender) Send(ctx context.Context, text string) error {
	switch s.provider {
	case "", "none":
		return nil
	case "telegram":
		return s.telegram.Send(ctx, s.Redact(text))
	case "discord":
		return s.discord.Send(ctx, s.Redact(text))
	default:
		return fmt.Errorf("invalid notification provider")
	}
}

func (s Sender) Redact(text string) string {
	for _, token := range []string{s.telegram.BotToken, s.discord.BotToken} {
		if token != "" {
			text = strings.ReplaceAll(text, token, "[redacted]")
		}
	}
	return text
}

type Discord struct {
	BotToken  string
	ChannelID string
}

func (d Discord) Send(ctx context.Context, text string) error {
	body, err := json.Marshal(map[string]any{
		"content":          Clip(text, 2000),
		"allowed_mentions": map[string][]string{"parse": {}},
	})
	if err != nil {
		return fmt.Errorf("encode Discord message")
	}
	url := "https://discord.com/api/v10/channels/" + d.ChannelID + "/messages"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build Discord message request")
	}
	req.Header.Set("Authorization", "Bot "+d.BotToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "DiscordBot (https://github.com/teinfai/Universal-server-manager, 1.0)")
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("Discord could not connect")
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("Discord send message HTTP %d", res.StatusCode)
	}
	return nil
}

func Clip(text string, limit int) string {
	units := 0
	last := 0
	for i, r := range text {
		if units >= limit {
			return text[:last] + "…"
		}
		last = i
		units++
		if r > 0xffff {
			units++
		}
	}
	if units > limit {
		return text[:last] + "…"
	}
	return text
}
