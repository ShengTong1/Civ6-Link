/*
 * injciv6 v2 - NIC policy implementation (see nic_policy.h).
 */
#include "nic_policy.h"

#include <iphlpapi.h>
#include <mswsock.h>
#include <windows.h>

#include <stdio.h>
#include <string.h>

#include <string>

/* Some Windows SDKs do not define IPV6_RECVPKTINFO; on Windows it shares the
 * value of IPV6_PKTINFO (19) for the receive-side pktinfo option. */
#ifndef IPV6_RECVPKTINFO
#define IPV6_RECVPKTINFO 19
#endif

#pragma comment(lib, "iphlpapi.lib")
#pragma comment(lib, "ws2_32.lib")

namespace icv6 {

/* ---- WSARecvMsg / WSASendMsg must be fetched via WSAIoctl (not exported by name) ---- */
typedef INT(WSAAPI *LPFN_WSARECVMSG)(SOCKET, LPWSAMSG, LPDWORD, LPWSAOVERLAPPED, LPWSAOVERLAPPED_COMPLETION_ROUTINE);
typedef INT(WSAAPI *LPFN_WSASENDMSG)(SOCKET, LPWSAMSG, DWORD, LPDWORD, LPWSAOVERLAPPED,
                                    LPWSAOVERLAPPED_COMPLETION_ROUTINE);

static LPFN_WSARECVMSG g_wsarecvmsg = NULL;
static LPFN_WSASENDMSG g_wsasendmsg = NULL;
static bool g_ext_loaded = false;

static void load_extensions() {
    if (g_ext_loaded) return;
    g_ext_loaded = true;
    SOCKET s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    if (s != INVALID_SOCKET) {
        GUID guid_recv = WSAID_WSARECVMSG;
        GUID guid_send = WSAID_WSASENDMSG;
        DWORD bytes = 0;
        WSAIoctl(s, SIO_GET_EXTENSION_FUNCTION_POINTER, &guid_recv, sizeof(guid_recv), &g_wsarecvmsg,
                 sizeof(g_wsarecvmsg), &bytes, NULL, NULL);
        WSAIoctl(s, SIO_GET_EXTENSION_FUNCTION_POINTER, &guid_send, sizeof(guid_send), &g_wsasendmsg,
                 sizeof(g_wsasendmsg), &bytes, NULL, NULL);
        closesocket(s);
    }
}

/* ---- parsing helpers ---- */

NICMode ParseNICMode(const std::string &s) {
    if (s == "pinned" || s == "fixed" || s == "manual") return NIC_PINNED;
    return NIC_AUTO;
}

NICPolicy MakeNICPolicy(const std::string &mode, const std::string &adapter_id, const std::string &ipv4,
                        const std::string &ipv6) {
    NICPolicy p;
    p.mode = ParseNICMode(mode);
    p.adapter_id = adapter_id;
    p.ipv4 = ipv4;
    p.ipv6 = ipv6;
    return p;
}

static std::string trim(const std::string &s) {
    size_t b = s.find_first_not_of(" \t\r\n");
    if (b == std::string::npos) return std::string();
    size_t e = s.find_last_not_of(" \t\r\n");
    return s.substr(b, e - b + 1);
}

static bool parse_ipv4(const std::string &s, uint32_t &out_be) {
    std::string t = trim(s);
    if (t.empty()) return false;
    IN_ADDR a;
    if (InetPtonA(AF_INET, t.c_str(), &a) != 1) return false;
    out_be = a.S_un.S_addr; /* already network byte order */
    return true;
}

static bool parse_ipv6(const std::string &s, uint8_t out[16], std::string &zone) {
    std::string t = trim(s);
    zone.clear();
    size_t pct = t.find('%');
    if (pct != std::string::npos) {
        zone = t.substr(pct + 1);
        t = t.substr(0, pct);
    }
    if (t.empty()) return false;
    IN6_ADDR a;
    if (InetPtonA(AF_INET6, t.c_str(), &a) != 1) return false;
    memcpy(out, &a, 16);
    return true;
}

/* ---- adapter enumeration ---- */

struct FoundAdapter {
    bool found = false;
    std::string id;
    std::string name;
    bool up = false;
    uint32_t if_index4 = 0;
    uint32_t if_index6 = 0;
    /* candidate unicast addresses */
    struct U {
        int family;
        uint32_t v4_be; /* for family 4 */
        uint8_t v6[16]; /* for family 6 */
        uint8_t prefix;
        uint32_t scope; /* IPv6 link-local scope */
        bool dad_ok;
        bool temporary;
    };
    std::vector<U> addrs;
};

static std::string guid_to_string(const char *name) {
    /* AdapterName is "{XXXXXXXX-XXXX-XXXX-XXXX-XXXXXXXXXXXX}" ASCII. */
    if (!name) return std::string();
    std::string s(name);
    /* normalize to upper case */
    for (size_t i = 0; i < s.size(); i++) s[i] = (char)toupper((unsigned char)s[i]);
    return s;
}

static bool find_adapter(const std::string &want_id, FoundAdapter &out) {
    ULONG size = 16 * 1024;
    std::vector<BYTE> buf;
    ULONG r = ERROR_BUFFER_OVERFLOW;
    for (int i = 0; i < 4 && r == ERROR_BUFFER_OVERFLOW; i++) {
        buf.resize(size);
        r = GetAdaptersAddresses(AF_UNSPEC,
                                 GAA_FLAG_SKIP_ANYCAST | GAA_FLAG_SKIP_MULTICAST | GAA_FLAG_SKIP_DNS_SERVER |
                                     GAA_FLAG_INCLUDE_GATEWAYS,
                                 NULL, (PIP_ADAPTER_ADDRESSES)buf.data(), &size);
    }
    if (r != NO_ERROR) return false;
    std::string want = want_id;
    for (size_t i = 0; i < want.size(); i++) want[i] = (char)toupper((unsigned char)want[i]);
    for (PIP_ADAPTER_ADDRESSES a = (PIP_ADAPTER_ADDRESSES)buf.data(); a; a = a->Next) {
        std::string id = guid_to_string(a->AdapterName);
        if (id != want) continue;
        out.found = true;
        out.id = id;
        if (a->FriendlyName) {
            int n = WideCharToMultiByte(CP_UTF8, 0, a->FriendlyName, -1, NULL, 0, NULL, NULL);
            if (n > 1) {
                std::string nm(n - 1, 0);
                WideCharToMultiByte(CP_UTF8, 0, a->FriendlyName, -1, &nm[0], n, NULL, NULL);
                out.name = nm;
            }
        }
        out.up = a->OperStatus == IfOperStatusUp;
        out.if_index4 = a->IfIndex;
        out.if_index6 = a->Ipv6IfIndex;
        for (PIP_ADAPTER_UNICAST_ADDRESS u = a->FirstUnicastAddress; u; u = u->Next) {
            if (!u->Address.lpSockaddr) continue;
            FoundAdapter::U e;
            memset(&e, 0, sizeof(e));
            e.prefix = u->OnLinkPrefixLength;
            e.dad_ok = IsPreferredAddress(u->DadState);
            e.temporary = (u->SuffixOrigin == IpSuffixOriginRandom);
            if (u->Address.lpSockaddr->sa_family == AF_INET) {
                const sockaddr_in *s4 = (const sockaddr_in *)u->Address.lpSockaddr;
                e.family = 4;
                e.v4_be = s4->sin_addr.S_un.S_addr;
            } else if (u->Address.lpSockaddr->sa_family == AF_INET6) {
                const sockaddr_in6 *s6 = (const sockaddr_in6 *)u->Address.lpSockaddr;
                e.family = 6;
                memcpy(e.v6, &s6->sin6_addr, 16);
                e.scope = a->Ipv6IfIndex;
            } else {
                continue;
            }
            out.addrs.push_back(e);
        }
        return true;
    }
    return false;
}

static bool is_link_local_v6(const uint8_t a[16]) { return a[0] == 0xfe && (a[1] & 0xc0) == 0x80; }

/* Pick the primary (stable preferred) address of a family from the found adapter. */
static bool pick_source(const FoundAdapter &fa, int family, FoundAdapter::U &out) {
    bool have_temp = false;
    FoundAdapter::U temp;
    for (size_t i = 0; i < fa.addrs.size(); i++) {
        const FoundAdapter::U &e = fa.addrs[i];
        if (e.family != family || !e.dad_ok) continue;
        if (e.temporary) {
            if (!have_temp) {
                temp = e;
                have_temp = true;
            }
            continue;
        }
        out = e;
        return true;
    }
    if (have_temp) {
        out = temp;
        return true;
    }
    return false;
}

ResolvedNIC ResolvePinnedNIC(const NICPolicy &policy) {
    ResolvedNIC r;
    if (policy.mode != NIC_PINNED) {
        r.error = "policy is not pinned";
        return r;
    }
    if (trim(policy.adapter_id).empty()) {
        r.error = "固定网卡模式必须指定网卡";
        return r;
    }
    FoundAdapter fa;
    if (!find_adapter(policy.adapter_id, fa)) {
        r.error = "未找到所选网卡（可能已拔出、禁用或重装，请重新选择）";
        return r;
    }
    r.adapter_id = fa.id;
    r.name = fa.name;
    r.if_index4 = fa.if_index4;
    r.if_index6 = fa.if_index6;
    if (!fa.up) {
        r.error = "所选网卡未启用：" + fa.name;
        return r;
    }

    /* IPv4 */
    if (!trim(policy.ipv4).empty()) {
        uint32_t want = 0;
        if (!parse_ipv4(policy.ipv4, want)) {
            r.error = "IPv4 地址无效：" + policy.ipv4;
            return r;
        }
        bool ok = false;
        for (size_t i = 0; i < fa.addrs.size(); i++) {
            if (fa.addrs[i].family == 4 && fa.addrs[i].dad_ok && fa.addrs[i].v4_be == want) {
                r.ipv4 = want;
                r.ipv4_prefix = fa.addrs[i].prefix;
                ok = true;
                break;
            }
        }
        if (!ok) {
            r.error = "所选网卡上不存在该 IPv4 地址：" + policy.ipv4;
            return r;
        }
        r.has_ipv4 = true;
    } else {
        FoundAdapter::U u;
        if (pick_source(fa, 4, u)) {
            r.ipv4 = u.v4_be;
            r.ipv4_prefix = u.prefix;
            r.has_ipv4 = true;
        }
    }

    /* IPv6 */
    if (!trim(policy.ipv6).empty()) {
        uint8_t want[16];
        std::string zone;
        if (!parse_ipv6(policy.ipv6, want, zone)) {
            r.error = "IPv6 地址无效：" + policy.ipv6;
            return r;
        }
        bool ok = false;
        for (size_t i = 0; i < fa.addrs.size(); i++) {
            if (fa.addrs[i].family == 6 && fa.addrs[i].dad_ok && memcmp(fa.addrs[i].v6, want, 16) == 0) {
                memcpy(r.ipv6, want, 16);
                r.ipv6_prefix = fa.addrs[i].prefix;
                ok = true;
                break;
            }
        }
        if (!ok) {
            r.error = "所选网卡上不存在该 IPv6 地址：" + policy.ipv6;
            return r;
        }
        r.has_ipv6 = true;
        if (is_link_local_v6(r.ipv6)) {
            /* Link-local scope must be resolved locally, never taken from peer. */
            if (!zone.empty()) {
                char *end = NULL;
                unsigned long z = strtoul(zone.c_str(), &end, 10);
                bool zone_ok = (end && *end == 0 && (uint32_t)z == r.if_index6) || zone == fa.name;
                if (!zone_ok) {
                    r.error = "IPv6 scope 与本机网卡不符：" + zone;
                    return r;
                }
            }
            r.scope_id = r.if_index6;
        }
    } else {
        FoundAdapter::U u;
        if (pick_source(fa, 6, u)) {
            memcpy(r.ipv6, u.v6, 16);
            r.ipv6_prefix = u.prefix;
            r.has_ipv6 = true;
            if (is_link_local_v6(r.ipv6)) r.scope_id = r.if_index6;
        }
    }

    if (!r.has_ipv4 && !r.has_ipv6) {
        r.error = "所选网卡没有可用地址：" + fa.name;
        return r;
    }
    r.valid = true;
    return r;
}

/* ---- socket configuration ---- */

bool IsPreferredAddress(int dad_state) {
    return dad_state == IpDadStatePreferred;
}

bool ConfigureManagedSocket(SOCKET s, int family, const ResolvedNIC &nic, std::string &err) {
    if (!nic.valid) {
        err = "网卡未解析";
        return false;
    }
    if (family == 4) {
        if (!nic.has_ipv4 || nic.if_index4 == 0) {
            err = "所选网卡没有可用 IPv4 地址或接口索引";
            return false;
        }
        /* IP_UNICAST_IF requires the ifIndex in NETWORK byte order. */
        uint32_t idx_be = htonl(nic.if_index4);
        if (setsockopt(s, IPPROTO_IP, IP_UNICAST_IF, (const char *)&idx_be, sizeof(idx_be)) != 0) {
            err = "设置 IP_UNICAST_IF 失败";
            return false;
        }
        BOOL on = TRUE;
        if (setsockopt(s, IPPROTO_IP, IP_PKTINFO, (const char *)&on, sizeof(on)) != 0) {
            err = "开启 IP_PKTINFO 失败";
            return false;
        }
    } else if (family == 6) {
        if (!nic.has_ipv6 || nic.if_index6 == 0) {
            err = "所选网卡没有可用 IPv6 地址或接口索引";
            return false;
        }
        /* IPV6_UNICAST_IF requires the ifIndex in HOST byte order. */
        DWORD idx = nic.if_index6;
        if (setsockopt(s, IPPROTO_IPV6, IPV6_UNICAST_IF, (const char *)&idx, sizeof(idx)) != 0) {
            err = "设置 IPV6_UNICAST_IF 失败";
            return false;
        }
        DWORD on = 1;
        if (setsockopt(s, IPPROTO_IPV6, IPV6_RECVPKTINFO, (const char *)&on, sizeof(on)) != 0) {
            err = "开启 IPV6_RECVPKTINFO 失败";
            return false;
        }
    } else {
        err = "未知地址族";
        return false;
    }
    return true;
}

bool ReadBackUnicastIf(SOCKET s, int family, uint32_t &if_index) {
    if (family == 4) {
        uint32_t v = 0;
        int l = sizeof(v);
        if (getsockopt(s, IPPROTO_IP, IP_UNICAST_IF, (char *)&v, &l) != 0) return false;
        /* Windows returns IP_UNICAST_IF from getsockopt in HOST byte order
         * (setsockopt takes network order); do not byte-swap here. */
        if_index = v;
        return true;
    }
    if (family == 6) {
        DWORD v = 0;
        int l = sizeof(v);
        if (getsockopt(s, IPPROTO_IPV6, IPV6_UNICAST_IF, (char *)&v, &l) != 0) return false;
        if_index = (uint32_t)v;
        return true;
    }
    return false;
}

/* ---- send ---- */

static bool prefix_matches(const uint8_t *address, const uint8_t *prefix, unsigned bits) {
    const unsigned bytes = bits / 8;
    const unsigned remaining = bits % 8;
    if (memcmp(address, prefix, bytes) != 0) return false;
    if (remaining == 0) return true;
    const unsigned mask = 0xffu << (8 - remaining);
    return ((address[bytes] ^ prefix[bytes]) & mask) == 0;
}

static bool pinned_route_matches(SOCKADDR_INET &dest, uint32_t index) {
    const bool v4 = dest.si_family == AF_INET;
    const uint8_t *address = v4 ? (const uint8_t *)&dest.Ipv4.sin_addr : dest.Ipv6.sin6_addr.u.Byte;
    const bool group = v4 ? ((address[0] & 0xf0) == 0xe0 || dest.Ipv4.sin_addr.s_addr == INADDR_BROADCAST)
                          : IN6_IS_ADDR_MULTICAST(&dest.Ipv6.sin6_addr);
    if (!group) {
        DWORD best = 0;
        if (GetBestInterfaceEx((sockaddr *)&dest, &best) != NO_ERROR || best != index) return false;
    }

    // An unreachable on-link peer can make the best-interface lookup return a
    // less specific route. Reject that fallback even if it uses the selected NIC.
    PMIB_IPFORWARD_TABLE2 table = NULL;
    if (GetIpForwardTable2(dest.si_family, &table) != NO_ERROR) return false;
    int longest = -1, selected = -1;
    for (ULONG i = 0; i < table->NumEntries; ++i) {
        const MIB_IPFORWARD_ROW2 &row = table->Table[i];
        const SOCKADDR_INET &prefix = row.DestinationPrefix.Prefix;
        const int bits = row.DestinationPrefix.PrefixLength;
        if (prefix.si_family != dest.si_family || bits > (v4 ? 32 : 128)) continue;
        const uint8_t *bytes = v4 ? (const uint8_t *)&prefix.Ipv4.sin_addr : prefix.Ipv6.sin6_addr.u.Byte;
        if (!prefix_matches(address, bytes, bits)) continue;
        if (bits > longest) longest = bits;
        if (row.InterfaceIndex == index && bits > selected) selected = bits;
    }
    FreeMibTable(table);
    return selected >= 0 && selected == longest;
}

static bool pinned_destination(int family, const ResolvedNIC &nic, const sockaddr *to, int tolen,
                               SOCKADDR_INET &dest) {
    uint32_t index;
    if (nic.valid && to && family == 4 && tolen >= (int)sizeof(sockaddr_in) && to->sa_family == AF_INET &&
        nic.has_ipv4 && nic.if_index4 != 0 && ((const sockaddr_in *)to)->sin_addr.s_addr != INADDR_ANY) {
        dest.Ipv4 = *(const sockaddr_in *)to;
        index = nic.if_index4;
    } else if (nic.valid && to && family == 6 && tolen >= (int)sizeof(sockaddr_in6) && to->sa_family == AF_INET6 &&
               nic.has_ipv6 && nic.if_index6 != 0) {
        dest.Ipv6 = *(const sockaddr_in6 *)to;
        index = nic.if_index6;
        if (IN6_IS_ADDR_V4MAPPED(&dest.Ipv6.sin6_addr) || IN6_IS_ADDR_UNSPECIFIED(&dest.Ipv6.sin6_addr)) {
            WSASetLastError(WSAEINVAL);
            return false;
        }
        if (dest.Ipv6.sin6_scope_id != 0 && dest.Ipv6.sin6_scope_id != index) {
            WSASetLastError(WSAENETUNREACH);
            return false;
        }
        if (IN6_IS_ADDR_LINKLOCAL(&dest.Ipv6.sin6_addr) || IN6_IS_ADDR_MC_LINKLOCAL(&dest.Ipv6.sin6_addr) ||
            IN6_IS_ADDR_MC_NODELOCAL(&dest.Ipv6.sin6_addr)) dest.Ipv6.sin6_scope_id = index;
    } else {
        WSASetLastError(WSAEINVAL);
        return false;
    }
    if (!pinned_route_matches(dest, index)) {
        WSASetLastError(WSAENETUNREACH);
        return false;
    }
    return true;
}

bool CheckPinnedDestination(int family, const ResolvedNIC &nic, const sockaddr *to, int tolen) {
    SOCKADDR_INET dest = {};
    return pinned_destination(family, nic, to, tolen, dest);
}

int SendPinned(SOCKET s, int family, const ResolvedNIC &nic, const sockaddr *to, int tolen, const uint8_t *data,
               int len) {
    SOCKADDR_INET dest = {};
    if (!pinned_destination(family, nic, to, tolen, dest)) return SOCKET_ERROR;
    tolen = family == 4 ? sizeof(dest.Ipv4) : sizeof(dest.Ipv6);
    load_extensions();
    if (!g_wsasendmsg) {
        WSASetLastError(WSAEOPNOTSUPP);
        return SOCKET_ERROR;
    }
    WSABUF buf;
    buf.buf = (CHAR *)data;
    buf.len = (ULONG)len;

    /* Control buffer holds one cmsg: header + pktinfo. */
    union {
        char raw[WSA_CMSG_SPACE(sizeof(IN_PKTINFO)) > WSA_CMSG_SPACE(sizeof(IN6_PKTINFO))
                      ? WSA_CMSG_SPACE(sizeof(IN_PKTINFO))
                      : WSA_CMSG_SPACE(sizeof(IN6_PKTINFO))];
        WSACMSGHDR align;
    } ctrl;
    memset(&ctrl, 0, sizeof(ctrl));

    WSAMSG msg;
    memset(&msg, 0, sizeof(msg));
    msg.name = (LPSOCKADDR)&dest;
    msg.namelen = tolen;
    msg.lpBuffers = &buf;
    msg.dwBufferCount = 1;

    if (family == 4) {
        msg.Control.buf = ctrl.raw;
        msg.Control.len = (ULONG)WSA_CMSG_SPACE(sizeof(IN_PKTINFO));
        WSACMSGHDR *h = (WSACMSGHDR *)ctrl.raw;
        h->cmsg_len = WSA_CMSG_LEN(sizeof(IN_PKTINFO));
        h->cmsg_level = IPPROTO_IP;
        h->cmsg_type = IP_PKTINFO;
        IN_PKTINFO *pi = (IN_PKTINFO *)WSA_CMSG_DATA(h);
        memset(pi, 0, sizeof(*pi));
        pi->ipi_addr.S_un.S_addr = nic.ipv4; /* exact source */
        pi->ipi_ifindex = nic.if_index4;
    } else {
        msg.Control.buf = ctrl.raw;
        msg.Control.len = (ULONG)WSA_CMSG_SPACE(sizeof(IN6_PKTINFO));
        WSACMSGHDR *h = (WSACMSGHDR *)ctrl.raw;
        h->cmsg_len = WSA_CMSG_LEN(sizeof(IN6_PKTINFO));
        h->cmsg_level = IPPROTO_IPV6;
        h->cmsg_type = IPV6_PKTINFO;
        IN6_PKTINFO *pi = (IN6_PKTINFO *)WSA_CMSG_DATA(h);
        memset(pi, 0, sizeof(*pi));
        memcpy(&pi->ipi6_addr, nic.ipv6, 16);
        pi->ipi6_ifindex = nic.if_index6;
    }

    DWORD sent = 0;
    if (g_wsasendmsg(s, &msg, 0, &sent, NULL, NULL) == SOCKET_ERROR) return SOCKET_ERROR;
    return (int)sent;
}

/* ---- receive ---- */

int RecvWithPktInfo(SOCKET s, int family, uint8_t *buf, int buflen, sockaddr *from, int *fromlen, RecvMeta &meta) {
    load_extensions();
    meta = RecvMeta();
    meta.family = family;
    if (!g_wsarecvmsg) {
        WSASetLastError(WSAEOPNOTSUPP);
        return SOCKET_ERROR;
    }
    WSABUF data;
    data.buf = (CHAR *)buf;
    data.len = (ULONG)buflen;

    union {
        char raw[WSA_CMSG_SPACE(sizeof(IN_PKTINFO)) > WSA_CMSG_SPACE(sizeof(IN6_PKTINFO))
                      ? WSA_CMSG_SPACE(sizeof(IN_PKTINFO))
                      : WSA_CMSG_SPACE(sizeof(IN6_PKTINFO))];
        WSACMSGHDR align;
    } ctrl;
    memset(&ctrl, 0, sizeof(ctrl));

    WSAMSG msg;
    memset(&msg, 0, sizeof(msg));
    msg.name = from;
    msg.namelen = fromlen ? *fromlen : 0;
    msg.lpBuffers = &data;
    msg.dwBufferCount = 1;
    msg.Control.buf = ctrl.raw;
    msg.Control.len = (ULONG)sizeof(ctrl.raw);

    DWORD recvd = 0;
    if (g_wsarecvmsg(s, &msg, &recvd, NULL, NULL) == SOCKET_ERROR) return SOCKET_ERROR;
    if (fromlen) *fromlen = (int)msg.namelen;

    for (WSACMSGHDR *h = WSA_CMSG_FIRSTHDR(&msg); h != NULL; h = WSA_CMSG_NXTHDR(&msg, h)) {
        if (family == 4 && h->cmsg_level == IPPROTO_IP && h->cmsg_type == IP_PKTINFO &&
            h->cmsg_len >= WSA_CMSG_LEN(sizeof(IN_PKTINFO))) {
            IN_PKTINFO *pi = (IN_PKTINFO *)WSA_CMSG_DATA(h);
            meta.has_pktinfo = true;
            meta.if_index = pi->ipi_ifindex;
            memcpy(meta.local_dst, &pi->ipi_addr.S_un.S_addr, 4);
        } else if (family == 6 && h->cmsg_level == IPPROTO_IPV6 && h->cmsg_type == IPV6_PKTINFO &&
                   h->cmsg_len >= WSA_CMSG_LEN(sizeof(IN6_PKTINFO))) {
            IN6_PKTINFO *pi = (IN6_PKTINFO *)WSA_CMSG_DATA(h);
            meta.has_pktinfo = true;
            meta.if_index = pi->ipi6_ifindex;
            memcpy(meta.local_dst, &pi->ipi6_addr, 16);
        }
    }
    return (int)recvd;
}

bool MetaMatches(const ResolvedNIC &nic, int family, const RecvMeta &meta) {
    if (!nic.valid) return false;
    if (!meta.has_pktinfo) return false; /* missing metadata -> never trust */
    if (family == 4) {
        uint32_t want_idx = nic.if_index4;
        if (want_idx == 0 || meta.if_index != want_idx) return false;
        uint32_t dst_be;
        memcpy(&dst_be, meta.local_dst, 4);
        /* allow limited broadcast 255.255.255.255 and directed broadcast */
        if (dst_be == 0xFFFFFFFFu) return true;
        if (nic.has_ipv4 && dst_be == nic.ipv4) return true;
        /* directed broadcast of the selected prefix */
        if (nic.has_ipv4 && nic.ipv4_prefix > 0 && nic.ipv4_prefix < 32) {
            uint32_t mask = nic.ipv4_prefix == 0 ? 0 : htonl(0xFFFFFFFFu << (32 - nic.ipv4_prefix));
            uint32_t bcast = (nic.ipv4 & mask) | ~mask;
            if (dst_be == bcast) return true;
        }
        return false;
    }
    if (family == 6) {
        uint32_t want_idx = nic.if_index6;
        if (want_idx == 0 || meta.if_index != want_idx) return false;
        if (nic.has_ipv6 && memcmp(meta.local_dst, nic.ipv6, 16) == 0) return true;
        /* IPv6 multicast (ff00::/8) allowed */
        if (meta.local_dst[0] == 0xff) return true;
        return false;
    }
    return false;
}

bool PinnedDirectedBroadcast(const ResolvedNIC &nic, uint32_t &bcast_be) {
    if (!nic.valid || !nic.has_ipv4 || nic.ipv4_prefix == 0 || nic.ipv4_prefix >= 31) return false;
    uint32_t mask = htonl(0xFFFFFFFFu << (32 - nic.ipv4_prefix));
    bcast_be = (nic.ipv4 & mask) | ~mask;
    return true;
}

std::string ResolvedNICSummary(const ResolvedNIC &nic) {
    if (!nic.valid) return "nic(invalid): " + nic.error;
    char buf[256];
    char v4[32] = "none";
    char v6[64] = "none";
    if (nic.has_ipv4) {
        IN_ADDR a;
        a.S_un.S_addr = nic.ipv4;
        InetNtopA(AF_INET, &a, v4, sizeof(v4));
    }
    if (nic.has_ipv6) {
        IN6_ADDR a;
        memcpy(&a, nic.ipv6, 16);
        InetNtopA(AF_INET6, &a, v6, sizeof(v6));
    }
    snprintf(buf, sizeof(buf), "nic(%s) if4=%u if6=%u v4=%s/%u v6=%s/%u scope=%u", nic.name.c_str(), nic.if_index4,
             nic.if_index6, v4, nic.ipv4_prefix, v6, nic.ipv6_prefix, nic.scope_id);
    return std::string(buf);
}

} // namespace icv6
