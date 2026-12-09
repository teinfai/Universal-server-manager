#!/usr/bin/env bash
set -euo pipefail

umask 077

if (( EUID != 0 )); then
    printf 'Run with sudo.\n'
    exit 1
fi

mode=${1:-}
case "$mode" in
    ''|--update|--uninstall) [[ $# -le 1 ]] || exit 2 ;;
    --install-helper) [[ $# -eq 3 ]] || exit 2 ;;
    *) printf 'Unknown option.\n'; exit 2 ;;
esac

if [[ $(uname -s) != Linux ]]; then
    printf 'USM requires Ubuntu or Debian with systemd.\n'
    exit 1
fi

missing=()
for dependency in curl flock runuser sha256sum ssh-keygen ssh-keyscan systemctl useradd timedatectl; do
    if ! command -v "$dependency" >/dev/null 2>&1; then
        missing+=("$dependency")
    fi
done
if (( ${#missing[@]} > 0 )); then
    printf 'Missing: %s\n' "${missing[*]}"
    exit 1
fi

cpu=$(uname -m)
case "$cpu" in
    x86_64) arch=amd64 ;;
    aarch64) arch=arm64 ;;
    *) printf 'Unsupported CPU: %s\n' "$cpu"; exit 1 ;;
esac

timezone_pattern='^[A-Za-z0-9._+-]+(/[A-Za-z0-9._+-]+)*$'

valid_timezone() {
    local value=$1
    [[ $value =~ $timezone_pattern ]] || return 1
    case "/$value/" in
        */./*|*/../*) return 1 ;;
    esac
    [[ -f /usr/share/zoneinfo/$value ]]
}

ask() {
    local question=$1 default=$2 pattern=$3 kind=${4:-text}
    while true; do
        printf '%s ' "$question" > /dev/tty
        if [[ $kind == secret ]]; then
            IFS= read -rs answer < /dev/tty
            printf '\n' > /dev/tty
        else
            IFS= read -r answer < /dev/tty
        fi
        answer=${answer:-$default}
        if [[ $answer =~ $pattern ]]; then
            case "$kind" in
                port)
                    if (( 10#$answer >= 1 && 10#$answer <= 65535 )); then
                        answer=$((10#$answer))
                        return
                    fi
                    ;;
                timezone)
                    if valid_timezone "$answer"; then
                        return
                    fi
                    ;;
                *) return ;;
            esac
        fi
        printf 'Invalid answer. Try again.\n' > /dev/tty
    done
}

ask_timezone() {
    local default_timezone
    default_timezone=$(timedatectl show -p Timezone --value)
    valid_timezone "$default_timezone" || default_timezone=UTC
    if ! valid_timezone "$default_timezone"; then
        printf 'Invalid system time zone.\n'
        exit 1
    fi
    ask "Time zone [$default_timezone]" "$default_timezone" "$timezone_pattern" timezone
    timezone=$answer
}

download_dir=$(mktemp -d /tmp/usm.XXXXXXXXXX)
if [[ ! $download_dir =~ ^/tmp/usm\.[A-Za-z0-9]{10}$ ]]; then
    printf 'Unexpected temporary folder.\n'
    exit 1
fi
config_candidate= hosts_candidate= binary_candidate=
helper_snapshot=false
helper_files=(/usr/local/sbin/usm-step.sh /usr/local/sbin/usm-activity.sh /usr/local/sbin/usm-os.sh /etc/usm-backup-dir /etc/sudoers.d/usm)
cleanup() {
    local status=$? file name
    if [[ $helper_snapshot == true ]]; then
        for file in "${helper_files[@]}"; do
            name=${file##*/}
            if [[ -e $download_dir/previous-$name || -L $download_dir/previous-$name ]]; then
                mv -fT -- "$download_dir/previous-$name" "$file" || status=1
            else
                rm -f -- "$file" || status=1
            fi
        done
    fi
    for file in "$config_candidate" "$hosts_candidate" "$binary_candidate"; do
        if [[ -n $file ]]; then rm -f -- "$file"; fi
    done
    rm -rf -- "$download_dir"
    return "$status"
}
trap cleanup EXIT

release_url=https://github.com/teinfai/Universal-server-manager/releases/latest/download
curl -fsSL "$release_url/usm-linux-$arch" -o "$download_dir/usm-linux-$arch"
curl -fsSL "$release_url/SHA256SUMS" -o "$download_dir/SHA256SUMS"
if ! (
    cd "$download_dir" || exit 1
    grep " usm-linux-$arch\$" SHA256SUMS | sha256sum -c -
); then
    printf 'Checksum failed.\n'
    exit 1
fi
binary=$download_dir/usm-linux-$arch
chmod 0755 "$binary"
chmod 0755 "$download_dir"
if [[ $mode == --install-helper ]]; then
    "$binary" install-helper "$2" "$3"
    exit
fi
if [[ $mode == --uninstall ]]; then
    "$binary" uninstall
    exit
fi
platform=$("$binary" platform)
printf 'Detected controller OS: %s\n' "$platform"

if systemctl is-active --quiet usm.service; then
    printf 'USM is running. Wait for the job to finish before updating USM.\n'
    exit 1
fi
if ! id usm >/dev/null 2>&1; then
    useradd --system --user-group --home-dir /var/lib/usm --shell /usr/sbin/nologin usm
fi
for directory in /etc/usm /var/lib/usm /var/log/usm; do
    [[ ! -L $directory ]] || exit 1
done
install -d -o root -g usm -m 0750 /etc/usm
install -d -o usm -g usm -m 0750 /var/lib/usm /var/log/usm

coproc USM_INSTALL_LOCK {
    runuser -u usm -- /bin/bash -eu -c '
        umask 077
        exec 9>>/var/lib/usm/usm.lock
        flock -n 9
        printf "locked\n"
        IFS= read -r release
    '
}
if [[ -z ${USM_INSTALL_LOCK[0]:-} ]] || ! IFS= read -r -u "${USM_INSTALL_LOCK[0]}" locked || [[ $locked != locked ]]; then
    printf 'USM is running. Wait for the job to finish before changing the installation.\n'
    exit 1
fi

keep_settings=false
config_path=/etc/usm/config.yaml
if [[ -e /etc/usm/config.yaml ]]; then
    [[ ! -L /etc/usm/config.yaml ]] || exit 1
    chown root:usm /etc/usm/config.yaml
    chmod 0640 /etc/usm/config.yaml
    if [[ $mode == --update ]]; then
        answer=Y
    else
        ask 'Keep current settings? [Y/n]' Y '^[YyNn]$'
    fi
    if [[ $answer == [Yy] ]]; then
        settings=$("$binary" setup-info)
        mapfile -t current <<< "$settings"
        [[ ${#current[@]} == 4 ]] || exit 1
        ssh_host=${current[0]}
        ssh_user=${current[1]}
        backup_dir=${current[2]}
        provider=${current[3]}
        keep_settings=true
    fi
fi

if [[ $keep_settings == false ]]; then
    ask 'Name for this GitLab server [gitlab]' gitlab '^[A-Za-z0-9._-]{1,40}$'
    server_name=$answer
    ask 'Is GitLab on this server? [Y/n]' Y '^[YyNn]$'
    same_server=$answer
    if [[ $same_server == [Yy] ]]; then
        ssh_host=127.0.0.1
    else
        ask 'GitLab server address (IP or host name)' '' '^[A-Za-z0-9.-]+$'
        ssh_host=$answer
    fi
    ask 'SSH port [22]' 22 '^[0-9]{1,5}$' port
    ssh_port=$answer
    if [[ $same_server == [Yy] ]]; then
        ssh_user=usm
    else
        ask 'SSH user on the GitLab server [usm]' usm '^[a-z_][a-z0-9_-]{0,31}$'
        ssh_user=$answer
    fi
    ask 'GitLab web address (like https://gitlab.example.com)' '' '^https?://[A-Za-z0-9.:-]+/?$'
    gitlab_url=${answer%/}
    ask 'Alerts and chat controls [none/telegram/discord] (default none)' none '^(none|telegram|discord)$'
    provider=$answer
    telegram_bot_token= telegram_chat_id= discord_bot_token= discord_channel_id=
    case "$provider" in
        telegram)
            ask 'Telegram bot token (input hidden)' '' '^[0-9]+:[A-Za-z0-9_-]+$' secret
            telegram_bot_token=$answer
            ask 'Telegram group ID (like -1001234567890)' '' '^-[0-9]+$'
            telegram_chat_id=$answer
            ;;
        discord)
            ask 'Discord bot token (input hidden)' '' '^[A-Za-z0-9._-]+$' secret
            discord_bot_token=$answer
            ask 'Discord channel ID' '' '^[0-9]+$'
            discord_channel_id=$answer
            ;;
    esac
    ask_timezone
    ask 'Enable automatic patch upgrades? [y/N]' N '^[YyNn]$'
    auto_patch=false
    if [[ $answer == [Yy] ]]; then auto_patch=true; fi
    ask 'Backup folder on the GitLab server [/var/opt/gitlab/backups]' /var/opt/gitlab/backups '^/[A-Za-z0-9._/-]+$'
    backup_dir=$answer

    [[ ! -L /etc/usm/id_ed25519 && ! -L /etc/usm/id_ed25519.pub && ! -L /etc/usm/known_hosts ]] || exit 1
    if [[ ! -e /etc/usm/id_ed25519 ]]; then
        local_hostname=$(hostname)
        if [[ ! $local_hostname =~ ^[A-Za-z0-9.-]+$ ]]; then
            printf 'Unexpected host name format.\n'
            exit 1
        fi
        ssh-keygen -t ed25519 -N "" -C "usm@$local_hostname" -f /etc/usm/id_ed25519
    fi
    chown usm:usm /etc/usm/id_ed25519 /etc/usm/id_ed25519.pub
    mapfile -t public_key_lines < /etc/usm/id_ed25519.pub
    public_key_pattern='^ssh-ed25519 [A-Za-z0-9+/=]+ usm@[A-Za-z0-9.-]+$'
    if (( ${#public_key_lines[@]} != 1 )) || [[ ! ${public_key_lines[0]} =~ $public_key_pattern ]]; then
        printf 'Unexpected public key format.\n'
        exit 1
    fi
    public_key=${public_key_lines[0]}
    if [[ $same_server == [Yy] ]]; then
        usm_home=$(getent passwd usm | cut -d: -f6)
        if [[ ! $usm_home =~ ^/[A-Za-z0-9._/-]+$ ]]; then
            printf 'Unexpected home folder for usm.\n'
            exit 1
        fi
        usermod --shell /bin/bash usm
        runuser -u usm -- /bin/bash -eu -c '
            umask 077
            mkdir -p -- "$1/.ssh"
            file=$1/.ssh/authorized_keys
            touch -- "$file"
            chmod 0600 -- "$file"
            grep -qxF -- "$2" "$file" || printf "%s\n" "$2" >> "$file"
        ' bash "$usm_home" "$public_key"
    else
        if [[ $ssh_user == usm ]]; then
            cat <<EOF
Create the USM account on the GitLab server if it does not exist:
sudo useradd --create-home --shell /bin/bash usm
Add this key to the usm account's authorized_keys:
$public_key
EOF
        else
            cat <<EOF
Add this key to the $ssh_user account's authorized_keys on the GitLab server:
$public_key
EOF
        fi
    fi

    if ! ssh-keyscan -p "$ssh_port" -- "$ssh_host" > "$download_dir/known_hosts" || [[ ! -s $download_dir/known_hosts ]]; then
        printf 'Cannot reach %s:%s.\n' "$ssh_host" "$ssh_port"
        exit 1
    fi
    if [[ $same_server != [Yy] ]]; then
        ssh-keygen -lf "$download_dir/known_hosts"
        ask "Is this the GitLab server's key? [y/N]" N '^[YyNn]$'
        if [[ $answer != [Yy] ]]; then
            printf 'Stopped. The key was not confirmed.\n'
            exit 1
        fi
    fi
    hosts_candidate=$(mktemp /etc/usm/.known_hosts.XXXXXXXXXX)
    install -o root -g usm -m 0640 "$download_dir/known_hosts" "$hosts_candidate"
    config_candidate=$(mktemp /etc/usm/.config.XXXXXXXXXX)
    chown root:usm "$config_candidate"
    chmod 0640 "$config_candidate"
    config_path=$config_candidate
    start_time=02:00 end_time=04:30
    write_config() {
        cat > "$config_candidate" <<EOF
server_name: "$server_name"
ssh:
  host: "$ssh_host"
  port: $ssh_port
  user: "$ssh_user"
  key_file: "/etc/usm/id_ed25519"
  known_hosts_file: "$1"
gitlab:
  url: "$gitlab_url"
  backup_dir: "$backup_dir"
telegram:
  bot_token: "$telegram_bot_token"
  chat_id: "$telegram_chat_id"
discord:
  bot_token: "$discord_bot_token"
  channel_id: "$discord_channel_id"
alerts:
  provider: "$provider"
  digest: "09:00"
schedule:
  timezone: "$timezone"
  start: "$start_time"
  end: "$end_time"
  check_minutes: 240
  auto_patch: $auto_patch
log_retention_days: 7
state_dir: "/var/lib/usm"
log_dir: "/var/log/usm"
EOF
    }
    write_config "$hosts_candidate"
fi

if [[ $ssh_host == 127.0.0.1 || $ssh_host == localhost ]]; then
    for file in "${helper_files[@]}"; do
        if [[ -e $file || -L $file ]]; then cp -pP -- "$file" "$download_dir/previous-${file##*/}"; fi
    done
    helper_snapshot=true
    "$binary" install-helper "$ssh_user" "$backup_dir"
else
    printf 'Provision the matching USM helper on the GitLab server:\n'
    printf 'curl -fsSL https://raw.githubusercontent.com/teinfai/Universal-server-manager/main/install.sh | sudo bash -s -- --install-helper %q %q\n' "$ssh_user" "$backup_dir"
    ask 'Press Enter when the helper is ready' '' '^$'
fi

if ! runuser -u usm -- "$binary" test --config "$config_path"; then
    printf 'Fix the items above, then run the install line again.\n'
    exit 1
fi
if [[ $keep_settings == false ]]; then
    runuser -u usm -- "$binary" window --config "$config_path" || true
    ask 'Maintenance window start [02:00]' 02:00 '^([01][0-9]|2[0-3]):[0-5][0-9]$'
    start_time=$answer
    while true; do
        ask 'Maintenance window end [04:30]' 04:30 '^([01][0-9]|2[0-3]):[0-5][0-9]$'
        end_time=$answer
        if [[ $start_time != "$end_time" ]]; then break; fi
        printf 'Choose an end time different from the start.\n'
    done
    write_config /etc/usm/known_hosts
fi

binary_candidate=$(mktemp /usr/local/bin/.usm.XXXXXXXXXX)
install -m 0755 "$binary" "$binary_candidate"
if [[ $keep_settings == false ]]; then
    mv -fT -- "$hosts_candidate" /etc/usm/known_hosts
    mv -fT -- "$config_candidate" /etc/usm/config.yaml
    rm -f -- /var/lib/usm/settings.json
fi
mv -fT -- "$binary_candidate" /usr/local/bin/usm
helper_snapshot=false

cat > /etc/systemd/system/usm.service <<'EOF'
[Unit]
Description=USM GitLab maintenance
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
User=usm
ExecStart=/usr/local/bin/usm run
TimeoutStartSec=20h
EOF
chmod 0644 /etc/systemd/system/usm.service

cat > /etc/systemd/system/usm.timer <<'EOF'
[Unit]
Description=Check the USM maintenance schedule

[Timer]
OnCalendar=*-*-* *:*:00
AccuracySec=1s

[Install]
WantedBy=timers.target
EOF
chmod 0644 /etc/systemd/system/usm.timer

cat > /etc/systemd/system/usm-bot.service <<'EOF'
[Unit]
Description=USM chat commands
After=network-online.target
Wants=network-online.target

[Service]
User=usm
ExecStart=/usr/local/bin/usm bot
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=multi-user.target
EOF
chmod 0644 /etc/systemd/system/usm-bot.service
systemctl daemon-reload

if [[ $provider == none ]]; then
    systemctl disable --now usm-bot.service
else
    systemctl enable usm-bot.service
    systemctl restart usm-bot.service
fi

systemctl enable usm.timer
systemctl restart usm.timer
printf '\n' >&"${USM_INSTALL_LOCK[1]}"
printf 'Installed. Review the maintenance schedule with sudo -u usm usm schedule.\n'
printf 'View the GitLab host OS and OS patch schedule with sudo -u usm usm os-status.\n'
printf 'Check: sudo -u usm usm status\n'
printf 'Update later: sudo usm update\n'
exit 0
