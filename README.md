# Universal Server Manager (USM)

USM upgrades apt-installed GitLab CE or EE and can apply security patches to the GitLab host's operating system. It recommends maintenance windows from observed GitLab activity. Each team runs its own USM instance. Telegram and Discord are optional.

## Supported systems

| System | Supported releases | Architecture |
| --- | --- | --- |
| Ubuntu LTS | 22.04, 24.04, 26.04 | amd64, arm64 |
| Debian | 12, 13 | amd64, arm64 |

Both the controller and GitLab host need a supported release with APT and running systemd. Setup detects both hosts, and `usm platform` displays the local platform. The GitLab host needs an official GitLab CE or EE Linux package for its OS release and architecture. Check the GitLab matrix for the minimum GitLab version on your OS. [GitLab Linux package compatibility](https://docs.gitlab.com/install/package/)

## Install

Run the installer on the USM controller. The controller can be the GitLab server or a separate Linux host with systemd.

```sh
curl -fsSL https://teinfai.github.io/usm.sh | sudo bash
```

Provide the GitLab URL, the time zone, and the backup directory. For a separate controller, follow the SSH key and helper setup printed by the installer. Use a dedicated SSH account separate from GitLab's `git` account and provision the helper from the same USM release. USM verifies the SSH host key. The helper has a dedicated sudo rule for USM's GitLab operations.

New installs check every four hours. Choose **check only** or enable automatic patch upgrades. The default maintenance window is **02:00–04:30** in the selected time zone. Setup displays a window recommendation before asking for the start and end times. Existing installs keep their schedule and Telegram configuration and can automate patch upgrades. Minor and major upgrades require operator approval.

### Alerts and chat access

- **None** is the default. USM writes local logs and all host commands remain available.
- **Telegram** requires a bot from `@BotFather`, its token, and the negative ID of the group or supergroup where it was added. Configure the bot for polling. Use `/menu@your_bot_username` if Telegram privacy mode limits unaddressed commands. [Telegram bot setup](https://core.telegram.org/bots/features)
- **Discord** requires a bot token and a server text channel ID. Install the app on the server with bot and application command access. Grant the bot permission to view the channel and send messages, and members permission to use application commands. Leave the Interactions Endpoint URL blank for Gateway delivery. [Discord slash commands](https://discord.com/blog/slash-commands-are-here)

Use a group or channel whose members can administer GitLab. All members of that destination can use ordinary upgrade commands. Retrying a paused upgrade in Telegram requires a current group owner or administrator. Existing Telegram private-chat IDs continue to receive alerts. Reconfigure to a group to enable commands. Keep bot tokens on the host.

The routine digest defaults to **09:00** local time. Critical advisory matches and upgrade progress and results are sent when they occur. USM attempts each alert once and logs delivery failures while automation continues.

## Maintenance and recovery

USM checks the package repository and GitLab's required upgrade stops. It offers the latest patch on the installed release series before a minor or major jump. It also evaluates official GitLab patch advisories against the installed version. Advisory status is `critical`, `normal`, or `unknown`. `unknown` means the published data available to USM did not establish the classification. [GitLab upgrade paths](https://docs.gitlab.com/update/upgrade_paths/)

The window recommendation uses up to 14 days of available GitLab web, API, and Git-over-SSH logs. It reports how much history it found. During an automatic upgrade window, recent activity defers the upgrade for 30 minutes. If the window closes, USM tries again at the next window. It recalculates the next package and reruns the checks before installing. Request history cannot identify every running CI job. Check active jobs before starting a manual upgrade. [GitLab logging](https://docs.gitlab.com/administration/logs/)

An upgrade takes one step on the supported path. USM checks the available disk space, replaces its previous backup with a fresh GitLab and configuration backup, installs the exact package, and checks readiness. Keep independent backups for any external database or object storage. If installation or readiness fails, USM attempts to restore the backup and pauses future upgrades until an operator reviews the failure. Restoring a backup removes changes made after that backup.

## OS security patches

OS patching targets the GitLab host over the existing SSH connection, including when the controller is a separate machine. Install the distro's `unattended-upgrades` package on the GitLab host. USM uses the installed release's vendor security repositories, including Ubuntu Pro security repositories when configured. It excludes GitLab packages and keeps automatic reboots and removals disabled. Operating-system release upgrades and reboots are separate host maintenance. Packages can still restart services during installation. [Ubuntu automatic updates](https://ubuntu.com/server/docs/how-to/software/automatic-updates/) · [Debian unattended upgrades](https://manpages.debian.org/trixie/unattended-upgrades/unattended-upgrade.8.en.html)

1. Preview eligible packages with `sudo -u usm usm os-check`.
2. Apply them once with `sudo -u usm usm os-patch --yes`, or opt into automatic patching with `sudo -u usm usm os-schedule auto 05:00 06:00`. Those times are an example. Choose a window that does not overlap an enabled GitLab upgrade window.
3. Check `sudo -u usm usm os-status` for the last outcome, the detected OS, and any reboot marker. Use `sudo -u usm usm os-schedule off` to turn automatic OS patching off.

Automatic OS patching defaults to **off**. When enabled, USM checks recent GitLab activity and tries again after 30 minutes when it defers within the window. It verifies GitLab readiness after patching and pauses OS patching after a failure. Review the host and the OS package manager logs before running `sudo -u usm usm os-resume`. The GitLab backup and restore workflow covers GitLab upgrades. OS patch recovery uses your host backup or snapshot process. USM leaves the distro's own update schedule under host administration.

## Host commands

Run operations as `usm` unless the command calls for `sudo` alone.

| Command | Purpose |
| --- | --- |
| `sudo -u usm usm status` | Show recorded state, installed version, and upgrade path. |
| `sudo -u usm usm check` | Check the next package and advisory now. |
| `sudo -u usm usm window` | Scan GitLab's recent history and recommend a quiet window. |
| `sudo -u usm usm run --now` | Install one eligible step immediately. |
| `sudo -u usm usm schedule` | Show the check interval, maintenance window, and policy. |
| `sudo -u usm usm schedule 240 02:00 04:30 auto` | Check every four hours and enable automatic patches in this window. Use `check` for a check-only policy. |
| `sudo -u usm usm alerts 09:00` | Set the routine digest time. Use `off` to disable the digest. |
| `sudo -u usm usm retention 7` | Set the retention, in days, for USM logs. |
| `usm platform` | Show the detected local OS and architecture. |
| `sudo -u usm usm os-status` | Show the GitLab host OS, patch status, and any reboot marker. |
| `sudo -u usm usm os-check` | Preview eligible OS security patches. |
| `sudo -u usm usm os-patch --yes` | Apply OS security patches once. |
| `sudo -u usm usm os-schedule` | Show or change automatic OS patching. |
| `sudo -u usm usm os-resume` | Resume OS patching after reviewing a failure. |
| `sudo -u usm usm test` | Verify the GitLab connection and permissions and attempt a test alert if configured. |
| `sudo -u usm usm resume` | Resume upgrades after reviewing a failure. |
| `sudo -u usm usm restore --yes` | Restore the last USM backup. |
| `sudo usm update` | Update USM and retain settings. |
| `sudo usm uninstall` | Remove USM. Keep settings and logs unless you opt to purge them. |

Timestamped controller logs are in `/var/log/usm`. New remote step logs are in `/var/log/usm-remote` on the GitLab host. Both default to seven days of retention. GitLab backups have their own lifecycle. If GitLab runs on another host, uninstall prints the helper and SSH key cleanup to perform there.

## Chat commands

Use `/menu` to open the action list, or invoke `/status`, `/check`, `/window`, `/upgrade`, `/schedule`, or `/alerts` directly. Schedule and alert changes and manual upgrades show a preview for the person who requested the action to confirm. An upgrade confirmation applies to the exact installed and target packages shown in its preview. Change credentials, restore backups, resume manually, set retention, or uninstall from the host.

When upgrades are paused, **Upgrade** shows the saved reason. In Telegram, a group administrator can select **Check again**. If the checks pass, that administrator has five minutes to select **Retry once** for the displayed versions. USM verifies their role with Telegram again at confirmation. It keeps the recovery copy until it records a replacement. Insufficient space for both keeps the pause and existing copy in place. A successful retry clears the pause. If USM cannot confirm that recovery is safe, review the failure on the host. [Telegram administrator lookup](https://core.telegram.org/bots/api#getchatadministrators)

Settings examples show the Telegram text syntax. On Discord, enter the same values in the command's settings field.

```text
/schedule 240 02:00 04:30 auto
/alerts 09:00
```

## License

USM is released under the [MIT License](LICENSE). Run the first upgrade against a test GitLab instance and keep independent backups before using it on production.
