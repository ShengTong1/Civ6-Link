#!/bin/sh
# Run as root from a verified CivLink relay distribution.
set -eu
umask 077
export LC_ALL=C

dir=/usr/local/lib/civlink-relay
conf=/etc/civlink-relay
env_file=$conf/relay.env
cloud_file=$conf/cloud.env
service=civlink-relay.service
unit=/etc/systemd/system/$service

die() { printf '%s\n' "$*" >&2; exit 1; }
usage() { printf '%s\n' 'Usage: relay-install.sh [install|--upgrade|--uninstall]'; }
[ "$#" -le 1 ] || { usage >&2; exit 2; }
action=${1:-install}
case "$action" in
    -h|--help) usage; exit 0 ;;
    install|--upgrade|--uninstall) ;;
    *) usage >&2; exit 2 ;;
esac

[ "$(uname -s)" = Linux ] || die 'Linux is required.'
[ "$(id -u)" = 0 ] || die 'Run this script as root.'
command -v systemctl >/dev/null && [ -d /run/systemd/system ] || die 'A running systemd system manager is required.'
command -v flock >/dev/null || die 'flock (util-linux) is required.'
exec 9>/run/civlink-relay-install.lock
flock -n 9 || die 'Another CivLink relay install operation is running.'

if [ "$action" = --uninstall ]; then
    if [ -f "$unit" ]; then
        systemctl stop "$service"
        systemctl disable "$service"
        rm -f "$unit"
        systemctl daemon-reload
    fi
    rm -f "$dir/civlink-relay"
    if [ -d "$dir" ]; then rmdir "$dir" 2>/dev/null || :; fi
    printf 'Uninstalled. Configuration and service account retained. Credential files: %s and %s\n' "$env_file" "$cloud_file"
    exit 0
fi

command -v ss >/dev/null || die 'ss (iproute2) is required to check UDP ports.'
case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) die 'Supported architectures: x86_64 (amd64), aarch64 (arm64).' ;;
esac
cd -- "$(dirname -- "$0")"
[ "$(cat ARCH)" = "$arch" ] || die "Use the linux-$arch release archive for this machine."
sha256sum -c SHA256SUMS

fragment=$(systemctl show -p FragmentPath "$service" | cut -d= -f2)
[ -z "$fragment" ] || [ "$fragment" = "$unit" ] || die "A different unit already uses $service: $fragment"
if [ "$action" = --upgrade ]; then
    [ -f "$unit" ] && [ -x "$dir/civlink-relay" ] && [ -f "$env_file" ] ||
        die 'No complete CivLink relay installation found to upgrade.'
else
    [ ! -e "$unit" ] && [ ! -e "$dir/civlink-relay" ] ||
        die 'CivLink relay is already installed. Use --upgrade.'
fi

main_pid() {
    systemctl show -p MainPID "$service" | cut -d= -f2
}

# Check all UDP sockets, including connected ones. On upgrade every owner of
# every matching socket must be the running unit's MainPID.
sockets() { ss -H -uanp "sport = :$1"; }
only_pid() {
    awk -v wanted="$1" '
        {
            found = 0
            while (match($0, /pid=[0-9]+,/)) {
                if (substr($0, RSTART, RLENGTH) != "pid=" wanted ",") exit 1
                $0 = substr($0, RSTART + RLENGTH)
                found = 1
            }
            if (!found) exit 1
        }
    '
}
pid=0
if [ "$action" = --upgrade ]; then pid=$(main_pid); fi
for port in 34800 3478; do
    listeners=$(sockets "$port") || die "Could not check UDP $port."
    if [ -n "$listeners" ]; then
        if [ "${pid:-0}" = 0 ] || ! printf '%s\n' "$listeners" | only_pid "$pid"; then
            printf '%s\n' "$listeners" >&2
            die "UDP $port is occupied by another process. Stop or relocate it first."
        fi
    fi
done

if ! getent passwd civlink-relay >/dev/null; then
    useradd --system --user-group --no-create-home --shell /sbin/nologin civlink-relay
fi
install -d -o root -g root -m 0755 "$dir"
install -d -o root -g root -m 0700 "$conf"
if [ ! -e "$env_file" ]; then
    token=$(od -An -N8 -tu8 /dev/urandom | tr -d '[:space:]')
    while [ "$token" = 0 ]; do
        token=$(od -An -N8 -tu8 /dev/urandom | tr -d '[:space:]')
    done
    case "$token" in ''|*[!0-9]*) die 'Could not generate a decimal token.' ;; esac
    temp_env=$(mktemp "$conf/.relay.env.XXXXXX")
    printf 'CIVLINK_RELAY_TOKEN=%s\n' "$token" > "$temp_env"
    mv -f "$temp_env" "$env_file"
    unset token
fi
chown root:root "$env_file"
chmod 0600 "$env_file"

if [ ! -e "$cloud_file" ]; then
    admin=$(od -An -v -N32 -tx1 /dev/urandom | tr -d '[:space:]')
    while [ "$admin" = 0000000000000000000000000000000000000000000000000000000000000000 ]; do
        admin=$(od -An -v -N32 -tx1 /dev/urandom | tr -d '[:space:]')
    done
    case "$admin" in *[!0-9a-f]*) die 'Could not generate a cloud administrator credential.' ;; esac
    [ "${#admin}" = 64 ] || die 'Could not generate a cloud administrator credential.'
    temp_cloud=$(mktemp "$conf/.cloud.env.XXXXXX")
    printf 'CIVLINK_CLOUD_ADMIN=%s\n' "$admin" > "$temp_cloud"
    mv -f "$temp_cloud" "$cloud_file"
    unset admin
fi
chown root:root "$cloud_file"
chmod 0600 "$cloud_file"

# Stage replacements on the target filesystems, so each rename is atomic.
bin_stage=''
unit_stage=''
changed=0
was_active=0
if systemctl is-active --quiet "$service"; then was_active=1; fi
cleanup() {
    result=$?
    trap - EXIT HUP INT TERM
    set +e
    if [ "$result" -ne 0 ] && [ "$changed" = 1 ]; then
        printf '%s\n' "Startup failed. Restoring service files. Inspect: journalctl -u $service -n 80" >&2
        systemctl stop "$service"
        if [ "$action" = --upgrade ]; then
            if mv -f "$bin_stage/old" "$dir/civlink-relay" &&
                mv -f "$unit_stage/old" "$unit" && systemctl daemon-reload; then
                if [ "$was_active" = 1 ]; then systemctl start "$service"; fi
            else
                printf 'Rollback incomplete. Inspect %s and %s\n' "$bin_stage" "$unit_stage" >&2
                exit "$result"
            fi
        else
            systemctl disable "$service"
            rm -f "$unit" "$dir/civlink-relay"
            systemctl daemon-reload
        fi
    fi
    if [ -n "$bin_stage" ]; then rm -f "$bin_stage/old" "$bin_stage/new"; rmdir "$bin_stage"; fi
    if [ -n "$unit_stage" ]; then rm -f "$unit_stage/old" "$unit_stage/new"; rmdir "$unit_stage"; fi
    exit "$result"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
bin_stage=$(mktemp -d "$dir/.stage.XXXXXX")
unit_stage=$(mktemp -d "/etc/systemd/system/.civlink-relay.XXXXXX")
install -m 0755 civlink-relay "$bin_stage/new"
install -m 0644 "$service" "$unit_stage/new"
"$bin_stage/new" --version
if [ "$action" = --upgrade ]; then
    cp -p "$dir/civlink-relay" "$bin_stage/old"
    cp -p "$unit" "$unit_stage/old"
fi
changed=1
mv -f "$bin_stage/new" "$dir/civlink-relay"
mv -f "$unit_stage/new" "$unit"
systemctl daemon-reload
systemctl restart "$service"

ready() {
    systemctl is-active --quiet "$service" || return 1
    current=$(main_pid) || return 1
    [ "${current:-0}" != 0 ] || return 1
    for p in 34800 3478; do
        bound=$(sockets "$p") || return 1
        [ -n "$bound" ] && printf '%s\n' "$bound" | only_pid "$current" || return 1
    done
}
attempt=0
until ready; do
    attempt=$((attempt + 1))
    [ "$attempt" -lt 10 ] || die "Service did not bind UDP 34800 and 3478."
    sleep 1
done
if [ "$action" = install ]; then systemctl enable "$service"; fi
changed=0

printf 'Service ready. Permit inbound UDP 34800 (relay). Legacy STUN clients also need UDP 3478. CVLR v2 is plaintext, unencrypted.\n'
if command -v ufw >/dev/null; then
    printf 'UFW examples: sudo ufw allow 34800/udp; sudo ufw allow 3478/udp\n'
fi
if command -v firewall-cmd >/dev/null; then
    printf 'firewalld examples (use the active zone):\n'
    printf '  sudo firewall-cmd --permanent --add-port=34800/udp --add-port=3478/udp\n'
    printf '  sudo firewall-cmd --reload\n'
fi
printf 'Token file: %s\nView privately: sudo cat %s\n' "$env_file" "$env_file"
printf 'Cloud administrator credential (view privately): sudo cat %s\n' "$cloud_file"
