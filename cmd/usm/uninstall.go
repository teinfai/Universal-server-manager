package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/config"
	"github.com/teinfai/Universal-server-manager/internal/remote"
	"github.com/teinfai/Universal-server-manager/internal/state"
	"golang.org/x/sys/unix"
)

func uninstall() error {
	if os.Geteuid() != 0 {
		return errors.New("run with sudo: sudo usm uninstall")
	}
	c, err := config.Load(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	local := c != nil && (c.SSH.Host == "127.0.0.1" || c.SSH.Host == "localhost")
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return err
	}
	fmt.Fprint(terminal, "Also delete USM settings, state and logs? [y/N] ")
	answer, err := bufio.NewReader(terminal).ReadString('\n')
	terminal.Close()
	if err != nil {
		return err
	}
	purge := strings.EqualFold(strings.TrimSpace(answer), "y")
	if c != nil {
		lock, err := uninstallLock(c.StateDir)
		if err != nil {
			return err
		}
		defer lock.Close()
		s, err := state.Load(c.StateDir)
		if err != nil {
			return err
		}
		if s.ActiveStep != "" {
			client := remote.Client{Config: c.SSH, Logf: func(string) {}}
			defer client.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := client.Connect(ctx); err != nil {
				return err
			}
			status, err := client.Poll(ctx, s.ActiveStep)
			if err != nil || !remote.Terminal(status) {
				return errors.New("GitLab step is active or its outcome is unavailable; check USM status before uninstalling")
			}
		}
	}
	for _, unit := range []string{"usm.timer", "usm-bot.service"} {
		if _, err := os.Stat("/etc/systemd/system/" + unit); err == nil {
			if err := systemctl("disable", "--now", unit); err != nil {
				return err
			}
		}
	}
	paths := []string{"/etc/systemd/system/usm.timer", "/etc/systemd/system/usm.service", "/etc/systemd/system/usm-bot.service", "/etc/sudoers.d/usm-self-update", "/usr/local/bin/usm", "/etc/usm/.install-pending"}
	if local {
		if c.SSH.User == "usm" {
			executable, err := os.Executable()
			if err != nil {
				return err
			}
			cmd := exec.Command("runuser", "-u", "usm", "--", executable, "remove-local-key", c.SSH.KeyFile+".pub")
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				return err
			}
		}
		paths = append(paths, "/etc/sudoers.d/usm", "/etc/usm-backup-dir", "/usr/local/sbin/usm-step.sh", "/usr/local/sbin/usm-activity.sh", "/usr/local/sbin/usm-os.sh")
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	if purge {
		dirs := []string{"/etc/usm", "/var/lib/usm", "/var/log/usm"}
		if local {
			dirs = append(dirs, "/var/lib/usm-remote", "/var/log/usm-remote")
		}
		for _, dir := range dirs {
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
		}
	}
	if !local {
		fmt.Println("If the GitLab helper is on another host, remove its USM authorized key, /etc/sudoers.d/usm, /etc/usm-backup-dir, /usr/local/sbin/usm-step.sh, /usr/local/sbin/usm-activity.sh, and /usr/local/sbin/usm-os.sh there.")
	}
	return nil
}

func uninstallLock(dir string) (*os.File, error) {
	path := filepath.Join(dir, "usm.lock")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if err := exec.Command("runuser", "-u", "usm", "--", "touch", "--", path).Run(); err != nil {
			return nil, err
		}
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errors.New("a USM job is running; retry uninstall after it finishes")
		}
		return nil, err
	}
	return file, nil
}

func systemctl(args ...string) error {
	cmd := exec.Command("systemctl", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func removeLocalSSHKey(publicPath string) error {
	public, err := os.ReadFile(publicPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	account, err := user.Lookup("usm")
	if err != nil {
		return err
	}
	path := filepath.Join(account.HomeDir, ".ssh", "authorized_keys")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	key := strings.TrimSpace(string(public))
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != key {
			lines = append(lines, line)
		}
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".authorized_keys-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.WriteString(strings.Join(lines, "\n")); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
