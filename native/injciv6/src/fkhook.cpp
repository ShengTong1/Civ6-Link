/*
 * injciv6 v2 - Winsock hook layer + runtime (threads, config, IPC).
 *
 * Managed sockets: IPv4 UDP sockets that Civilization VI uses for
 *   - the game session (bound to game_port, default 62056)          CHAN_GAME
 *   - hosting room discovery (bound to 62900..62999)                CHAN_LOBBY_HOST
 *   - searching rooms (unbound socket broadcasting 8D E8 FC 70)     CHAN_LOBBY_CLIENT
 * Every other socket (TCP, DNS, Steam, EOS, ...) is passed straight through.
 *
 * For a managed socket the real receive path is owned by the worker thread
 * (it polls the game's IPv4 socket plus an IPv6-only companion socket bound
 * to the same port), feeds datagrams into the overlay engine and the engine
 * queues what the game should see. recvfrom/WSARecvFrom/select/WSAPoll/
 * ioctlsocket(FIONREAD) on a managed socket are served from that queue.
 */
#include <winsock2.h>
#include <ws2tcpip.h>
#include <iphlpapi.h>
#include <windows.h>
#include <ntsecapi.h>

#include "MinHook.h"
#include "enginepatch.h"
#include "fkhook.h"
#include "icv6_config.h"
#include "icv6_ipc.h"
#include "icv6_log.h"
#include "icv6_util.h"
#include "nic_policy.h"
#include "overlay_engine.h"
#include "platform.h"
#include "relay_transport.h"

#include <algorithm>
#include <atomic>
#include <deque>
#include <memory>
#include <stddef.h>
#include <unordered_map>
#include <unordered_set>
#include <vector>

using namespace icv6;

#ifndef SIO_UDP_CONNRESET
#define SIO_UDP_CONNRESET _WSAIOW(IOC_VENDOR, 12)
#endif

#define ICV6_DLL_VERSION ((0u << 16) | (4u << 8) | 2u)

/* ======================= original function pointers ======================= */

typedef int(WINAPI *bind_fn)(SOCKET, const sockaddr *, int);
typedef int(WINAPI *sendto_fn)(SOCKET, const char *, int, int, const sockaddr *, int);
typedef int(WINAPI *recvfrom_fn)(SOCKET, char *, int, int, sockaddr *, int *);
typedef int(WINAPI *wsasendto_fn)(SOCKET, LPWSABUF, DWORD, LPDWORD, DWORD, const sockaddr *, int, LPWSAOVERLAPPED,
                                  LPWSAOVERLAPPED_COMPLETION_ROUTINE);
typedef int(WINAPI *wsarecvfrom_fn)(SOCKET, LPWSABUF, DWORD, LPDWORD, LPDWORD, sockaddr *, LPINT, LPWSAOVERLAPPED,
                                    LPWSAOVERLAPPED_COMPLETION_ROUTINE);
typedef int(WINAPI *select_fn)(int, fd_set *, fd_set *, fd_set *, const TIMEVAL *);
typedef int(WINAPI *wsapoll_fn)(LPWSAPOLLFD, ULONG, INT);
typedef int(WINAPI *ioctlsocket_fn)(SOCKET, long, u_long *);
typedef int(WINAPI *closesocket_fn)(SOCKET);

static decltype(&::send) o_send = nullptr;
static decltype(&::recv) o_recv = nullptr;
static decltype(&::WSASend) o_wsasend = nullptr;
static decltype(&::WSARecv) o_wsarecv = nullptr;
static bind_fn o_bind = NULL;
static sendto_fn o_sendto = NULL;
static recvfrom_fn o_recvfrom = NULL;
static wsasendto_fn o_wsasendto = NULL;
static wsarecvfrom_fn o_wsarecvfrom = NULL;
static select_fn o_select = NULL;
static wsapoll_fn o_wsapoll = NULL;
static ioctlsocket_fn o_ioctlsocket = NULL;
static closesocket_fn o_closesocket = NULL;

/* ======================= global state ======================= */

static std::atomic<bool> g_hooks_on{false};
static std::atomic<bool> g_stop{false};
static std::atomic<bool> g_running{false};
static std::atomic<long> g_inflight{0};
static std::atomic<bool> g_force_reload{false};
static std::atomic<bool> g_ipc_dirty{false};
static std::atomic<HANDLE> g_rt_thread{NULL};
static bool g_mh_initialized = false;
static HANDLE g_wake = NULL;

struct Datagram {
    Endpoint from;
    std::vector<uint8_t> data;
};

struct ManagedSocket {
    SOCKET s = INVALID_SOCKET;
    std::atomic<SOCKET> s6{INVALID_SOCKET};
    uint64_t nic_epoch = 0;
    int chan = 0;
    ChanKind kind = CHAN_GAME;
    uint16_t port = 0;
    CritSec qcs;
    std::deque<Datagram> q;
    HANDLE ev = NULL; /* manual reset, signaled while q not empty or closed */
    std::atomic<bool> closed{false};
    ManagedSocket() { ev = CreateEventW(NULL, TRUE, FALSE, NULL); }
    ~ManagedSocket() {
        if (ev) CloseHandle(ev);
    }
};
typedef std::shared_ptr<ManagedSocket> MSPtr;

static SRWLOCK g_reg_lock = SRWLOCK_INIT;
static std::unordered_map<SOCKET, MSPtr> g_by_sock;
static std::unordered_set<SOCKET> g_rejected;
static std::unordered_map<int, MSPtr> g_by_chan;
static std::atomic<int> g_reg_count{0};
static int g_next_chan = 1;
static CritSec g_poll_cs; /* held by the worker while it touches real sockets */

static SRWLOCK g_nb_lock = SRWLOCK_INIT;
static std::unordered_map<SOCKET, bool> g_nonblock;
static std::atomic<int> g_nb_count{0};

static OverlayEngine *g_engine = NULL;
static std::atomic<bool> g_cloud{false};
// Owned by the runtime, so pipe shutdown never runs under the DLL loader lock.
static RelayTransport *g_relay = nullptr;
static SRWLOCK g_relay_dispatch_lock = SRWLOCK_INIT;
static RelayConfig g_active_relay;
static int g_active_relay_role = 0;
static uint64_t g_relay_generation = 0;
static bool g_relay_started = false;
static uint16_t g_active_relay_disc_base = 0;
static std::atomic<int> g_cloud_state{ICV6_DLL_INIT};
enum RelayWait { RELAY_WAIT_NONE = 0, RELAY_WAIT_READY, RELAY_WAIT_FAILED };
static std::atomic<int> g_relay_wait{RELAY_WAIT_NONE}; /* changed under g_relay_dispatch_lock */
static uint64_t g_relay_wait_since = 0;                /* when the Ready wait started */
/* The relay transport gives the broker kFrameMs (5 s) to complete the pipe
 * handshake; Ready over the ready pipe then arrives promptly. */
static const uint64_t kRelayReadyTimeoutMs = 6000;

/* config / status (g_cfg_cs) */
static CritSec g_cfg_cs;
static CritSec g_channel_cs; // serialize open and close outside registry and policy locks
/* Per-channel failures guarded by g_cfg_cs: the game channel, the host lobby
 * channel, the searching/other lobby sockets and cloud relay send errors. Each
 * belongs to the channel that raised it, is cleared when that kind is
 * (re)opened successfully or when it sends successfully again, and is a
 * recoverable warning: it never turns the DLL state into ERROR. */
static std::string g_game_error, g_lobby_error, g_search_error, g_cloud_error;
static std::string g_resolve_warning;
// Opening another socket does not prove a failed send has recovered.
static std::string g_send_errors[CHAN_LOBBY_CLIENT + 1];

static std::string direct_warning() {
    CsGuard policy(g_cfg_cs);
    if (!g_resolve_warning.empty()) return g_resolve_warning;
    for (const auto kind : {CHAN_GAME, CHAN_LOBBY_HOST, CHAN_LOBBY_CLIENT}) {
        if (!g_send_errors[kind].empty()) return g_send_errors[kind];
    }
    if (!g_game_error.empty()) return g_game_error;
    return g_lobby_error.empty() ? g_search_error : g_lobby_error;
}

/* Completion callbacks queued with QueueUserAPC by a detour. The context and
 * the callback outlive the detour, so every queued callback is counted in
 * g_apc_refs and, inside the DLL, also holds a loader reference until it has
 * run. Unload waits for the count to reach zero and refuses while non-zero. */
static std::atomic<long> g_apc_refs{0};
static HMODULE g_module = NULL; /* this DLL, resolved once by the runtime thread */

/* Records the last failure of one channel kind and publishes it without
 * touching terminal state. */
static void channel_error(ChanKind kind, const char *message) {
    CsGuard policy(g_cfg_cs);
    if (kind == CHAN_GAME) g_game_error = message;
    else if (kind == CHAN_LOBBY_HOST) g_lobby_error = message;
    else g_search_error = message;
    g_ipc_dirty = true;
}
static void clear_channel_error(ChanKind kind) {
    CsGuard policy(g_cfg_cs);
    if (kind == CHAN_GAME) g_game_error.clear();
    else if (kind == CHAN_LOBBY_HOST) g_lobby_error.clear();
    else g_search_error.clear();
    g_ipc_dirty = true;
}
/* Aggregates the recoverable warnings that must reach the desktop in cloud
 * mode. Cloud mode carries every channel over the relay pipe, so the relay
 * warning (g_cloud_error), a game send failure (g_game_error), a host lobby
 * bind/send failure (g_lobby_error) and a guest search failure (g_search_error)
 * are all published. Each slot is cleared independently when its own channel
 * recovers, so one channel's success never hides another channel's failure. */
static std::string cloud_warning_text() {
    CsGuard policy(g_cfg_cs);
    if (!g_cloud_error.empty()) return g_cloud_error;
    if (!g_game_error.empty()) return g_game_error;
    if (!g_lobby_error.empty()) return g_lobby_error;
    return g_search_error;
}
static Config g_cfg;
static EngineConfig g_ecfg;
static std::string g_last_error; /* terminal failures only: never a waiting note */
static uint32_t g_reload_count = 0;
static bool g_config_error = false;
static bool g_resolve_failed = false;
static bool g_host_is_name = false;
static bool g_patch_enabled = false;
static std::atomic<int> g_role{ICV6_ROLE_CLIENT};
static std::atomic<uint16_t> g_game_port{62056};
static std::atomic<uint16_t> g_disc_base{62900};
static std::atomic<uint32_t> g_patch_status{0};
static std::atomic<int> g_last_wsa{0};
static std::atomic<uint64_t> g_unmanaged_drops{0};
static int g_game_kind = ICV6_GAME_UNKNOWN;
static std::wstring g_log_path;

/* NIC policy (guarded by g_cfg_cs). g_nic_pinned is true only when a pinned
 * policy resolved successfully; g_nic_failed is true when a pinned policy was
 * requested but could not be resolved (managed channels must stop, no fallback). */
static NICPolicy g_nic_policy;
static ResolvedNIC g_resolved_nic;
static bool g_nic_pinned = false;
static bool g_nic_failed = false;
static uint64_t g_nic_epoch = 0;
static std::string g_nic_error;
static std::atomic<uint64_t> g_nic_drops{0};    /* datagrams dropped by ingress/dest filter */
static std::atomic<uint64_t> g_nic_send_fail{0}; /* pinned send failures */
static std::atomic<uint64_t> g_nic_no_meta{0};   /* datagrams dropped for missing pktinfo */

struct InflightGuard {
    InflightGuard() { g_inflight.fetch_add(1, std::memory_order_acq_rel); }
    ~InflightGuard() { g_inflight.fetch_sub(1, std::memory_order_acq_rel); }
};

/* ======================= small helpers ======================= */

static MSPtr lookup_sock(SOCKET s) {
    if (g_reg_count.load(std::memory_order_acquire) == 0) return MSPtr();
    SrwShared g(&g_reg_lock);
    auto it = g_by_sock.find(s);
    return it == g_by_sock.end() ? MSPtr() : it->second;
}

static MSPtr lookup_chan(int chan) {
    SrwShared g(&g_reg_lock);
    auto it = g_by_chan.find(chan);
    return it == g_by_chan.end() ? MSPtr() : it->second;
}

static bool is_nonblocking(SOCKET s) {
    if (g_nb_count.load(std::memory_order_acquire) == 0) return false;
    SrwShared g(&g_nb_lock);
    auto it = g_nonblock.find(s);
    return it != g_nonblock.end() && it->second;
}

static bool is_udp(SOCKET s) {
    int t = 0;
    int l = sizeof(t);
    return getsockopt(s, SOL_SOCKET, SO_TYPE, (char *)&t, &l) == 0 && t == SOCK_DGRAM;
}

static void disable_connreset(SOCKET s) {
    BOOL off = FALSE;
    DWORD ret = 0;
    WSAIoctl(s, SIO_UDP_CONNRESET, &off, sizeof(off), NULL, 0, &ret, NULL, NULL);
}

/* ---- NIC policy helpers ---- */

/* Snapshot the pinned state (thread-safe). Returns true when pinned is active. */
static bool nic_pinned_active(ResolvedNIC &out) {
    CsGuard g(g_cfg_cs);
    if (g_nic_pinned) {
        out = g_resolved_nic;
        return true;
    }
    return false;
}

/* Call under g_cfg_cs. A policy change retires sockets and their queued
 * datagrams. The game must reopen them before they can use the new policy. */
static bool channel_blocked(const ManagedSocket &ms) {
    return g_nic_failed || ms.closed || ms.nic_epoch != g_nic_epoch;
}

static int nic_error(int code = WSAENETUNREACH) {
    g_last_wsa = code;
    g_nic_send_fail.fetch_add(1);
    WSASetLastError(code);
    return SOCKET_ERROR;
}

static int nic_send(const ManagedSocket &ms, SOCKET s, int family, const sockaddr *to, int tolen,
                    const uint8_t *data, int len) {
    CsGuard g(g_cfg_cs);
    if (channel_blocked(ms)) return nic_error();
    if (s == INVALID_SOCKET) return nic_error(WSAENOTSOCK);
    if (!g_nic_pinned) return o_sendto(s, (const char *)data, len, 0, to, tolen);
    int r = SendPinned(s, family, g_resolved_nic, to, tolen, data, len);
    if (r == SOCKET_ERROR) return nic_error(WSAGetLastError());
    return r;
}

static uint16_t local_port_of(SOCKET s) {
    sockaddr_storage ss;
    int l = sizeof(ss);
    if (getsockname(s, (sockaddr *)&ss, &l) != 0) return 0;
    return Endpoint::from_sockaddr((sockaddr *)&ss, l).port;
}

/* Binds an unbound IPv4 socket to 0.0.0.0:0 so that the worker can receive on it. */
static uint16_t ensure_bound(SOCKET s) {
    uint16_t p = local_port_of(s);
    if (p) return p;
    sockaddr_in any;
    memset(&any, 0, sizeof(any));
    any.sin_family = AF_INET;
    if (o_bind(s, (sockaddr *)&any, sizeof(any)) != 0) return 0;
    return local_port_of(s);
}

/* Reports whether the adapter has a usable (DAD-ready) IPv4 address. A pure
 * IPv6 adapter is served by the IPv6 companion only, so its IPv4 game socket
 * must not be rejected. */
static bool nic_has_ipv4(const ResolvedNIC &nic) { return nic.valid && nic.has_ipv4 && nic.if_index4 != 0; }

static SOCKET create_companion_v6(uint16_t port, bool allow_any_port) {
    SOCKET s6 = socket(AF_INET6, SOCK_DGRAM, IPPROTO_UDP);
    if (s6 == INVALID_SOCKET) return INVALID_SOCKET;
    DWORD on = 1;
    if (setsockopt(s6, IPPROTO_IPV6, IPV6_V6ONLY, (const char *)&on, sizeof(on)) != 0) {
        ErrorPreserver error;
        o_closesocket(s6);
        return INVALID_SOCKET;
    }
    sockaddr_in6 a;
    memset(&a, 0, sizeof(a));
    a.sin6_family = AF_INET6;
    a.sin6_addr = in6addr_any;
    a.sin6_port = htons(port);
    if (o_bind(s6, (sockaddr *)&a, sizeof(a)) != 0) {
        if (!allow_any_port || port == 0) {
            ErrorPreserver error;
            o_closesocket(s6);
            return INVALID_SOCKET;
        }
        a.sin6_port = 0;
        if (o_bind(s6, (sockaddr *)&a, sizeof(a)) != 0) {
            ErrorPreserver error;
            o_closesocket(s6);
            return INVALID_SOCKET;
        }
    }
    u_long nb = 1;
    if (o_ioctlsocket(s6, FIONBIO, &nb) != 0) {
        ErrorPreserver error;
        o_closesocket(s6);
        return INVALID_SOCKET;
    }
    disable_connreset(s6);
    // Both the initial and lazy paths publish only fully configured sockets.
    if (g_nic_pinned) {
        std::string err;
        if (!ConfigureManagedSocket(s6, 6, g_resolved_nic, err)) {
            LOGE("hook: configure IPv6 companion for pinned NIC failed: %s", err.c_str());
            o_closesocket(s6);
            nic_error();
            return INVALID_SOCKET;
        }
    }
    return s6;
}

static uint64_t secure_rand64() {
    uint64_t v = 0;
    if (!RtlGenRandom(&v, sizeof(v))) {
        LARGE_INTEGER q;
        QueryPerformanceCounter(&q);
        v = (uint64_t)q.QuadPart ^ ((uint64_t)GetCurrentProcessId() << 32) ^ GetTickCount64();
        v ^= v >> 33;
        v *= 0xff51afd7ed558ccdULL;
        v ^= v >> 33;
    }
    return v;
}

/* ======================= engine IO ======================= */

class HookIO : public EngineIO {
public:
    bool send_real(int chan, const Endpoint &to, const uint8_t *data, int len) override {
        MSPtr ms = lookup_chan(chan);
        if (!ms || ms->closed) return false;
        CsGuard policy(g_cfg_cs);
        if (channel_blocked(*ms)) {
            nic_error();
            return false;
        }
        if (g_cloud) {
            if (!to.is_relay()) return false;
            const int index = static_cast<int>(to.port) - g_disc_base.load();
            if (ms->kind != CHAN_GAME && (index < 0 || index >= kBridgeDiscoveryPortCount)) return false;
            const uint8_t channel = ms->kind == CHAN_GAME ? 0 : static_cast<uint8_t>(index + 1);
            const bool ok = g_relay->send(to.relay_peer_id, channel, data, len);
            /* A successful cloud send proves only this channel works again:
             * clear it, not a sibling channel. A host game/lobby send must not
             * hide a guest discovery/bind failure, and vice versa. */
            if (ok) {
                clear_channel_error(ms->kind);
            } else {
                channel_error(ms->kind, "云中继发送失败，请检查服务器连接");
            }
            return ok;
        }
        if (to.is_relay()) return false;
        SOCKET sock = INVALID_SOCKET;
        if (to.family == 1) {
            sock = ms->s;
        } else if (to.family == 2) {
            sock = ms->s6.load();
            if (sock == INVALID_SOCKET) {
                /* lazily create an IPv6 companion (client side: any port is fine) */
                SOCKET n = create_companion_v6(ms->kind == CHAN_LOBBY_CLIENT ? 0 : ms->port, true);
                if (n == INVALID_SOCKET) {
                    g_last_wsa = WSAGetLastError();
                    g_send_errors[ms->kind] = "IPv6 伴随套接字创建失败，请检查网卡和端口";
                    g_ipc_dirty = true;
                    return false;
                }
                SOCKET expected = INVALID_SOCKET;
                if (!ms->s6.compare_exchange_strong(expected, n)) {
                    o_closesocket(n);
                    sock = expected;
                } else {
                    sock = n;
                    LOGI("hook: IPv6 companion socket created for channel %d (port %u)", chan, local_port_of(n));
                    if (g_wake) SetEvent(g_wake);
                }
            }
        }
        if (sock == INVALID_SOCKET) return false;
        sockaddr_storage ss;
        int sl = to.to_sockaddr(&ss);
        int r = nic_send(*ms, sock, to.family == 2 ? 6 : 4, (sockaddr *)&ss, sl, data, len);
        if (r == SOCKET_ERROR) {
            int e = WSAGetLastError();
            g_send_errors[ms->kind] = g_nic_pinned ? "指定网卡发送失败，请检查路由和地址" : "发送失败，请检查网络和地址";
            g_ipc_dirty = true;
            if (e != WSAEWOULDBLOCK) {
                g_last_wsa = e;
                LOGD("hook: send to %s failed, error %d", to.str().c_str(), e);
            }
            return false;
        }
        g_send_errors[ms->kind].clear();
        clear_channel_error(ms->kind);
        return true;
    }

    void deliver(int chan, const Endpoint &from, const uint8_t *data, int len) override {
        MSPtr ms = lookup_chan(chan);
        if (!ms || from.family != 1) return;
        CsGuard policy(g_cfg_cs);
        if (channel_blocked(*ms)) return;
        CsGuard q(ms->qcs);
        if (ms->q.size() >= 4096) ms->q.pop_front();
        Datagram d;
        d.from = from;
        d.data.assign(data, data + len);
        ms->q.push_back(std::move(d));
        SetEvent(ms->ev);
    }

    uint64_t rand64() override { return secure_rand64(); }

    void report_channel_error(ChanKind kind, const char *message) override {
        // An unresolved manual target already has a DNS warning. Duplicating it
        // in the search slot would leave stale text until the next send.
        CsGuard policy(g_cfg_cs);
        if (kind == CHAN_LOBBY_CLIENT && !g_resolve_warning.empty()) return;
        channel_error(kind, message);
    }

    void discard_virtual(Vip vip) override {
        SrwShared registry(&g_reg_lock);
        for (const auto &entry : g_by_chan) {
            const MSPtr &ms = entry.second;
            CsGuard queue(ms->qcs);
            auto first = std::remove_if(ms->q.begin(), ms->q.end(), [vip](const Datagram &d) {
                const Vip from = d.from.v4_u32();
                return vip ? from == vip : vip_in_net(from) || disc_in_net(from);
            });
            ms->q.erase(first, ms->q.end());
            if (ms->q.empty() && !ms->closed) ResetEvent(ms->ev);
        }
    }
};

static HookIO g_io;

/* ======================= registration ======================= */

static bool rejected_socket(SOCKET s) {
    SrwShared g(&g_reg_lock);
    return g_rejected.count(s) != 0;
}

// Keep rejected handles classified until closesocket, even after a reload.
static void reject_socket(SOCKET s) {
    SrwExclusive g(&g_reg_lock);
    g_rejected.insert(s);
}

static MSPtr register_socket(SOCKET s, ChanKind kind, uint16_t port) {
    CsGuard lifetime(g_channel_cs);
    bool direct = false;
    MSPtr ms;
    {
        CsGuard policy(g_cfg_cs);
        MSPtr existing = lookup_sock(s);
        if (existing) return existing;
        if (rejected_socket(s)) return MSPtr();
        if (g_nic_failed || !is_udp(s) || (g_nic_pinned && (!g_resolved_nic.valid ||
            (!nic_has_ipv4(g_resolved_nic) && !g_resolved_nic.has_ipv6)))) {
            channel_error(kind, "套接字或指定网卡无效");
            reject_socket(s);
            return MSPtr();
        }
        ms = std::make_shared<ManagedSocket>();
        ms->s = s;
        ms->kind = kind;
        ms->port = port;
        ms->nic_epoch = g_nic_epoch;
        disable_connreset(s);
        if (g_nic_pinned && nic_has_ipv4(g_resolved_nic)) {
            std::string err;
            if (!ConfigureManagedSocket(s, 4, g_resolved_nic, err)) {
                LOGE("hook: configure game socket %llu for pinned NIC failed: %s",
                     (unsigned long long)s, err.c_str());
                channel_error(kind, "无法为游戏套接字配置指定网卡");
                reject_socket(s);
                return MSPtr();
            }
        }
        if (!g_cloud && (kind == CHAN_GAME || kind == CHAN_LOBBY_HOST)) {
            ms->s6 = create_companion_v6(port, kind == CHAN_GAME && g_role.load() == ICV6_ROLE_CLIENT);
            direct = g_nic_pinned && !nic_has_ipv4(g_resolved_nic);
            if ((direct || g_cfg.mode == ICV6_MODE_IPV6) &&
                (ms->s6 == INVALID_SOCKET || !local_port_of(ms->s6.load()))) {
                if (ms->s6 != INVALID_SOCKET) o_closesocket(ms->s6.exchange(INVALID_SOCKET));
                channel_error(kind, "IPv6 伴随套接字绑定失败，请检查网卡和端口占用");
                reject_socket(s);
                return {};
            }
        }
        SrwExclusive g(&g_reg_lock);
        ms->chan = g_next_chan++;
        g_by_sock[s] = ms;
        g_by_chan[ms->chan] = ms;
        g_reg_count = (int)g_by_chan.size();
    }
    g_engine->open_channel(ms->chan, kind, port, now_ms(), direct);
    /* Opening a channel of this kind ends its previous warning. */
    clear_channel_error(kind);
    const char *kn = kind == CHAN_GAME ? "game" : (kind == CHAN_LOBBY_HOST ? "lobby-host" : "lobby-search");
    LOGI("hook: managing %s socket %llu (port %u, channel %d, IPv6 %s)", kn, (unsigned long long)s, port, ms->chan,
         ms->s6.load() != INVALID_SOCKET ? "yes" : "no");
    g_ipc_dirty = true;
    if (g_wake) SetEvent(g_wake);
    return ms;
}

static void unregister_socket(const MSPtr &ms) {
    g_engine->close_channel(ms->chan, now_ms()); /* sends LEAVE while the socket still exists */
    {
        SrwExclusive g(&g_reg_lock);
        g_by_sock.erase(ms->s);
        g_by_chan.erase(ms->chan);
        g_reg_count = (int)g_by_chan.size();
    }
    { CsGuard pg(g_poll_cs); } /* the worker is no longer polling these sockets */
    CsGuard policy(g_cfg_cs);
    ms->closed = true;
    SetEvent(ms->ev);
    SOCKET s6 = ms->s6.exchange(INVALID_SOCKET);
    if (s6 != INVALID_SOCKET) o_closesocket(s6);
    g_ipc_dirty = true;
    LOGD("hook: released socket %llu (channel %d)", (unsigned long long)ms->s, ms->chan);
}

/* ======================= shared send / receive logic ======================= */

static bool looks_like_discovery(const Endpoint &to, const uint8_t *data, int len) {
    uint16_t base = g_disc_base.load();
    return len >= 4 && memcmp(data, kLobbyReq, 4) == 0 && to.port >= base && to.port <= base + 99 &&
           (g_cloud || is_limited_broadcast(to));
}

static bool product_port(uint16_t port) {
    const uint16_t base = g_disc_base.load();
    return port == g_game_port.load() || (port >= base && port < base + kLocalDiscoveryPortCount);
}

static bool unsupported_cloud_port(uint16_t port) {
    const int index = int(port) - g_disc_base.load();
    return g_cloud && port != g_game_port.load() && index >= kBridgeDiscoveryPortCount && index < kLocalDiscoveryPortCount;
}

static bool strict_policy() { return g_nic_pinned || g_nic_failed; }

static bool product_socket(SOCKET s) {
    if (!is_udp(s)) return false;
    if (product_port(local_port_of(s))) return true;
    sockaddr_storage peer;
    int length = sizeof(peer);
    return getpeername(s, (sockaddr *)&peer, &length) == 0 &&
           product_port(Endpoint::from_sockaddr((sockaddr *)&peer, length).port);
}

enum Route { ROUTE_SYSTEM, ROUTE_HANDLED, ROUTE_DENIED };

static Route route_send(SOCKET s, const sockaddr *to, int tolen, const uint8_t *data, int len) {
    if (rejected_socket(s)) return ROUTE_DENIED;
    MSPtr ms = lookup_sock(s);
    if (!to || tolen < (int)sizeof(sockaddr_in) || to->sa_family != AF_INET)
        return g_cloud && ms ? ROUTE_HANDLED : ROUTE_SYSTEM;
    ErrorPreserver ep;
    Endpoint dst = Endpoint::from_sockaddr(to, tolen);
    if (unsupported_cloud_port(dst.port) && (ms || looks_like_discovery(dst, data, len))) {
        channel_error(CHAN_LOBBY_CLIENT, "云中继仅支持前四个发现端口");
        return ROUTE_DENIED;
    }
    if (!ms) {
        uint32_t a = dst.v4_u32();
        if (vip_in_net(a) || disc_in_net(a)) {
            if (g_unmanaged_drops.fetch_add(1) == 0)
                LOGE("hook: dropped send to overlay address %s from unmanaged socket %llu", dst.str().c_str(),
                     (unsigned long long)s);
            CsGuard policy(g_cfg_cs);
            return strict_policy() ? ROUTE_DENIED : ROUTE_HANDLED;
        }
        {
            CsGuard policy(g_cfg_cs);
            const bool discovery = looks_like_discovery(dst, data, len) ||
                (strict_policy() && product_port(dst.port) && len >= 4 && memcmp(data, kLobbyReq, 4) == 0);
            if (!discovery || !is_udp(s)) return ROUTE_SYSTEM;
            uint16_t port = ensure_bound(s);
            if (!port) {
                channel_error(CHAN_LOBBY_CLIENT, "发现端口绑定失败");
                reject_socket(s);
                return ROUTE_DENIED;
            }
        }
        ms = register_socket(s, CHAN_LOBBY_CLIENT, local_port_of(s));
        if (!ms) return ROUTE_DENIED;
    }
    {
        CsGuard policy(g_cfg_cs);
        if (channel_blocked(*ms)) return ROUTE_DENIED;
    }
    SendResult r = g_engine->on_game_send(ms->chan, dst, data, len, now_ms());
    // Consumption prevents raw fallback. Only send_real knows about recovery.
    return r == SR_PASSTHROUGH ? ROUTE_SYSTEM : ROUTE_HANDLED;
}

// Unmanaged sockets that already have a product endpoint (e.g. bound before
// injection) cannot use raw Winsock under a strict policy.
static bool deny_raw(SOCKET s, const MSPtr &ms) {
    const bool restricted = strict_policy() || g_cloud.load();
    if (s == INVALID_SOCKET || rejected_socket(s)) return true;
    return ms ? channel_blocked(*ms) || restricted : restricted && product_socket(s);
}

static bool strict_destination(SOCKET s, const sockaddr *to, int len) {
    if ((!strict_policy() && !g_cloud) || !to || len < (int)sizeof(sockaddr_in) ||
        !product_port(Endpoint::from_sockaddr(to, len).port) || !is_udp(s)) return false;
    if (!lookup_sock(s)) reject_socket(s);
    return true;
}

static int managed_recv(const MSPtr &ms, WSABUF *bufs, DWORD nbufs, DWORD flags, sockaddr *from, int *fromlen,
                        DWORD *out_bytes, bool *partial, bool force_nonblocking) {
    *out_bytes = 0;
    *partial = false;
    if (from && (!fromlen || *fromlen < (int)sizeof(sockaddr_in))) {
        WSASetLastError(WSAEFAULT);
        return SOCKET_ERROR;
    }
    bool nb = force_nonblocking || is_nonblocking(ms->s);
    DWORD rcvtimeo = 0;
    if (!nb) {
        int l = sizeof(rcvtimeo);
        if (getsockopt(ms->s, SOL_SOCKET, SO_RCVTIMEO, (char *)&rcvtimeo, &l) != 0) rcvtimeo = 0;
    }
    uint64_t start = now_ms();
    for (;;) {
        {
            CsGuard policy(g_cfg_cs);
            if (channel_blocked(*ms)) return nic_error();
            CsGuard q(ms->qcs);
            if (!ms->q.empty()) {
                Datagram &d = ms->q.front();
                size_t cap = 0;
                for (DWORD i = 0; i < nbufs; i++) cap += bufs[i].len;
                size_t n = std::min(cap, d.data.size());
                size_t off = 0;
                for (DWORD i = 0; i < nbufs && off < n; i++) {
                    size_t c = std::min<size_t>(bufs[i].len, n - off);
                    if (c) memcpy(bufs[i].buf, d.data.data() + off, c);
                    off += c;
                }
                if (from) {
                    sockaddr_in sa;
                    memset(&sa, 0, sizeof(sa));
                    sa.sin_family = AF_INET;
                    sa.sin_port = htons(d.from.port);
                    memcpy(&sa.sin_addr, d.from.addr, 4);
                    memcpy(from, &sa, sizeof(sa));
                    *fromlen = sizeof(sa);
                }
                *out_bytes = (DWORD)n;
                *partial = d.data.size() > cap;
                if (!(flags & MSG_PEEK)) {
                    ms->q.pop_front();
                    if (ms->q.empty() && !ms->closed) ResetEvent(ms->ev);
                }
                if (*partial) {
                    WSASetLastError(WSAEMSGSIZE);
                    return SOCKET_ERROR;
                }
                return 0;
            }
        }
        if (ms->closed || g_stop) {
            WSASetLastError(WSAEINTR);
            return SOCKET_ERROR;
        }
        if (nb) {
            WSASetLastError(WSAEWOULDBLOCK);
            return SOCKET_ERROR;
        }
        DWORD slice = 100;
        if (rcvtimeo) {
            uint64_t el = now_ms() - start;
            if (el >= rcvtimeo) {
                WSASetLastError(WSAETIMEDOUT);
                return SOCKET_ERROR;
            }
            slice = (DWORD)std::min<uint64_t>(slice, rcvtimeo - el);
        }
        WaitForSingleObject(ms->ev, slice);
    }
}

struct ApcCtx {
    LPWSAOVERLAPPED_COMPLETION_ROUTINE routine;
    LPWSAOVERLAPPED ov;
    DWORD bytes;
    DWORD flags;
    HMODULE self; /* loader reference held while queued, released after the callback runs */
};

/* Runs on the calling thread at its next alertable wait, possibly long after
 * the detour returned and after unload refused to proceed. Each queued context
 * is counted in g_apc_refs and holds a loader reference until it has run. */
static void CALLBACK apc_thunk(ULONG_PTR p) {
    ApcCtx *c = (ApcCtx *)p;
    c->routine(0, c->bytes, c->ov, c->flags);
    HMODULE self = c->self;
    delete c;
    g_apc_refs.fetch_sub(1, std::memory_order_acq_rel);
    if (self) FreeLibraryAndExitThread(self, 0);
}

static void complete_overlapped(LPWSAOVERLAPPED ov, LPWSAOVERLAPPED_COMPLETION_ROUTINE routine, DWORD bytes,
                                DWORD flags) {
    if (ov) {
        ov->Internal = 0;
        ov->InternalHigh = bytes;
        if (ov->hEvent) SetEvent(ov->hEvent);
    }
    if (routine) {
        /* A plain loader reference (a PIN would never be released) held until
         * apc_thunk has run, so the queued callback cannot land in unmapped
         * code even if the injector drops its own reference. */
        HMODULE self = NULL;
        if (g_module) GetModuleHandleExW(GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS, (LPCWSTR)apc_thunk, &self);
        ApcCtx *c = new ApcCtx{routine, ov, bytes, flags, self};
        g_apc_refs.fetch_add(1, std::memory_order_acq_rel);
        if (!QueueUserAPC(apc_thunk, GetCurrentThread(), (ULONG_PTR)c)) {
            delete c;
            g_apc_refs.fetch_sub(1, std::memory_order_acq_rel);
            if (self) FreeLibrary(self);
        }
    }
}

/* ======================= detours ======================= */

static int WINAPI d_bind(SOCKET s, const sockaddr *addr, int addrlen) {
    InflightGuard ig;
    if (!g_hooks_on || !addr || addrlen < (int)sizeof(sockaddr_in))
        return o_bind(s, addr, addrlen);
    uint16_t port = Endpoint::from_sockaddr(addr, addrlen).port;
    if (!product_port(port) || !is_udp(s)) return o_bind(s, addr, addrlen);
    const ChanKind kind = port == g_game_port.load() ? CHAN_GAME :
        (g_role.load() == ICV6_ROLE_CLIENT ? CHAN_LOBBY_CLIENT : CHAN_LOBBY_HOST);
    if (unsupported_cloud_port(port)) {
        channel_error(kind, "云中继仅支持前四个发现端口");
        reject_socket(s);
        return nic_error(WSAEOPNOTSUPP);
    }
    {
        CsGuard policy(g_cfg_cs);
        const bool wrong_source = g_nic_pinned &&
            nic_has_ipv4(g_resolved_nic) &&
            (addr->sa_family != AF_INET ||
             (((const sockaddr_in *)addr)->sin_addr.s_addr != INADDR_ANY &&
              ((const sockaddr_in *)addr)->sin_addr.s_addr != g_resolved_nic.ipv4));
        if (rejected_socket(s) || g_nic_failed || wrong_source) {
            channel_error(kind, "绑定地址与指定网卡不匹配");
            reject_socket(s);
            return nic_error();
        }
    }
    int r = o_bind(s, addr, addrlen);
    if (r != 0) {
        ErrorPreserver preserve;
        channel_error(kind, "游戏或发现端口绑定失败，请检查端口占用");
        return r;
    }
    if (addr->sa_family != AF_INET) return r;
    if (!register_socket(s, kind, port)) return nic_error();
    return 0;
}

static int WINAPI d_sendto(SOCKET s, const char *buf, int len, int flags, const sockaddr *to, int tolen) {
    InflightGuard ig;
    if (!g_hooks_on) return o_sendto(s, buf, len, flags, to, tolen);
    Route route = buf && len >= 0 ? route_send(s, to, tolen, (const uint8_t *)buf, len) : ROUTE_SYSTEM;
    if (route == ROUTE_DENIED) return nic_error();
    CsGuard policy(g_cfg_cs);
    MSPtr ms = lookup_sock(s);
    if (ms && channel_blocked(*ms)) return nic_error();
    if (route == ROUTE_HANDLED) return len;
    if (ms && g_nic_pinned && buf && len >= 0 && flags == 0 && to && tolen >= (int)sizeof(sockaddr_in) &&
        to->sa_family == AF_INET)
        return nic_send(*ms, s, 4, to, tolen, (const uint8_t *)buf, len);
    if (deny_raw(s, ms) || strict_destination(s, to, tolen)) return nic_error();
    return o_sendto(s, buf, len, flags, to, tolen);
}

static int WINAPI d_wsasendto(SOCKET s, LPWSABUF bufs, DWORD nbufs, LPDWORD sent, DWORD flags, const sockaddr *to,
                              int tolen, LPWSAOVERLAPPED ov, LPWSAOVERLAPPED_COMPLETION_ROUTINE routine) {
    InflightGuard ig;
    if (!g_hooks_on) return o_wsasendto(s, bufs, nbufs, sent, flags, to, tolen, ov, routine);
    auto raw = [&]() {
        CsGuard policy(g_cfg_cs);
        if (deny_raw(s, lookup_sock(s)) || strict_destination(s, to, tolen)) return nic_error();
        return o_wsasendto(s, bufs, nbufs, sent, flags, to, tolen, ov, routine);
    };
    if (!to || tolen < (int)sizeof(sockaddr_in) || (!bufs && nbufs)) return raw();
    if (to->sa_family != AF_INET && !(g_cloud && lookup_sock(s))) return raw();
    Endpoint dst = Endpoint::from_sockaddr(to, tolen);
    const uint32_t a = dst.v4_u32();
    const bool candidate = vip_in_net(a) || disc_in_net(a) || is_limited_broadcast(dst) ||
                           product_port(dst.port) || lookup_sock(s);
    if (!candidate) return raw();
    size_t total = 0;
    for (DWORD i = 0; i < nbufs; i++) total += bufs[i].len;
    if (total > 65507) return raw();
    uint8_t stackbuf[2048];
    std::vector<uint8_t> heap;
    uint8_t *flat = stackbuf;
    if (total > sizeof(stackbuf)) {
        heap.resize(total);
        flat = heap.data();
    }
    size_t off = 0;
    for (DWORD i = 0; i < nbufs; i++) {
        if (bufs[i].len) memcpy(flat + off, bufs[i].buf, bufs[i].len);
        off += bufs[i].len;
    }
    Route route = route_send(s, to, tolen, flat, (int)total);
    if (route == ROUTE_DENIED) return nic_error();
    CsGuard policy(g_cfg_cs);
    MSPtr ms = lookup_sock(s);
    if (ms && channel_blocked(*ms)) return nic_error();
    if (route == ROUTE_SYSTEM) {
        if (!ms || !g_nic_pinned || flags != 0 || to->sa_family != AF_INET) return raw();
        if (nic_send(*ms, s, 4, to, tolen, flat, (int)total) == SOCKET_ERROR) return SOCKET_ERROR;
    }
    if (sent) *sent = (DWORD)total;
    if (ov || routine) complete_overlapped(ov, routine, (DWORD)total, 0);
    return 0;
}

static int WINAPI d_recvfrom(SOCKET s, char *buf, int len, int flags, sockaddr *from, int *fromlen) {
    InflightGuard ig;
    MSPtr ms = g_hooks_on ? lookup_sock(s) : MSPtr();
    if (!ms) {
        // Do not hold the policy lock across a potentially blocking raw receive.
        {
            CsGuard policy(g_cfg_cs);
            if (g_hooks_on && deny_raw(s, ms)) return nic_error();
        }
        return o_recvfrom(s, buf, len, flags, from, fromlen);
    }
    WSABUF b;
    b.buf = buf;
    b.len = len > 0 ? (ULONG)len : 0;
    DWORD n = 0;
    bool partial = false;
    if (managed_recv(ms, &b, 1, (DWORD)flags, from, fromlen, &n, &partial, false) == SOCKET_ERROR) return SOCKET_ERROR;
    return (int)n;
}

static int WINAPI d_wsarecvfrom(SOCKET s, LPWSABUF bufs, DWORD nbufs, LPDWORD recvd, LPDWORD flags, sockaddr *from,
                                LPINT fromlen, LPWSAOVERLAPPED ov, LPWSAOVERLAPPED_COMPLETION_ROUTINE routine) {
    InflightGuard ig;
    MSPtr ms = g_hooks_on ? lookup_sock(s) : MSPtr();
    if (!ms) {
        // Do not hold the policy lock across a potentially blocking raw receive.
        {
            CsGuard policy(g_cfg_cs);
            if (g_hooks_on && deny_raw(s, ms)) return nic_error();
        }
        return o_wsarecvfrom(s, bufs, nbufs, recvd, flags, from, fromlen, ov, routine);
    }
    DWORD n = 0;
    bool partial = false;
    DWORD fl = flags ? *flags : 0;
    int r = managed_recv(ms, bufs, nbufs, fl, from, fromlen, &n, &partial, ov != NULL || routine != NULL);
    if (recvd) *recvd = n;
    if (flags) *flags = partial ? MSG_PARTIAL : 0;
    if (r == 0 && (ov || routine)) complete_overlapped(ov, routine, n, partial ? MSG_PARTIAL : 0);
    return r;
}

// Connected Winsock calls do not carry a destination for the overlay engine.
static bool deny_connected(SOCKET s) {
    return g_hooks_on && deny_raw(s, lookup_sock(s));
}

static int WINAPI d_send(SOCKET s, const char *buf, int len, int flags) {
    InflightGuard ig;
    CsGuard policy(g_cfg_cs);
    if (deny_connected(s)) return nic_error();
    return o_send(s, buf, len, flags);
}

static int WINAPI d_recv(SOCKET s, char *buf, int len, int flags) {
    InflightGuard ig;
    {
        CsGuard policy(g_cfg_cs);
        if (deny_connected(s)) return nic_error();
    }
    return o_recv(s, buf, len, flags);
}

static int WINAPI d_wsasend(SOCKET s, LPWSABUF bufs, DWORD nbufs, LPDWORD sent, DWORD flags,
                            LPWSAOVERLAPPED ov, LPWSAOVERLAPPED_COMPLETION_ROUTINE routine) {
    InflightGuard ig;
    CsGuard policy(g_cfg_cs);
    if (deny_connected(s)) return nic_error();
    return o_wsasend(s, bufs, nbufs, sent, flags, ov, routine);
}

static int WINAPI d_wsarecv(SOCKET s, LPWSABUF bufs, DWORD nbufs, LPDWORD recvd, LPDWORD flags,
                            LPWSAOVERLAPPED ov, LPWSAOVERLAPPED_COMPLETION_ROUTINE routine) {
    InflightGuard ig;
    {
        CsGuard policy(g_cfg_cs);
        if (deny_connected(s)) return nic_error();
    }
    return o_wsarecv(s, bufs, nbufs, recvd, flags, ov, routine);
}

/* fd_set helpers that work for any fd_count */
static std::vector<SOCKET> fdset_list(const fd_set *f) {
    std::vector<SOCKET> v;
    if (f) v.assign(f->fd_array, f->fd_array + f->fd_count);
    return v;
}

struct DynFdSet {
    std::vector<uint8_t> mem;
    explicit DynFdSet(const std::vector<SOCKET> &v) {
        mem.resize(offsetof(fd_set, fd_array) + (v.size() + 1) * sizeof(SOCKET));
        fd_set *f = get();
        f->fd_count = (u_int)v.size();
        if (!v.empty()) memcpy(f->fd_array, v.data(), v.size() * sizeof(SOCKET));
    }
    fd_set *get() { return (fd_set *)mem.data(); }
    std::vector<SOCKET> list() { return fdset_list(get()); }
};

static void fdset_write(fd_set *f, const std::vector<SOCKET> &v) {
    if (!f) return;
    f->fd_count = (u_int)v.size();
    for (size_t i = 0; i < v.size(); i++) f->fd_array[i] = v[i];
}

static int WINAPI d_select(int nfds, fd_set *rd, fd_set *wr, fd_set *ex, const TIMEVAL *tv) {
    InflightGuard ig;
    if (!g_hooks_on || g_reg_count.load() == 0 || !rd || rd->fd_count == 0) return o_select(nfds, rd, wr, ex, tv);
    std::vector<MSPtr> mng;
    std::vector<SOCKET> rd_real;
    for (u_int i = 0; i < rd->fd_count; i++) {
        MSPtr m = lookup_sock(rd->fd_array[i]);
        if (m) mng.push_back(m);
        else rd_real.push_back(rd->fd_array[i]);
    }
    if (mng.empty()) return o_select(nfds, rd, wr, ex, tv);
    std::vector<SOCKET> wr_in = fdset_list(wr), ex_in = fdset_list(ex);
    bool have_real = !rd_real.empty() || !wr_in.empty() || !ex_in.empty();
    bool infinite = tv == NULL;
    uint64_t timeout = tv ? (uint64_t)tv->tv_sec * 1000 + ((uint64_t)tv->tv_usec + 999) / 1000 : 0;
    uint64_t start = now_ms();
    std::vector<HANDLE> evs;
    for (auto &m : mng)
        if (evs.size() < MAXIMUM_WAIT_OBJECTS) evs.push_back(m->ev);
    for (;;) {
        std::vector<SOCKET> rd_out, rr, ww, ee;
        for (auto &m : mng) {
            CsGuard q(m->qcs);
            if (!m->q.empty() || m->closed) rd_out.push_back(m->s);
        }
        if (have_real) {
            DynFdSet a(rd_real), b(wr_in), c(ex_in);
            TIMEVAL z = {0, 0};
            int r = o_select(0, rd_real.empty() ? NULL : a.get(), wr_in.empty() ? NULL : b.get(),
                             ex_in.empty() ? NULL : c.get(), &z);
            if (r == SOCKET_ERROR) return SOCKET_ERROR;
            if (r > 0) {
                if (!rd_real.empty()) rr = a.list();
                if (!wr_in.empty()) ww = b.list();
                if (!ex_in.empty()) ee = c.list();
            }
        }
        size_t total = rd_out.size() + rr.size() + ww.size() + ee.size();
        if (total > 0) {
            rd_out.insert(rd_out.end(), rr.begin(), rr.end());
            fdset_write(rd, rd_out);
            fdset_write(wr, ww);
            fdset_write(ex, ee);
            return (int)total;
        }
        uint64_t el = now_ms() - start;
        if (!infinite && el >= timeout) {
            rd->fd_count = 0;
            if (wr) wr->fd_count = 0;
            if (ex) ex->fd_count = 0;
            return 0;
        }
        DWORD slice = have_real ? 1 : 50;
        if (!infinite) slice = (DWORD)std::min<uint64_t>(slice, timeout - el);
        WaitForMultipleObjects((DWORD)evs.size(), evs.data(), FALSE, slice);
        if (g_stop) {
            WSASetLastError(WSAEINTR);
            return SOCKET_ERROR;
        }
    }
}

static int WINAPI d_wsapoll(LPWSAPOLLFD fds, ULONG n, INT timeout) {
    InflightGuard ig;
    if (!g_hooks_on || g_reg_count.load() == 0 || !fds || n == 0) return o_wsapoll(fds, n, timeout);
    std::vector<MSPtr> mng(n);
    bool any = false;
    for (ULONG i = 0; i < n; i++) {
        mng[i] = lookup_sock(fds[i].fd);
        if (mng[i]) any = true;
    }
    if (!any) return o_wsapoll(fds, n, timeout);
    std::vector<WSAPOLLFD> real;
    std::vector<ULONG> idx;
    std::vector<HANDLE> evs;
    for (ULONG i = 0; i < n; i++) {
        if (mng[i]) {
            if (evs.size() < MAXIMUM_WAIT_OBJECTS) evs.push_back(mng[i]->ev);
        } else {
            real.push_back(fds[i]);
            idx.push_back(i);
        }
    }
    uint64_t start = now_ms();
    for (;;) {
        int cnt = 0;
        for (ULONG i = 0; i < n; i++) {
            if (!mng[i]) continue;
            SHORT re = 0;
            {
                CsGuard q(mng[i]->qcs);
                if ((fds[i].events & POLLRDNORM) && !mng[i]->q.empty()) re |= POLLRDNORM;
            }
            if (fds[i].events & POLLWRNORM) re |= POLLWRNORM;
            if (mng[i]->closed) re |= POLLHUP;
            fds[i].revents = re;
            if (re) cnt++;
        }
        if (!real.empty()) {
            for (auto &r : real) r.revents = 0;
            int rr = o_wsapoll(real.data(), (ULONG)real.size(), 0);
            if (rr == SOCKET_ERROR) return SOCKET_ERROR;
            for (size_t k = 0; k < real.size(); k++) {
                fds[idx[k]].revents = real[k].revents;
                if (real[k].revents) cnt++;
            }
        }
        if (cnt > 0 || timeout == 0) return cnt;
        uint64_t el = now_ms() - start;
        if (timeout > 0 && el >= (uint64_t)timeout) return 0;
        DWORD slice = real.empty() ? 50 : 1;
        if (timeout > 0) slice = (DWORD)std::min<uint64_t>(slice, (uint64_t)timeout - el);
        WaitForMultipleObjects((DWORD)evs.size(), evs.data(), FALSE, slice);
        if (g_stop) {
            WSASetLastError(WSAEINTR);
            return SOCKET_ERROR;
        }
    }
}

static int WINAPI d_ioctlsocket(SOCKET s, long cmd, u_long *argp) {
    InflightGuard ig;
    if (g_hooks_on && (u_long)cmd == (u_long)FIONREAD && argp) {
        MSPtr ms = lookup_sock(s);
        if (ms) {
            CsGuard q(ms->qcs);
            *argp = ms->q.empty() ? 0 : (u_long)ms->q.front().data.size();
            return 0;
        }
    }
    int r = o_ioctlsocket(s, cmd, argp);
    if (r == 0 && (u_long)cmd == (u_long)FIONBIO && argp) {
        SrwExclusive g(&g_nb_lock);
        g_nonblock[s] = *argp != 0;
        g_nb_count = (int)g_nonblock.size();
    }
    return r;
}

static int WINAPI d_closesocket(SOCKET s) {
    InflightGuard ig;
    CsGuard lifetime(g_channel_cs);
    if (g_reg_count.load() > 0) {
        MSPtr ms = lookup_sock(s);
        if (ms) {
            ErrorPreserver ep;
            unregister_socket(ms);
        }
    }
    if (g_nb_count.load() > 0) {
        SrwExclusive g(&g_nb_lock);
        g_nonblock.erase(s);
        g_nb_count = (int)g_nonblock.size();
    }
    CsGuard policy(g_cfg_cs);
    int r = o_closesocket(s);
    if (r == 0) {
        SrwExclusive registry(&g_reg_lock);
        g_rejected.erase(s);
    }
    return r;
}

/* ======================= hook install ======================= */

struct HookDef {
    const char *name;
    LPVOID detour;
    LPVOID *orig;
};

static HookDef g_hook_defs[] = {
    {"send", (LPVOID)d_send, (LPVOID *)&o_send},
    {"recv", (LPVOID)d_recv, (LPVOID *)&o_recv},
    {"WSASend", (LPVOID)d_wsasend, (LPVOID *)&o_wsasend},
    {"WSARecv", (LPVOID)d_wsarecv, (LPVOID *)&o_wsarecv},
    {"bind", (LPVOID)d_bind, (LPVOID *)&o_bind},
    {"sendto", (LPVOID)d_sendto, (LPVOID *)&o_sendto},
    {"recvfrom", (LPVOID)d_recvfrom, (LPVOID *)&o_recvfrom},
    {"WSASendTo", (LPVOID)d_wsasendto, (LPVOID *)&o_wsasendto},
    {"WSARecvFrom", (LPVOID)d_wsarecvfrom, (LPVOID *)&o_wsarecvfrom},
    {"select", (LPVOID)d_select, (LPVOID *)&o_select},
    {"WSAPoll", (LPVOID)d_wsapoll, (LPVOID *)&o_wsapoll},
    {"ioctlsocket", (LPVOID)d_ioctlsocket, (LPVOID *)&o_ioctlsocket},
    {"closesocket", (LPVOID)d_closesocket, (LPVOID *)&o_closesocket},
};

static bool resolve_originals() {
    HMODULE ws2 = LoadLibraryW(L"ws2_32.dll");
    if (!ws2) return false;
    for (auto &h : g_hook_defs) {
        *h.orig = (LPVOID)GetProcAddress(ws2, h.name);
        if (!*h.orig) return false;
    }
    return true;
}

static bool install_hooks() {
    HMODULE ws2 = GetModuleHandleW(L"ws2_32.dll");
    if (!ws2) return false;
    MH_STATUS st = MH_Initialize();
    if (st != MH_OK && st != MH_ERROR_ALREADY_INITIALIZED) {
        LOGE("hook: MinHook init failed: %s", MH_StatusToString(st));
        return false;
    }
    g_mh_initialized = true;
    for (auto &h : g_hook_defs) {
        LPVOID target = (LPVOID)GetProcAddress(ws2, h.name);
        st = MH_CreateHook(target, h.detour, h.orig);
        if (st != MH_OK) {
            LOGE("hook: cannot hook %s: %s", h.name, MH_StatusToString(st));
            MH_Uninitialize();
            g_mh_initialized = false;
            resolve_originals();
            return false;
        }
        st = MH_QueueEnableHook(target);
        if (st != MH_OK) {
            LOGE("hook: queue enable %s failed: %s", h.name, MH_StatusToString(st));
            MH_Uninitialize();
            g_mh_initialized = false;
            resolve_originals();
            return false;
        }
    }
    st = MH_ApplyQueued();
    if (st != MH_OK) {
        LOGE("hook: enable failed: %s", MH_StatusToString(st));
        MH_Uninitialize();
        g_mh_initialized = false;
        resolve_originals();
        return false;
    }
    return true;
}

/* Disables the Winsock detours and waits a bounded time for threads still
 * inside a detour and for completion callbacks queued with QueueUserAPC.
 * Returns true when both are drained and the MinHook engine can be torn down;
 * false when pending asynchronous work remains, in which case nothing is
 * released (g_mh_initialized and the trampolines stay valid) so the runtime
 * keeps running and a later unload can retry. */
static bool drain_hooks(DWORD timeout_ms) {
    g_hooks_on = false;
    if (!g_mh_initialized) return g_apc_refs.load(std::memory_order_acquire) == 0;
    while (MH_DisableHook(MH_ALL_HOOKS) != MH_OK) {
        LOGE("hook: disable failed, retaining runtime for retry");
        Sleep(1000);
    }
    /* wait for threads still running inside a detour (blocking calls bail out on g_stop) */
    const uint64_t start = now_ms();
    for (int round = 0; round < 2; round++) {
        while (g_inflight.load() > 0 && now_ms() - start < timeout_ms) Sleep(2);
        Sleep(20);
    }
    /* Queued completion callbacks and their heap contexts: the calling thread
     * runs them at its next alertable wait, which may be later than unload. */
    while (g_apc_refs.load(std::memory_order_acquire) > 0 && now_ms() - start < timeout_ms) Sleep(2);
    const long calls = g_inflight.load(std::memory_order_acquire);
    const long apcs = g_apc_refs.load(std::memory_order_acquire);
    if (calls > 0) LOGE("hook: %ld calls still in flight, retaining runtime until drained; retry unload", calls);
    if (apcs > 0) LOGE("hook: %ld queued completion callbacks still pending, retaining runtime; retry unload", apcs);
    return calls == 0 && apcs == 0;
}

static void remove_hooks() {
    if (!g_mh_initialized) return;
    MH_Uninitialize();
    g_mh_initialized = false;
    resolve_originals(); /* never leave o_* pointing at freed MinHook trampolines */
}

/* ======================= config application ======================= */

static bool is_numeric_host(const std::string &h) {
    in6_addr a6;
    in_addr a4;
    return inet_pton(AF_INET6, h.c_str(), &a6) == 1 || inet_pton(AF_INET, h.c_str(), &a4) == 1;
}

static bool resolve_host(const Config &c, std::vector<Endpoint> &out, std::string &err, bool &is_name,
                         const ResolvedNIC *nic) {
    out.clear();
    is_name = false;
    std::string host;
    uint16_t port = 0;
    if (!split_host_port(c.host_address, host, port)) {
        err = "房主地址格式错误: " + c.host_address;
        return false;
    }
    if (host.empty() || host == "255.255.255.255" || host == "::" || host == "::0" || host == "0.0.0.0") return true;
    is_name = !is_numeric_host(host.substr(0, host.find('%')));
    ADDRINFOW hints;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = c.mode == ICV6_MODE_IPV6 ? AF_INET6 : (c.mode == ICV6_MODE_IPV4 ? AF_INET : AF_UNSPEC);
    hints.ai_socktype = SOCK_DGRAM;
    hints.ai_protocol = IPPROTO_UDP;
    ADDRINFOW *res = NULL;
    std::wstring wh = utf8_to_wide(host);
    int r = GetAddrInfoW(wh.c_str(), NULL, &hints, &res);
    if (r != 0 || !res) {
        err = "无法解析房主地址 " + host + " (错误 " + std::to_string(r) + ")";
        return false;
    }
    for (ADDRINFOW *p = res; p; p = p->ai_next) {
        Endpoint e = Endpoint::from_sockaddr(p->ai_addr, (int)p->ai_addrlen);
        if (!e.valid()) continue;
        const uint8_t unspecified[16]{};
        if (memcmp(e.addr, unspecified, e.addr_len()) == 0) continue;
        if (e.family == 1 && (vip_in_net(e.v4_u32()) || disc_in_net(e.v4_u32()))) {
            err = "房主地址不能是虚拟 IP (169.254.253/254.x)";
            continue;
        }
        e.port = port ? port : c.host_port;
        if (nic) {
            sockaddr_storage addr;
            const int size = e.to_sockaddr(&addr);
            if (!CheckPinnedDestination(e.family == 1 ? 4 : 6, *nic, (sockaddr *)&addr, size)) {
                err = "No route to a host address on the selected adapter (" + e.str() + ")";
                continue;
            }
        }
        out.push_back(e);
        err.clear();
        break; /* first reachable address in system preference order */

    }
    FreeAddrInfoW(res);
    if (out.empty()) {
        if (err.empty()) err = "房主地址没有可用的 IP";
        return false;
    }
    return true;
}

static std::vector<uint32_t> enumerate_broadcasts() {
    std::vector<uint32_t> out;
    /* Pinned NIC: only the selected prefix's directed broadcast. If the pinned
     * prefix cannot produce a directed broadcast, discovery degrades to the
     * selected-address unicast only (documented降级). */
    ResolvedNIC nic;
    if (nic_pinned_active(nic)) {
        uint32_t b = 0;
        if (PinnedDirectedBroadcast(nic, b)) out.push_back(ntohl(b));
        return out;
    }
    ULONG sz = 16 * 1024;
    std::vector<uint8_t> buf;
    ULONG r = ERROR_BUFFER_OVERFLOW;
    for (int i = 0; i < 3 && r == ERROR_BUFFER_OVERFLOW; i++) {
        buf.resize(sz);
        r = GetAdaptersAddresses(AF_INET,
                                 GAA_FLAG_SKIP_ANYCAST | GAA_FLAG_SKIP_MULTICAST | GAA_FLAG_SKIP_DNS_SERVER |
                                     GAA_FLAG_SKIP_FRIENDLY_NAME,
                                 NULL, (PIP_ADAPTER_ADDRESSES)buf.data(), &sz);
    }
    if (r != NO_ERROR) return out;
    for (PIP_ADAPTER_ADDRESSES a = (PIP_ADAPTER_ADDRESSES)buf.data(); a; a = a->Next) {
        if (a->OperStatus != IfOperStatusUp || a->IfType == IF_TYPE_SOFTWARE_LOOPBACK) continue;
        for (PIP_ADAPTER_UNICAST_ADDRESS u = a->FirstUnicastAddress; u; u = u->Next) {
            if (!u->Address.lpSockaddr || u->Address.lpSockaddr->sa_family != AF_INET) continue;
            UINT8 plen = u->OnLinkPrefixLength;
            if (plen == 0 || plen >= 31) continue;
            Endpoint e = Endpoint::from_sockaddr(u->Address.lpSockaddr, u->Address.iSockaddrLength);
            uint32_t ip = e.v4_u32();
            if ((ip >> 16) == 0xA9FE) continue; /* link-local / our VIP space */
            uint32_t mask = plen == 0 ? 0 : (0xFFFFFFFFu << (32 - plen));
            uint32_t b = (ip & mask) | ~mask;
            if (std::find(out.begin(), out.end(), b) == out.end()) out.push_back(b);
        }
    }
    std::sort(out.begin(), out.end());
    return out;
}

static EngineConfig make_engine_config(const Config &c, const std::vector<Endpoint> &hosts,
                                       const std::vector<uint32_t> &bcast) {
    EngineConfig e;
    e.role = c.role;
    e.mode = c.mode;
    e.cloud = c.cloud;
    e.enable_p2p = c.enable_p2p;
    e.fanout = c.vlan_broadcast_fanout;
    e.host_port = c.host_port;
    e.game_port = c.game_port;
    e.disc_base = c.discovery_port_base;
    e.bridge_discovery_base = c.bridge_discovery_base;
    e.host_eps = hosts;
    e.bcast_v4 = bcast;
    e.drop_direct = c.debug_drop_direct;
    e.block_p2p = c.debug_block_p2p;
    e.manual_host = !c.host_address.empty();
    return e;
}

static void apply_patch_setting(bool enable) {
    if (g_game_kind != ICV6_GAME_DX11 && g_game_kind != ICV6_GAME_DX12) {
        g_patch_status = ICV6_PATCH_NOT_CIV6 | (enable ? 0 : ICV6_PATCH_DISABLED);
        return;
    }
    if (enable == g_patch_enabled && g_patch_status.load() != 0) return;
    g_patch_enabled = enable;
    g_patch_status = engine_patch_set(enable);
}

/* Loads the config from disk and applies it. Safe to call from the control thread. */
static void reload_config(bool is_reload) {
    Config c;
    {
        CsGuard g(g_cfg_cs);
        c = g_cfg;
    }
    std::string err;
    ConfigSource src = load_config(c, err);
    const bool was_cloud = g_cloud.load();
    {
        CsGuard policy(g_cfg_cs);
        if (is_reload && src == CFG_DEFAULT && (g_nic_pinned || g_nic_failed))
            err = "NIC configuration disappeared during the session";
    }
    if (was_cloud && !c.cloud) {
        c.cloud = true;
        c.relay = {};
        err = "Switching from cloud to local requires restarting the injected session";
    }
    if (c.cloud || (!is_reload && src == CFG_JSON && !err.empty())) {
        c.cloud = true;
        c.enable_p2p = false;
        c.vlan_broadcast_fanout = false;
        c.bridge_discovery_base = 0;
        g_cloud = true;
    }
    if (!c.cloud) {
        /* Cloud relay failures from an earlier session are not terminal
         * errors of the direct session that started after them. */
        CsGuard g(g_cfg_cs);
        g_cloud_error.clear();
        if (g_cloud_state.load() == ICV6_DLL_ERROR) g_cloud_state = ICV6_DLL_INIT;
    }
    if (!err.empty()) LOGE("config: %s", err.c_str());

    /* Resolve the NIC policy. auto -> no constraint. pinned -> strict; a
     * resolution failure stops managed channels (no silent fallback). */
    NICPolicy nic_pol = MakeNICPolicy(c.nic_policy, c.nic_adapter_id, c.nic_ipv4, c.nic_ipv6);
    ResolvedNIC resolved;
    bool nic_pinned = false, nic_failed = false;
    std::string nic_err;
    if (!err.empty()) {
        nic_failed = true;
        nic_err = err;
    } else if (!c.cloud && nic_pol.mode == NIC_PINNED) {
        resolved = ResolvePinnedNIC(nic_pol);
        if (resolved.valid && (c.mode == ICV6_MODE_IPV6 ? resolved.has_ipv6 :
            c.mode == ICV6_MODE_IPV4 ? resolved.has_ipv4 : resolved.has_ipv4 || resolved.has_ipv6)) {
            nic_pinned = true;
            LOGI("config: NIC pinned -> %s", ResolvedNICSummary(resolved).c_str());
        } else {
            nic_failed = true;
            nic_err = resolved.valid ? "所选网卡没有可用的 IPv4 或 IPv6 地址" : resolved.error;
            LOGE("config: NIC pinned policy failed: %s (managed channels will stop)", nic_err.c_str());
        }
    }

    bool retired_channels = false;
    {
        CsGuard policy(g_cfg_cs);
        const ResolvedNIC &old = g_resolved_nic;
        if (nic_pinned != g_nic_pinned || nic_failed != g_nic_failed ||
            (nic_pinned && (resolved.adapter_id != old.adapter_id || resolved.if_index4 != old.if_index4 ||
                            resolved.if_index6 != old.if_index6 || resolved.ipv4 != old.ipv4 ||
                            resolved.ipv4_prefix != old.ipv4_prefix || resolved.ipv6_prefix != old.ipv6_prefix ||
                            resolved.scope_id != old.scope_id ||
                            memcmp(resolved.ipv6, old.ipv6, sizeof(old.ipv6)) != 0))) {
            ++g_nic_epoch;
            retired_channels = g_reg_count.load() > 0;
        }
        g_nic_policy = nic_pol;
        g_resolved_nic = resolved;
        g_nic_pinned = nic_pinned;
        g_nic_failed = nic_failed;
        g_nic_error = nic_err;
    }
    std::vector<Endpoint> hosts;
    std::string rerr;
    bool is_name = false;
    bool rok = c.cloud || (!nic_failed && resolve_host(c, hosts, rerr, is_name, nic_pinned ? &resolved : nullptr));
    if (!c.cloud && c.mode == ICV6_MODE_IPV6 && c.role == ICV6_ROLE_CLIENT && hosts.empty() && rok) {
        rok = false;
        rerr = "IPv6 客机需要明确的房主地址";
    }
    if (!rok && !nic_failed) LOGE("config: %s", rerr.c_str());

    // Enumerate only after the selected policy is installed, including the first tick.
    EngineConfig ec = make_engine_config(c, hosts, c.cloud || nic_failed ? std::vector<uint32_t>{} : enumerate_broadcasts());
    SrwExclusive relay_dispatch(&g_relay_dispatch_lock);
    const bool keep_relay = err.empty() && c.relay == g_active_relay && c.role == g_active_relay_role &&
                            c.discovery_port_base == g_active_relay_disc_base;
    if (c.cloud && !keep_relay) {
        g_cloud_state = ICV6_DLL_ERROR;
        g_relay_wait = RELAY_WAIT_NONE;
        g_engine->relay_disconnected();
        g_relay->stop();
        g_active_relay = {};
    }
    g_role = c.role;
    g_game_port = c.game_port;
    g_disc_base = c.discovery_port_base;
    g_engine->set_config(ec);
    if (c.cloud) {
        if (!keep_relay) {
            if (err.empty() && g_relay_started && c.relay.generation <= g_relay_generation) err = "Cloud relay generation must increase";
            if (err.empty()) {
                if (g_relay->start(c.relay, c.role == ICV6_ROLE_HOST)) {
                    g_active_relay = c.relay;
                    g_active_relay_role = c.role;
                    g_active_relay_disc_base = c.discovery_port_base;
                    g_cloud_state = ICV6_DLL_INIT;
                    g_relay_wait = RELAY_WAIT_READY;
                    g_relay_wait_since = now_ms();
                    g_relay_generation = c.relay.generation;
                    g_relay_started = true;
                    /* A normal wait stays in INIT with no error text: the broker
                     * may take seconds to answer Ready. */
                } else {
                    err = "Could not start cloud relay pipe worker";
                }
            }
        }
    }
    const bool cfg_err = !err.empty();
    {
        CsGuard g(g_cfg_cs);
        g_cfg = c;
        g_ecfg = ec;
        g_config_error = cfg_err;
        g_resolve_failed = !rok;
        g_host_is_name = is_name;
        g_resolve_warning = !rok && is_name ? rerr : std::string();
        if (nic_failed) {
            g_last_error = "网卡固定失败: " + nic_err;
        } else {
            g_last_error = cfg_err ? ("配置文件错误: " + err) : (!rok && !is_name ? rerr : std::string());
        }
        if (!cfg_err && !nic_failed && c.cloud && !keep_relay) {
            /* A new relay session starts from a clean cloud error channel. */
            g_cloud_error.clear();
        }
        if (retired_channels && g_last_error.empty())
            g_last_error = "NIC policy changed; restart the game to reopen the managed sockets";
        if (is_reload) g_reload_count++;
    }
    log_set_level(c.log_level);
    apply_patch_setting(c.enable_engine_patch);
    LOGI("config %s (%s): role=%s mode=%s host=%s%s game_port=%u discovery=%u p2p=%s fanout=%s patch=%s seq=%u",
         is_reload ? "reloaded" : "loaded",
         src == CFG_JSON ? "json" : "defaults", role_name(c.role),
         mode_name(c.mode), c.host_address.empty() ? "(none)" : c.host_address.c_str(),
         hosts.empty() ? "" : (" -> " + hosts[0].str()).c_str(), c.game_port, c.discovery_port_base,
         c.enable_p2p ? "on" : "off", c.vlan_broadcast_fanout ? "on" : "off", c.enable_engine_patch ? "on" : "off",
         c.config_seq);
}

static void refresh_broadcasts() {
    if (g_cloud) return;
    std::vector<uint32_t> b = enumerate_broadcasts();
    EngineConfig ec;
    {
        CsGuard g(g_cfg_cs);
        if (b == g_ecfg.bcast_v4) return;
        g_ecfg.bcast_v4 = b;
        ec = g_ecfg;
    }
    std::string list;
    for (uint32_t x : b) list += Endpoint::v4(x, 0).addr_str() + " ";
    LOGI("net: LAN/VLAN broadcast targets: %s", list.empty() ? "(none)" : list.c_str());
    g_engine->set_config(ec);
}

static void re_resolve_host() {
    if (g_cloud) return;
    Config c;
    {
        CsGuard g(g_cfg_cs);
        if (!g_host_is_name || g_nic_failed) return;
        c = g_cfg;
    }
    std::vector<Endpoint> hosts;
    std::string err;
    bool is_name;
    ResolvedNIC nic;
    const bool pinned = nic_pinned_active(nic);
    bool ok = resolve_host(c, hosts, err, is_name, pinned ? &nic : nullptr);
    EngineConfig ec;
    {
        CsGuard g(g_cfg_cs);
        if (!ok) {
            g_resolve_failed = true;
            /* Transient: the next lookup may succeed, so it is a flag plus a
             * warning text, never g_last_error (which holds terminal errors). */
            g_resolve_warning = err;
            g_ipc_dirty = true;
            /* Never drop the last good endpoints on a transient re-resolution
             * failure, including a fixed (pinned) NIC: keep sending to the
             * existing host instead of clearing host_eps and fanouting. */
            return;
        } else {
            g_resolve_warning.clear();
            g_resolve_failed = false;
            g_ipc_dirty = true;
            if (hosts == g_ecfg.host_eps) return;
        }
        g_ecfg.host_eps = hosts;
        ec = g_ecfg;
    }
    if (ok) LOGI("net: host name %s now resolves to %s", c.host_address.c_str(), hosts[0].str().c_str());
    g_engine->set_config(ec);
}

/* ======================= IPC publishing ======================= */

static void publish_ipc() {
    if (!ipc_is_open() || !g_engine) return;
    uint64_t now = now_ms();
    EngineSnapshot snap;
    g_engine->snapshot(snap, now);
    Config c;
    std::string last_err, warning_msg;
    uint32_t reloads;
    bool cfg_err, res_fail;
    bool nic_pinned = false, nic_failed = false;
    uint32_t nic_if4 = 0, nic_if6 = 0;
    {
        CsGuard g(g_cfg_cs);
        c = g_cfg;
        /* The message field carries a terminal error first; without one it
         * carries the active recoverable warning (cloud relay warning, or the
         * most recent per-channel warning in direct mode). A warning never
         * drives the DLL state to ERROR. */
        last_err = g_last_error;
        warning_msg = c.cloud ? cloud_warning_text() : direct_warning();
        reloads = g_reload_count;
        cfg_err = g_config_error;
        res_fail = g_resolve_failed;
        nic_pinned = g_nic_pinned;
        nic_failed = g_nic_failed;
        if (g_nic_pinned) {
            nic_if4 = g_resolved_nic.if_index4;
            nic_if6 = g_resolved_nic.if_index6;
        }
    }
    bool v6 = false;
    {
        SrwShared g(&g_reg_lock);
        for (auto &kv : g_by_chan)
            if (kv.second->s6.load() != INVALID_SOCKET) v6 = true;
    }
    std::string log_path = wide_to_utf8(g_log_path);
    uint32_t patch = g_patch_status.load();
    bool hooks = g_hooks_on.load();
    ipc_write([&](ICV6State *s) {
        if (!hooks) s->dll_state = g_stop ? ICV6_DLL_UNLOADING : ICV6_DLL_ERROR;
        else if (cfg_err || nic_failed || !last_err.empty()) s->dll_state = ICV6_DLL_ERROR;
        else if (c.cloud && g_cloud_state.load() != ICV6_DLL_READY) s->dll_state = (uint8_t)g_cloud_state.load();
        else if (snap.game_open) s->dll_state = snap.role == ICV6_ROLE_HOST ? ICV6_DLL_HOST_ACTIVE : ICV6_DLL_CLIENT_ACTIVE;
        else if (snap.lobby_open) s->dll_state = ICV6_DLL_HOST_ACTIVE;
        else s->dll_state = ICV6_DLL_READY;
        s->role = (uint8_t)snap.role;
        s->mode = (uint8_t)c.mode;
        s->game_kind = (uint8_t)g_game_kind;
        uint32_t f = 0;
        if (c.enable_p2p) f |= ICV6_FLAG_P2P_ENABLED;
        if (!c.cloud && (c.vlan_broadcast_fanout || c.mode == ICV6_MODE_VLAN_BROADCAST)) f |= ICV6_FLAG_VLAN_FANOUT;
        if (snap.role == ICV6_ROLE_CLIENT && snap.joined) f |= ICV6_FLAG_HOST_CONNECTED;
        if (v6) f |= ICV6_FLAG_IPV6_READY;
        if (snap.game_open || snap.lobby_open) f |= ICV6_FLAG_IPV4_READY;
        if (snap.game_open) f |= ICV6_FLAG_GAME_SOCKET_ACTIVE;
        if (snap.lobby_open) f |= ICV6_FLAG_LOBBY_ACTIVE;
        if (c.enable_engine_patch) f |= ICV6_FLAG_ENGINE_PATCH_CFG;
        if (hooks) f |= ICV6_FLAG_HOOKS_ACTIVE;
        if (cfg_err) f |= ICV6_FLAG_CONFIG_ERROR;
        if (res_fail) f |= ICV6_FLAG_RESOLVE_FAILED;
        if (snap.searching) f |= ICV6_FLAG_SEARCHING;
        s->flags = f;
        put32(s->local_vip, snap.local_vip);
        put32(s->host_vip, kHostVip);
        s->patch_status = patch;
        s->config_reload_count = reloads;
        s->config_seq = c.config_seq;
        s->host_epoch = snap.epoch;
        s->last_wsa_error = g_last_wsa.load();
        s->last_update_unix_ms = unix_ms();
        s->tx_packets = snap.stats.tx_packets;
        s->rx_packets = snap.stats.rx_packets;
        s->tx_bytes = snap.stats.tx_bytes;
        s->rx_bytes = snap.stats.rx_bytes;
        s->relayed_packets = snap.stats.relayed;
        s->direct_packets = snap.stats.direct;
        s->broadcast_fanout_packets = snap.stats.fanout;
        s->dropped_packets = snap.stats.dropped + g_unmanaged_drops.load() + g_relay->drops();
        /* NIC status (v3). */
        s->nic_mode = nic_pinned ? ICV6_NIC_MODE_PINNED : ICV6_NIC_MODE_AUTO;
        s->nic_status = nic_failed ? ICV6_NIC_STATUS_FAILED
                                   : (nic_pinned ? ICV6_NIC_STATUS_OK : ICV6_NIC_STATUS_UNKNOWN);
        s->nic_if_index4 = nic_if4;
        s->nic_if_index6 = nic_if6;
        s->nic_drops = (uint32_t)g_nic_drops.load();
        s->nic_send_fail = (uint32_t)g_nic_send_fail.load();
        s->nic_no_meta = (uint32_t)g_nic_no_meta.load();
        s->dll_version = ICV6_DLL_VERSION;
        s->host_rtt_ms = snap.host_rtt;
        s->game_port = snap.game_port;
        s->lobby_port = snap.lobby_port;
        copy_utf8(s->host_address, sizeof(s->host_address), c.host_address.c_str());
        copy_utf8(s->log_path, sizeof(s->log_path), log_path.c_str());
        copy_utf8(s->last_error_msg, sizeof(s->last_error_msg), last_err.empty() ? warning_msg.c_str() : last_err.c_str());
        uint32_t n = (uint32_t)std::min<size_t>(snap.peers.size(), ICV6_MAX_PEERS);
        memset(s->peers, 0, sizeof(s->peers));
        for (uint32_t i = 0; i < n; i++) {
            const PeerView &v = snap.peers[i];
            ICV6PeerInfo &p = s->peers[i];
            put32(p.vip, v.vip);
            p.link_type = v.link;
            p.state = v.state;
            p.is_host = v.is_host ? 1 : 0;
            p.addr_family = v.ep.is_relay() ? 0 : v.ep.family;
            p.port = v.ep.is_relay() ? 0 : v.ep.port;
            p.rtt_ms = v.rtt;
            p.last_seen_ago_ms = v.last_seen_ago;
            p.tx_packets = v.tx_packets;
            p.rx_packets = v.rx_packets;
            p.tx_bytes = v.tx_bytes;
            p.rx_bytes = v.rx_bytes;
            memcpy(p.real_addr, v.ep.addr, 16);
            copy_utf8(p.real_addr_str, sizeof(p.real_addr_str), v.ep.valid() ? v.ep.str().c_str() : "");
        }
        s->peer_count = n;
    });
}

/* ======================= threads ======================= */

/* True while a relay session is armed and no terminal outcome (Ready, timeout,
 * Disconnected) has been reached. The runtime only waits on the relay pipe in
 * that window; after a Dead/Ready outcome poll_relay just drains frames. */
static bool relay_waiting() { return g_cloud_state.load() == ICV6_DLL_INIT && g_relay_wait.load() == RELAY_WAIT_READY; }

static void poll_relay() {
    if (!g_cloud) return;
    SrwExclusive relay_dispatch(&g_relay_dispatch_lock);
    RelayFrame frame;
    for (int i = 0; i < 64 && g_relay->pop(frame); ++i) {
        const auto &header = frame.header;
        const uint8_t *payload = frame.payload.data();
        switch (header.kind) {
        case RelayKind::Ready:
            if (g_engine->relay_ready(get32(payload), get32(payload + 4))) {
                g_cloud_state = ICV6_DLL_READY;
                g_relay_wait = RELAY_WAIT_NONE;
                CsGuard g(g_cfg_cs);
                g_last_error.clear();
                g_cloud_error.clear();
                LOGI("cloud relay pipe ready");
            }
            break;
        case RelayKind::Data:
            g_engine->on_relay_receive(header.channel, header.peer, payload, header.len, now_ms());
            break;
        case RelayKind::PeerGone:
            if (g_engine->relay_peer_gone(get32(payload), now_ms())) {
                /* The relay host went away. The relay pipe itself is still
                 * alive, so this is a recoverable cloud warning, not a terminal
                 * failure: the next Ready (or the same host rejoining) clears it. */
                g_relay_wait = RELAY_WAIT_FAILED;
                g_relay->stop();
                g_active_relay = {};
                g_cloud_state = ICV6_DLL_INIT;
                CsGuard g(g_cfg_cs);
                g_cloud_error = "Cloud relay host disconnected";
                LOGI("%s", g_cloud_error.c_str());
            }
            break;
        case RelayKind::Disconnected:
            g_cloud_state = ICV6_DLL_ERROR;
            g_relay_wait = RELAY_WAIT_FAILED;
            g_engine->relay_disconnected();
            g_active_relay = {};
            {
                CsGuard g(g_cfg_cs);
                /* Terminal for this relay session: the pipe is gone. */
                g_last_error = "Cloud relay pipe disconnected (" + std::to_string(get32(payload)) + ")";
                g_cloud_error.clear();
                LOGE("%s", g_last_error.c_str());
            }
            break;
        case RelayKind::Error: {
            /* Broker-reported error frame: the pipe stays open and Ready may
             * still follow, so keep it as a recoverable cloud warning. */
            CsGuard g(g_cfg_cs);
            g_cloud_error = "Cloud relay broker error (" + std::to_string(get32(payload)) + ")";
            LOGE("%s", g_cloud_error.c_str());
            break;
        }
        default:
            break;
        }
        g_ipc_dirty = true;
    }
    /* A relay still waiting for Ready after the transport handshake window is
     * a terminal failure of this relay session. */
    if (g_cloud_state.load() == ICV6_DLL_INIT && g_relay_wait.load() == RELAY_WAIT_READY &&
        now_ms() - g_relay_wait_since >= kRelayReadyTimeoutMs) {
        g_cloud_state = ICV6_DLL_ERROR;
        g_relay_wait = RELAY_WAIT_FAILED;
        g_relay->stop();
        g_active_relay = {};
        CsGuard g(g_cfg_cs);
        g_last_error = "Cloud relay Ready timed out";
        g_cloud_error.clear();
        LOGE("%s", g_last_error.c_str());
        g_ipc_dirty = true;
    }
}

static void worker_poll_once(uint8_t *buf, size_t bufsz) {
    struct Entry {
        SOCKET sock;
        int chan;
        int family; /* 4 for the game socket, 6 for the IPv6 companion */
        MSPtr ms;
    };
    std::vector<Entry> socks;
    CsGuard pg(g_poll_cs);
    {
        CsGuard policy(g_cfg_cs);
        SrwShared g(&g_reg_lock);
        for (auto &kv : g_by_chan) {
            if (g_cloud || channel_blocked(*kv.second)) continue;
            socks.push_back({kv.second->s, kv.first, 4, kv.second});
            SOCKET s6 = kv.second->s6.load();
            if (s6 != INVALID_SOCKET) socks.push_back({s6, kv.first, 6, kv.second});
        }
    }
    if (socks.empty()) {
        WaitForSingleObject(g_wake, 20);
        return;
    }
    fd_set rd;
    FD_ZERO(&rd);
    for (auto &e : socks)
        if (rd.fd_count < FD_SETSIZE) rd.fd_array[rd.fd_count++] = e.sock;
    TIMEVAL tv = {0, 5000};
    int r = o_select(0, &rd, NULL, NULL, &tv);
    if (r == SOCKET_ERROR) {
        int e = WSAGetLastError();
        if (e != WSAENOTSOCK && e != WSAEINVAL) LOGD("worker: select error %d", e);
        Sleep(1);
        return;
    }
    if (r == 0) return;
    for (auto &e : socks) {
        bool ready = false;
        for (u_int i = 0; i < rd.fd_count; i++)
            if (rd.fd_array[i] == e.sock) { ready = true; break; }
        if (!ready) continue;
        sockaddr_storage ss;
        int sl = sizeof(ss);
        int n;
        {
            CsGuard policy(g_cfg_cs);
            if (g_cloud || channel_blocked(*e.ms)) continue;
            if (g_nic_pinned) {
                /* Pinned: receive with pktinfo and filter by ingress ifIndex + local dest. */
                RecvMeta meta;
                n = RecvWithPktInfo(e.sock, e.family, buf, (int)bufsz, (sockaddr *)&ss, &sl, meta);
                if (n != SOCKET_ERROR) {
                    if (!meta.has_pktinfo) {
                        g_nic_no_meta.fetch_add(1);
                        continue;
                    }
                    if (!MetaMatches(g_resolved_nic, e.family, meta)) {
                        g_nic_drops.fetch_add(1);
                        continue;
                    }
                }
            } else {
                n = o_recvfrom(e.sock, (char *)buf, (int)bufsz, 0, (sockaddr *)&ss, &sl);
            }
        }
        if (n == SOCKET_ERROR) {
            int err = WSAGetLastError();
            if (err != WSAECONNRESET && err != WSAEWOULDBLOCK && err != WSAEMSGSIZE && err != WSAENOTSOCK) {
                g_last_wsa = err;
                LOGD("worker: recv error %d on channel %d", err, e.chan);
            }
            continue;
        }
        Endpoint from = Endpoint::from_sockaddr((sockaddr *)&ss, sl);
        if (!from.valid()) continue;
        g_engine->on_real_receive(e.chan, from, buf, n, now_ms());
        if (is_overlay(buf, n) && buf[6] >= 0x10) g_ipc_dirty = true;
    }
}

static DWORD WINAPI control_thread(LPVOID) {
    uint64_t last_mtime = config_mtime();
    uint64_t last_bcast = now_ms(), last_resolve = now_ms();
    while (!g_stop) {
        HANDLE ev = ipc_reload_event();
        DWORD w = ev ? WaitForSingleObject(ev, 500) : (Sleep(500), WAIT_TIMEOUT);
        if (g_stop) break;
        bool force = w == WAIT_OBJECT_0 || g_force_reload.exchange(false);
        uint64_t mt = config_mtime();
        if (force || mt != last_mtime) {
            last_mtime = mt;
            reload_config(true);
            publish_ipc();
        }
        uint64_t now = now_ms();
        if (now - last_bcast >= 10000) {
            refresh_broadcasts();
            last_bcast = now;
        }
        if (now - last_resolve >= 60000) {
            re_resolve_host();
            last_resolve = now;
        }
    }
    return 0;
}

static void close_all_managed() {
    std::vector<MSPtr> all;
    {
        SrwExclusive g(&g_reg_lock);
        for (auto &kv : g_by_chan) all.push_back(kv.second);
        g_by_chan.clear();
        g_by_sock.clear();
        g_rejected.clear();
        g_reg_count = 0;
    }
    for (auto &ms : all) {
        ms->closed = true;
        SetEvent(ms->ev);
        SOCKET s6 = ms->s6.exchange(INVALID_SOCKET);
        if (s6 != INVALID_SOCKET) o_closesocket(s6);
    }
}

DWORD WINAPI icv6_runtime_thread(LPVOID param) {
    HMODULE ref = (HMODULE)param; /* reference taken in DllMain, released below */
    g_module = ref;
    g_running = true;
    DWORD pid = GetCurrentProcessId();

    wchar_t mname[64];
    swprintf(mname, 64, L"Local\\InjCiv6Mutex_%lu", (unsigned long)pid);
    HANDLE mtx = CreateMutexW(ipc_security_attributes(), FALSE, mname);
    DWORD wr = mtx ? WaitForSingleObject(mtx, 5000) : WAIT_FAILED;
    if (wr != WAIT_OBJECT_0 && wr != WAIT_ABANDONED) {
        /* another injciv6 instance is active in this process */
        if (mtx) CloseHandle(mtx);
        g_running = false;
        FreeLibraryAndExitThread(ref, 0);
    }

    WSADATA wsa;
    WSAStartup(MAKEWORD(2, 2), &wsa);
    resolve_originals();
    g_wake = CreateEventW(NULL, FALSE, FALSE, NULL);

    {
        Config c;
        std::string err;
        load_config(c, err);
        log_set_level(c.log_level);
    }
    g_log_path = config_dir() + L"\\" + ICV6_LOG_FILE;
    log_open(g_log_path);
    if (ipc_open(pid)) log_set_sink(ipc_log_line);
    g_game_kind = detect_game_kind();
    LOGI("injciv6 v0.4.2 (%s) loaded into pid %lu, game: %s", sizeof(void *) == 8 ? "x64" : "x86",
         (unsigned long)pid,
         g_game_kind == ICV6_GAME_DX12 ? "CivilizationVI_DX12" : (g_game_kind == ICV6_GAME_DX11 ? "CivilizationVI DX11"
                                                                                                : "other process"));

    g_relay = new RelayTransport;
    g_engine = new OverlayEngine(&g_io);
    /* Initialize MinHook & Winsock trampolines before reload_config() so Patch 3
     * can create its hook cleanly (Winsock detours stay pass-through until
     * g_hooks_on = ok below). */
    const bool ok = install_hooks();
    reload_config(false);
    g_hooks_on = ok;
    if (ok) LOGI("hook: Winsock hooks active");
    else {
        CsGuard g(g_cfg_cs);
        g_last_error = "Winsock Hook 安装失败，请查看日志";
    }
    /* Serve the relay pipe once before the first publish so a quick Ready is
     * already reflected in the INIT -> READY state instead of ERROR. */
    if (ok && relay_waiting()) poll_relay();
    publish_ipc();

    HANDLE ctl = CreateThread(NULL, 0, control_thread, NULL, 0, NULL);

    std::vector<uint8_t> buf(65536);
    uint64_t last_tick = 0, last_pub = 0;
    for (;;) {
        while (!g_stop) {
            poll_relay();
            if (ok && g_reg_count.load() > 0) {
                worker_poll_once(buf.data(), buf.size());
            } else if (ok || g_stop) {
                WaitForSingleObject(g_wake, 20);
            } else {
                /* Hooks could not be installed: no relay can become Ready, so a
                 * bounded wait keeps the relay handshake timing out into ERROR. */
                WaitForSingleObject(g_wake, 200);
            }
            uint64_t now = now_ms();
            if (now - last_tick >= 20) {
                g_engine->tick(now);
                last_tick = now;
            }
            if (g_ipc_dirty.exchange(false) || now - last_pub >= 200) {
                publish_ipc();
                last_pub = now;
            }
        }

        /* ---------- shutdown ---------- */
        LOGI("injciv6 unloading...");
        if (ipc_reload_event()) SetEvent(ipc_reload_event());
        if (ctl) {
            if (WaitForSingleObject(ctl, 10000) != WAIT_OBJECT_0) {
                LOGE("control thread still running; retaining runtime, retry unload");
                while (WaitForSingleObject(ctl, 1000) != WAIT_OBJECT_0) Sleep(20);
            }
            CloseHandle(ctl);
            ctl = NULL;
        }
        /* An unload that may be refused below leaves the detours disabled:
         * callers fall through to the real Winsock functions until a retry. */
        g_hooks_on = false;
        bool drained = true;
        /* Wake any threads blocked inside d_select / d_recvfrom before waiting for inflight detours */
        {
            std::vector<int> chans;
            {
                SrwShared g(&g_reg_lock);
                for (auto &kv : g_by_chan) {
                    chans.push_back(kv.first);
                    SetEvent(kv.second->ev);
                }
            }
            drained = drain_hooks(5000);
            if (drained) {
                g_relay->stop();
                g_engine->relay_disconnected();
                for (int ch : chans) g_engine->close_channel(ch, now_ms());
            }
        }
        /* Revert byte patches and remove Patch 3 MinHook detour before MH_Uninitialize().
         * The broadcast detour has its own in-flight count (enginepatch.cpp): when
         * those calls are still running, engine_patch_shutdown retains the hook,
         * the function pointers and MinHook state so none of them return into
         * freed code. */
        if (drained && (g_game_kind == ICV6_GAME_DX11 || g_game_kind == ICV6_GAME_DX12)) {
            g_patch_status = engine_patch_shutdown();
            if (!engine_patch_shutdown_complete()) drained = false;
        }
        if (!drained) {
            /* Refuse to unload: keep the relay, engine, managed sockets and
             * module references alive. The unload request returns failure, the
             * injector keeps its LoadLibrary reference, and a later request
             * retries once the pending async work has drained. */
            g_stop = false;
            g_force_reload = false;
            /* Re-arm the Winsock detours that drain_hooks disabled; the MinHook
             * trampolines and state are still intact. */
            if (ok && g_mh_initialized) MH_EnableHook(MH_ALL_HOOKS);
            g_hooks_on = ok;
            publish_ipc();
            LOGI("injciv6 unload refused: asynchronous work still pending; runtime kept alive");
            ctl = CreateThread(NULL, 0, control_thread, NULL, 0, NULL);
            continue; /* resume the main loop until the next stop request */
        }
        break;
    }
    remove_hooks();
    close_all_managed();
    publish_ipc();
    LOGI("injciv6 unloaded cleanly");
    log_set_sink(NULL);
    ipc_close();
    log_close();
    delete g_engine;
    g_engine = NULL;
    delete g_relay;
    g_relay = nullptr;
    if (g_wake) CloseHandle(g_wake);
    g_wake = NULL;
    WSACleanup();
    ReleaseMutex(mtx);
    CloseHandle(mtx);
    g_running = false;
    FreeLibraryAndExitThread(ref, 0);
    return 0;
}

void icv6_set_runtime_thread(HANDLE h) { g_rt_thread.store(h, std::memory_order_release); }

void icv6_request_stop() {
    g_stop = true;
    // Runtime polls every 20 ms. A retry must not signal a closing wake handle.
}

bool icv6_request_stop_and_wait(DWORD timeout_ms) {
    static SRWLOCK stopping = SRWLOCK_INIT;
    if (!TryAcquireSRWLockExclusive(&stopping)) return false;
    HANDLE t = g_rt_thread.load();
    if (t) icv6_request_stop();
    const bool done = t && WaitForSingleObject(t, timeout_ms) == WAIT_OBJECT_0;
    if (done) CloseHandle(g_rt_thread.exchange(NULL));
    ReleaseSRWLockExclusive(&stopping);
    return done;
}

bool icv6_hooks_active() { return g_hooks_on.load(); }

void icv6_request_reload() {
    g_force_reload = true;
    HANDLE ev = ipc_reload_event();
    if (ev) SetEvent(ev);
}

bool icv6_runtime_running() { return g_running.load(); }

void icv6_detach_fallback() {
    engine_patch_disable_fast();
    if (g_mh_initialized) {
        g_hooks_on = false;
        MH_DisableHook(MH_ALL_HOOKS);
        MH_Uninitialize();
        g_mh_initialized = false;
    }
}
