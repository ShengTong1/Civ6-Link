#!/bin/bash
# Run on the dedicated Ubuntu x86_64 hub as root. Use an already verified distribution directory.
set -euo pipefail
umask 077
dir=/usr/local/lib/civlink-hub
unit=/etc/systemd/system/civlink-hub.service
test "$(id -u)" = 0
test ! -e "$dir" && test ! -e "$unit" || { echo "Already installed, refusing to replace"; exit 1; }
test -x ./easytier-core && test -x ./easytier-cli
echo 'f49cfa5474989eddae1bff258846437fc9cee2b5d0ea5dbe0343e63c36aa9366  easytier-core' | sha256sum -c -
echo '04c8b19a8c3058b09d6abbf2b4fdc08f8b17ad75e2b8b256a4e8d9df7bbee6b6  easytier-cli' | sha256sum -c -
if ss -H -uln 'sport = :34837' | grep -q . || ss -H -tln 'sport = :34838' | grep -q .; then echo 'Hub ports in use'; exit 1; fi
install -d -m 0755 "$dir"
install -m 0755 easytier-core easytier-cli "$dir"
printf 'ET_NETWORK_SECRET=%s\n' "$(openssl rand -hex 32)" > "$dir/network.env"
cat > "$dir/room" <<'ROOM'
#!/bin/bash
set -euo pipefail
cd /usr/local/lib/civlink-hub
exec 9>room.lock
flock -w 10 9
case "${1:-}" in
 invite)
    ./easytier-cli -p 127.0.0.1:34838 -o json credential generate --ttl 43200 --reusable true --credential-id 441d8816-2851-4d28-bd39-22610e8a76b4
    ;;
 close)
    # Drop all ephemeral room credentials and established sessions.
    systemctl restart civlink-hub.service
    echo CLOSED
    ;;
 *) echo 'room invite|close' >&2;exit 2 ;;
esac
ROOM
chmod 0700 "$dir/room"
cat > "$unit" <<'SERVICE'
[Unit]
Description=CivLink private game network (EasyTier)
Wants=network-online.target
After=network-online.target

[Service]
Type=simple
DynamicUser=yes
WorkingDirectory=/usr/local/lib/civlink-hub
EnvironmentFile=/usr/local/lib/civlink-hub/network.env
ExecStart=/usr/local/lib/civlink-hub/easytier-core --network-name CivLink2 --private-mode true --secure-mode true --disable-ipv6 true --disable-upnp true --disable-p2p true --disable-udp-hole-punching true --disable-tcp-hole-punching true --disable-sym-hole-punching true --stun-servers --manual-routes --disable-quic-input true --disable-kcp-input true --accept-dns false --console-log-level error --file-log-level off --hostname CL-Hub --no-tun true --listeners quic://0.0.0.0:34837 --relay-network-whitelist CivLink2 --rpc-portal 127.0.0.1:34838 --rpc-portal-whitelist 127.0.0.1/32
StandardOutput=null
StandardError=null
Restart=on-failure
RestartSec=4
NoNewPrivileges=yes
PrivateDevices=yes
PrivateTmp=yes
ProtectSystem=strict
ProtectHome=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictSUIDSGID=yes
CapabilityBoundingSet=
RestrictAddressFamilies=AF_INET AF_INET6 AF_NETLINK AF_UNIX
MemoryMax=250M
TasksMax=64
LimitNOFILE=2048

[Install]
WantedBy=multi-user.target
SERVICE
chmod 0644 "$unit"
systemctl daemon-reload
systemctl start civlink-hub
sleep 2
systemctl is-active --quiet civlink-hub
"$dir/easytier-cli" -p 127.0.0.1:34838 -o json peer >/dev/null
systemctl enable civlink-hub
echo READY