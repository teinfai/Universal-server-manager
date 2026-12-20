package job

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/teinfai/Universal-server-manager/internal/config"
	"github.com/teinfai/Universal-server-manager/internal/gitlab"
	"github.com/teinfai/Universal-server-manager/internal/state"
)

func (j *Job) RetryPreview() (Plan, error) {
	lock, err := j.begin()
	if err != nil {
		return Plan{}, err
	}
	defer lock.Close()
	p, err := j.retryPlan(true)
	return p.Plan, err
}

func installUnchanged(base string) string {
	return "Failed at Install. Nothing changed, GitLab is still " + base + ".\nUpdates stopped. When checked: usm resume"
}

func backupMatchesDir(backup state.Backup, dir string) bool {
	file := filepath.Base(backup.EtcTar)
	return config.Validate("backup name", backup.Name) == nil && config.Validate("etc file", file) == nil &&
		backup.EtcTar == dir+"/"+backup.Name+"-etc/"+file
}

func (j *Job) retryEligible() error {
	s := j.state
	if !s.Stopped {
		return errors.New("Upgrades are already enabled. Open Upgrade again.")
	}
	if s.ActiveStep != "" || s.UpgradePhase != "" || s.OSInProgress {
		return errors.New("A previous operation is unfinished. Check the host before resuming.")
	}
	backup := s.LastBackup
	version, err := gitlab.ParseVersion(backup.Version)
	_, timeErr := time.Parse(time.RFC3339, s.LastRun.Time)
	if err != nil || timeErr != nil || s.StopReason != "Failed at Install" || s.LastRun.Result != "failed" || s.LastRun.Detail != installUnchanged(version.Base) {
		return errors.New("USM could not verify that the failed install left GitLab on its previous version. Review the failure on the host.")
	}
	if !backupMatchesDir(backup, j.config.GitLab.BackupDir) {
		return errors.New("USM has no matching recovery backup. Check the host before resuming.")
	}
	return nil
}

func (j *Job) retryPlan(preview bool) (packagePlan, error) {
	var p packagePlan
	if err := j.retryEligible(); err != nil {
		return p, err
	}
	if err := j.connect(); err != nil {
		return p, fmt.Errorf("cannot check the GitLab host: %w", err)
	}
	p, err := j.discover(preview, !preview)
	if err != nil {
		return p, err
	}
	backup := j.state.LastBackup
	if backup.Package != p.pkg || backup.Version != p.Installed {
		return p, errors.New("The installed GitLab package differs from the recovery backup. Review it on the host.")
	}
	if p.Next == "" {
		return p, errors.New("No newer package is available on the upgrade path. Upgrades remain paused.")
	}
	if err := j.preflight(); err != nil {
		return p, err
	}
	dir := j.config.GitLab.BackupDir
	if err := j.checkBackup(backup); err != nil {
		return p, err
	}
	if err := j.checkSpace("backup-space", dir); err != nil {
		return p, fmt.Errorf("fresh backup space with the recovery copy kept: %w", err)
	}
	if err := j.checkSpace("install-space", p.pkg, p.Next); err != nil {
		return p, err
	}
	p.failure = j.state.LastRun
	p.backup = backup
	return p, nil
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

func (j *Job) blockRetry(err error) int {
	j.state.UpgradePhase = ""
	if saveErr := j.save(); saveErr != nil {
		return j.local(saveErr)
	}
	j.outcome = "Retry stopped before installation.\n" + j.problem("", err)
	j.logf(j.outcome)
	return 2
}
