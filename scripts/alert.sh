#!/usr/bin/env bash
set -euo pipefail
umask 077

unit=${1:?systemd unit is required}
recipient=${FSS_ALERT_TO:?configure the operator email address}
[[ $unit =~ ^[A-Za-z0-9_.@-]+$ && $recipient =~ ^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$ ]]
state=${FSS_OPS_STATE_DIR:-/var/lib/fss-operations}
install -d -m 0700 -- "$state"
exec 9>"$state/alerts.lock"
flock -w 10 9
now=$(date +%s)
stamp=$state/alert-"$unit"
previous=$(cat "$stamp" 2>/dev/null || printf 0)
if (( now - previous < 3600 )); then exit 0; fi
{
    printf 'To: %s\nSubject: FSS failure on %s\n\n' "$recipient" "$(hostname)"
    printf 'Unit %s reported an error at %s. Check its journal on the FSS host.\n' "$unit" "$(date -Is)"
} | sendmail -t -oi
printf '%s\n' "$now" >"$stamp"
