package job

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/teinfai/Universal-server-manager/internal/config"
	"github.com/teinfai/Universal-server-manager/internal/state"
)

func installUnchanged(base string) string {
	return "Failed at Install. Nothing changed, GitLab is still " + base + ".\nUpdates stopped. When checked: usm resume"
}

func backupMatchesDir(backup state.Backup, dir string) bool {
	file := filepath.Base(backup.EtcTar)
	return config.Validate("backup name", backup.Name) == nil && config.Validate("etc file", file) == nil &&
		backup.EtcTar == dir+"/"+backup.Name+"-etc/"+file
}

func (j *Job) checkBackup(b state.Backup) error {
	if _, err := j.remote.Privileged(context.Background(), "backup-ready", j.config.GitLab.BackupDir, b.Name, filepath.Base(b.EtcTar)); err != nil {
		return fmt.Errorf("cannot verify the recorded data and configuration backup: %w", err)
	}
	return nil
}

func (j *Job) checkSpace(check string, args ...string) error {
	target := "installer"
	if check == "backup-space" {
		target = "backup"
	}
	output, err := j.remote.Privileged(context.Background(), check, args...)
	if err != nil {
		return fmt.Errorf("cannot verify space for the GitLab %s: %w", target, err)
	}
	output = strings.TrimSpace(output)
	if output == "" {
		return fmt.Errorf("the GitLab host did not report %s space", target)
	}
	if output != "ok" {
		return errors.New(output)
	}
	return nil
}
