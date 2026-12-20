# Working on USM

USM is a Go binary that backs up, upgrades and maintains a GitLab host over SSH.
It supports the GitLab CE and EE Linux packages (Omnibus). Jobs run on a
schedule or on request through Telegram, Discord or the command line.
See `README.md` for setup and user commands.

## Working rules

- Investigate first. Trace callers, failure paths and saved state before editing.
- Verify technical claims in code, logs or official docs. Say “unknown” when
  you cannot verify a claim. Cite the file and line for code findings.
- Keep changes small and simple. Reuse existing code and fix the cause.
- Run the checks below. The owner tests by hand. Add no unit tests, test
  scripts or code comments.
- Get explicit owner approval before changing production hosts or GitLab
  configuration, raising timeouts, forcing upgrades, resuming paused upgrades
  or changing schedules.
- Commit, push, tag or deploy only when the owner asks.
- This repo is public. Keep host details, personal data and secrets out of it.
- Give short answers in simple English. Give time estimates only with evidence.
- When delegating to Codex, use high reasoning effort.

## Package map

- `cmd/usm` connects commands and bot actions to jobs and handles self-updates.
- `internal/bot` handles chat commands, schedule edits and confirmations.
- `internal/config` validates configuration and applies saved settings over YAML.
- `internal/gitlab` checks packages, upgrade paths, advisories, activity and health.
- `internal/job` schedules work and manages upgrades, recovery and OS patches.
- `internal/notify` sends alerts and hides bot credentials in messages.
- `internal/release` checks release tags, versions and available downloads.
- `internal/remote` installs helpers and manages steps over SSH.
- `internal/state` locks jobs and saves progress, pauses and backup details.

## Remote steps

`internal/remote/helper.go` uses `go:embed` to include three scripts from
`internal/remote` at build time. Rebuild USM after editing a script.
The `install-helper` command writes the embedded copies on the GitLab host.

- `usm-step.sh` → `/usr/local/sbin/usm-step.sh`
- `activity.sh` → `/usr/local/sbin/usm-activity.sh`
- `os-maintenance.sh` → `/usr/local/sbin/usm-os.sh`

On a shared host, `install.sh` reinstalls the helpers during setup and updates.
On separate hosts, install the matching release with `--install-helper` on
the GitLab host first. A Telegram update verifies all three checksums over SSH.

- The SSH user runs the helper as root with `sudo -n -- /usr/local/sbin/usm-step.sh`.
  Limit the helper sudo rule to this script. It calls the other two.
- Keep argument checks in Go and the shell in sync. Both validate long steps.
- Backup, install, restore and OS patch run in transient systemd units
  started with `systemd-run --unit=usm-<id> --collect`.
- The controller saves the step ID before launch. After an SSH disconnect,
  reconnect and poll the same step. Starting it again risks duplicate work.
- Read output in `/var/log/usm-remote/<id>.log` and the exit code in
  `/var/lib/usm-remote/<id>.status`. A poll result of `gone` means the unit
  ended without a result. Treat it as an error.

## GitLab file permissions

- Keep `umask 077` as the script-wide default in `usm-step.sh`.
- Use the standard sudo `umask 022` for package commands that create or change
  GitLab data or configuration. Follow the `install)` and `restore)` branches
  for `apt-get install` of `gitlab-ce` or `gitlab-ee`, `gitlab-ctl reconfigure`
  and `gitlab-backup restore`.
- `gitlab-rake` switches to the `git` user through `chpst` and keeps the
  caller's umask. With `077`, restored files can become unreadable by `git`.
  The registry directory must be readable by `git` or the next
  `gitlab-backup create` fails. The package default is `0770 registry:git`.

## Upgrade order

1. Take the job lock and reload settings and state. Use the next step on the
   GitLab upgrade path. Check sudo access, services, readiness and background
   migrations before starting.
2. For automatic upgrades, check the window and recent pushes before backup
   and again before installation. Defer on a push in the last 15 minutes or
   if the push check fails. Allow one automatic install per window.
3. Check space for the replacement backup. The helper repeats the check under
   lock, then deletes the recorded USM backup and its settings **before**
   making the new one. A failed backup can leave no recovery copy.
4. Verify the limited backup and its configuration archive before recording
   them. Preserve `.usm-backup-mode` in the `-etc` directory. It tells restore
   which files to skip. Restore treats an unmarked backup as a full backup.
5. Check download and unpack space, install the exact target version and
   verify the installed version. Require healthy services and readiness.
   A later `gitlab:check` error is logged only.

## Failures and recovery

- A backup failure stops installation. Backup, install and health check
  failures pause automatic upgrades, even after a successful rollback.
- For a Gitaly restart timeout during installation, GitLab's troubleshooting
  step is to check that all Gitaly processes have stopped, then rerun
  `sudo gitlab-ctl reconfigure`. USM only reports this advice in the alert.
  It follows the normal rollback checks without retrying reconfiguration.
- On install or health failure, USM attempts to restore the backed-up version
  and data automatically. It waits for human review if the step is running
  or its status cannot be read. It skips restore after an install failure
  if the original version is still installed and healthy.
- If rollback fails, stop and alert the owner with both errors. Leave stopped
  services down for human review. Never auto-start GitLab after a failed
  rollback. A pause alone does not guarantee every service is stopped.
- For a failed step, `failure-report` in `usm-step.sh` scans the last 64 KiB
  of its log for known causes, then falls back to the last matching error
  line. If neither is available, USM reports the exit code and log path.

## Chat confirmations

- Anyone in the configured chat can confirm a GitLab upgrade. **Upgrade**
  previews the change. **Confirm** rechecks both versions and runs safety
  checks, then clears the pause and starts the upgrade. Disk checks come next.
- Only the requester can cancel, change settings or confirm a USM update.
  Confirmations expire after five minutes and work once.

## GitLab Linux package

- Follow official GitLab documentation for every GitLab operation. If it
  does not cover a case, stop and report the gap.
- Before each package upgrade, GitLab makes a database-only backup named
  `*_gitlab_backup.tar` in the backups directory. GitLab prunes these only
  when `gitlab_rails['backup_keep_time']` is set in `/etc/gitlab/gitlab.rb`.
  Zero keeps them forever. Manage retention there, outside USM.
- GitLab 19.7 stops setting `GODEBUG` by default. Gitaly then fully restarts
  during reconfigure instead of reloading gracefully. The official preparation
  is to set `gitaly['env'] = { 'GODEBUG' => 'tlsmlkem=1' }` before upgrading.

## Build and verify

Run from the module root with the Go version in `go.mod`. The repo has no
automated tests. `gofmt -l .` must print nothing.

```sh
gofmt -l .
go build ./...
go vet ./...
for script in internal/remote/*.sh; do bash -n "$script" || exit 1; done
```

Use the loop because `bash -n internal/remote/*.sh` checks only the first file.

## Commits and releases

- Write one short imperative sentence in plain English describing the
  behavior change. Start with the verb and omit prefixes.
- End commits made by Claude with a `Co-Authored-By:` trailer line.
- Tag only the commit on `main` that should ship. Push its `vX.Y.Z` tag.
  `.github/workflows/release.yml` triggers on `v*` tags without checking
  the branch. Use three numbers without leading zeros.
- GitHub Actions builds Linux binaries with the tag as the version and
  publishes `usm-linux-amd64`, `usm-linux-arm64`, `install.sh` and `SHA256SUMS`.
- Hosts update through **Check USM** → **Update USM** in Telegram or
  `sudo usm update` on the controller.
