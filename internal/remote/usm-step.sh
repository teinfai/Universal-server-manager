#!/bin/bash
set -euo pipefail
umask 077
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export LC_ALL=C

[[ $EUID == 0 && $# -ge 1 ]] || exit 64
command=$1
shift
state=/var/lib/usm-remote
logs=/var/log/usm-remote
valid_id() { [[ $1 =~ ^(backup|install|restore|os-patch)-[0-9]{14}-[0-9a-f]{8}$ ]]; }
valid_name() { [[ $1 =~ ^usm-[0-9]{8}-[0-9]{6}-[0-9]+\.[0-9]+\.[0-9]+$ ]]; }
read_dir() {
    IFS= read -r backup_dir < /etc/usm-backup-dir
    [[ $backup_dir =~ ^/[A-Za-z0-9._/-]+$ && $backup_dir != / && $(realpath -e -- "$backup_dir") == "$backup_dir" && -d $backup_dir ]] || exit 65
    local dir=$backup_dir git_uid
    git_uid=$(id -u git)
    while [[ $dir != / ]]; do
        read -r owner mode < <(stat -c '%u %a' -- "$dir")
        [[ $owner == 0 || $owner == "$git_uid" ]] || exit 65
        (( (8#$mode & 022) == 0 )) || exit 65
        dir=$(dirname -- "$dir")
    done
}
running() { systemctl is-active --quiet "usm-$1.service"; }

limited_skip=builds,artifacts,uploads,packages
read_restore_mode() {
    local file=$1 mode owner permissions
    restore_skip=
    if [[ -e $file || -L $file ]]; then
        [[ -f $file && ! -L $file ]] || exit 65
        read -r owner permissions < <(stat -c '%u %a' -- "$file")
        [[ $owner == 0 ]] && (( (8#$permissions & 022) == 0 )) || exit 65
        mode=$(cat -- "$file")
        case "$mode" in
          limited) restore_skip=$limited_skip ;;
          full) ;;
          *) exit 65 ;;
        esac
    fi
}

check_staging() {
    local entry
    for entry in "$backup_dir"/{backup_information.yml,db,repositories,*.tar.gz}; do
        if [[ -e $entry || -L $entry ]]; then
            printf 'Existing GitLab staging file: %s\n' "$entry" >&2
            exit 65
        fi
    done
}

backup_ready() {
    local data=$1 etc_tar=$2 owner mode
    [[ -d $data && ! -L $data && -f $data/backup_information.yml && -s $data/backup_information.yml && ! -L $data/backup_information.yml ]] || return 1
    [[ -d $data/db && ! -L $data/db && -d $data/repositories && ! -L $data/repositories ]] || return 1
    [[ -n $(find "$data/db" -type f -size +0c -print -quit) ]] || return 1
    [[ -d $data-etc && ! -L $data-etc && -f $etc_tar && -s $etc_tar && ! -L $etc_tar ]] || return 1
    read_restore_mode "$data-etc/.usm-backup-mode"
    if [[ -n $restore_skip ]]; then
        [[ -f $data/registry.tar.gz && -s $data/registry.tar.gz && ! -L $data/registry.tar.gz ]] || return 1
        local component
        for component in ${restore_skip//,/ }; do
            [[ ! -e $data/$component.tar.gz && ! -L $data/$component.tar.gz ]] || return 1
        done
    fi
    read -r owner mode < <(stat -c '%u %a' -- "$etc_tar") || return 1
    [[ $owner == 0 ]] && (( (8#$mode & 022) == 0 )) || return 1
    tar -tf "$etc_tar" | awk 'NF { found=1 } END { exit !found }'
}

free_bytes() {
    df -B1 --output=avail -- "$1" | awk 'NR == 2 && $1 ~ /^[0-9]+$/ { print $1; ok=1 } END { exit !ok }'
}

gib() { awk -v bytes="$1" 'BEGIN { printf "%.2f GiB", bytes/1073741824 }'; }

backup_estimate() {
    local -a excludes
    excludes=(--exclude=/var/opt/gitlab/gitlab-ci/builds --exclude=/var/opt/gitlab/gitlab-rails/{uploads,shared/artifacts,shared/packages})
    if [[ $backup_dir == /var/opt/gitlab/* || $backup_dir == /etc/gitlab/* ]]; then
        excludes+=(--exclude="$backup_dir")
    fi
    du -sbc "${excludes[@]}" -- /var/opt/gitlab /etc/gitlab | awk '$2 == "total" { print $1 }'
}

check_backup_space() {
    local old dev reclaim=0 estimate usage used free other capacity
    estimate=$(backup_estimate)
    check_staging
    if (( $# == 2 )); then
        valid_name "$1" && [[ $2 =~ ^gitlab_config_[0-9_]+\.tar$ ]] || exit 64
        old=$backup_dir/$1
        backup_ready "$old" "$old-etc/$2" || exit 65
        dev=$(stat -Lc %d -- "$backup_dir")
        [[ $(stat -Lc %d -- "$old") == "$dev" && $(stat -Lc %d -- "$old-etc") == "$dev" ]] || exit 65
        reclaim=$(find "$old" "$old-etc" -xdev -type f -links 1 -printf '%b\n' | awk '{ blocks += $1 } END { printf "%.0f", blocks*512 }')
    fi
    usage=$(df -B1 --output=used,avail -- "$backup_dir" | awk 'NR == 2 && NF == 2 { print $1, $2 }')
    read -r used free <<< "$usage"
    [[ $used =~ ^[0-9]{1,18}$ && $free =~ ^[0-9]{1,18}$ && $reclaim =~ ^[0-9]{1,18}$ && $estimate =~ ^[1-9][0-9]{0,17}$ ]] || exit 65
    (( reclaim <= used )) || exit 65
    other=$((used - reclaim))
    capacity=$((used + free))
    if (( other + estimate >= capacity )); then
        if [[ $command == execute ]]; then
            log 'Backup space check failed before writing the new backup'
            exit 65
        fi
        printf 'Not enough space for the GitLab backup. Other files use %s. The new backup needs about %s. Usable capacity is %s.\n' "$(gib "$other")" "$(gib "$estimate")" "$(gib "$capacity")"
        exit 0
    fi
}

remove_backup() {
    valid_name "$1" || exit 64
    rm -rf --one-file-system -- "${backup_dir:?}/$1" "${backup_dir:?}/$1-etc"
}

case "$command" in
  check) [[ $# == 0 && -x /usr/local/sbin/usm-activity.sh && -r /etc/usm-backup-dir ]]; exit ;;
  services) [[ $# == 0 ]]; exec gitlab-ctl status ;;
  migrations) [[ $# == 0 ]]; exec gitlab-psql -t -A -c 'SELECT count(*) FROM batched_background_migrations WHERE status NOT IN (3, 6);' ;;
  migration-status)
    [[ $# == 0 ]] || exit 64
    gitlab-rake db:migrate:status | awk '
        !NF || /^-+$/ || ($1 == "Status" && $2 == "Migration" && $3 == "ID") { next }
        $1 == "database:" {
            if (database && !rows) invalid = 1
            database = 1
            rows = 0
            next
        }
        ($1 == "up" || $1 == "down") && $2 ~ /^[0-9]+$/ {
            rows++
            if ($1 == "down") pending++
            next
        }
        { invalid = 1 }
        END { if (invalid || !rows) exit 65; print pending + 0 }
    '
    exit
    ;;
  apt-refresh) [[ $# == 0 ]]; exec apt-get update -qq ;;
  failure-report)
    [[ $# -le 1 ]] || exit 64
    if (( $# )); then
        valid_id "$1" || exit 64
        file=$logs/$1.log
        if [[ -f $file && ! -L $file ]]; then
            tail -c 65536 -- "$file" | awk -v step="${1%%-*}" '
                /No space left on device|not have enough free space|don.t have enough free space/ { reason="Ran out of space during the GitLab " step " step." }
                /Backup space check failed before writing the new backup/ { reason="Not enough space for the new backup. No backup was removed." }
                /not have enough free space in .*apt\/archives|don.t have enough free space in .*apt\/archives/ { reason="Not enough space to download the GitLab installer." }
                /Cannot allocate memory|Out of memory/ { reason="The server ran out of memory." }
                /Could not get lock|Unable to acquire the dpkg frontend lock/ { reason="The package manager is locked." }
                /Temporary failure resolving/ { reason="The server could not resolve a download host name." }
                /unmet dependencies|held broken packages/ { reason="APT could not resolve package dependencies." }
                /timeout: run: \/opt\/gitlab\/service\/gitaly/ { reason="Gitaly did not restart in time during GitLab setup. GitLab troubleshooting says: check that all Gitaly processes are stopped, then rerun sudo gitlab-ctl reconfigure." }
                /PG::[A-Za-z]+|[A-Za-z:]+Error: |ERROR: |FATAL: / {
                    lastError=$0
                    sub(/^[^ ]+ /, "", lastError)
                }
                END {
                    if (reason) print "Reason: " reason
                    else if (lastError) print "Reason: Last error in the log: " lastError
                }' || true
        fi
    fi
    disk_space() {
        df -B1 --output=size,avail -- "$2" 2>/dev/null | awk -v label="$1" '
            NR == 2 && $1 > 0 { printf "%s: %.2f GiB free of %.2f GiB\n", label, $2/1073741824, $1/1073741824; found=1 }
            END { exit !found }' || echo "$1: unavailable"
    }
    disk_space 'Disk (GitLab)' /opt/gitlab
    if IFS= read -r backup_dir < /etc/usm-backup-dir && [[ $backup_dir == /* ]]; then
        if [[ $(stat -Lc %d -- "$backup_dir" 2>/dev/null) != "$(stat -Lc %d -- /opt/gitlab 2>/dev/null)" ]]; then
            disk_space 'Disk (backup)' "$backup_dir"
        fi
    fi
    awk '/^MemTotal:/ { total=$2 } /^MemAvailable:/ { avail=$2 }
        END { if (total > 0 && avail != "" && avail <= total) printf "RAM: %.2f GiB used of %.2f GiB (%.0f%%), %.2f GiB available\n", (total-avail)/1048576, total/1048576, 100*(total-avail)/total, avail/1048576
              else print "RAM: unavailable" }' /proc/meminfo || echo 'RAM: unavailable'
    cpu_sample() { awk '/^cpu / { for (i=2; i<=9; i++) total+=$i; printf "%.0f %.0f\n", total, $5+$6; exit }' /proc/stat; }
    if read -r total idle < <(cpu_sample) && sleep 1 && read -r total2 idle2 < <(cpu_sample) &&
        (( total2 > total && idle2 >= idle && idle2-idle <= total2-total )); then
        printf 'CPU: %d%% busy\n' "$(( 100 - (100*(idle2-idle) + (total2-total)/2)/(total2-total) ))"
    else
        echo 'CPU: unavailable'
    fi
    exit 0
    ;;
  install-space)
    [[ $# == 2 && $1 =~ ^gitlab-(ce|ee)$ && $2 =~ ^[0-9]+\.[0-9]+\.[0-9]+-(ce|ee)\.[0-9]+$ ]] || exit 64
    arch=$(dpkg --print-architecture)
    metadata=$(apt-cache --no-all-versions show "$1:$arch=$2")
    download=$(awk '$1 == "Size:" {print $2; exit}' <<< "$metadata")
    [[ $download =~ ^[1-9][0-9]{0,15}$ ]] || exit 65
    assignment=$(apt-config shell archive_dir 'Dir::Cache::archives/d')
    [[ $assignment =~ ^archive_dir=\'(/[^\']*)\'$ ]] || exit 65
    archive_dir=${BASH_REMATCH[1]}
    [[ -d $archive_dir ]] || exit 65
    cached=$archive_dir/${1}_${2}_${arch}.deb
    if [[ -f $cached && ! -L $cached && $(stat -c %s -- "$cached") == "$download" ]]; then
        expected=$(awk '$1 == "SHA256:" {print $2; exit}' <<< "$metadata")
        if [[ $expected =~ ^[a-f0-9]{64}$ ]] && [[ $(sha256sum < "$cached") == "$expected  -" ]]; then
            download=0
        fi
    fi
    if (( download > 0 )); then
        archive_free=$(free_bytes "$archive_dir")
        if (( archive_free <= download )); then
            printf 'GitLab installer download needs %s. Available: %s.\n' "$(gib "$download")" "$(gib "$archive_free")"
            exit 0
        fi
    fi
    installed=$(awk '$1 == "Installed-Size:" {print $2; exit}' <<< "$metadata")
    [[ $installed =~ ^[1-9][0-9]{0,12}$ ]] || exit 65
    unpack=$(( installed * 1024 ))
    unpack_dev=$(stat -Lc %d -- /opt/gitlab)
    archive_dev=$(stat -Lc %d -- "$archive_dir")
    unpack_free=$(free_bytes /opt/gitlab)
    if [[ $unpack_dev == "$archive_dev" ]] && (( download > 0 && unpack_free <= unpack + download )); then
        printf 'GitLab installer needs %s (%s to download and %s to unpack). Available: %s.\n' "$(gib "$((unpack + download))")" "$(gib "$download")" "$(gib "$unpack")" "$(gib "$unpack_free")"
    elif (( unpack_free <= unpack )); then
        printf 'Unpacking the GitLab installer needs %s. Available: %s.\n' "$(gib "$unpack")" "$(gib "$unpack_free")"
    else
        printf 'ok\n'
    fi
    exit 0
    ;;
  gitlab-check) [[ $# == 0 ]]; exec gitlab-rake gitlab:check SANITIZE=true ;;
  activity) [[ $# == 0 ]]; exec /usr/local/sbin/usm-activity.sh ;;
  activity-recent|activity-pushes) [[ $# == 0 ]]; exec /usr/local/sbin/usm-activity.sh "${command#activity-}" ;;
  platform|os-prereq|os-reboot)
    [[ $# == 0 ]]; exec /usr/local/sbin/usm-os.sh "${command#os-}"
    ;;
  os-check)
    [[ $# == 0 ]]
    install -d -m 0700 "$state"
    exec flock -n "$state/step.lock" /usr/local/sbin/usm-os.sh check
    ;;
  backup-list|backup-free)
    [[ $# == 1 ]]; read_dir; [[ $1 == "$backup_dir" ]]
    if [[ $command == backup-list ]]; then exec ls -1 -- "$backup_dir"; fi
    exec df -B1 --output=avail -- "$backup_dir"
    ;;
  backup-space)
    [[ $# == 1 || $# == 3 ]] || exit 64
    read_dir
    [[ $1 == "$backup_dir" ]] || exit 64
    check_backup_space "${@:2}"
    echo ok
    exit 0
    ;;
  backup-size)
    [[ $# == 2 ]]; read_dir; [[ $1 == "$backup_dir" ]]
    case "$2" in
      included) backup_estimate; exit ;;
      data) target=/var/opt/gitlab ;;
      backup) target=$backup_dir ;;
      *) [[ $2 =~ ^usm-[0-9]{8}-[0-9]{6}-[0-9]+\.[0-9]+\.[0-9]+(-etc|_gitlab_backup\.tar)?$ ]] || exit 64
         target=$backup_dir/$2 ;;
    esac
    exec du -sb -- "$target"
    ;;
  backup-metadata|backup-config-list)
    [[ $# == 2 ]]; valid_name "$2"; read_dir; [[ $1 == "$backup_dir" ]]
    if [[ $command == backup-metadata ]]; then [[ ! -L $backup_dir/$2 && -s $backup_dir/$2/backup_information.yml ]]; exit; fi
    [[ ! -L $backup_dir/$2-etc ]]; exec ls -1 -- "$backup_dir/$2-etc"
    ;;
  backup-ready)
    [[ $# == 3 ]]; read_dir; [[ $1 == "$backup_dir" ]]; valid_name "$2"
    [[ $3 =~ ^gitlab_config_[0-9_]+\.tar$ ]]
    backup_ready "$backup_dir/$2" "$backup_dir/$2-etc/$3"
    exit
    ;;
  backup-remove)
    [[ $# == 2 ]]; read_dir; [[ $1 == "$backup_dir" ]]
    exec 4>"$state/step.lock"
    flock -n 4
    remove_backup "$2"
    exit
    ;;
  poll|step-available)
    [[ $# == 1 ]]; valid_id "$1"
    if [[ $command == step-available ]]; then [[ ! -e $state/$1.status && ! -e $logs/$1.log ]] && ! running "$1"; exit; fi
    if running "$1"; then echo running; elif [[ -f $state/$1.status ]]; then cat -- "$state/$1.status"; else echo gone; fi
    exit 0
    ;;
  logs-prune)
    [[ $# == 2 && $1 =~ ^[1-9][0-9]{0,4}$ ]]
    if [[ -n $2 ]]; then valid_id "$2"; fi
    (( $1 <= 36500 ))
    [[ -d $logs && -d $state ]] || exit 0
    while IFS= read -r -d '' file; do
        id=${file##*/}; id=${id%.*}
        if valid_id "$id" && [[ $id != "$2" ]] && ! running "$id"; then rm -f -- "$logs/$id.log" "$state/$id.status"; fi
    done < <(find "$logs" "$state" -maxdepth 1 -type f \( -name '*.log' -o -name '*.status' \) -mmin "+$(( $1 * 1440 ))" -print0)
    exit 0
    ;;
  start) ;;
  execute) [[ -z ${SUDO_USER:-} ]] || exit 64 ;;
  *) exit 64 ;;
esac

[[ $# -ge 2 ]] || exit 64
id=$1
action=$2
shift 2
valid_id "$id"
[[ $action =~ ^(backup|install|restore|os-patch)$ ]] || exit 64
[[ $id == "$action-"* ]] || exit 64
if [[ $action != os-patch ]]; then read_dir; fi

case "$action" in
  os-patch) [[ $# == 1 && $1 =~ ^(0|[1-9][0-9]{0,11})$ ]] ;;
  backup)
    [[ $# -eq 2 || $# -eq 4 ]] || exit 64
    name=$1
    dir=$2
    valid_name "$name" || exit 64
    [[ $dir == "$backup_dir" ]] || exit 64
    if (( $# == 4 )); then
        valid_name "$3" && [[ $name != "$3" && $4 =~ ^gitlab_config_[0-9_]+\.tar$ ]] || exit 64
    fi
    ;;
  install|restore)
    if [[ $action == install ]]; then
      [[ $# -eq 2 ]] || exit 64
    else
      [[ $# -eq 5 ]] || exit 64
    fi
    pkg=$1
    ver=$2
    [[ $pkg =~ ^gitlab-(ce|ee)$ ]] || exit 64
    [[ $ver =~ ^[0-9]+\.[0-9]+\.[0-9]+-(ce|ee)\.[0-9]+$ ]] || exit 64
    if [[ $action == restore ]]; then
      name=$3
      dir=$4
      etc_tar=$5
      [[ $name =~ ^usm-[0-9]{8}-[0-9]{6}-[0-9]+\.[0-9]+\.[0-9]+$ ]] || exit 64
      [[ $dir == "$backup_dir" && $etc_tar == "$dir/$name-etc/"* ]] || exit 64
      [[ ${etc_tar#"$dir/$name-etc/"} =~ ^gitlab_config_[0-9_]+\.tar$ ]] || exit 64
    fi
    ;;
esac

install -d -m 0700 "$logs" "$state"
if [[ $command == start ]]; then
    exec systemd-run --unit="usm-$id" --collect /usr/local/sbin/usm-step.sh execute "$id" "$action" "$@"
fi
exec 3>>"$logs/$id.log"
log() { printf '%s %s\n' "$(date --iso-8601=seconds)" "$*" >&3; }
restore_staging=()
finish() {
    local code=$?
    if (( ${#restore_staging[@]} > 0 )); then
        if ! rm -rf -- "${restore_staging[@]}"; then
            log 'Could not remove restore staging files'
            code=1
        fi
    fi
    log "$action finished with exit $code"
    printf '%s\n' "$code" >"$state/$id.status"
    exit "$code"
}
trap finish EXIT
exec 4>"$state/step.lock"
flock -n 4
log "$action started"
exec >/dev/null 2> >(while IFS= read -r line; do log "$line"; done)

case "$action" in
  os-patch) /usr/local/sbin/usm-os.sh apply "$1" ;;
  backup)
    [[ ! -e $dir/$name && ! -L $dir/$name && ! -e $dir/$name-etc && ! -L $dir/$name-etc ]] || exit 65
    check_backup_space "${@:3}"
    if (( $# == 4 )); then
        log "Removing previous USM backup $3"
        remove_backup "$3"
    fi
    gitlab-backup create "SKIP=tar,$limited_skip"
    install -d -o git -g git -m 0700 "$dir/$name"
    shopt -s nullglob
    mv "$dir/backup_information.yml" "$dir/db" "$dir/repositories" "$dir"/*.tar.gz "$dir/$name/"
    shopt -u nullglob
    mkdir -m 0700 -- "$dir/$name-etc"
    gitlab-ctl backup-etc --backup-path "$dir/$name-etc"
    (set -C; printf 'limited\n' > "$dir/$name-etc/.usm-backup-mode")
    ;;
  install)
    umask 022
    apt-mark unhold "$pkg" || true
    DEBIAN_FRONTEND=noninteractive apt-get install -y "$pkg=$ver" 2>&1 | while IFS= read -r line || [[ -n $line ]]; do log "$line"; done
    apt-mark hold "$pkg"
    ;;
  restore)
    umask 022
    check_staging
    backup_ready "$dir/$name" "$etc_tar"
    apt-cache madison "$pkg" | awk -F '|' -v wanted="$ver" '{ gsub(/[[:space:]]/, "", $2); if ($2 == wanted) found=1 } END { exit !found }'
    for entry in "$dir/$name"/*; do
      component=${entry##*/}
      [[ $component =~ ^(backup_information\.yml|repositories|db|[a-z_]+\.tar\.gz)$ && ! -e $dir/$component && ! -L $dir/$component ]] || exit 65
      restore_staging+=("$dir/$component")
      cp -al -- "$entry" "$dir/$component"
    done
    gitlab-ctl stop puma
    gitlab-ctl stop sidekiq
    apt-mark unhold "$pkg" || true
    dpkg -r "$pkg"
    DEBIAN_FRONTEND=noninteractive apt-get install -y "$pkg=$ver"
    apt-mark hold "$pkg"
    mv /etc/gitlab "/etc/gitlab.usm-$(date +%s)"
    tar -xf "$etc_tar" -C /
    gitlab-ctl reconfigure
    gitlab-ctl stop puma
    gitlab-ctl stop sidekiq
    GITLAB_ASSUME_YES=1 gitlab-backup restore ${restore_skip:+"SKIP=$restore_skip"}
    gitlab-ctl reconfigure
    gitlab-ctl restart
    ;;
esac
