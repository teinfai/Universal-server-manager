package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/config"
)

//go:embed usm-step.sh activity.sh os-maintenance.sh
var helperFiles embed.FS

func VerifyHelper(ssh config.SSH) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := Client{Config: ssh}
	defer client.Close()
	if err := client.Connect(ctx); err != nil {
		return err
	}
	for source, target := range map[string]string{"usm-step.sh": "usm-step.sh", "activity.sh": "usm-activity.sh", "os-maintenance.sh": "usm-os.sh"} {
		data, err := helperFiles.ReadFile(source)
		if err != nil {
			return err
		}
		path := "/usr/local/sbin/" + target
		out, err := client.Exec(ctx, "sha256sum "+path)
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) != fmt.Sprintf("%x  %s", sha256.Sum256(data), path) {
			return errors.New("install the matching helper on the GitLab host before confirming")
		}
	}
	return nil
}

func LocalPlatform() (string, error) {
	script, err := helperFiles.ReadFile("os-maintenance.sh")
	if err != nil {
		return "", err
	}
	cmd := exec.Command("/bin/bash", "-s", "--", "platform")
	cmd.Stdin = bytes.NewReader(script)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("detect local OS: %s (%w)", strings.TrimSpace(string(output)), err)
	}
	return strings.TrimSpace(string(output)), nil
}

func InstallHelper(user, dir string) error {
	if os.Geteuid() != 0 {
		return errors.New("install-helper requires sudo")
	}
	if _, err := LocalPlatform(); err != nil {
		return err
	}
	if !regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`).MatchString(user) {
		return errors.New("invalid SSH user")
	}
	uid, err := exec.Command("id", "-u", user).Output()
	if err != nil {
		return errors.New("SSH user does not exist")
	}
	gitUID, err := exec.Command("id", "-u", "git").Output()
	if err != nil {
		return errors.New("GitLab's git account does not exist")
	}
	if strings.TrimSpace(string(uid)) == "0" || string(uid) == string(gitUID) {
		return errors.New("install-helper requires an SSH account distinct from root and GitLab's git account")
	}
	if config.Validate("backup dir", dir) != nil || dir == "/" || filepath.Clean(dir) != dir {
		return errors.New("invalid GitLab backup directory")
	}
	for _, file := range []struct{ source, target string }{
		{"usm-step.sh", "/usr/local/sbin/usm-step.sh"},
		{"activity.sh", "/usr/local/sbin/usm-activity.sh"},
		{"os-maintenance.sh", "/usr/local/sbin/usm-os.sh"},
	} {
		data, err := helperFiles.ReadFile(file.source)
		if err != nil {
			return err
		}
		if err := writeHelperFile(file.target, data, 0755, nil); err != nil {
			return err
		}
	}
	if err := writeHelperFile("/etc/usm-backup-dir", []byte(dir+"\n"), 0600, nil); err != nil {
		return err
	}
	rule := []byte(fmt.Sprintf("%s ALL=(root) NOPASSWD: /usr/local/sbin/usm-step.sh\n", user))
	return writeHelperFile("/etc/sudoers.d/usm", rule, 0440, func(path string) error {
		output, err := exec.Command("visudo", "-cf", path).CombinedOutput()
		if err != nil {
			return fmt.Errorf("validate USM sudoers rule: %w: %s", err, output)
		}
		return nil
	})
}

func writeHelperFile(path string, data []byte, mode os.FileMode, validate func(string) error) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".usm-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Chmod(mode); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if validate != nil {
		if err := validate(file.Name()); err != nil {
			return err
		}
	}
	return os.Rename(file.Name(), path)
}
