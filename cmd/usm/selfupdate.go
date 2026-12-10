package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/bot"
	"github.com/teinfai/Universal-server-manager/internal/config"
	"github.com/teinfai/Universal-server-manager/internal/notify"
	"github.com/teinfai/Universal-server-manager/internal/release"
)

func canUpdateUSM(target string) bool {
	if target == version && release.Valid(target) {
		_, err := os.Stat("/etc/usm/.install-pending")
		return err == nil
	}
	return release.Newer(target, version)
}

func latestUSM(ctx context.Context, expected string) (string, error) {
	latest, err := release.Latest(ctx)
	if err != nil {
		return "", err
	}
	if expected != "" && latest != expected {
		return "", errors.New("The available USM release changed. Open Check USM in the menu to review the new version.")
	}
	return latest, nil
}

func selfUpdatePreview(ctx context.Context, path string, c *config.Config, tag string) (string, bot.Confirm, error) {
	if path != configPath || c.Alerts.Provider != "telegram" {
		return "", nil, errors.New("Use the configured Telegram bot on the USM controller.")
	}
	tag, err := latestUSM(ctx, tag)
	if err != nil {
		return "", nil, err
	}
	if !canUpdateUSM(tag) {
		return release.Status(version, tag), nil, nil
	}
	text := fmt.Sprintf("Update USM on %s from %s to %s? The USM bot will restart. GitLab will keep running.", c.ServerName, version, tag)
	if c.SSH.Host != "localhost" && c.SSH.Host != "127.0.0.1" {
		text += fmt.Sprintf("\nFirst install the matching helper on the GitLab host:\ncurl -fsSL %s/download/%s/install.sh | sudo bash -s -- --install-helper %s %s", release.Downloads, tag, c.SSH.User, c.GitLab.BackupDir)
	}
	return text, func(ctx context.Context, actor string) (string, error) {
		current, err := config.Load(path)
		if err != nil {
			return "", err
		}
		if c.Telegram != current.Telegram || current.Alerts.Provider != "telegram" || current.SSH != c.SSH || current.GitLab != c.GitLab || current.ServerName != c.ServerName {
			return "", errors.New("USM settings changed. Request a new preview.")
		}
		cmd := exec.CommandContext(ctx, "sudo", "-n", "--", "/usr/local/bin/usm", "queue-self-update", version, tag)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("Could not start the USM update: %s (%w)", out, err)
		}
		fmt.Fprintf(os.Stderr, "USM update %s to %s confirmed by %s\n", version, tag, actor)
		return "", nil
	}, nil
}

func selfUpdateWorker(command, from, target string) error {
	if os.Geteuid() != 0 {
		return errors.New("USM update worker requires root")
	}
	if !release.Valid(from) || !release.Valid(target) {
		return errors.New("Invalid USM release tag")
	}
	c, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if c.Alerts.Provider != "telegram" || !strings.HasPrefix(c.Telegram.ChatID, "-") {
		return errors.New("A Telegram group is required")
	}
	if from != version || !canUpdateUSM(target) {
		err = errors.New("The installed USM version has changed or is already current.")
	} else {
		_, err = latestUSM(context.Background(), target)
	}
	if command == "queue-self-update" {
		if err != nil {
			return err
		}
		cmd := exec.Command("/usr/bin/systemd-run", "--collect", "--unit=usm-self-update", "/usr/local/bin/usm", "apply-self-update", from, target)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run()
	}
	if err == nil {
		if sendErr := sendUpdateNotice(c, "Preparing USM "+target+". Downloading and verifying the installer.", false); sendErr != nil {
			fmt.Fprintln(os.Stderr, "Could not send USM update progress:", sendErr)
		}
		err = installConfirmedRelease(target)
	}
	if err != nil {
		message := "USM update to " + target + " failed. " + err.Error() + "\nFor details on the host, run journalctl -u usm-self-update."
		if sendErr := sendUpdateNotice(c, message, true); sendErr != nil {
			fmt.Fprintln(os.Stderr, "Could not send USM update result:", sendErr)
		}
	}
	return err
}

func sendUpdateNotice(c *config.Config, message string, showCheck bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sender := notify.FromConfig(c)
	message = c.ServerName + ": " + message
	if !showCheck {
		return sender.Send(ctx, message)
	}
	api := notify.Telegram{BotToken: c.Telegram.BotToken, ChatID: c.Telegram.ChatID}
	return api.Call(ctx, "sendMessage", map[string]any{
		"chat_id": api.ChatID, "text": notify.Clip(sender.Redact(message), 4096),
		"reply_markup": map[string]any{"inline_keyboard": [][]map[string]string{{{"text": "Check USM", "callback_data": "usm:menu:usm_check"}}}},
	}, nil)
}

func reportInstalledUSM(alreadyInstalled bool) error {
	c, err := config.Load(configPath)
	if err != nil {
		return err
	}
	message := "USM update complete. Installed version: " + version + "."
	if alreadyInstalled {
		message = "USM " + version + " is already installed."
	}
	return sendUpdateNotice(c, message, false)
}

func installConfirmedRelease(target string) error {
	dir, err := os.MkdirTemp("", "usm-release-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	script := filepath.Join(dir, "install.sh")
	for _, file := range []string{"SHA256SUMS", "install.sh"} {
		download := exec.Command("/usr/bin/curl", "--proto", "=https", "--proto-redir", "=https", "-fsSL", "--max-time", "60", "-o", filepath.Join(dir, file), release.Downloads+"/download/"+target+"/"+file)
		download.Stderr = os.Stderr
		if err := download.Run(); err != nil {
			return fmt.Errorf("Could not download %s: %w", file, err)
		}
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		return err
	}
	data, err := os.ReadFile(script)
	if err != nil {
		return err
	}
	expected := fmt.Sprintf("%x  install.sh", sha256.Sum256(data))
	if !strings.Contains("\n"+string(manifest)+"\n", "\n"+expected+"\n") {
		return errors.New("USM installer checksum did not match")
	}
	cmd := exec.Command("/bin/bash", script, "--update")
	cmd.Env = append(os.Environ(), "USM_CONFIRMED_FROM="+version, "USM_CONFIRMED_TARGET="+target)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			switch exit.ExitCode() {
			case 75:
				return errors.New("The server is busy. Try again after the current USM job finishes.")
			case 65:
				return errors.New("An installation check failed. Review the host log before trying again.")
			}
		}
		return fmt.Errorf("The installer did not finish: %w", err)
	}
	return nil
}
