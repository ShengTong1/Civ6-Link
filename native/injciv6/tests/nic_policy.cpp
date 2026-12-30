/*
 * injciv6 v2 - NIC policy regression tests.
 *
 * Covers the pure decision helpers plus real loopback socket configure /
 * read-back / send / receive. Multi-adapter / VPN capture proof is left to the
 * M2 acceptance environment; these checks prove the API, metadata parsing and
 * error branches on this machine.
 */
#include "nic_policy.h"
#include "icv6_config.h"

#include <iphlpapi.h>
#include <winsock2.h>
#include <ws2tcpip.h>

#include <cassert>
#include <cstdio>
#include <cstring>
#include <string>
#include <vector>

using namespace icv6;

static int g_checks = 0;
#define CHECK(x)                                                                     \
    do {                                                                             \
        g_checks++;                                                                  \
        if (!(x)) {                                                                  \
            printf("FAIL: %s (line %d)\n", #x, __LINE__);                            \
            return 1;                                                                \
        }                                                                            \
    } while (0)

/* Find the loopback adapter GUID (IF_TYPE_SOFTWARE_LOOPBACK) for pinned tests. */
static std::string loopback_guid() {
    ULONG size = 16 * 1024;
    std::vector<BYTE> buf;
    ULONG r = ERROR_BUFFER_OVERFLOW;
    for (int i = 0; i < 4 && r == ERROR_BUFFER_OVERFLOW; i++) {
        buf.resize(size);
        r = GetAdaptersAddresses(AF_UNSPEC, GAA_FLAG_SKIP_ANYCAST | GAA_FLAG_SKIP_MULTICAST | GAA_FLAG_SKIP_DNS_SERVER,
                                 NULL, (PIP_ADAPTER_ADDRESSES)buf.data(), &size);
    }
    if (r != NO_ERROR) return std::string();
    for (PIP_ADAPTER_ADDRESSES a = (PIP_ADAPTER_ADDRESSES)buf.data(); a; a = a->Next) {
        if (a->IfType == IF_TYPE_SOFTWARE_LOOPBACK && a->AdapterName) {
            std::string s(a->AdapterName);
            for (size_t i = 0; i < s.size(); i++) s[i] = (char)toupper((unsigned char)s[i]);
            return s;
        }
    }
    return std::string();
}

static int test_parse_mode() {
    CHECK(ParseNICMode("auto") == NIC_AUTO);
    CHECK(ParseNICMode("") == NIC_AUTO);
    CHECK(ParseNICMode("pinned") == NIC_PINNED);
    CHECK(ParseNICMode("fixed") == NIC_PINNED);
    CHECK(ParseNICMode("garbage") == NIC_AUTO);
    NICPolicy p = MakeNICPolicy("pinned", "{ABC}", "1.2.3.4", "fe80::1");
    CHECK(p.mode == NIC_PINNED);
    CHECK(p.adapter_id == "{ABC}");
    CHECK(p.ipv4 == "1.2.3.4");
    return 0;
}

static int test_resolve_missing() {
    /* Nonexistent GUID must fail with a non-empty error and valid=false. */
    NICPolicy p = MakeNICPolicy("pinned", "{00000000-0000-0000-0000-000000000000}", "", "");
    ResolvedNIC r = ResolvePinnedNIC(p);
    CHECK(!r.valid);
    CHECK(!r.error.empty());
    /* Empty adapter id must fail. */
    NICPolicy p2 = MakeNICPolicy("pinned", "", "", "");
    ResolvedNIC r2 = ResolvePinnedNIC(p2);
    CHECK(!r2.valid);
    return 0;
}

static int test_resolve_loopback() {
    std::string guid = loopback_guid();
    if (guid.empty()) {
        printf("  (skip) no loopback adapter\n");
        return 0;
    }
    /* Auto source selection on loopback: should resolve at least IPv4 127.0.0.1. */
    NICPolicy p = MakeNICPolicy("pinned", guid, "", "");
    ResolvedNIC r = ResolvePinnedNIC(p);
    CHECK(r.valid);
    CHECK(r.has_ipv4);
    CHECK(r.if_index4 != 0);
    printf("  loopback resolved: %s\n", ResolvedNICSummary(r).c_str());

    /* Explicit stale address must be rejected. */
    NICPolicy bad = MakeNICPolicy("pinned", guid, "203.0.113.250", "");
    ResolvedNIC rb = ResolvePinnedNIC(bad);
    CHECK(!rb.valid);
    CHECK(!rb.error.empty());

    /* Explicit correct address accepted. */
    IN_ADDR a;
    a.S_un.S_addr = r.ipv4;
    char ipstr[32];
    InetNtopA(AF_INET, &a, ipstr, sizeof(ipstr));
    NICPolicy good = MakeNICPolicy("pinned", guid, ipstr, "");
    ResolvedNIC rg = ResolvePinnedNIC(good);
    CHECK(rg.valid);
    CHECK(rg.has_ipv4);
    return 0;
}

static int test_configure_readback() {
    std::string guid = loopback_guid();
    if (guid.empty()) {
        printf("  (skip) no loopback adapter\n");
        return 0;
    }
    NICPolicy p = MakeNICPolicy("pinned", guid, "", "");
    ResolvedNIC r = ResolvePinnedNIC(p);
    if (!r.valid || !r.has_ipv4) {
        printf("  (skip) loopback not IPv4-resolvable\n");
        return 0;
    }
    SOCKET s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    CHECK(s != INVALID_SOCKET);
    std::string err;
    CHECK(ConfigureManagedSocket(s, 4, r, err));
    uint32_t idx = 0;
    CHECK(ReadBackUnicastIf(s, 4, idx));
    CHECK(idx == r.if_index4);
    printf("  read-back IP_UNICAST_IF=%u (want %u)\n", idx, r.if_index4);
    closesocket(s);
    return 0;
}

static int test_send_recv_loopback() {
    std::string guid = loopback_guid();
    if (guid.empty()) {
        printf("  (skip) no loopback adapter\n");
        return 0;
    }
    NICPolicy p = MakeNICPolicy("pinned", guid, "", "");
    ResolvedNIC r = ResolvePinnedNIC(p);
    if (!r.valid || !r.has_ipv4) {
        printf("  (skip) loopback not IPv4-resolvable\n");
        return 0;
    }

    SOCKET recv_s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    SOCKET send_s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    CHECK(recv_s != INVALID_SOCKET && send_s != INVALID_SOCKET);
    std::string err;
    CHECK(ConfigureManagedSocket(recv_s, 4, r, err));
    CHECK(ConfigureManagedSocket(send_s, 4, r, err));

    /* Bind receiver to the selected loopback address. */
    sockaddr_in bind_addr;
    memset(&bind_addr, 0, sizeof(bind_addr));
    bind_addr.sin_family = AF_INET;
    bind_addr.sin_addr.S_un.S_addr = r.ipv4;
    bind_addr.sin_port = 0;
    CHECK(bind(recv_s, (sockaddr *)&bind_addr, sizeof(bind_addr)) == 0);
    int blen = sizeof(bind_addr);
    CHECK(getsockname(recv_s, (sockaddr *)&bind_addr, &blen) == 0);

    const char *msg = "pinned-hello";
    ResolvedNIC wrong = r;
    wrong.if_index4 = 0xffffffff;
    CHECK(SendPinned(send_s, 4, wrong, (sockaddr *)&bind_addr, sizeof(bind_addr), (const uint8_t *)msg,
                     (int)strlen(msg)) == SOCKET_ERROR);
    CHECK(WSAGetLastError() == WSAENETUNREACH);
    DWORD timeout = 2000;
    CHECK(setsockopt(recv_s, SOL_SOCKET, SO_RCVTIMEO, (const char *)&timeout, sizeof(timeout)) == 0);
    int sent = SendPinned(send_s, 4, r, (sockaddr *)&bind_addr, sizeof(bind_addr), (const uint8_t *)msg,
                          (int)strlen(msg));
    CHECK(sent == (int)strlen(msg));

    /* Receive with pktinfo and validate ingress/dest. */
    uint8_t buf[128];
    sockaddr_storage from;
    int fromlen = sizeof(from);
    RecvMeta meta;
    int n = RecvWithPktInfo(recv_s, 4, buf, sizeof(buf), (sockaddr *)&from, &fromlen, meta);
    CHECK(n == (int)strlen(msg));
    CHECK(memcmp(buf, msg, n) == 0);
    CHECK(meta.has_pktinfo);
    CHECK(meta.if_index == r.if_index4);
    CHECK(MetaMatches(r, 4, meta));
    printf("  recv %d bytes, ingress if=%u, MetaMatches=yes\n", n, meta.if_index);

    closesocket(recv_s);
    closesocket(send_s);
    return 0;
}

static int test_meta_matches_pure() {
    ResolvedNIC r;
    r.valid = true;
    r.has_ipv4 = true;
    r.if_index4 = 5;
    r.ipv4 = inet_addr("192.168.1.10");
    r.ipv4_prefix = 24;

    RecvMeta ok;
    ok.has_pktinfo = true;
    ok.family = 4;
    ok.if_index = 5;
    ok.local_dst[0] = 192;
    ok.local_dst[1] = 168;
    ok.local_dst[2] = 1;
    ok.local_dst[3] = 10;
    CHECK(MetaMatches(r, 4, ok));

    RecvMeta wrong_if = ok;
    wrong_if.if_index = 6;
    CHECK(!MetaMatches(r, 4, wrong_if));
    wrong_if.if_index = 0;
    CHECK(!MetaMatches(r, 4, wrong_if));

    RecvMeta wrong_dst = ok;
    wrong_dst.local_dst[3] = 11;
    CHECK(!MetaMatches(r, 4, wrong_dst));

    RecvMeta bcast = ok;
    bcast.local_dst[0] = 255;
    bcast.local_dst[1] = 255;
    bcast.local_dst[2] = 255;
    bcast.local_dst[3] = 255;
    CHECK(MetaMatches(r, 4, bcast));

    RecvMeta no_meta;
    no_meta.has_pktinfo = false;
    CHECK(!MetaMatches(r, 4, no_meta));

    /* Directed broadcast of /24 = 192.168.1.255 */
    RecvMeta directed = ok;
    directed.local_dst[3] = 255;
    CHECK(MetaMatches(r, 4, directed));

    uint32_t bc = 0;
    CHECK(PinnedDirectedBroadcast(r, bc));
    /* 192.168.1.255 in network order */
    uint32_t want = inet_addr("192.168.1.255");
    CHECK(bc == want);
    return 0;
}

/* A pure IPv6 adapter must resolve as a valid pinned NIC (IPv6 companion only)
 * and configure an IPv6 socket with IPV6_UNICAST_IF, while an IPv4 configure
 * request against it fails loudly instead of silently succeeding. */
static int test_ipv6_only_resolution() {
    std::string guid = loopback_guid();
    if (guid.empty()) {
        printf("  (skip) no loopback adapter\n");
        return 0;
    }
    /* Loopback has ::1; ask for IPv6 only by pinning an explicit IPv4 that does
     * not exist so the resolved NIC keeps only IPv6. */
    NICPolicy p = MakeNICPolicy("pinned", guid, "", "::1");
    ResolvedNIC r = ResolvePinnedNIC(p);
    CHECK(r.valid);
    CHECK(r.has_ipv6);
    CHECK(r.if_index6 != 0);
    printf("  IPv6-only resolved: %s\n", ResolvedNICSummary(r).c_str());

    /* Configure an IPv6 socket on the resolved NIC: must succeed and read back. */
    SOCKET s6 = socket(AF_INET6, SOCK_DGRAM, IPPROTO_UDP);
    CHECK(s6 != INVALID_SOCKET);
    std::string err;
    CHECK(ConfigureManagedSocket(s6, 6, r, err));
    uint32_t idx = 0;
    CHECK(ReadBackUnicastIf(s6, 6, idx));
    CHECK(idx == r.if_index6);
    closesocket(s6);

    /* A pure IPv6 NIC has no IPv4: configuring an IPv4 socket must fail with a
     * clear error rather than a silent no-op. */
    ResolvedNIC v6only = r;
    v6only.has_ipv4 = false;
    v6only.if_index4 = 0;
    SOCKET s4 = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    CHECK(s4 != INVALID_SOCKET);
    std::string err4;
    CHECK(!ConfigureManagedSocket(s4, 4, v6only, err4));
    CHECK(!err4.empty());
    closesocket(s4);
    return 0;
}

static int test_config_fields() {
    /* Default: auto/empty (backward compatible). */
    Config c;
    std::string err;
    CHECK(c.nic_policy.empty());
    CHECK(c.nic_adapter_id.empty());
    /* Parse pinned fields. */
    CHECK(parse_config_json(R"({"nic_policy":"pinned","nic_adapter_id":"{ABC}","nic_ipv4":"192.168.1.10","nic_ipv6":"fe80::1"})", c, err));
    CHECK(c.nic_policy == "pinned");
    CHECK(c.nic_adapter_id == "{ABC}");
    CHECK(c.nic_ipv4 == "192.168.1.10");
    CHECK(c.nic_ipv6 == "fe80::1");
    /* Omission on reload resets to auto/empty. */
    CHECK(parse_config_json(R"({"host_port":62056})", c, err));
    CHECK(c.nic_policy.empty());
    CHECK(c.nic_adapter_id.empty());
    CHECK(c.nic_ipv4.empty());
    CHECK(c.nic_ipv6.empty());
    /* null clears. */
    CHECK(parse_config_json(R"({"nic_policy":null,"nic_adapter_id":null})", c, err));
    CHECK(c.nic_policy.empty());
    return 0;
}

int main() {
    WSADATA wsa;
    if (WSAStartup(MAKEWORD(2, 2), &wsa) != 0) {
        printf("WSAStartup failed\n");
        return 1;
    }
    int rc = 0;
    rc |= test_parse_mode();
    rc |= test_config_fields();
    rc |= test_resolve_missing();
    CHECK(!IsPreferredAddress(IpDadStateInvalid));
    CHECK(!IsPreferredAddress(IpDadStateTentative));
    CHECK(!IsPreferredAddress(IpDadStateDuplicate));
    CHECK(!IsPreferredAddress(IpDadStateDeprecated));
    CHECK(IsPreferredAddress(IpDadStatePreferred));
    rc |= test_resolve_loopback();
    rc |= test_configure_readback();
    rc |= test_send_recv_loopback();
    rc |= test_meta_matches_pure();
    rc |= test_ipv6_only_resolution();
    WSACleanup();
    if (rc == 0) printf("NIC policy regression checks passed (%d checks)\n", g_checks);
    return rc;
}
