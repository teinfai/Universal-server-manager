package bot

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/config"
	"github.com/teinfai/Universal-server-manager/internal/notify"
	"github.com/teinfai/Universal-server-manager/internal/release"
	"github.com/teinfai/Universal-server-manager/internal/state"
)

type Action func(ctx context.Context, command, argument string) (string, Confirm, error)

type Confirm func(ctx context.Context, actor string) (string, error)

type SaveSchedule func(actor string, before, after config.Schedule) error

var ErrUpgradePaused = errors.New("GitLab upgrades are paused")

type command struct {
	name        string
	label       string
	description string
	setting     bool
}

const confirmationTTL = 5 * time.Minute

type button struct {
	label string
	id    string
}

type reply func(text string, rows [][]button) error

type confirmation struct {
	actor   string
	expires time.Time
	apply   Confirm
	draft   *scheduleDraft
}

type controller struct {
	configPath   string
	version      string
	commands     []command
	action       Action
	saveSchedule SaveSchedule
	sender       notify.Sender
	workers      chan struct{}
	mu           sync.Mutex
	pending      map[string]confirmation
}

func Run(ctx context.Context, c *config.Config, version, configPath string, saveSchedule SaveSchedule, action Action) error {
	b := &controller{
		configPath: configPath,
		version:    version,
		commands: []command{
			{"menu", "Menu", "Open the USM menu", false},
			{"status", "Status", "Show the current GitLab and USM status", false},
			{"check", "Check GitLab updates", "Check for a GitLab update", false},
			{"upgrade", "Upgrade", "Review and confirm the next GitLab upgrade", false},
			{"schedule", "Schedule", "View or change the maintenance schedule", true},
			{"alerts", "Alerts", "View or change alert timing", true},
			{"window", "Recommend a window", "Find quiet times for GitLab maintenance", false},
		},
		action:       action,
		saveSchedule: saveSchedule,
		sender:       notify.FromConfig(c),
		workers:      make(chan struct{}, 4),
		pending:      make(map[string]confirmation),
	}
	switch c.Alerts.Provider {
	case "", "none":
		return nil
	case "telegram":
		b.commands = append(b.commands,
			command{"help", "Help", "Get help and set up alerts", false},
			command{"usm_check", "Check USM", "Show the installed and latest USM versions", false},
			command{"usm_update", "Update USM", "Review and confirm a USM update", false},
		)
		return b.telegram(ctx, notify.Telegram{BotToken: c.Telegram.BotToken, ChatID: c.Telegram.ChatID})
	case "discord":
		return b.discord(ctx, notify.Discord{BotToken: c.Discord.BotToken, ChannelID: c.Discord.ChannelID})
	default:
		return fmt.Errorf("invalid bot provider")
	}
}

func (b *controller) start(work func()) bool {
	select {
	case b.workers <- struct{}{}:
		go func() {
			defer func() { <-b.workers }()
			work()
		}()
		return true
	default:
		return false
	}
}

func (b *controller) findCommand(name string) (command, bool) {
	for _, item := range b.commands {
		if item.name == name {
			return item, true
		}
	}
	return command{}, false
}

func (b *controller) reply(send reply, text string, rows [][]button) {
	if text == "" {
		text = "Done."
	}
	if err := send(b.sender.Redact(text), rows); err != nil {
		b.report(err)
	}
}

func (b *controller) report(err error) {
	fmt.Fprintln(os.Stderr, time.Now().Format(time.RFC3339), b.sender.Redact(err.Error()))
}

func chatError(err error) string {
	if errors.Is(err, state.ErrLocked) {
		return "Another USM operation is running. Try again when it finishes."
	}
	return err.Error()
}

func (b *controller) prepare(ctx context.Context, actor, name, argument string, send reply) {
	if ctx.Err() != nil {
		return
	}
	item, ok := b.findCommand(name)
	if !ok {
		return
	}
	if name == "menu" {
		var rows [][]button
		for i, choice := range b.commands[1:] {
			if i%2 == 0 {
				rows = append(rows, nil)
			}
			last := len(rows) - 1
			rows[last] = append(rows[last], button{choice.label, "usm:menu:" + choice.name})
		}
		b.reply(send, "GitLab maintenance", rows)
		return
	}
	argument = strings.TrimSpace(argument)
	if len(argument) > 200 {
		b.reply(send, "Settings must be 200 characters or less.", nil)
		return
	}
	if !item.setting && argument != "" {
		b.reply(send, "This command does not take any arguments.", nil)
		return
	}
	if name == "help" {
		b.reply(send, "What would you like to do?", [][]button{
			{{"GitLab schedule and upgrades", "usm:menu:schedule"}},
			{{"Set up a daily summary", "usm:menu:alerts"}},
			{{"See all commands", "usm:menu:menu"}},
		})
		return
	}
	if name == "usm_check" {
		latest, err := release.Latest(ctx)
		if err != nil {
			b.reply(send, fmt.Sprintf("Installed USM: %s\nCould not check the latest release: %v", b.version, err), nil)
			return
		}
		var rows [][]button
		if release.Newer(latest, b.version) {
			rows = [][]button{{{"Update USM", "usm:self-update:" + latest}}}
		}
		b.reply(send, release.Status(b.version, latest), rows)
		return
	}
	if name == "schedule" && argument == "" && strings.HasPrefix(actor, "telegram:") {
		b.openSchedule(actor, send)
		return
	}
	text, apply, err := b.action(ctx, name, argument)
	if errors.Is(err, ErrUpgradePaused) {
		if strings.HasPrefix(actor, "telegram:") {
			b.reply(send, text, [][]button{{{"Check again", "usm:recheck:upgrade"}}})
		} else {
			b.reply(send, text+"\nReview the failure on the host before running usm resume.", nil)
		}
		return
	}
	if err != nil {
		message := chatError(err)
		if name == "check" {
			message = "Could not check for GitLab updates. " + message
		}
		b.reply(send, message, nil)
		return
	}
	if apply == nil {
		if name == "alerts" && strings.HasPrefix(actor, "telegram:") {
			b.reply(send, text+"\nChoose a time below, or type your own. For example, /alerts 07:30 sends the group summary at 7:30 AM.", [][]button{
				{{"9 AM", "usm:alerts:09:00"}, {"6 PM", "usm:alerts:18:00"}},
				{{"Preview the summary", "usm:menu:status"}},
				{{"Turn off daily summary", "usm:alerts:off"}},
			})
			return
		}
		b.reply(send, text, nil)
		return
	}
	b.offerConfirmation(actor, text, "Confirm", apply, send)
}

func (b *controller) offerConfirmation(actor, text, label string, apply Confirm, send reply) {
	token, ok := b.savePending(confirmation{actor: actor, apply: apply})
	if !ok {
		b.reply(send, "Too many confirmations are pending. Try again shortly.", nil)
		return
	}
	rows := [][]button{{{label, "usm:confirm:" + token}, {"Cancel", "usm:cancel:" + token}}}
	b.reply(send, text+"\n\nConfirmation expires in 5 minutes.", rows)
}

func (b *controller) savePending(pending confirmation) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	for token, item := range b.pending {
		if !now.Before(item.expires) {
			delete(b.pending, token)
		}
	}
	if len(b.pending) >= 100 {
		return "", false
	}
	token := rand.Text()
	pending.expires = now.Add(confirmationTTL)
	b.pending[token] = pending
	return token, true
}

func (b *controller) takePending(actor, token string, schedule bool) (confirmation, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	item, ok := b.pending[token]
	if !ok || !time.Now().Before(item.expires) {
		delete(b.pending, token)
		return confirmation{}, "That request expired or was already used. Please open it again."
	}
	if item.actor != actor || (item.draft != nil) != schedule {
		return confirmation{}, "Only the requester can use these buttons."
	}
	delete(b.pending, token)
	return item, ""
}

func (b *controller) button(ctx context.Context, actor, id string, send, finish reply) {
	if ctx.Err() != nil {
		return
	}
	data, ok := strings.CutPrefix(id, "usm:")
	if !ok {
		return
	}
	operation, value, ok := strings.Cut(data, ":")
	if !ok {
		return
	}
	switch operation {
	case "pick-time", "schedule":
		if strings.HasPrefix(actor, "telegram:") {
			b.openSchedule(actor, send)
		}
	case "alerts":
		if strings.HasPrefix(actor, "telegram:") {
			b.prepare(ctx, actor, "alerts", value, send)
		}
	case "menu":
		b.prepare(ctx, actor, value, "", send)
	case "confirm", "cancel":
		item, message := b.takePending(actor, value, false)
		if message != "" {
			b.reply(send, message, nil)
			return
		}
		if operation == "cancel" {
			b.reply(send, "Cancelled.", nil)
			return
		}
		b.reply(send, "Confirmation received.", nil)
		text, err := item.apply(ctx, actor)
		if err != nil {
			text = chatError(err)
		}
		if text != "" {
			b.reply(finish, text, nil)
		}
	}
}
