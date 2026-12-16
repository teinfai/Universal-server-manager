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
backup_mode() {
    local file=$1 mode owner permissions
    skip=
    if [[ -e $file || -L $file ]]; then
        [[ -f $file && ! -L $file ]] || exit 65
        read -r owner permissions < <(stat -c '%u %a' -- "$file")
        [[ $owner == 0 ]] && (( (8#$permissions & 022) == 0 )) || exit 65
        mode=$(cat -- "$file")
        case "$mode" in
          limited) skip=$limited_skip ;;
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
    backup_mode "$data-etc/.usm-backup-mode"
    if [[ -n $skip ]]; then
        [[ -f $data/registry.tar.gz && -s $data/registry.tar.gz && ! -L $data/registry.tar.gz ]] || return 1
        local component
        for component in ${skip//,/ }; do
            [[ ! -e $data/$component.tar.gz && ! -L $data/$component.tar.gz ]] || return 1
        done
    fi
    read -r owner mode < <(stat -c '%u %a' -- "$etc_tar") || return 1
    [[ $owner == 0 ]] && (( (8#$mode & 022) == 0 )) || return 1
    tar -tf "$etc_tar" | awk 'NF { found=1 } END { exit !found }'
}

case "$command" in
  check) [[ $# == 0 && -x /usr/local/sbin/usm-activity.sh && -r /etc/usm-backup-dir ]]; exit ;;
  services) [[ $# == 0 ]]; exec gitlab-ctl status ;;
  migrations) [[ $# == 0 ]]; exec gitlab-psql -t -A -c 'SELECT count(*) FROM batched_background_migrations WHERE status NOT IN (3, 6);' ;;
  apt-refresh) [[ $# == 0 ]]; exec apt-get update -qq ;;
  failure-report)
    [[ $# -le 1 ]] || exit 64
    if (( $# )); then
        valid_id "$1" || exit 64
        file=$logs/$1.log
        if [[ -f $file && ! -L $file ]]; then
            tail -c 65536 -- "$file" | awk '
                /No space left on device|not have enough free space|don.t have enough free space/ { reason="There is not enough disk space." }
                /Cannot allocate memory|Out of memory/ { reason="The server ran out of memory." }
                /Could not get lock|Unable to acquire the dpkg frontend lock/ { reason="The package manager is locked." }
                /Temporary failure resolving/ { reason="The server could not resolve a download host name." }
                /unmet dependencies|held broken packages/ { reason="APT could not resolve package dependencies." }
                END { if (reason) print "Reason: " reason }' || true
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
    installed=$(awk '$1 == "Installed-Size:" {print $2; exit}' <<< "$metadata")
    download=$(awk '$1 == "Size:" {print $2; exit}' <<< "$metadata")
    [[ $installed =~ ^[1-9][0-9]{0,12}$ && $download =~ ^[1-9][0-9]{0,15}$ ]] || exit 65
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
    unpack=$(( installed * 1024 ))
    unpack_dev=$(stat -Lc %d -- /opt/gitlab)
    archive_dev=$(stat -Lc %d -- "$archive_dir")
    if [[ $unpack_dev == "$archive_dev" ]]; then
        unpack=$(( unpack + download ))
    else
        free=$(df -B1 --output=avail -- "$archive_dir" | tail -n 1)
        if (( free <= download )); then
            printf 'APT cache needs %d MiB, has %d MiB.\n' "$(( (download + 1048575) / 1048576 ))" "$(( free / 1048576 ))"
            exit 0
        fi
    fi
    free=$(df -B1 --output=avail -- /opt/gitlab | tail -n 1)
    if (( free <= unpack )); then
        printf 'GitLab package needs %d MiB, has %d MiB.\n' "$(( (unpack + 1048575) / 1048576 ))" "$(( free / 1048576 ))"
    else
        printf 'ok\n'
    fi
    exit 0
    ;;
  gitlab-check) [[ $# == 0 ]]; exec gitlab-rake gitlab:check SANITIZE=true ;;
  activity) [[ $# == 0 ]]; exec /usr/local/sbin/usm-activity.sh ;;
  activity-recent) [[ $# == 0 ]]; exec /usr/local/sbin/usm-activity.sh recent ;;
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
  backup-size)
    [[ $# == 2 ]]; read_dir; [[ $1 == "$backup_dir" ]]
    case "$2" in
      included)
        backup_mode /etc/usm/backup-mode
        excludes=()
        if [[ $backup_dir == /var/opt/gitlab/* ]]; then
            excludes+=(--exclude="$backup_dir")
        fi
        if [[ -n $skip ]]; then
            excludes+=(--exclude=/var/opt/gitlab/gitlab-ci/builds --exclude=/var/opt/gitlab/gitlab-rails/{uploads,shared/artifacts,shared/packages})
        fi
        du -sbc "${excludes[@]}" -- /var/opt/gitlab /etc/gitlab | awk '$2 == "total" { print $1 }'
        exit
        ;;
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
    [[ $# == 2 && $2 =~ ^usm-[0-9]{8}-[0-9]{6}-[0-9]+\.[0-9]+\.[0-9]+(-etc|_gitlab_backup\.tar)?$ ]]; read_dir; [[ $1 == "$backup_dir" ]]
    exec rm -rf -- "$backup_dir/$2"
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
    [[ $# -eq 2 ]] || exit 64
    name=$1
    dir=$2
    [[ $name =~ ^usm-[0-9]{8}-[0-9]{6}-[0-9]+\.[0-9]+\.[0-9]+$ ]] || exit 64
    [[ $dir == "$backup_dir" ]] || exit 64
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
    check_staging
    backup_mode /etc/usm/backup-mode
    gitlab-backup create "SKIP=tar${skip:+,$skip}"
    install -d -o git -g git -m 0700 "$dir/$name"
    shopt -s nullglob
    mv "$dir/backup_information.yml" "$dir/db" "$dir/repositories" "$dir"/*.tar.gz "$dir/$name/"
    shopt -u nullglob
    mkdir -m 0700 -- "$dir/$name-etc"
    gitlab-ctl backup-etc --backup-path "$dir/$name-etc"
    if [[ -n $skip ]]; then
        (set -C; printf 'limited\n' > "$dir/$name-etc/.usm-backup-mode")
    fi
    ;;
  install)
    apt-mark unhold "$pkg" || true
    DEBIAN_FRONTEND=noninteractive apt-get install -y "$pkg=$ver"
    apt-mark hold "$pkg"
    ;;
  restore)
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
    GITLAB_ASSUME_YES=1 gitlab-backup restore ${skip:+"SKIP=$skip"}
    gitlab-ctl reconfigure
    gitlab-ctl restart
    ;;
esac
