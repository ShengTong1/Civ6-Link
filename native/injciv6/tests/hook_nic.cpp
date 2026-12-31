// Exercise the detours with counted originals and real loopback sockets.
#include <winsock2.h>
#include <ws2tcpip.h>
#include "icv6_config.h"

static bool dns_down = false;
static int lookup(PCWSTR, PCWSTR service, const ADDRINFOW *hints, PADDRINFOW *out) {
    return dns_down ? WSAHOST_NOT_FOUND : GetAddrInfoW(L"127.0.0.1", service, hints, out);
}
static icv6::ConfigSource dns_config(icv6::Config &cfg, std::string &) {
    cfg = {};
    cfg.host_address = "test.invalid";
    cfg.enable_engine_patch = false;
    return icv6::CFG_JSON;
}
#define GetAddrInfoW lookup
#define load_config dns_config
#include "../src/fkhook.cpp"
#undef load_config
#undef GetAddrInfoW

#include <cstdio>
#include <cstdlib>
#include <thread>

static unsigned checks;
static unsigned raw_calls;

static void check(bool ok, const char *message) {
    ++checks;
    if (!ok) {
        fprintf(stderr, "FAIL: %s (WSA %d)\n", message, WSAGetLastError());
        exit(1);
    }
}

static int WINAPI raw_sendto(SOCKET, const char *, int, int, const sockaddr *, int) {
    ++raw_calls;
    return 1;
}
static int WINAPI raw_recvfrom(SOCKET, char *, int, int, sockaddr *, int *) {
    ++raw_calls;
    return 1;
}
static int WINAPI raw_send(SOCKET, const char *, int, int) {
    ++raw_calls;
    return 1;
}
static int WINAPI raw_recv(SOCKET, char *, int, int) {
    ++raw_calls;
    return 1;
}
static int WINAPI raw_wsasend(SOCKET, LPWSABUF, DWORD, LPDWORD, DWORD, LPWSAOVERLAPPED,
                              LPWSAOVERLAPPED_COMPLETION_ROUTINE) {
    ++raw_calls;
    return 0;
}
static int WINAPI raw_wsarecv(SOCKET, LPWSABUF, DWORD, LPDWORD, LPDWORD, LPWSAOVERLAPPED,
                              LPWSAOVERLAPPED_COMPLETION_ROUTINE) {
    ++raw_calls;
    return 0;
}

int main() {
    WSADATA wsa;
    check(WSAStartup(MAKEWORD(2, 2), &wsa) == 0, "Winsock startup");
    check(resolve_originals(), "resolve originals");
    o_sendto = raw_sendto;
    o_recvfrom = raw_recvfrom;
    o_send = raw_send;
    o_recv = raw_recv;
    o_wsasend = raw_wsasend;
    o_wsarecv = raw_wsarecv;
    o_wsasendto = [](SOCKET, LPWSABUF, DWORD, LPDWORD, DWORD, const sockaddr *, int,
                   LPWSAOVERLAPPED, LPWSAOVERLAPPED_COMPLETION_ROUTINE) -> int {
        ++raw_calls;
        return 0;
    };
    o_wsarecvfrom = [](SOCKET, LPWSABUF, DWORD, LPDWORD, LPDWORD, sockaddr *, LPINT,
                     LPWSAOVERLAPPED, LPWSAOVERLAPPED_COMPLETION_ROUTINE) -> int {
        ++raw_calls;
        return 0;
    };
    OverlayEngine engine(&g_io);
    g_engine = &engine;
    g_hooks_on = true;

    SOCKET s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    check(s != INVALID_SOCKET, "open game socket");
    sockaddr_in dst = {};
    dst.sin_family = AF_INET;
    dst.sin_addr.s_addr = htonl(INADDR_BROADCAST);
    dst.sin_port = htons(g_disc_base.load());
    const sockaddr *to = (sockaddr *)&dst;
    char discovery[] = {char(0x8d), char(0xe8), char(0xfc), char(0x70)};
    char buf[8] = {};
    WSABUF wsabuf = {sizeof(discovery), discovery};

    g_nic_failed = true;
    check(d_wsasendto(s, &wsabuf, 1, nullptr, 0, to, sizeof(dst), nullptr, nullptr) == SOCKET_ERROR,
          "discovery registration fails closed");
    check(rejected_socket(s), "rejection retained for receive and reload");
    g_nic_failed = false;
    check(d_sendto(s, discovery, sizeof(discovery), 0, to, sizeof(dst)) == SOCKET_ERROR, "sendto blocked");
    check(d_wsarecvfrom(s, &wsabuf, 1, nullptr, nullptr, nullptr, nullptr, nullptr, nullptr) == SOCKET_ERROR,
          "WSARecvFrom blocked");
    check(d_recvfrom(s, buf, sizeof(buf), 0, nullptr, nullptr) == SOCKET_ERROR, "recvfrom blocked");
    check(d_send(s, buf, sizeof(buf), 0) == SOCKET_ERROR && d_recv(s, buf, sizeof(buf), 0) == SOCKET_ERROR,
          "connected send and recv blocked");
    check(d_wsasend(s, &wsabuf, 1, nullptr, 0, nullptr, nullptr) == SOCKET_ERROR &&
          d_wsarecv(s, &wsabuf, 1, nullptr, nullptr, nullptr, nullptr) == SOCKET_ERROR,
          "connected overlapped APIs blocked");
    check(raw_calls == 0, "no raw traffic for rejected sockets");
    check(d_closesocket(s) == 0 && !rejected_socket(s), "close clears rejection");

    {
        EngineConfig cfg;
        cfg.mode = ICV6_MODE_VLAN_BROADCAST;
        cfg.bcast_v4 = {0xc00002ff};
        engine.set_config(cfg);
        static unsigned attempts, successes;
        o_sendto = [](SOCKET, const char *, int len, int, const sockaddr *, int) -> int {
            if (successes & (1u << attempts++)) return len;
            WSASetLastError(WSAEACCES);
            return SOCKET_ERROR;
        };
        SOCKET search = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
        check(register_socket(search, CHAN_LOBBY_CLIENT, 0) != nullptr, "register discovery test");
        auto probe = [&] { return d_sendto(search, discovery, sizeof(discovery), 0, to, sizeof(dst)); };
        check(probe() == 4 && attempts == 2 && !direct_warning().empty(), "all failed, consumed without raw fallback");
        successes = 1u << 3;
        check(probe() == 4 && attempts == 4 && direct_warning().empty(), "later successful target recovers");
        successes = 1u << 4;
        check(probe() == 4 && attempts == 6 && !direct_warning().empty(), "later failed target remains visible");
        channel_error(CHAN_LOBBY_HOST, "host warning");
        successes = ~0u;
        engine.tick(now_ms() + 300);
        check(attempts == 12 && direct_warning() == "host warning", "delayed success clears only search warning");
        clear_channel_error(CHAN_LOBBY_HOST);
        check(direct_warning().empty(), "delayed raw recovered");
        d_closesocket(search);
        o_sendto = raw_sendto;
        engine.set_config(EngineConfig{});
    }

    g_nic_pinned = true;
    for (int delta : {3, 4, 99}) {
        check(product_port(62900 + delta), "local discovery range");
        g_cloud = true;
        check(unsupported_cloud_port(62900 + delta) == (delta >= 4), "relay range");
        if (delta >= 4) {
            SOCKET probe = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
            sockaddr_in bound{};
            bound.sin_family = AF_INET;
            bound.sin_port = htons(62900 + delta);
            check(d_bind(probe, (sockaddr *)&bound, sizeof(bound)) == SOCKET_ERROR &&
                  WSAGetLastError() == WSAEOPNOTSUPP && rejected_socket(probe), "cloud bind explicitly denied");
            d_closesocket(probe);
        }
        g_cloud = false;
    }
    s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    check(!register_socket(s, CHAN_GAME, 62056) && !lookup_sock(s), "invalid pinned policy");
    d_closesocket(s);
    check(!register_socket(INVALID_SOCKET, CHAN_GAME, 62056) && rejected_socket(INVALID_SOCKET),
          "invalid handle cannot be configured");
    check(d_sendto(INVALID_SOCKET, buf, sizeof(buf), 0, to, sizeof(dst)) == SOCKET_ERROR, "invalid handle blocked");

    g_nic_pinned = false;
    s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    check(s != INVALID_SOCKET, "open socket for reload");
    MSPtr ms = register_socket(s, CHAN_LOBBY_CLIENT, 0);
    check(ms != nullptr, "register auto socket");
    g_io.deliver(ms->chan, Endpoint::v4(htonl(INADDR_LOOPBACK), 1), (uint8_t *)buf, sizeof(buf));
    check(!ms->q.empty(), "queue pre-reload data");
    ++g_nic_epoch;
    check(d_recvfrom(s, buf, sizeof(buf), 0, nullptr, nullptr) == SOCKET_ERROR, "retired queue inaccessible");
    check(d_sendto(s, buf, sizeof(buf), 0, to, sizeof(dst)) == SOCKET_ERROR, "retired socket cannot send");
    check(d_closesocket(s) == 0, "close retired socket");

    sockaddr_in addr4 = {};
    addr4.sin_family = AF_INET;
    addr4.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    sockaddr_in6 addr6 = {};
    addr6.sin6_family = AF_INET6;
    addr6.sin6_addr = in6addr_loopback;
    addr6.sin6_port = htons(1);
    DWORD index4 = 0, index6 = 0;
    check(GetBestInterfaceEx((sockaddr *)&addr4, &index4) == NO_ERROR && index4 &&
          GetBestInterfaceEx((sockaddr *)&addr6, &index6) == NO_ERROR && index6, "find loopback indices");
    g_resolved_nic.valid = g_resolved_nic.has_ipv4 = g_resolved_nic.has_ipv6 = true;
    g_resolved_nic.if_index4 = index4;
    g_resolved_nic.if_index6 = index6;
    g_resolved_nic.ipv4 = addr4.sin_addr.s_addr;
    memcpy(g_resolved_nic.ipv6, &addr6.sin6_addr, 16);
    g_nic_pinned = true;
    g_resolved_nic.ipv4 = inet_addr("192.168.1.42");
    g_resolved_nic.ipv4_prefix = 24;
    auto broadcasts = enumerate_broadcasts();
    check(broadcasts.size() == 1, "one directed broadcast");
    sockaddr_storage target{};
    Endpoint::v4(broadcasts.front(), 62900).to_sockaddr(&target);
    auto ip = reinterpret_cast<sockaddr_in *>(&target)->sin_addr;
    check(ip.s_addr == inet_addr("192.168.1.255"), "directed destination byte order");
    RecvMeta ingress{true, index4, 4};
    memcpy(ingress.local_dst, &ip, 4);
    check(MetaMatches(g_resolved_nic, 4, ingress), "directed ingress");
    g_resolved_nic.ipv4 = addr4.sin_addr.s_addr;
    g_role = ICV6_ROLE_CLIENT;
    for (int delta : {3, 4, 99}) {
        // Use an OS-assigned port so tests never occupy the game's actual ports.
        SOCKET probe = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
        check(o_bind(probe, (sockaddr *)&addr4, sizeof(addr4)) == 0, "allocate discovery test port");
        uint16_t port = local_port_of(probe);
        o_closesocket(probe);
        g_disc_base = port - delta;
        sockaddr_in bind_addr = addr4;
        bind_addr.sin_port = htons(port);
        s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
        check(d_bind(s, (sockaddr *)&bind_addr, sizeof(bind_addr)) == 0 && lookup_sock(s) &&
              lookup_sock(s)->kind == CHAN_LOBBY_CLIENT, "fixed client discovery source managed");
        d_closesocket(s);
    }
    g_disc_base = 62900;
    s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    check(s != INVALID_SOCKET, "open pinned discovery socket");
    ms = register_socket(s, CHAN_LOBBY_CLIENT, 0);
    check(ms && ms->s6 == INVALID_SOCKET, "IPv6 is lazy");
    Endpoint loop = Endpoint::from_sockaddr((sockaddr *)&addr6, sizeof(addr6));
    check(g_io.send_real(ms->chan, loop, (uint8_t *)buf, sizeof(buf)), "first IPv6 discovery send");
    const SOCKET v6 = ms->s6.load();
    check(v6 != INVALID_SOCKET, "first IPv6 discovery publishes the companion");
    DWORD pktinfo = 0;
    int size = sizeof(pktinfo);
    check(getsockopt(v6, IPPROTO_IPV6, IPV6_PKTINFO, (char *)&pktinfo, &size) == 0 && pktinfo != 0,
          "lazy companion enables IPv6 receive metadata");
    addr6.sin6_port = htons(local_port_of(v6));
    SOCKET peer = socket(AF_INET6, SOCK_DGRAM, IPPROTO_UDP);
    check(peer != INVALID_SOCKET, "open IPv6 loopback peer");
    check(::sendto(peer, buf, sizeof(buf), 0, (sockaddr *)&addr6, sizeof(addr6)) == sizeof(buf),
          "send IPv6 reply to lazy companion");
    fd_set readable;
    FD_ZERO(&readable);
    FD_SET(v6, &readable);
    TIMEVAL timeout = {1, 0};
    check(o_select(0, &readable, nullptr, nullptr, &timeout) == 1, "lazy IPv6 companion becomes readable");
    sockaddr_storage from;
    int fromlen = sizeof(from);
    RecvMeta meta;
    check(RecvWithPktInfo(v6, 6, (uint8_t *)buf, sizeof(buf), (sockaddr *)&from, &fromlen, meta) == sizeof(buf) &&
          MetaMatches(g_resolved_nic, 6, meta), "first IPv6 reply carries matching ingress metadata");
    o_closesocket(peer);
    check(d_closesocket(s) == 0, "close discovery and companion");

    g_resolved_nic.has_ipv4 = false;
    SOCKET occupied = create_companion_v6(0, false);
    check(occupied != INVALID_SOCKET, "reserve IPv6 port");
    s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    check(!register_socket(s, CHAN_LOBBY_HOST, local_port_of(occupied)) && !lookup_sock(s) &&
          !g_lobby_error.empty() && g_reg_count == 0, "busy companion fails before publication");
    d_closesocket(s);
    o_closesocket(occupied);
    for (int i = 0; i < 3; ++i) {
        s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
        ms = register_socket(s, CHAN_GAME, 0);
        check(ms && ms->s6 != INVALID_SOCKET, "IPv6-only companion");
        EngineSnapshot snapshot;
        engine.snapshot(snapshot, now_ms());
        check(snapshot.game_open, "direct session open");
        engine.set_config(engine.config());
        check(engine.on_game_send(ms->chan, loop, (uint8_t *)buf, sizeof(buf), now_ms()) == SR_DROPPED,
              "config refresh preserves companion ownership");
        std::thread ticks([&] { for (int j = 0; j < 500; ++j) engine.tick(now_ms()); });
        check(d_closesocket(s) == 0, "concurrent close");
        ticks.join();
        engine.snapshot(snapshot, now_ms());
        check(!snapshot.game_open && !lookup_sock(s), "direct owner retired");
    }
    g_resolved_nic.has_ipv4 = true;

    g_resolved_nic.has_ipv6 = false;
    s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    ms = register_socket(s, CHAN_LOBBY_CLIENT, 0);
    check(ms && !g_io.send_real(ms->chan, loop, (uint8_t *)buf, sizeof(buf)) && ms->s6 == INVALID_SOCKET,
          "IPv6 setup failure leaves no published socket");
    check(d_closesocket(s) == 0, "close IPv4-only discovery");
    check(raw_calls == 0, "no raw traffic under fixed policy");
    HANDLE stalled = CreateEventW(nullptr, TRUE, FALSE, nullptr);
    check(stalled != nullptr, "create stalled runtime fixture");
    icv6_set_runtime_thread(stalled);
    check(!icv6_request_stop_and_wait(0) && g_rt_thread.load() == stalled, "timeout retains runtime handle");
    check(SetEvent(stalled) && icv6_request_stop_and_wait(100) && !g_rt_thread.load(), "retry joins runtime once");

    /* ---- completion callbacks queued with QueueUserAPC outlive the detour ---- */
    {
        static int fired;
        static DWORD fired_bytes, fired_flags;
        static LPWSAOVERLAPPED fired_ov;
        fired = 0;
        auto cb = [](DWORD, DWORD bytes, LPWSAOVERLAPPED ov, DWORD flags) {
            fired_bytes = bytes;
            fired_ov = ov;
            fired_flags = flags;
            ++fired;
        };
        OVERLAPPED ov = {};
        ov.hEvent = CreateEventW(nullptr, TRUE, FALSE, nullptr);
        check(ov.hEvent != nullptr, "create overlapped event");
        const long before = g_apc_refs.load();
        complete_overlapped(&ov, cb, 77, 0x11);
        check(fired == 0, "APC is queued, not run inline");
        check(g_apc_refs.load() == before + 1, "queued callback counts as pending async work");
        check(ov.Internal == 0 && ov.InternalHigh == 77 && WaitForSingleObject(ov.hEvent, 0) == WAIT_OBJECT_0,
              "overlapped fields and event published before the callback runs");
        /* A non-alertable wait must not deliver the APC. */
        check(SleepEx(20, FALSE) == 0 && fired == 0, "non-alertable wait leaves callback queued");
        SleepEx(0, TRUE);
        check(fired == 1 && fired_bytes == 77 && fired_flags == 0x11 && fired_ov == &ov,
              "alertable wait runs the queued callback");
        check(g_apc_refs.load() == before, "completed callback releases its reference");
        CloseHandle(ov.hEvent);
        /* The WSARecvFrom detour path queues one callback for an overlapped receive. */
        SOCKET qs = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
        check(qs != INVALID_SOCKET, "open overlapped test socket");
        MSPtr qms = register_socket(qs, CHAN_LOBBY_CLIENT, 0);
        check(qms != nullptr, "register overlapped test socket");
        g_io.deliver(qms->chan, Endpoint::v4(0x7F000001, 1), (const uint8_t *)"abcd", 4);
        fired = 0;
        OVERLAPPED rov = {};
        rov.hEvent = CreateEventW(nullptr, TRUE, FALSE, nullptr);
        WSABUF rb = {4, buf};
        DWORD rn = 0;
        check(d_wsarecvfrom(qs, &rb, 1, &rn, nullptr, nullptr, nullptr, &rov, cb) == 0 && rn == 4,
              "overlapped receive completes inline");
        check(fired == 0 && g_apc_refs.load() == before + 1, "overlapped receive queues its callback");
        SleepEx(0, TRUE);
        check(fired == 1 && fired_bytes == 4 && fired_ov == &rov && g_apc_refs.load() == before,
              "overlapped receive callback runs and releases");
        CloseHandle(rov.hEvent);
        check(d_closesocket(qs) == 0, "close overlapped test socket");
    }

    /* ---- cloud warning is a recoverable per-channel state, cleared on recovery ---- */
    {
        g_cloud = true;
        /* A bridge warning must survive search failures and recovery. */
        clear_channel_error(CHAN_GAME);
        clear_channel_error(CHAN_LOBBY_HOST);
        clear_channel_error(CHAN_LOBBY_CLIENT);
        channel_error(CHAN_GAME, "game send failed");
        check(g_game_error == "game send failed" && g_lobby_error.empty() && g_cloud_error.empty(),
              "game warning stored in the game slot");
        channel_error(CHAN_LOBBY_HOST, "lobby send failed");
        check(g_lobby_error == "lobby send failed" && g_game_error == "game send failed", "host lobby slot separate");
        channel_error(CHAN_LOBBY_CLIENT, "search send failed");
        check(g_search_error == "search send failed" && g_lobby_error == "lobby send failed", "search slot separate");
        g_cloud_error = "bridge failed";
        clear_channel_error(CHAN_LOBBY_CLIENT);
        check(cloud_warning_text() == "bridge failed" && g_search_error.empty(), "search recovery preserves bridge");
        channel_error(CHAN_LOBBY_CLIENT, "search send failed");
        check(cloud_warning_text() == "bridge failed", "search failure preserves bridge");
        g_cloud_error.clear();
        check(cloud_warning_text() == "game send failed", "bridge recovery preserves game");
        clear_channel_error(CHAN_LOBBY_HOST);
        check(g_lobby_error.empty() && g_game_error == "game send failed" && g_search_error == "search send failed",
              "clear is per kind");
        clear_channel_error(CHAN_GAME);
        clear_channel_error(CHAN_LOBBY_CLIENT);
        check(cloud_warning_text().empty(), "all warnings cleared");
        g_cloud = false;
    }

    /* ---- P1-3: a cloud host/guest discovery-port bind rejection is published ---- */
    {
        g_cloud = true;
        g_disc_base = 62900;
        sockaddr_in bind_addr{};
        bind_addr.sin_family = AF_INET;
        bind_addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
        bind_addr.sin_port = htons(62904); /* +4 beyond the four discovery channels */
        g_role = ICV6_ROLE_HOST;
        clear_channel_error(CHAN_GAME);
        clear_channel_error(CHAN_LOBBY_HOST);
        clear_channel_error(CHAN_LOBBY_CLIENT);
        SOCKET probe = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
        check(d_bind(probe, (sockaddr *)&bind_addr, sizeof(bind_addr)) == SOCKET_ERROR &&
              WSAGetLastError() == WSAEOPNOTSUPP, "host cloud 62904 bind rejected");
        check(!g_lobby_error.empty(), "host lobby warning recorded");
        check(!cloud_warning_text().empty(), "host bind rejection published to IPC");
        d_closesocket(probe);
        g_role = ICV6_ROLE_CLIENT;
        clear_channel_error(CHAN_LOBBY_HOST);
        clear_channel_error(CHAN_LOBBY_CLIENT);
        SOCKET probe2 = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
        check(d_bind(probe2, (sockaddr *)&bind_addr, sizeof(bind_addr)) == SOCKET_ERROR &&
              WSAGetLastError() == WSAEOPNOTSUPP, "guest cloud 62904 bind rejected");
        check(!g_search_error.empty() && g_cloud_error.empty(), "guest search warning recorded");
        check(!cloud_warning_text().empty(), "guest bind rejection published to IPC");
        d_closesocket(probe2);
        clear_channel_error(CHAN_LOBBY_CLIENT);
        /* A cloud game-send failure and the per-channel recovery rules. */
        channel_error(CHAN_GAME, "game send failed");
        channel_error(CHAN_LOBBY_HOST, "host lobby failed");
        check(cloud_warning_text().find("game send failed") != std::string::npos,
              "cloud warning aggregates the game failure");
        clear_channel_error(CHAN_GAME);
        check(cloud_warning_text().find("host lobby failed") != std::string::npos,
              "recovering the game keeps the host lobby warning");
        clear_channel_error(CHAN_LOBBY_HOST);
        check(cloud_warning_text().empty(), "all cloud warnings cleared");
        g_cloud = false;
    }

    /* ---- P1-2: manual host without a reachable endpoint must not fan out ---- */
    {
        const bool saved_pinned = g_nic_pinned; /* earlier blocks pinned the loopback NIC */
        g_nic_pinned = false;                   /* this block exercises the auto-NIC send path */
        EngineConfig cfg;
        cfg.role = ICV6_ROLE_CLIENT;
        cfg.mode = ICV6_MODE_AUTO;
        cfg.fanout = true;
        cfg.manual_host = true; /* host_address configured, resolution produced no endpoint */
        cfg.bcast_v4 = {0xc00002ff};
        cfg.host_eps = {};
        engine.set_config(cfg);
        static unsigned manual_attempts;
        manual_attempts = 0;
        o_sendto = [](SOCKET, const char *, int, int, const sockaddr *, int) -> int {
            ++manual_attempts;
            return 1;
        };
        SOCKET search = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
        check(register_socket(search, CHAN_LOBBY_CLIENT, 0) != nullptr, "register manual discovery test");
        clear_channel_error(CHAN_LOBBY_CLIENT);
        sockaddr_in bcast{};
        bcast.sin_family = AF_INET;
        bcast.sin_addr.s_addr = htonl(INADDR_BROADCAST);
        bcast.sin_port = htons(g_disc_base.load());
        check(d_sendto(search, discovery, sizeof(discovery), 0, (sockaddr *)&bcast, sizeof(bcast)) == sizeof(discovery),
              "manual unresolved discovery consumed, no raw fallback");
        check(manual_attempts == 0, "manual unresolved host sends no directed/limited broadcast");
        check(!direct_warning().empty(), "manual unresolved host reports an error");
        /* Switch to an explicit IPv4 target: the old queued raw copies (if any)
         * are retired, so no 4-byte packet reaches the old broadcast later. */
        cfg.host_eps = {Endpoint::v4(inet_addr("192.168.1.9"), cfg.host_port)};
        engine.set_config(cfg);
        engine.tick(now_ms() + 300);
        check(manual_attempts == 0, "no stale 4-byte packet to old broadcast after target switch");
        /* Recovery: once the target resolves again, the discovery request goes
         * to the resolved host (not to the broadcast) and the unresolved
         * warning is cleared. */
        clear_channel_error(CHAN_LOBBY_CLIENT);
        static unsigned resolved_sends;
        resolved_sends = 0;
        o_sendto = [](SOCKET, const char *, int len, int, const sockaddr *, int) -> int {
            ++resolved_sends;
            return len;
        };
        sockaddr_in bcast2{};
        bcast2.sin_family = AF_INET;
        bcast2.sin_addr.s_addr = htonl(INADDR_BROADCAST);
        bcast2.sin_port = htons(g_disc_base.load());
        const int send_rc = d_sendto(search, discovery, sizeof(discovery), 0, (sockaddr *)&bcast2, sizeof(bcast2));
        check(send_rc == sizeof(discovery) && resolved_sends >= 1, "resolved target sends the discovery request");
        engine.tick(now_ms() + 400);
        check(direct_warning().empty(), "resolved manual host clears the unresolved warning");
        d_closesocket(search);
        o_sendto = raw_sendto;
        engine.set_config(EngineConfig{});
        clear_channel_error(CHAN_LOBBY_CLIENT);
        g_nic_pinned = saved_pinned;
    }

    {
        RelayTransport relay;
        g_relay = &relay;
        g_nic_pinned = false;
        g_nic_failed = false;
        check(ipc_open(GetCurrentProcessId()), "open DNS status mapping");
        auto verify = [](bool failed) {
            publish_ipc();
            ipc_write([&](ICV6State *state) {
                check(state->dll_state == ICV6_DLL_READY, "DNS warning keeps polling active");
                check(bool(state->flags & ICV6_FLAG_RESOLVE_FAILED) == failed, "DNS flag follows lookup");
                check(bool(state->last_error_msg[0]) == failed, "DNS text follows lookup");
            });
        };
        dns_down = true;
        reload_config(false);
        g_io.report_channel_error(CHAN_LOBBY_CLIENT, "unresolved manual target");
        verify(true);
        dns_down = false;
        re_resolve_host();
        verify(false);
        const auto hosts = engine.config().host_eps;
        dns_down = true;
        re_resolve_host();
        check(!hosts.empty() && engine.config().host_eps == hosts, "keep last good host");
        verify(true);
        channel_error(CHAN_LOBBY_HOST, "independent lobby failure");
        dns_down = false;
        re_resolve_host();
        check(direct_warning() == "independent lobby failure", "DNS recovery preserves lobby failure");
        clear_channel_error(CHAN_LOBBY_HOST);
        verify(false);
        ipc_close();
        g_relay = nullptr;
    }
    WSACleanup();
    printf("Hook NIC regression passed (%u checks)\n", checks);
}
