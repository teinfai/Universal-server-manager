# Universal Server Manager (USM)

USM checks for GitLab updates, backs up GitLab, and installs one update at a time. Checks for USM itself are manual. Tap **Check USM** in Telegram to see the latest release.

## Everyday commands

| I want to… | Run |
| --- | --- |
| See my installed USM version on the host | `usm version` |
| See the installed and latest USM versions in Telegram | Tap **Check USM** in the menu. If a newer release is ready, tap **Update USM** in the reply. |
| Update USM | Tap **Update USM** in the Telegram group, or run `sudo usm update` on the host |
| Set up the group's daily summary | In Telegram, open `/help` and tap **Set up a daily summary**. Choose a time or send `/alerts 07:30`, then confirm. |
| Choose automatic GitLab upgrades | Open **Schedule** in Telegram. Tap **Patch**, **Minor** or **Major** to switch each type on or off, then tap **Save Settings**. |
| Change the GitLab update time | Tap **Schedule → Change Check Time**. Pick a preset or **Choose my own times**, then tap **Save Settings**. |
| See GitLab disk space, CPU use, memory use, and upgrade status | Tap **Status** in Telegram, or run `sudo -u usm usm status` on the host |
| Check for a GitLab update | Tap **Check GitLab updates** in Telegram, or run `sudo -u usm usm check` on the host |

Updating **USM** keeps your settings and skips the install if you already have the latest release. To start a manual GitLab upgrade, use **Upgrade** in Telegram or Discord. Check for active CI jobs first because GitLab restarts.

**Update USM from Telegram** — Tap **Update USM** to review the version, then **Confirm USM update**. Only the person who requested the update can confirm it. The group gets progress messages during the update. **USM update complete** shows the verified installed version. If the update fails, tap **Check USM** to see the installed version.

## Install

Use Ubuntu LTS 22.04, 24.04, or 26.04, or Debian 12 or 13, on amd64 or arm64. GitLab must use the official CE or EE Linux package. [GitLab system support](https://docs.gitlab.com/install/package/)

Run this on the machine that will manage GitLab. It can be the GitLab server itself.

```sh
curl -fsSL https://github.com/teinfai/Universal-server-manager/releases/latest/download/install.sh | sudo bash
```

Have your GitLab URL, time zone, and backup folder ready. Choose **check only** if you want to approve every update. The default GitLab check runs once a day at 02:00 local time.

If a temporary network or server error interrupts the GitLab upgrade path download, USM makes up to three attempts in total. Each attempt has a 30-second timeout. USM waits one second before the second attempt and two seconds before the third. It reports a failure only if the download still fails. Invalid upgrade instructions stop the check immediately.

## If GitLab upgrades are paused

USM checks for missing database migrations before replacing the backup, after installation and after a restore. If the check fails after installation, USM pauses upgrades and keeps the backup without rolling back. On the GitLab host, run `sudo gitlab-rake db:migrate:status` and follow [GitLab's recovery steps](https://docs.gitlab.com/administration/raketasks/maintenance/#run-incomplete-database-migrations) for any rows marked `down`. Background migrations can continue after installation and must finish before the next upgrade.

The failure alert shows the reason, free disk space, available RAM, and CPU use on the GitLab server. If USM cannot read a number, it shows **unavailable**.

1. Tap **Upgrade** to see why upgrades paused and which GitLab version is next.
2. Tap **Confirm** to resume upgrades and start this upgrade. Anyone in the chat can confirm.
3. If a safety check fails before the upgrade starts, upgrades stay paused and USM shows the reason. Disk space checks run after upgrades resume.

On the host, you can still run `sudo -u usm usm resume` to clear the pause.

## More tasks

<details>
<summary>Connect Telegram or Discord</summary>

Use a trusted group or channel. Its members can start ordinary upgrades. Keep bot tokens on the host.

- **Telegram** — Create a bot with `@BotFather`, add it to a group, and give setup the token and negative group ID. Use polling. Open `/menu` or `/menu@your_bot_username`. Private chats support alerts only. [Telegram setup](https://core.telegram.org/bots/features)
- **Discord** — Give setup the bot token and text channel ID. Allow the bot to view and send messages and members to use slash commands. Enable bot and application commands and leave the Interactions Endpoint URL blank. [Discord commands](https://discord.com/blog/slash-commands-are-here)

Use `/status`, `/check`, `/window`, `/upgrade`, `/schedule`, or `/alerts`. Anyone in the chat can confirm a GitLab upgrade. Only the requester can confirm settings changes. Telegram accepts settings as text. Discord uses the settings field.

Telegram reports every scheduled GitLab check and every host `usm check`, including failures and checks with no update. A group `/check` gets one direct reply. When an update is available, the report says whether USM will install it automatically or needs approval. The optional daily summary defaults to 09:00 local time. Turning it off leaves check reports enabled. Failed deliveries are logged.

USM checks the installed version against [GitLab patch announcements](https://docs.gitlab.com/releases/patch-releases.xml). When the next version starts a new series such as 19.7.0, USM looks for the installed patch and checks newer announcements for relevant fixes. `normal` means USM found no applicable critical advisory in the announcements it assessed. If the installed version ends in .0 and has no matching patch announcement, USM reports `not listed`. A failed or incomplete check shows `unknown` with the reason.

USM announces the backup, installation and final checks during a GitLab upgrade. If a step takes over two minutes, USM posts an update with elapsed time and details such as free disk space or what the installer has finished. Telegram refreshes that same message about every two minutes. Discord gets one update per long step.

</details>

<details>
<summary>Schedule or start a GitLab upgrade</summary>

| Task | Command |
| --- | --- |
| See the current schedule | `sudo -u usm usm schedule` |
| Find a quiet time | `sudo -u usm usm window` |
| Check daily at 02:00 and allow automatic GitLab upgrades until 04:30 | `sudo -u usm usm schedule 1440 02:00 04:30 auto` |
| Check daily without installing | `sudo -u usm usm schedule 1440 02:00 04:30 check` |
| Start one upgrade now | `sudo -u usm usm run --now` |

**Schedule** opens with all three switches on for existing automatic schedules and all off for check-only schedules. The host commands above reset all three switches together. In Telegram, only the person who opened the schedule can edit and save it. **Back** on the main schedule screen discards changes. The buttons expire after five minutes of inactivity.

USM checks each required step on the [GitLab upgrade path](https://docs.gitlab.com/update/upgrade_paths/). A patch changes the last version number, a minor upgrade changes the middle number, and a major upgrade changes the first number. If the next step is off, USM reports it and waits for a manual upgrade or a settings change. USM installs at most one automatic step per maintenance window. GitLab restarts during installation.

Before backup and again before installation, automatic GitLab upgrades look for Git pushes logged over HTTP or SSH in the last 15 minutes. A push from a person or a bot delays the upgrade. Page views, API polling, clones and fetches do not. USM still defers if it cannot verify recent activity. This check does not tell whether CI jobs are running.

Daily checks use the start of the maintenance window in your chosen time zone. Changing the start time allows one check at the new time, even if GitLab was checked earlier that day. Changing only the end time or upgrade switches does not trigger another check. If USM is busy at the start, it can still check once before the window closes.

Both the old 240-minute setting and 1440 select this daily schedule. A deferred upgrade waits for the next window. Manual checks and the optional 09:00 summary do not change this schedule. Other custom intervals keep their previous timing.

</details>

<details>
<summary>Backups, recovery, and logs</summary>

- A version check alone never removes a backup. Before a scheduled or manual upgrade, USM estimates disk use after replacement. It subtracts the space it can reclaim from the recorded backup and its settings, then adds one estimated new backup. If this would fill the disk or the check fails, USM keeps the old backup.
- **USM checks again just before deleting the recorded backup and its settings folder.** It then creates the new backup. The actual size can differ from the estimate. If the new backup fails, USM pauses before installation and you may have no recovery copy. Separate GitLab archives stay in place.
- After verifying the new backup, USM checks the actual space needed to download and unpack the installer. It keeps the new backup if the installer cannot fit.
- Keep an independent backup, including any external database or object storage.
- Starting with v0.18.0, USM creates only limited backups. It keeps repositories, databases, the local container registry and GitLab settings. It skips CI job logs, artifacts, uploads and packages. The old `/etc/usm/backup-mode` setting is ignored.
- Save any skipped files you need elsewhere before the next GitLab upgrade. The replacement is limited even when the previous backup was full.
- A limited restore leaves skipped files in place. It cannot recover missing files, and the restored database may refer to different files. Keep the hidden `.usm-backup-mode` file inside the backup’s `-etc` folder. Older full backups still restore in full.
- **Restore** replaces GitLab data. You lose changes made after the backup. After reviewing the backup, run `sudo -u usm usm restore --yes`.
- Controller logs are in `/var/log/usm`. GitLab host logs are in `/var/log/usm-remote`. Set how long to keep **logs** with `sudo -u usm usm retention 7` (seven days).

</details>

<details>
<summary>Apply OS security patches</summary>

Automatic OS patching starts off. Install `unattended-upgrades` on the GitLab host first.

| Task | Command |
| --- | --- |
| Preview security patches | `sudo -u usm usm os-check` |
| Apply patches once | `sudo -u usm usm os-patch --yes` |
| See status or a pending reboot | `sudo -u usm usm os-status` |
| Enable a separate patch window (example) | `sudo -u usm usm os-schedule auto 05:00 06:00` |
| Turn automatic OS patches off | `sudo -u usm usm os-schedule off` |

Choose a window outside GitLab upgrades. OS patches can restart services. You control reboots. After a failure, review the host logs before running `sudo -u usm usm os-resume`. For OS recovery, use your host backup or snapshot.

</details>

<details>
<summary>Separate hosts, alerts, and other commands</summary>

- For a separate GitLab host, follow the installer's SSH key and helper steps. Use a dedicated SSH account and the same USM release on both machines. Both need APT and systemd.
- Before a Telegram USM update on separate hosts, run the helper command shown in the preview on the GitLab host.
- `usm platform` shows the local OS and CPU. `usm --version` shows the USM version. Builds made without a release version display `dev`.
- `sudo -u usm usm test` checks the connection and permissions and sends a test alert if configured.
- `sudo -u usm usm alerts 09:00` sets the daily summary time. Use `off` to disable it.
- `sudo usm uninstall` removes USM. Settings and logs stay unless you choose to delete them. Follow the printed cleanup steps for a separate GitLab host.

</details>

[MIT License](LICENSE)
