#!/usr/bin/env bash
# Accept a trusted, decrypted pg_dump -Fc only. Never connect using a caller's DSN.
set -euo pipefail
if [[ $# -lt 1 || $# -gt 2 || ! -f "$1" || ! -s "$1" || ! ${2-7} =~ ^[1-9][0-9]{0,3}$ ]]; then
    echo "Usage: restore-drill.sh solitudes.dump [max-age-days]" >&2
    exit 2
fi
dump=$(realpath -- "$1")
# A weekly drill must not keep reporting success on a stale archive.
if [[ $# == 2 ]] && (( EPOCHSECONDS - $(stat -c %Y -- "$dump") > $2 * 86400 )); then
    echo "Backup is older than $2 days" >&2
    exit 1
fi
checks=$(realpath -- "$(dirname -- "$0")/restored-data.sql")
# The throwaway cluster owns its own port, database and password. Nothing
# here starts the site or dispatches any restored queues.
# shellcheck disable=SC2016  # The isolated shell receives both paths as positional arguments.
exec env -i PATH="$PATH" HOME="$HOME" LC_ALL=C.UTF-8 \
    pg_virtualenv -t bash -eu -c '
        createdb solitudes_drill
        pg_restore --format=custom --exit-on-error --no-owner --no-privileges \
            --dbname=solitudes_drill "$1"
        psql -X --set=ON_ERROR_STOP=1 --dbname=solitudes_drill --file="$2"
    ' restore-drill "$dump" "$checks"
