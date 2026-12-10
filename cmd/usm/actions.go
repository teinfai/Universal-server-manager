package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/teinfai/Universal-server-manager/internal/bot"
	"github.com/teinfai/Universal-server-manager/internal/config"
	"github.com/teinfai/Universal-server-manager/internal/job"
)

type settingsEdit func(*config.Settings) error

func planSettings(c *config.Config, command string, args []string) (string, settingsEdit, error) {
	settings := config.Settings{Schedule: c.Schedule, OSPatch: c.OSPatch, Digest: c.Alerts.Digest, LogRetentionDays: c.LogRetentionDays}
	var edit settingsEdit
	switch command {
	case "schedule":
		if len(args) != 0 {
			if len(args) != 4 || (args[3] != "check" && args[3] != "auto") {
				return "", nil, errors.New("use schedule <check-minutes> <start-HH:MM> <end-HH:MM> <check|auto>")
			}
			minutes, err := strconv.Atoi(args[0])
			if err != nil {
				return "", nil, errors.New("check interval must be a number of minutes")
			}
			edit = func(s *config.Settings) error {
				if s.Schedule != c.Schedule {
					return errors.New("schedule changed since this request was opened")
				}
				s.Schedule.CheckMinutes, s.Schedule.Start, s.Schedule.End, s.Schedule.AutoPatch = minutes, args[1], args[2], args[3] == "auto"
				return nil
			}
			if err := edit(&settings); err != nil {
				return "", nil, err
			}
		}
		policy := "check only"
		if settings.Schedule.AutoPatch {
			policy = "automatic patch upgrades"
		}
		return fmt.Sprintf("Check every %d minutes. Maintenance window %s–%s (%s). Policy: %s.", settings.Schedule.CheckMinutes, settings.Schedule.Start, settings.Schedule.End, settings.Schedule.Timezone, policy), edit, settings.Validate()
	case "alerts":
		if len(args) > 1 {
			return "", nil, errors.New("use alerts <digest-HH:MM|off>")
		}
		if len(args) == 1 {
			digest := args[0]
			if digest == "off" {
				digest = ""
			}
			edit = func(s *config.Settings) error {
				if s.Digest != c.Alerts.Digest {
					return errors.New("alert timing changed since this request was opened")
				}
				s.Digest = digest
				return nil
			}
			if err := edit(&settings); err != nil {
				return "", nil, err
			}
		}
		message := fmt.Sprintf("Daily summary at %s (%s).", settings.Digest, c.Schedule.Timezone)
		if settings.Digest == "" {
			message = fmt.Sprintf("Daily summary is off. Times use %s.", c.Schedule.Timezone)
		}
		if c.Alerts.Provider == "none" {
			message = "Alert delivery is off. " + message
		} else {
			message += fmt.Sprintf(" Critical warnings and upgrade results go to %s as they happen.", c.Alerts.Provider)
		}
		return message, edit, settings.Validate()
	case "retention":
		if len(args) > 1 {
			return "", nil, errors.New("use retention <days>")
		}
		if len(args) == 1 {
			days, err := strconv.Atoi(args[0])
			if err != nil {
				return "", nil, errors.New("log retention must be a number of days")
			}
			edit = func(s *config.Settings) error { s.LogRetentionDays = days; return nil }
			settings.LogRetentionDays = days
		}
		return fmt.Sprintf("USM logs are kept for %d days.", settings.LogRetentionDays), edit, settings.Validate()
	}
	return "", nil, errors.New("unknown settings command")
}

func settingsCommand(path string, c *config.Config, command string, args []string) error {
	message, edit, err := planSettings(c, command, args)
	if err != nil {
		return err
	}
	if edit != nil {
		if err := config.Change(path, edit); err != nil {
			return err
		}
	}
	fmt.Println(message)
	return nil
}

func runBot(path string, c *config.Config) error {
	if c.Alerts.Provider == "none" {
		return nil
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	err := bot.Run(ctx, c, func(ctx context.Context, command, argument string) (string, bot.Confirm, error) {
		current, err := config.Load(path)
		if err != nil {
			return "", nil, err
		}
		j := job.New(current)
		defer j.Close()
		switch command {
		case "usm_check":
			latest, err := latestUSM(ctx, "")
			if err != nil {
				return "", nil, fmt.Errorf("Installed USM: %s\nCould not check the latest release: %w", version, err)
			}
			return usmReleaseStatus(latest), nil, nil
		case "self-update":
			if current.Telegram != c.Telegram {
				return "", nil, errors.New("Telegram settings changed. Restart the bot.")
			}
			return selfUpdatePreview(ctx, path, current, argument)
		case "status":
			text, err := j.StatusText()
			return text, nil, err
		case "check":
			plan, err := j.Check()
			return plan.String(), nil, err
		case "window":
			text, err := j.Window()
			return text, nil, err
		case "upgrade", "retry":
			var plan job.Plan
			retry := command == "retry"
			if retry {
				if current.Alerts.Provider != "telegram" || current.Telegram != c.Telegram {
					return "", nil, errors.New("Telegram settings changed. Restart the bot before retrying.")
				}
				plan, err = j.RetryPreview()
			} else {
				plan, err = j.Preview()
				if err == nil && plan.PauseReason != "" {
					return "GitLab upgrades are paused.\nRecorded reason: " + plan.PauseReason, nil, bot.ErrUpgradePaused
				}
			}
			if err != nil || plan.Next == "" {
				return plan.String(), nil, err
			}
			text := plan.String() + "\nGitLab restarts during installation. Check active CI jobs before confirming."
			if retry {
				text += "\nRetry once clears the pause after a successful upgrade."
			}
			return text, func(_ context.Context, actor string) (string, error) {
				latest, err := config.Load(path)
				if err != nil {
					return "", err
				}
				if retry && (latest.Alerts.Provider != "telegram" || latest.Telegram != current.Telegram || latest.SSH != current.SSH || latest.GitLab != current.GitLab || latest.StateDir != current.StateDir) {
					return "", errors.New("USM settings changed. Open a new upgrade preview.")
				}
				upgrade := job.New(latest)
				defer upgrade.Close()
				_, outcome := upgrade.Upgrade(plan, actor)
				return outcome, nil
			}, nil
		case "schedule", "alerts":
			text, edit, err := planSettings(current, command, strings.Fields(argument))
			if err != nil {
				return text, nil, err
			}
			if edit == nil {
				if command == "schedule" {
					text += "\nTo change it, supply check minutes, start, end, and check or auto. Example: 240 02:00 04:30 auto."
				} else if current.Alerts.Provider == "discord" {
					text += "\nTo change the daily summary, enter a time like 09:00 or off in settings."
				}
				return text, nil, nil
			}
			return text, func(_ context.Context, actor string) (string, error) {
				if err := config.Change(path, edit); err != nil {
					return "", err
				}
				audit := job.New(current)
				defer audit.Close()
				if err := audit.Audit(actor, command+" changed"); err != nil {
					return "", fmt.Errorf("settings saved but audit log failed: %w", err)
				}
				return text, nil
			}, nil
		}
		return "", nil, errors.New("unknown command")
	})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
