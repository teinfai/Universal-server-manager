#!/bin/bash
set -euo pipefail
umask 077
export PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C

[[ $# -ge 1 ]] || exit 64
action=$1
shift

[[ -r /etc/os-release ]] || { printf 'USM requires Linux with /etc/os-release.\n' >&2; exit 65; }
. /etc/os-release
case "${ID:-}:${VERSION_ID:-}" in
    ubuntu:22.04|ubuntu:24.04|ubuntu:26.04|debian:12|debian:13) ;;
    *) printf 'Unsupported OS: %s. Use Ubuntu 22.04, 24.04, 26.04, or Debian 12 or 13.\n' "${PRETTY_NAME:-unknown}" >&2; exit 65 ;;
esac

if ! command -v apt-get >/dev/null || ! command -v dpkg >/dev/null || ! command -v systemctl >/dev/null || [[ ! -d /run/systemd/system ]]; then
    printf 'USM requires APT and a running systemd.\n' >&2
    exit 65
fi
arch=$(dpkg --print-architecture)
case "$arch:$(uname -m)" in
    amd64:x86_64|arm64:aarch64) ;;
    *) printf 'USM requires a native amd64 or arm64 installation.\n' >&2; exit 65 ;;
esac

case "$action" in
    platform)
        [[ $# == 0 ]]
        printf '%s %s (%s)\n' "$ID" "$VERSION_ID" "$arch"
        exit 0
        ;;
    prereq|reboot|check) [[ $# == 0 ]] ;;
    apply) [[ $# == 1 && $1 =~ ^(0|[1-9][0-9]{0,11})$ ]] ;;
    *) exit 64 ;;
esac
[[ $EUID == 0 ]] || exit 64

if [[ $action == reboot ]]; then
    if [[ -e /run/reboot-required ]]; then printf 'reboot-required\n'; else printf 'no-reboot-marker\n'; fi
    exit 0
fi
if [[ ! -x /usr/bin/unattended-upgrade ]]; then
    printf 'Install unattended-upgrades on the GitLab host before using USM OS patching.\n' >&2
    exit 69
fi
if [[ $action == prereq ]]; then exit 0; fi

deadline=${1:-0}
window_open() { [[ $deadline == 0 ]] || (( $(date +%s) < deadline )); }
window_open || exit 75
apt-get -o APT::Update::Error-Mode=any -qq update
window_open || exit 75

policy=$(mktemp -d /tmp/usm-os.XXXXXXXXXX)
trap 'rm -rf -- "$policy"' EXIT
printf 'Dir::Etc::main "%s/main";\n' "$policy" > "$policy/apt.conf"
{
    if [[ -f /etc/apt/apt.conf ]]; then printf '#include "/etc/apt/apt.conf";\n'; fi
    cat <<'EOF'
USM::SecurityPatchPolicy "loaded";
#clear Unattended-Upgrade::Allowed-Origins;
#clear Unattended-Upgrade::Origins-Pattern;
Unattended-Upgrade::Package-Blacklist:: "^gitlab(-|$)";
Unattended-Upgrade::Automatic-Reboot "false";
Unattended-Upgrade::Remove-Unused-Dependencies "false";
Unattended-Upgrade::Remove-New-Unused-Dependencies "false";
Unattended-Upgrade::Remove-Unused-Kernel-Packages "false";
Unattended-Upgrade::AutoFixInterruptedDpkg "false";
Unattended-Upgrade::Allow-downgrade "false";
Unattended-Upgrade::Mail "";
APT::Get::Download-Only "false";
APT::Get::AllowUnauthenticated "false";
APT::Get::Remove "false";
EOF
    if [[ $ID == ubuntu ]]; then
        cat <<'EOF'
Unattended-Upgrade::Allowed-Origins {
    "Ubuntu:${distro_codename}-security";
    "UbuntuESM:${distro_codename}-infra-security";
    "UbuntuESMApps:${distro_codename}-apps-security";
};
EOF
    else
        cat <<'EOF'
Unattended-Upgrade::Origins-Pattern {
    "origin=Debian,codename=${distro_codename},label=Debian-Security";
    "origin=Debian,codename=${distro_codename}-security,label=Debian-Security";
};
EOF
    fi
} > "$policy/main"

export APT_CONFIG=$policy/apt.conf DEBIAN_FRONTEND=noninteractive
if [[ $(apt-config shell POLICY USM::SecurityPatchPolicy) != "POLICY='loaded'" ]]; then
    printf 'Could not load the USM security-only APT policy.\n' >&2
    exit 65
fi
if [[ $action == check ]]; then
    /usr/bin/unattended-upgrade --dry-run --verbose
    exit
fi
window_open || exit 75
/usr/bin/unattended-upgrade
