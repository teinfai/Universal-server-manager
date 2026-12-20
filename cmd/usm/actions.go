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

func changeSchedule(before, after config.Schedule) settingsEdit {
	return func(s *config.Settings) error {
		if s.Schedule != before {
			return errors.New("schedule changed since this request was opened. Open /schedule again")
		}
		s.Schedule = after
		return nil
	}
}

func planSettings(c *config.Config, command string, args []string) (string, settingsEdit, error) {
	settings := config.Settings{Schedule: c.Schedule, OSPatch: c.OSPatch, Digest: c.Alerts.Digest, LogRetentionDays: c.LogRetentionDays}
	var edit settingsEdit
	switch command {
	case "schedule":
		if len(args) != 0 {
			next := c.Schedule
			if len(args) == 4 && (args[3] == "check" || args[3] == "auto") {
				minutes, err := strconv.Atoi(args[0])
				if err != nil {
					return "", nil, errors.New("check interval must be a number of minutes")
				}
				next.CheckMinutes = minutes
				auto := args[3] == "auto"
				next.AutoPatch, next.AutoMinor, next.AutoMajor = auto, auto, auto
				args = args[1:3]
			}
			if len(args) != 2 {
				return "", nil, errors.New("use schedule <start-HH:MM> <end-HH:MM> or schedule <check-minutes> <start-HH:MM> <end-HH:MM> <check|auto>")
			}
			next.Start, next.End = args[0], args[1]
			edit = changeSchedule(c.Schedule, next)
			if err := edit(&settings); err != nil {
				return "", nil, err
			}
		}
		return settings.Schedule.Summary(), edit, settings.Validate()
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
		} else if c.Alerts.Provider == "telegram" {
			message += " Telegram reports every GitLab check and upgrade result, even when the daily summary is off."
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
	save := func(actor, command string, edit settingsEdit) error {
		if err := config.Change(path, edit); err != nil {
			return err
		}
		audit := job.New(c)
		defer audit.Close()
		if err := audit.Audit(actor, command+" changed"); err != nil {
			return fmt.Errorf("settings saved but audit log failed: %w", err)
		}
		return nil
	}
	saveSchedule := func(actor string, before, after config.Schedule) error {
		return save(actor, "schedule", changeSchedule(before, after))
	}
	err := bot.Run(ctx, c, version, path, saveSchedule, func(ctx context.Context, command, argument string) (string, bot.Confirm, error) {
		current, err := config.Load(path)
		if err != nil {
			return "", nil, err
		}
		j := job.New(current)
		defer j.Close()
		switch command {
		case "self-update":
			if current.Telegram != c.Telegram {
				return "", nil, errors.New("Telegram settings changed. Restart the bot.")
			}
			return selfUpdatePreview(ctx, path, current, argument)
		case "status":
			text, err := j.StatusText(ctx)
			return text, nil, err
		case "check":
			text, err := j.Check(true)
			return text, nil, err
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
			} else {
				text += "\nUSM removes the recorded backup before creating a new one. If the new backup fails, installation stops and you may have no recovery copy."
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
				if command == "schedule" && current.Alerts.Provider == "discord" {
					text += "\nFor a daily check at 02:00 with automatic upgrades, enter 1440 02:00 04:30 auto."
				} else if command == "alerts" && current.Alerts.Provider == "discord" {
					text += "\nTo change the daily summary, enter a time like 09:00 or off in settings."
				}
				return text, nil, nil
			}
			return text, func(_ context.Context, actor string) (string, error) {
				return text, save(actor, command, edit)
			}, nil
		}
		return "", nil, errors.New("unknown command")
	})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
