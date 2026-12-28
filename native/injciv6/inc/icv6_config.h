/*
 * injciv6 v2 - configuration (injciv6-config.json, legacy injciv6-config.txt)
 */
#pragma once

#include <stdint.h>
#include <array>
#include <string>

namespace icv6 {

constexpr int kBridgeDiscoveryPortCount = 4; /* Guest Bridge discovery channels */

struct RelayConfig {
    std::string pipe;                 /* bare local pipe name */
    std::array<uint8_t, 16> nonce{};
    uint64_t generation = 0;
    uint32_t broker_pid = 0;

    bool operator==(const RelayConfig &other) const {
        return pipe == other.pipe && nonce == other.nonce &&
               generation == other.generation && broker_pid == other.broker_pid;
    }
};

struct Config {
    bool cloud = false;
    RelayConfig relay;
    int version = 2;
    int role = 0;                 /* ICV6Role */
    int mode = 0;                 /* ICV6Mode */
    std::string host_address;     /* UTF-8 */
    uint16_t host_port = 62056;   /* host's game (session) port */
    uint16_t game_port = 62056;   /* local game port treated as session socket */
    uint16_t discovery_port_base = 62900;
    uint16_t bridge_discovery_base = 0; /* guest Bridge only; 0 uses normal discovery */
    bool enable_p2p = true;
    bool enable_engine_patch = true;
    bool vlan_broadcast_fanout = true;
    bool mtu_clamp_1200 = false;  /* reserved */
    int log_level = 2;            /* LogLevel */
    uint32_t config_seq = 0;
    bool debug_drop_direct = false;
    bool debug_block_p2p = false;
    /* NIC policy: default auto (no constraint, backward compatible). */
    std::string nic_policy;     /* "auto" | "pinned" (empty = auto) */
    std::string nic_adapter_id; /* interface GUID for pinned mode */
    std::string nic_ipv4;       /* optional explicit IPv4 source */
    std::string nic_ipv6;       /* optional explicit IPv6 source (may carry %zone) */
};

enum ConfigSource { CFG_DEFAULT = 0, CFG_JSON = 1, CFG_LEGACY = 2 };

/* Invalid settings preserve the previous config, except cloud errors close
 * the cloud session and clear its pipe credentials. */
bool parse_config_json(const std::string &text, Config &out, std::string &err);
bool parse_legacy_config(const std::string &text, Config &out);

/* Directory containing the config / log (game exe dir) or the INJCIV6_CONFIG override. */
std::wstring config_json_path();
std::wstring config_dir();

/* Loads the config file. Returns source; err non-empty on parse error. */
ConfigSource load_config(Config &out, std::string &err);

/* Last write time of the active config file (0 if missing). */
uint64_t config_mtime();

const char *role_name(int role);
const char *mode_name(int mode);

} // namespace icv6
