#!/bin/bash
set -euo pipefail
export PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C TZ=UTC

[[ $# == 0 || ( $# == 1 && ( $1 == recent || $1 == pushes ) ) ]] || exit 64
mode=${1:-history}
now=$(date +%s)
printf 'checked %s\n' "$now"

read_log() {
    local file=$1
    if [[ $mode == pushes ]]; then
        if [[ $file == *.gz ]]; then
            gzip -cd -- "$file"
        else
            cat -- "$file"
        fi | awk 'NR == 1 || /git-receive-pack/' || printf '\n!partial\n'
    elif [[ $file == *.gz ]]; then
        local -a outcome
        gzip -cd -- "$file" 2>/dev/null | head -c 4194304 || outcome=("${PIPESTATUS[@]}")
        if [[ -n ${outcome[0]:-} ]]; then
            printf '\n!partial\n'
        fi
    else
        printf '!tail-file\n'
        tail -c 4194305 -- "$file" 2>/dev/null || printf '\n!partial\n'
    fi
    printf '\n'
}

read_source() {
    local dir=$1 name=$2 file base count=0 max_files=20
    local -a age=(-mtime -15)
    [[ -d $dir && ! -L $dir ]] || return 0
    file="$dir/$name"
    if [[ -f $file && ! -L $file ]]; then
        printf '!file\n'
        read_log "$file"
        count=1
    fi
    if [[ $mode != history ]]; then
        age=(-mmin -20)
        max_files=3
    fi
    while IFS= read -r -d '' file; do
        file=${file#* }
        base=${file##*/}
        case $base in
            "$name".[0-9]*|"$name"-[0-9]*) ;;
            *) continue ;;
        esac
        if (( count == max_files )); then
            printf '!partial\n'
            break
        fi
        printf '!file\n'
        read_log "$file"
        count=$((count + 1))
    done < <(find -P "$dir" -maxdepth 1 -type f -name "$name*" "${age[@]}" -printf '%T@ %p\0' | sort -zrn)
}

summarize() {
    local source=$1 dir=$2 name=$3
    read_source "$dir" "$name" | awk -v source="$source" -v now="$now" -v mode="$mode" '
        function leap_years(year) {
            return int(year / 4) - int(year / 100) + int(year / 400)
        }
        function epoch(value, year, month, day, days, suffix, stamp, offset) {
            year = substr(value, 1, 4) + 0
            month = substr(value, 6, 2) + 0
            day = substr(value, 9, 2) + 0
            if (year < 1970 || month < 1 || month > 12 || day < 1 || day > 31) return -1
            days = 365 * (year - 1970) + leap_years(year - 1) - leap_years(1969)
            days += int((367 * month - 362) / 12) + day - 1
            if (month > 2) days -= leap_years(year) == leap_years(year - 1) ? 2 : 1
            stamp = days * 86400 + substr(value, 12, 2) * 3600 + substr(value, 15, 2) * 60 + substr(value, 18, 2)
            if (value ~ /Z$/) return stamp
            suffix = substr(value, length(value) - 5)
            offset = (substr(suffix, 2, 2) * 60 + substr(suffix, 5, 2)) * 60
            return stamp + (substr(suffix, 1, 1) == "+" ? -offset : offset)
        }
        function relevant(line, path) {
            if (mode == "pushes" && source == "ssh") return line ~ /"command"[[:space:]]*:[[:space:]]*"git-receive-pack"/
            if (source == "ssh") return line ~ /"command"[[:space:]]*:[[:space:]]*"git-(upload-pack|receive-pack|upload-archive)"/
            if (!match(line, /"path"[[:space:]]*:[[:space:]]*"\/[^"]*"/)) return 0
            path = substr(line, RSTART, RLENGTH)
            sub(/^[^:]+:[[:space:]]*"/, "", path)
            sub(/"$/, "", path)
            sub(/\?.*/, "", path)
            if (mode == "pushes") return line ~ /"method"[[:space:]]*:[[:space:]]*"POST"/ && path ~ /\/git-receive-pack\/?$/
            return path !~ /^\/-\/(health|readiness|liveness|metrics)(\/|$)/ && path !~ /^\/(health|metrics)(\/|$)/ && path !~ /^\/api\/v[0-9]+\/(internal(\/|$)|jobs\/request(\/|$))/
        }
        function check_tail() {
            if (tail_file && file_bytes > 4194304 && (mode == "history" || earliest == 0 || earliest > now - 900)) partial = 1
        }
        /^!file$/ {
            check_tail()
            files++
            tail_file = 0
            file_bytes = 0
            earliest = 0
            next
        }
        /^!partial$/ { partial = 1; next }
        /^!tail-file$/ { tail_file = 1; next }
        { file_bytes += length($0) + 1 }
        /[^[:space:]]/ { entries++ }
        match($0, /"time"[[:space:]]*:[[:space:]]*"[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9](\.[0-9]+)?(Z|[+-][0-9][0-9]:[0-9][0-9])"/) {
            value = substr($0, RSTART, RLENGTH)
            sub(/^[^:]+:[[:space:]]*"/, "", value)
            sub(/"$/, "", value)
            stamp = epoch(value)
            if (stamp < 0) next
            parsed++
            if (earliest == 0 || stamp < earliest) earliest = stamp
            if (stamp < now - 1209600 || stamp > now) next
            event = relevant($0)
            if (stamp >= now - 900 && event) recent++
            if (mode == "history") {
                bucket = int(stamp / 900) * 900
                buckets[bucket] += event
            }
        }
        END {
            check_tail()
            if (files > 0) printf "source %s %d %d %d %d\n", source, files, recent, partial, (entries > 0 && parsed == 0)
            for (bucket in buckets) printf "bucket %.0f %d\n", bucket, buckets[bucket]
        }
    '
}

summarize web /var/log/gitlab/gitlab-rails production_json.log
if [[ $mode != pushes ]]; then
    summarize api /var/log/gitlab/gitlab-rails api_json.log
fi
summarize ssh /var/log/gitlab/gitlab-shell gitlab-shell.log
