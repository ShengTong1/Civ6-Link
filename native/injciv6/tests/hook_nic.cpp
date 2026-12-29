// Exercise the detours with counted originals and real loopback sockets.
#include "../src/fkhook.cpp"

#include <cstdio>
#include <cstdlib>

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

    g_nic_pinned = true;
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
    s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    check(s != INVALID_SOCKET, "open pinned discovery socket");
    ms = register_socket(s, CHAN_LOBBY_CLIENT, 0);
    check(ms && ms->s6 == INVALID_SOCKET, "IPv6 is lazy");
    Endpoint loop = Endpoint::from_sockaddr((sockaddr *)&addr6, sizeof(addr6));
    g_io.send_real(ms->chan, loop, (uint8_t *)buf, sizeof(buf));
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

    g_resolved_nic.has_ipv6 = false;
    s = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    ms = register_socket(s, CHAN_LOBBY_CLIENT, 0);
    check(ms && !g_io.send_real(ms->chan, loop, (uint8_t *)buf, sizeof(buf)) && ms->s6 == INVALID_SOCKET,
          "IPv6 setup failure leaves no published socket");
    check(d_closesocket(s) == 0, "close IPv4-only discovery");
    check(raw_calls == 0, "no raw traffic under fixed policy");
    WSACleanup();
    printf("Hook NIC regression passed (%u checks)\n", checks);
}
