#!/bin/sh
### Collect PRO key requests of the brigades on this node for the ministry.
### Run by the realm through ssh_spawner_command.sh as root:
###   prorequests [-ch] [-id <brigade_id_base32>]...   (no -id = every brigade home)
### Each brigade keydesk spools requests as /home/<id>/pro-requests/pending/<request>.json
### (keydesk/proissue_spool.go): a key request {kind, request_id} or, since decision 39, a
### switch-off {action: "revoke", good_id, request_id}; both go up with "action" set. This script prints them as one JSON document and moves the
### files to /home/<id>/pro-requests/taken/ (root-owned), so a request is handed up once.
### The brigade id is the directory, never the file content. Files are user-controlled:
### only regular files are read, at most 4 KiB each, symlinked spool dirs are skipped.
set -u

chunked=""
ids=""
while [ "$#" -gt 0 ]; do
    case "$1" in
        -ch) chunked="1"; shift 1 ;;
        -id) ids="${ids} $2"; shift 2 ;;
        *) echo "Unknown option: $1" >&2; exit 1 ;;
    esac
done

if [ -z "${ids}" ]; then
    for d in /home/*/; do
        ids="${ids} $(basename "${d}")"
    done
fi

emit() {
    # print the document, chunked (one chunk) when asked, as the other node scripts do
    if [ -n "${chunked}" ]; then
        printf '%s' "$1" | awk 'BEGIN {ORS=""} {buf = buf $0 "\n"} END {print length(buf) "\r\n" buf "\r\n0\r\n\r\n"}'
    else
        printf '%s\n' "$1"
    fi
}

requests=""
sep=""
for id in ${ids}; do
    home="/home/${id}"
    spool="${home}/pro-requests"
    pending="${spool}/pending"
    taken="${spool}/taken"

    # a brigade is a unix user whose home this is; skip anything else and any symlink games
    id -u "${id}" >/dev/null 2>&1 || continue
    [ -d "${pending}" ] || continue
    [ -L "${spool}" ] && continue
    [ -L "${pending}" ] && continue
    [ "$(stat -c %U "${spool}")" = "${id}" ] || continue

    if [ -e "${taken}" ] && { [ -L "${taken}" ] || [ ! -d "${taken}" ] || [ "$(stat -c %U "${taken}")" != "root" ]; }; then
        echo "${id}: taken/ is not a root directory, skipping" >&2
        continue
    fi
    mkdir -p -m 0700 "${taken}" || continue

    for f in $(find "${pending}" -maxdepth 1 -type f -name '*.json' -size -4k 2>/dev/null | sort); do
        name="$(basename "${f}")"
        case "${name}" in
            *[!A-Za-z0-9_.-]*) continue ;;
        esac
        doc="$(head -c 4096 "${f}" | jq -c --arg b "${id}" \
            'select(((.request_id | type) == "string" and (.request_id | test("^[A-Za-z0-9_-]{1,64}$")))
                    and ((((.action // "issue") == "issue") and (.kind == "basic" or .kind == "unlim"))
                         or ((.action == "revoke") and (.good_id | type) == "string" and (.good_id | test("^[A-Za-z0-9_-]{1,60}$")))))
             | {brigade_id: $b, action: (.action // "issue"), kind: (.kind // ""), good_id: (.good_id // ""), request_id: .request_id, created_at: (.created_at // "")}' 2>/dev/null)" || doc=""
        if [ -z "${doc}" ]; then
            echo "${id}: ${name}: not a request, dropped" >&2
            rm -f "${f}"
            continue
        fi
        mv -f "${f}" "${taken}/${name}" || continue
        requests="${requests}${sep}${doc}"
        sep=","
    done
done

emit "{\"code\":200,\"status\":\"ok\",\"requests\":[${requests}]}"
