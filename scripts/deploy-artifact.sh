#!/bin/bash
# PersonalCRM artifact deploy (rootless Podman Quadlet edition).
#
# Promotes a single, already-built GHCR image (tagged :<sha>) to prod, with the
# name model image that revision names. Runs ON THE PI AS ROOT (via one sudoers
# entry), but EVERY podman/systemctl op against the crm runtime runs as the crm
# user (rootless store), never root's. The only genuine-root ops live inside
# backup-db.sh / restore-db.sh (the cold volume cp).
#
# Flow:
#   validate SHA -> read rollback anchors from the live units -> pull :<sha> ->
#   read the model image tag the backend image names -> pull it if the host
#   runs another -> pre-deploy offsite backup ->
#   migrate-check via the NEW image:
#     exit 0 (up-to-date): swap Image=, restart app, health-gate (no DB touched).
#     exit 2 (pending):    stop app -> snapshot -> start DB -> migrate -> swap ->
#                          start app -> health-gate. ANY failure after migrate
#                          succeeds routes to ROLLBACK-WITH-RESTORE.
#     exit 1/other:        abort before touching anything.
#
# The name model rides with the app: each swap installs the model's units from
# the image the revision names (only when that differs from the one the host
# runs), and each rollback reinstalls the units of the image it ran before. The
# model starts on demand through its socket, so no step here starts the model
# itself and the health gate never reaches it.
#
# Usage: deploy-artifact.sh <40-hex-sha>
#
# Notifications: sourced from /etc/personalcrm/ntfy.env if present (degrade-open
# -- absent file => skip ntfy and continue, so the script stays env-agnostic for
# staging). Bodies carry only the SHA + a fixed reason; NEVER PII or secrets.

set -euo pipefail

# ---------------------------------------------------------------------------
# Configuration (overridable by env for tests / staging; defaults are prod).
# ---------------------------------------------------------------------------
CRM_USER="${CRM_USER:-crm}"
CRM_HOME="${CRM_HOME:-/var/lib/personalcrm}"
# Export the tenant identity so the backup/restore children inherit it. In prod
# both equal their prior hardcoded defaults (crm / /var/lib/personalcrm), so the
# children behave identically; on the staging tenant they pick up staging values.
export CRM_USER CRM_HOME
QUADLET_DIR="${QUADLET_DIR:-$CRM_HOME/.config/containers/systemd}"
BACKEND_UNIT="${BACKEND_UNIT:-$QUADLET_DIR/personalcrm-backend.container}"
FRONTEND_UNIT="${FRONTEND_UNIT:-$QUADLET_DIR/personalcrm-frontend.container}"
BACKEND_REPO="${BACKEND_REPO:-ghcr.io/spengrah/personalcrm-backend}"
FRONTEND_REPO="${FRONTEND_REPO:-ghcr.io/spengrah/personalcrm-frontend}"
# The name model: a Quadlet container started on demand by a user socket unit.
# Its image tag follows the model's own sources, not the deployed SHA: the build
# stamps it on the backend image as MODEL_TAG_LABEL (name-model/image-tag.sh).
SYSTEMD_USER_DIR="${SYSTEMD_USER_DIR:-$CRM_HOME/.config/systemd/user}"
MODEL_UNIT="${MODEL_UNIT:-$QUADLET_DIR/personalcrm-name-model.container}"
MODEL_SOCKET_UNIT="${MODEL_SOCKET_UNIT:-$SYSTEMD_USER_DIR/personalcrm-name-model.socket}"
MODEL_REPO="${MODEL_REPO:-ghcr.io/spengrah/personalcrm-name-model}"
MODEL_TAG_LABEL="org.personalcrm.name-model.tag"
MODEL_IMAGE_UNITS="/opt/name-model/units"
ENV_FILE="${DEPLOY_ENV_FILE:-/srv/personalcrm/.env}"
PODMAN_NETWORK="${PODMAN_NETWORK:-crm}"
MIGRATIONS_PATH="${DEPLOY_MIGRATIONS_PATH:-/migrations}"
BACKUP_SCRIPT="${BACKUP_SCRIPT:-/usr/local/sbin/backup-db.sh}"
RESTORE_SCRIPT="${RESTORE_SCRIPT:-/usr/local/sbin/restore-db.sh}"
NTFY_ENV_FILE="${NTFY_ENV_FILE:-/etc/personalcrm/ntfy.env}"
HEALTH_RETRIES="${HEALTH_RETRIES:-40}"

# ---------------------------------------------------------------------------
# crm-user helpers: ALL podman/systemctl run rootless as the crm user.
# CRM_UID/XDG are resolved in main() AFTER SHA validation (so a bad arg is
# rejected with the documented exit 2 even on a host without the crm user).
# ---------------------------------------------------------------------------
CRM_UID=""
XDG=""

# crm_podman / crm_ctl: rootless ops against the crm-user store. cd /tmp because
# an interactive `sudo -u crm` inherits root's CWD, which crm can't chdir into.
crm_podman() { ( cd /tmp && sudo -u "$CRM_USER" HOME="$CRM_HOME" XDG_RUNTIME_DIR="$XDG" podman "$@" ); }
crm_ctl()    { sudo -u "$CRM_USER" HOME="$CRM_HOME" XDG_RUNTIME_DIR="$XDG" DBUS_SESSION_BUS_ADDRESS="unix:path=$XDG/bus" systemctl --user "$@"; }

# ---------------------------------------------------------------------------
# ntfy: source the env file if present (degrade-open). Two vars: NTFY_URL +
# NTFY_TOPIC. Absent file => ntfy disabled, deploy continues.
# ---------------------------------------------------------------------------
NTFY_ENABLED=false
if [ -f "$NTFY_ENV_FILE" ]; then
    # shellcheck source=/dev/null
    source "$NTFY_ENV_FILE"
    if [ -n "${NTFY_URL:-}" ] && [ -n "${NTFY_TOPIC:-}" ]; then
        NTFY_ENABLED=true
    fi
fi

# ntfy <title> <priority> <tags> <body>. Never logs the topic/URL. A failing POST
# is logged but never changes the deploy outcome.
ntfy() {
    local title="$1" priority="$2" tags="$3" body="$4"
    if [ "$NTFY_ENABLED" != true ]; then
        return 0
    fi
    # Bounded: an ntfy server that accepts the connection and then stalls would
    # otherwise hang the deploy at whichever notification point it reached.
    if ! curl -fsS --connect-timeout 5 --max-time 15 \
        -H "Title: $title" -H "Priority: $priority" -H "Tags: $tags" \
        -d "$body" "$NTFY_URL/$NTFY_TOPIC" >/dev/null 2>&1; then
        echo "warning: ntfy POST failed (deploy outcome unchanged)" >&2
    fi
}

log() { echo "[deploy] $*" >&2; }

# ---------------------------------------------------------------------------
# Pure-ish helpers (unit-tested via PATH stubs).
# ---------------------------------------------------------------------------

# valid_sha: 0 iff arg is exactly 40 lowercase hex chars.
valid_sha() { [[ "$1" =~ ^[0-9a-f]{40}$ ]]; }

# read_image_tag <unit>: echoes the value of the Image= line (e.g.
# "ghcr.io/.../personalcrm-backend:latest"). Empty if not found.
read_image_tag() {
    sed -n 's/^Image=//p' "$1" | head -1
}

# valid_model_tag: 0 iff arg is a model image tag, "src-" + 40 lowercase hex.
valid_model_tag() { [[ "$1" =~ ^src-[0-9a-f]{40}$ ]]; }

# rollback_ref_for <repo> <container> <unit>: resolve the immutable rollback ref.
# If the unit pins :<40-hex-sha> -> repo:<that-sha> (deterministic).
# If it pins :latest (or anything else mutable) -> resolve the RUNNING image
# digest of <container> -> repo@sha256:<digest> (immutable).
rollback_ref_for() {
    local repo="$1" container="$2" unit="$3" image tag digest image_id
    image="$(read_image_tag "$unit")"
    tag="${image##*:}"
    if [[ "$tag" =~ ^[0-9a-f]{40}$ ]]; then
        echo "$repo:$tag"
        return 0
    fi
    # Mutable tag (:latest etc.) -> pin the currently-running digest. RepoDigests is
    # an IMAGE field, not a container field: resolve the container's image id, then
    # read RepoDigests from the image.
    image_id="$(crm_podman inspect "$container" --format '{{.Image}}')"
    digest="$(crm_podman image inspect "$image_id" --format '{{index .RepoDigests 0}}')"
    if [ -z "$digest" ]; then
        echo "error: could not resolve running digest for $container" >&2
        return 1
    fi
    # digest is "<repo>@sha256:<hex>"; use it verbatim (already an immutable ref).
    echo "$digest"
}

# pin_image <unit> <ref>: rewrite the Image= line (as the crm user, to preserve
# ownership) then RE-READ and assert it took. Aborts non-zero if the rewrite
# did not land (a silent no-op sed must never ship the wrong image).
pin_image() {
    local unit="$1" ref="$2" got
    sudo -u "$CRM_USER" sed -i "s|^Image=.*|Image=$ref|" "$unit"
    got="$(read_image_tag "$unit")"
    if [ "$got" != "$ref" ]; then
        echo "error: Image= rewrite of $unit did not take (got '$got', want '$ref')" >&2
        return 1
    fi
}

# model_tag_of <backend-ref>: the model image tag the backend image's label
# names (podman prints "<no value>" for a missing label; valid_model_tag
# rejects it).
model_tag_of() {
    crm_podman image inspect --format "{{index .Labels \"$MODEL_TAG_LABEL\"}}" "$1"
}

# copy_model_unit <ref> <name> <dest>: write the unit file <name> held in model
# image <ref> to <dest>, owned by the crm user. Fails on an empty read.
copy_model_unit() {
    local ref="$1" name="$2" dest="$3"
    crm_podman run --rm --network none --entrypoint cat "$ref" "$MODEL_IMAGE_UNITS/$name" \
        | sudo -u "$CRM_USER" tee "$dest" >/dev/null \
        && [ -s "$dest" ]
}

# swap_model <ref>: put the host on model image <ref>. A no-op when the
# installed unit already pins <ref>, so a revision that changes no model source
# leaves the model untouched. Otherwise it installs both units from <ref> (the
# container unit's Image= pinned to <ref>), stops a model still running the old
# image, and restarts the socket on the new units: the next request starts the
# new image. Nothing here starts the model.
swap_model() {
    local ref="$1"
    if [ -f "$MODEL_UNIT" ] && [ "$(read_image_tag "$MODEL_UNIT")" = "$ref" ]; then
        return 0
    fi
    log "installing name model units from $ref"
    sudo -u "$CRM_USER" mkdir -p "$(dirname "$MODEL_UNIT")" "$(dirname "$MODEL_SOCKET_UNIT")" \
        && copy_model_unit "$ref" personalcrm-name-model.container "$MODEL_UNIT.new" \
        && pin_image "$MODEL_UNIT.new" "$ref" \
        && copy_model_unit "$ref" personalcrm-name-model.socket "$MODEL_SOCKET_UNIT.new" \
        && sudo -u "$CRM_USER" mv -f "$MODEL_UNIT.new" "$MODEL_UNIT" \
        && sudo -u "$CRM_USER" mv -f "$MODEL_SOCKET_UNIT.new" "$MODEL_SOCKET_UNIT" \
        && crm_ctl daemon-reload \
        && crm_ctl stop personalcrm-name-model.service \
        && crm_ctl enable personalcrm-name-model.socket \
        && crm_ctl restart personalcrm-name-model.socket
}

# rollback_model: reinstall the model image the host ran before this deploy.
# Best-effort, like the rolled-back app's start: a host that ran no model
# before keeps the new units idle, since nothing older to restore exists.
rollback_model() {
    if [ -z "$MODEL_ROLLBACK_REF" ]; then
        log "no name model was installed before this deploy; its new units stay installed, idle"
        return 0
    fi
    swap_model "$MODEL_ROLLBACK_REF" || log "warning: name model rollback to $MODEL_ROLLBACK_REF failed"
}

# run_migrate_admin runs crm-admin from the NEW image. The image ENTRYPOINT is
# crm-api, so --entrypoint is REQUIRED to run crm-admin instead. The mandatory
# -e MIGRATIONS_PATH overrides any stale host .env path (same guard as the unit).
run_migrate_admin() {
    local subcmd="$1"  # --migrate-check | --migrate
    crm_podman run --rm \
        --network "$PODMAN_NETWORK" \
        --env-file "$ENV_FILE" \
        -e "MIGRATIONS_PATH=$MIGRATIONS_PATH" \
        --entrypoint /usr/local/bin/crm-admin \
        "$BACKEND_REPO:$SHA" "$subcmd"
}

# ---------------------------------------------------------------------------
# Health gate: reads-only. All checks must pass within the retry budget.
#
# Optional arg <expected_sha>: when non-empty, additionally verify /health
# reports git_commit == <expected_sha> (forward-deploy gates pass "$SHA";
# rollback gates pass nothing — a rollback ref may be a pre-stamp image or a
# digest, so a commit assertion there is wrong by construction). Degrade
# semantics on the commit check:
#   - reported git_commit == expected_sha -> pass.
#   - reported git_commit == "unknown"    -> loud warning, PASS (transition/
#     rollback case: re-deploying a pre-stamp image whose binary predates the
#     build stamp must not brick the deploy path).
#   - reported git_commit == anything else (stamped but wrong) -> FAIL (wrong
#     image is actually serving; the status loop already waited for a healthy
#     responder, so this is deterministic, not a race).
# ---------------------------------------------------------------------------
health_gate() {
    local expected_sha="${1:-}"
    local i ok=false body
    # 1. backend /health reports overall healthy (bounded retry ~HEALTH_RETRIES s).
    #    The handler returns HTTP 503 (so `curl -sf` non-zeroes) AND top-level
    #    "status":"degraded" when the DB is unhealthy; 200 + "status":"healthy"
    #    only when the DB component is healthy. Gate on the top-level status (the
    #    DB status is nested under components.database, not a flat key).
    for ((i = 1; i <= HEALTH_RETRIES; i++)); do
        body="$(curl -sf http://127.0.0.1:8080/health 2>/dev/null)" \
            && grep -qE -- '"status":[[:space:]]*"healthy"' <<<"$body" \
            && { ok=true; break; }
        sleep 1
    done
    if [ "$ok" != true ]; then
        log "health-gate: backend /health did not report overall status healthy"
        return 1
    fi
    # 1b. (optional) verify the serving build's commit matches the deployed SHA.
    #     Same $body the loop captured when it reached healthy — no second fetch.
    #     Key-based grep (tolerant of field order and of later-added fields).
    if [ -n "$expected_sha" ]; then
        if grep -qE -- "\"git_commit\":[[:space:]]*\"${expected_sha}\"" <<<"$body"; then
            : # match -> pass
        elif grep -qE -- '"git_commit":[[:space:]]*"unknown"' <<<"$body"; then
            log "health-gate: build not stamped (git_commit=unknown); skipping commit verification"
        else
            log "health-gate: serving build git_commit does not match deployed $expected_sha"
            return 1
        fi
    fi
    # 1c. (forward gate only) the backend reads calendar days in the zone the
    #     image's TZ names, not UTC: system.timezone reads UTC when the image
    #     lost TZ or a host .env overrides it. An image that predates the field
    #     reports none and passes.
    if [ -n "$expected_sha" ] \
        && grep -qE -- '"timezone":[[:space:]]*"(Etc/)?UTC"' <<<"$body"; then
        log "health-gate: backend reads calendar days in UTC (system.timezone); the image's TZ did not take effect"
        return 1
    fi
    # 2. frontend answers.
    if ! curl -sf http://127.0.0.1:3001 >/dev/null 2>&1; then
        log "health-gate: frontend did not answer on 3001"
        return 1
    fi
    # 3. one authenticated read through Caddy. Plain curl: Caddy injects X-API-Key.
    #    MUST NOT send X-Mac-Host-ID (that bypasses injection -> 401).
    local code
    code="$(curl -s -o /dev/null -w '%{http_code}' http://localhost:80/api/v1/contacts 2>/dev/null || true)"
    if [ "$code" != "200" ]; then
        log "health-gate: authenticated read through Caddy returned $code (want 200)"
        return 1
    fi
    return 0
}

# post_migrate_swap: steps e-g of the pending path. Returns non-zero on the FIRST
# failing step (image swap/assert, daemon-reload, app start, or health gate) so
# the caller routes to ROLLBACK-WITH-RESTORE. Explicit && short-circuiting (not a
# `set -e` subshell) so a failure is never swallowed by the if/! context.
post_migrate_swap() {
    # e. SWAP image, daemon-reload, assert (pin_image asserts the rewrite took).
    pin_image "$BACKEND_UNIT" "$BACKEND_REPO:$SHA" \
        && pin_image "$FRONTEND_UNIT" "$FRONTEND_REPO:$SHA" \
        && crm_ctl daemon-reload \
        && crm_ctl start personalcrm-backend.service personalcrm-frontend.service \
        && swap_model "$MODEL_REF" \
        && health_gate "$SHA"
}

# ---------------------------------------------------------------------------
# Rollback. ROLLBACK-WITH-RESTORE restores the DB UNCONDITIONALLY (app stopped)
# BEFORE re-pinning the OLD image. A restore OR re-pin failure is max-priority
# "ROLLBACK FAILED" with the app left STOPPED and the snapshot retained.
# ---------------------------------------------------------------------------
rollback_with_restore() {
    local reason="$1"
    # Re-entry guard: this function always exits non-zero, which re-fires the EXIT
    # trap. Mark in-progress so the trap doesn't recursively re-invoke us.
    ROLLBACK_IN_PROGRESS=1
    log "ROLLBACK-WITH-RESTORE: $reason"

    # 1. Ensure the app is down. With it stopped, restoring the volume can never
    #    boot the wrong code against the restored DB.
    crm_ctl stop personalcrm-backend.service personalcrm-frontend.service || true

    # 2. RESTORE FIRST (unconditional). --no-app-start: DB restored + up, app NOT
    #    started. This undoes the forward migration regardless of image state.
    if ! "$RESTORE_SCRIPT" --local --no-app-start "$SNAPSHOT"; then
        ntfy "ROLLBACK FAILED — prod degraded" "urgent" "rotating_light" \
            "$SHA deploy failed AND restore/rollback failed; manual intervention required"
        log "ROLLBACK FAILED: restore-db.sh failed; app left STOPPED, snapshot retained"
        exit 1
    fi

    # 3. RE-PIN the OLD image on both units, then assert.
    if ! pin_image "$BACKEND_UNIT" "$BACKEND_ROLLBACK_REF" \
       || ! pin_image "$FRONTEND_UNIT" "$FRONTEND_ROLLBACK_REF" \
       || ! crm_ctl daemon-reload; then
        ntfy "ROLLBACK FAILED — prod degraded" "urgent" "rotating_light" \
            "$SHA DB restored, image re-pin failed, app left STOPPED; manual intervention required"
        log "ROLLBACK FAILED: DB restored but image re-pin failed; app left STOPPED"
        exit 1
    fi

    # 4. Start the app on the OLD image + restored OLD DB, and put the model
    #    back on the image the OLD revision named.
    crm_ctl start personalcrm-backend.service personalcrm-frontend.service || true
    rollback_model
    health_gate || log "rolled-back stack health-gate did not pass (best-effort)"

    ROLLED_BACK=true
    ntfy "Rolled back" "high" "warning" \
        "$SHA $reason; rolled back to $(short_ref "$BACKEND_ROLLBACK_REF")"
    exit 1
}

# prune_prior_snapshot <keep>: after a successful deploy, delete every other
# *.bak-* alongside the volume EXCEPT <keep> (the new recovery point). Never runs
# on a failure path -- the snapshot is only pruned once a newer one is retained.
# Compares BASENAMES, not full paths: <keep> comes from backup-db.sh while the
# glob is re-derived from a separate `volume inspect`, so any path-formatting
# difference (trailing slash, symlink resolution) must not delete the keep dir.
prune_prior_snapshot() {
    local keep="$1" keep_base volume_path d
    keep_base="$(basename "$keep")"
    volume_path="$(crm_podman volume inspect personalcrm-db --format '{{.Mountpoint}}' 2>/dev/null || true)"
    if [ -z "$volume_path" ]; then
        return 0
    fi
    while IFS= read -r d; do
        [ -n "$d" ] || continue
        if [ "$(basename "$d")" != "$keep_base" ]; then
            sudo rm -rf "$d" || log "warning: could not prune old snapshot $d"
        fi
    done < <(sudo bash -c "ls -d ${volume_path}.bak-* 2>/dev/null" || true)
}

# short_ref: truncate a digest ref's hex to the first 12 chars for ntfy
# readability. A plain :<sha> ref is returned unchanged.
short_ref() {
    local ref="$1"
    if [[ "$ref" == *@sha256:* ]]; then
        local prefix="${ref%@sha256:*}" hex="${ref##*@sha256:}"
        echo "$prefix@sha256:${hex:0:12}"
    else
        echo "$ref"
    fi
}

# ---------------------------------------------------------------------------
# EXIT trap: the post-migrate backstop. If we migrated but never reached a clean
# success, run ROLLBACK-WITH-RESTORE for an UNANTICIPATED failure in that region.
# Otherwise (services merely stopped mid-flight) best-effort restart.
# ---------------------------------------------------------------------------
MIGRATED=0
SNAPSHOT=""
DONE=0
ROLLED_BACK=false
APP_STOPPED=0
ROLLBACK_IN_PROGRESS=0

# Invoked indirectly via `trap on_exit EXIT`.
# shellcheck disable=SC2329
on_exit() {
    local rc=$?
    if [ "$rc" -eq 0 ] || [ "$DONE" -eq 1 ]; then
        return
    fi
    if [ "$ROLLBACK_IN_PROGRESS" -eq 1 ]; then
        # A rollback already ran (it exits non-zero, re-firing this trap). Don't
        # recurse -- its own ntfy/exit already reported the outcome.
        return
    fi
    if [ "$MIGRATED" -eq 1 ] && [ "$ROLLED_BACK" != true ]; then
        # Unanticipated failure after a successful migrate -> restore.
        rollback_with_restore "unexpected failure after migrate"
    elif [ "$APP_STOPPED" -eq 1 ]; then
        log "error (exit $rc) with app stopped pre-migrate; attempting restart"
        crm_ctl start personalcrm-database.service personalcrm-backend.service personalcrm-frontend.service || true
    fi
}
trap on_exit EXIT

# ---------------------------------------------------------------------------
# Main.
# ---------------------------------------------------------------------------
SHA="${1:-}"

# Validate the SHA arg FIRST (before resolving the crm uid, so a bad arg is
# rejected with exit 2 even on a host that lacks the crm user).
if ! valid_sha "$SHA"; then
    ntfy "Deploy aborted" "high" "warning" "bad SHA argument; no changes applied"
    echo "error: expected a 40-hex SHA, got '${SHA}'" >&2
    DONE=1
    exit 2
fi

# Resolve the crm uid now that the arg is valid.
CRM_UID="$(id -u "$CRM_USER")"
XDG="/run/user/$CRM_UID"

# ROLLBACK ANCHOR: read BEFORE any rewrite, so a rollback can re-pin the exact
# image prod was running (a :<sha> tag verbatim, or a resolved digest for :latest).
log "resolving rollback anchors from live units"
BACKEND_ROLLBACK_REF="$(rollback_ref_for "$BACKEND_REPO" crm-backend "$BACKEND_UNIT")"
FRONTEND_ROLLBACK_REF="$(rollback_ref_for "$FRONTEND_REPO" crm-frontend "$FRONTEND_UNIT")"
# The model's anchor is the image its installed unit pins (always a tag this
# script wrote); empty on a host where no deploy has installed the model yet.
MODEL_ROLLBACK_REF=""
if [ -f "$MODEL_UNIT" ]; then
    MODEL_ROLLBACK_REF="$(read_image_tag "$MODEL_UNIT")"
fi
log "backend rollback ref: $(short_ref "$BACKEND_ROLLBACK_REF")"
log "frontend rollback ref: $(short_ref "$FRONTEND_ROLLBACK_REF")"
log "name model rollback ref: ${MODEL_ROLLBACK_REF:-<none installed>}"

# Pull both :<sha> images (fail fast, no DB touched).
log "pulling $BACKEND_REPO:$SHA and $FRONTEND_REPO:$SHA"
if ! crm_podman pull "$BACKEND_REPO:$SHA" || ! crm_podman pull "$FRONTEND_REPO:$SHA"; then
    ntfy "Deploy aborted" "high" "warning" "$SHA image missing/pull failed; no changes applied"
    log "image pull failed; aborting before touching the DB"
    DONE=1
    exit 1
fi

# The model image this revision names, pulled only when the host runs another.
MODEL_TAG="$(model_tag_of "$BACKEND_REPO:$SHA" || true)"
if ! valid_model_tag "$MODEL_TAG"; then
    ntfy "Deploy aborted" "high" "warning" "$SHA names no name model image; no changes applied"
    log "backend image names no valid name model tag (got '$MODEL_TAG'); aborting before touching the DB"
    DONE=1
    exit 1
fi
MODEL_REF="$MODEL_REPO:$MODEL_TAG"
if [ "$MODEL_REF" = "$MODEL_ROLLBACK_REF" ]; then
    log "name model unchanged ($MODEL_TAG); not pulling it"
else
    log "pulling $MODEL_REF"
    if ! crm_podman pull "$MODEL_REF"; then
        ntfy "Deploy aborted" "high" "warning" "$SHA name model image missing/pull failed; no changes applied"
        log "name model image pull failed; aborting before touching the DB"
        DONE=1
        exit 1
    fi
fi

log "pre-deploy offsite backup"
if ! crm_ctl start personalcrm-backup-predeploy.service; then
    ntfy "Pre-deploy backup failed" "high" "warning" "$SHA: pre-deploy offsite backup failed; deploying anyway"
    log "warning: pre-deploy offsite backup failed; continuing with the deploy"
fi

# MIGRATE-CHECK via the NEW image. Branch on its exit code.
log "running migrate-check via the new image"
set +e
run_migrate_admin --migrate-check
CHECK_RC=$?
set -e
log "migrate-check exit code: $CHECK_RC"

case "$CHECK_RC" in
    0)
        # UP-TO-DATE: no DB work, zero DB downtime.
        log "up-to-date: swapping image and restarting app (DB untouched)"
        pin_image "$BACKEND_UNIT" "$BACKEND_REPO:$SHA"
        pin_image "$FRONTEND_UNIT" "$FRONTEND_REPO:$SHA"
        crm_ctl daemon-reload
        crm_ctl restart personalcrm-backend.service personalcrm-frontend.service
        if swap_model "$MODEL_REF" && health_gate "$SHA"; then
            ntfy "Deploy OK" "default" "white_check_mark" "Deployed $SHA (migrated=no)"
            log "deploy OK (migrated=no)"
            DONE=1
            exit 0
        fi
        # Health failed: re-pin rollback, restart. No DB was touched -> no restore.
        log "health-gate or model swap failed on up-to-date path; rolling back images (no DB restore needed)"
        pin_image "$BACKEND_UNIT" "$BACKEND_ROLLBACK_REF"
        pin_image "$FRONTEND_UNIT" "$FRONTEND_ROLLBACK_REF"
        crm_ctl daemon-reload
        crm_ctl restart personalcrm-backend.service personalcrm-frontend.service
        rollback_model
        # Health-gate the rolled-back stack (best-effort) so we don't report a
        # clean rollback while prod is still unhealthy on the OLD image too.
        health_gate || log "rolled-back stack health-gate did not pass (best-effort)"
        ntfy "Rolled back" "high" "warning" \
            "$SHA health-gate failed; rolled back to $(short_ref "$BACKEND_ROLLBACK_REF")"
        DONE=1
        exit 1
        ;;
    2)
        # PENDING: stop -> snapshot -> start DB -> migrate -> swap -> start -> gate.
        log "pending migrations: stop app, snapshot, migrate"
        # Set APP_STOPPED BEFORE the stop: if the stop itself errors under set -e,
        # the EXIT trap must still know the app may be down and attempt a restart.
        APP_STOPPED=1
        crm_ctl stop personalcrm-backend.service personalcrm-frontend.service

        # b. Snapshot (stops DB, cp -a volume, leaves DB stopped). Capture the
        #    path. Run with set -e OFF so a non-zero backup exit routes to the
        #    explicit abort branch (with ntfy) instead of the bare EXIT trap.
        log "taking pre-migrate snapshot via backup-db.sh"
        set +e
        SNAPSHOT_OUT="$("$BACKUP_SCRIPT" --local --no-restart)"
        BACKUP_RC=$?
        set -e
        SNAPSHOT="$(printf '%s\n' "$SNAPSHOT_OUT" | sed -n 's/^BACKUP_PATH=//p')"
        if [ "$BACKUP_RC" -ne 0 ] || [ -z "$SNAPSHOT" ]; then
            ntfy "Deploy aborted" "high" "warning" "$SHA snapshot failed; no migration applied"
            log "snapshot failed (rc=$BACKUP_RC); aborting (DB not migrated)"
            # Do NOT set DONE: the app is stopped and not migrated, so let the EXIT
            # trap's APP_STOPPED branch restart the stack on the OLD image.
            exit 1
        fi
        log "snapshot: $SNAPSHOT"

        # c. Start postgres only; the migrate container connects over the network.
        log "starting postgres for the migration"
        crm_ctl start personalcrm-database.service
        PG_READY=false
        for ((i = 1; i <= 30; i++)); do
            if crm_podman exec crm-postgres pg_isready -U crm_user >/dev/null 2>&1; then
                PG_READY=true
                break
            fi
            sleep 1
        done
        # If postgres never came up, this is a "DB didn't start" abort, NOT a
        # destructive restore: the DB has not been migrated and the snapshot
        # exists, so just abort before --migrate. The EXIT trap restarts the app.
        if [ "$PG_READY" != true ]; then
            ntfy "Deploy aborted" "high" "warning" "$SHA postgres did not start; no migration applied"
            log "postgres did not become ready; aborting before migrate (snapshot: $SNAPSHOT)"
            # Do NOT set DONE: the app+DB are stopped and not migrated, so let the
            # EXIT trap's APP_STOPPED branch restart the stack on the OLD image.
            exit 1
        fi

        # d. MIGRATE via the NEW image.
        log "applying migrations via the new image"
        if ! run_migrate_admin --migrate; then
            rollback_with_restore "migrate failed — restored"
        fi
        MIGRATED=1

        # e-g: post-migrate region. ANY failure -> ROLLBACK-WITH-RESTORE.
        #      post_migrate_swap returns non-zero on the first failing step. We
        #      can't use a `set -e` subshell here: bash disables `set -e` inside a
        #      subshell that is the operand of `!`/`if`, so a failing step would
        #      be silently swallowed. Explicit `&&` short-circuiting is immune.
        if ! post_migrate_swap; then
            rollback_with_restore "rolled back"
        fi

        # Success: retain this snapshot as the recovery point; prune the PRIOR one.
        log "deploy OK (migrated=yes); retaining snapshot, pruning prior"
        prune_prior_snapshot "$SNAPSHOT"
        ntfy "Deploy OK" "default" "white_check_mark" "Deployed $SHA (migrated=yes)"
        DONE=1
        exit 0
        ;;
    1)
        ntfy "Deploy aborted" "high" "warning" "$SHA migrate-check error; no changes applied"
        log "migrate-check operational error (exit 1); aborting before touching anything"
        DONE=1
        exit 1
        ;;
    *)
        ntfy "Deploy aborted" "high" "warning" "$SHA migrate-check returned $CHECK_RC; no changes applied"
        log "migrate-check returned unexpected $CHECK_RC; aborting before touching anything"
        DONE=1
        exit 1
        ;;
esac
