/*
 * injciv6 v2 - NIC policy: pin managed UDP channels to a user-selected adapter.
 *
 * Default policy is "auto" (no constraint, fully backward compatible). In
 * "pinned" mode the managed sockets set IP_UNICAST_IF / IPV6_UNICAST_IF and
 * pktinfo before use, bind/send with the exact selected source address, and
 * filter received datagrams by ingress ifIndex and local destination address.
 * A pinned failure stops the affected managed channel (counted); it never
 * silently falls back to sending on an arbitrary adapter.
 *
 * The pure decision helpers (ParseNICPolicy, MetaMatches, PickSource) are kept
 * free of socket calls so they can be unit tested with fake inputs.
 */
#pragma once

#include <stdint.h>
#include <string>
#include <vector>

#include <winsock2.h>
#include <ws2tcpip.h>

namespace icv6 {

/* Policy modes. */
enum NICMode { NIC_AUTO = 0, NIC_PINNED = 1 };

/* User-facing policy parsed from config (all strings, empty = unset). */
struct NICPolicy {
    NICMode mode = NIC_AUTO;
    std::string adapter_id; /* interface GUID, e.g. "{...}" */
    std::string ipv4;       /* optional explicit IPv4 source */
    std::string ipv6;       /* optional explicit IPv6 source (may carry %zone) */
};

/* Resolved runtime state for a pinned adapter. */
struct ResolvedNIC {
    bool valid = false;
    std::string adapter_id;
    std::string name;       /* friendly name (for logs) */
    uint32_t if_index4 = 0; /* IPv4 interface index */
    uint32_t if_index6 = 0; /* IPv6 interface index */
    uint32_t ipv4 = 0;      /* selected IPv4 source, network byte order u32 (0 = none) */
    uint8_t ipv4_prefix = 0;
    uint8_t ipv6[16] = {0}; /* selected IPv6 source (all zero = none) */
    uint8_t ipv6_prefix = 0;
    uint32_t scope_id = 0;  /* IPv6 link-local scope (= if_index6) */
    bool has_ipv4 = false;
    bool has_ipv6 = false;
    std::string error;      /* non-empty when resolution failed */
};

/* Parse a config value ("auto"|"pinned") into a NICMode. Unknown -> auto. */
NICMode ParseNICMode(const std::string &s);

/* Build a NICPolicy from config fields (mode string + ids). */
NICPolicy MakeNICPolicy(const std::string &mode, const std::string &adapter_id, const std::string &ipv4,
                        const std::string &ipv6);

/*
 * Resolve a pinned policy against the local adapters (GetAdaptersAddresses).
 * On success returns a ResolvedNIC with valid=true. On any failure returns a
 * ResolvedNIC with valid=false and a human-readable error; callers must treat
 * that as a hard stop for the managed channel (no fallback).
 */
ResolvedNIC ResolvePinnedNIC(const NICPolicy &policy);

/* Windows IP_DAD_STATE address eligibility. */
bool IsPreferredAddress(int dad_state);

/*
 * Configure an already-created UDP socket for a pinned NIC:
 *   - family 4: IP_UNICAST_IF (network-byte-order ifIndex) + IP_PKTINFO on
 *   - family 6: IPV6_UNICAST_IF (host-byte-order ifIndex) + IPV6_RECVPKTINFO on
 * Returns true on success; on failure fills err and returns false.
 */
bool ConfigureManagedSocket(SOCKET s, int family, const ResolvedNIC &nic, std::string &err);

/* Read back the effective unicast interface index for diagnostics. */
bool ReadBackUnicastIf(SOCKET s, int family, uint32_t &if_index);

/* Preflight a candidate without sending. SendPinned repeats the route check. */
bool CheckPinnedDestination(int family, const ResolvedNIC &nic, const sockaddr *to, int tolen);

/*
 * Send one datagram pinned to the selected source/interface using WSASendMsg
 * with IN_PKTINFO / IN6_PKTINFO. Returns bytes sent or SOCKET_ERROR.
 */
int SendPinned(SOCKET s, int family, const ResolvedNIC &nic, const sockaddr *to, int tolen, const uint8_t *data,
               int len);

/* Receive metadata from a pinned socket. */
struct RecvMeta {
    bool has_pktinfo = false;
    uint32_t if_index = 0;
    int family = 0;          /* 4 or 6 */
    uint8_t local_dst[16] = {0}; /* local destination address (4 or 16 bytes used) */
};

/*
 * Receive one datagram with WSARecvMsg, filling ingress ifIndex and local
 * destination into meta. Returns bytes received or SOCKET_ERROR.
 */
int RecvWithPktInfo(SOCKET s, int family, uint8_t *buf, int buflen, sockaddr *from, int *fromlen, RecvMeta &meta);

/*
 * Pure filter decision: does a received datagram's metadata match the pinned
 * NIC? Unicast must match the selected source; broadcast/multicast local
 * destinations are allowed for IPv4 discovery. Missing metadata -> false.
 */
bool MetaMatches(const ResolvedNIC &nic, int family, const RecvMeta &meta);

/*
 * Compute the directed broadcast address for the pinned IPv4 prefix, in
 * network-byte-order u32. Returns false when no IPv4 prefix is selected.
 */
bool PinnedDirectedBroadcast(const ResolvedNIC &nic, uint32_t &bcast_be);

/* Format helpers for logs. */
std::string ResolvedNICSummary(const ResolvedNIC &nic);

} // namespace icv6
