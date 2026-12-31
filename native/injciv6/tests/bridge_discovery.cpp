#include "icv6_config.h"
#include "overlay_engine.h"

#include <cassert>
#include <ws2tcpip.h>

using namespace icv6;

struct Datagram {
    Endpoint endpoint;
    std::vector<uint8_t> bytes;
};

struct TestIO : EngineIO {
    std::vector<Datagram> sent;
    std::vector<Datagram> delivered;
    std::vector<std::string> errors;
    bool succeed = true;

    bool send_real(int, const Endpoint &to, const uint8_t *data, int len) override {
        sent.push_back({to, {data, data + len}});
        return succeed;
    }
    void deliver(int, const Endpoint &from, const uint8_t *data, int len) override {
        delivered.push_back({from, {data, data + len}});
    }
    void report_channel_error(ChanKind, const char *message) override { errors.push_back(message); }
    uint64_t rand64() override { return 1; }
};

static void test_config() {
    Config config;
    std::string err;
    assert(parse_config_json(R"({"role":"client","mode":"vlan_broadcast","host_address":"","vlan_broadcast_fanout":true})", config, err));
    assert(config.role == ICV6_ROLE_CLIENT && config.mode == ICV6_MODE_VLAN_BROADCAST && config.vlan_broadcast_fanout);
    assert(config.bridge_discovery_base == 0);
    assert(parse_config_json(R"({"bridge_discovery_base":46301})", config, err));
    assert(config.bridge_discovery_base == 46301);
    assert(parse_config_json(R"({"host_port":62056})", config, err));
    assert(config.bridge_discovery_base == 0);
    assert(parse_config_json(R"({"bridge_discovery_base":46320})", config, err));
    assert(parse_config_json(R"({"bridge_discovery_base":0})", config, err));
    assert(config.bridge_discovery_base == 0);
    assert(!parse_config_json(R"({"bridge_discovery_base":65533})", config, err));
}

static void test_discovery(uint16_t bridge_base) {
    const uint32_t loopback = 0x7F000001;
    const uint16_t advertised_port = 62056;
    const Endpoint guest_data = Endpoint::v4(loopback, 46300);
    const Endpoint host_route = Endpoint::v4(loopback, 50100);
    const int lobby = 1, game = 2;

    TestIO client_io, host_io;
    OverlayEngine client(&client_io), host(&host_io);
    EngineConfig client_cfg, host_cfg;
    client_cfg.host_eps = {guest_data};
    client_cfg.host_port = guest_data.port;
    client_cfg.bridge_discovery_base = bridge_base;
    host_cfg.role = ICV6_ROLE_HOST;
    host_cfg.game_port = advertised_port;
    client.set_config(client_cfg);
    host.set_config(host_cfg);
    client.open_channel(lobby, CHAN_LOBBY_CLIENT, 50000, 0);
    client.open_channel(game, CHAN_GAME, 62056, 0);

    const std::vector<uint8_t> request = {
        0x49, 0x43, 0x56, 0x36, 0x5A, 0x02, MSG_DISCOVER_REQ, 0,
        0, 0, 0, 0, 0, 0, 0, 1, 0x8D, 0xE8, 0xFC, 0x70,
    };
    for (int idx = 0; idx < kBridgeDiscoveryPortCount; ++idx) {
        uint64_t now = 100 + 500 * idx;
        uint16_t native_port = 62900 + idx;
        Endpoint broadcast = Endpoint::v4(0xFFFFFFFFu, native_port);
        Endpoint wire_target = Endpoint::v4(loopback, bridge_base ? bridge_base + idx : native_port);
        assert(client.on_game_send(lobby, broadcast, kLobbyReq, sizeof(kLobbyReq), now) == SR_HANDLED);
        assert(client_io.sent.size() == 1);
        assert(client_io.sent[0].endpoint == wire_target);
        assert(client_io.sent[0].bytes == request);
        client_io.sent.clear();
        client.tick(now + 400);
        bool expect_raw = bridge_base == 0 && idx == 0; /* stops after the host answers */
        assert(client_io.sent.size() == (expect_raw ? 1u : 0u));
        if (expect_raw) {
            assert(client_io.sent[0].endpoint == wire_target);
            assert(client_io.sent[0].bytes == std::vector<uint8_t>(kLobbyReq, kLobbyReq + sizeof(kLobbyReq)));
        }
        client_io.sent.clear();

        host.open_channel(lobby, CHAN_LOBBY_HOST, native_port, now + 400);
        host.on_real_receive(lobby, host_route, request.data(), (int)request.size(), now + 400);
        assert(host_io.delivered.size() == 1);
        host_io.succeed = false;
        assert(host.on_game_send(lobby, host_io.delivered[0].endpoint, kLobbyResp, sizeof(kLobbyResp), now + 400) == SR_DROPPED);
        host_io.sent.clear();
        host_io.succeed = true;
        assert(host.on_game_send(lobby, host_io.delivered[0].endpoint, kLobbyResp, sizeof(kLobbyResp), now + 400) == SR_HANDLED);
        assert(host_io.sent.size() == 1);
        const Datagram &reply = host_io.sent[0];
        assert(reply.endpoint == host_route);
        assert(reply.bytes[6] == MSG_DISCOVER_RESP);
        assert(get16(reply.bytes.data() + 12) == advertised_port);
        client.on_real_receive(lobby, wire_target, reply.bytes.data(), (int)reply.bytes.size(), now + 400);
        assert(client_io.delivered.size() == 1);
        assert(client_io.delivered[0].endpoint == Endpoint::v4(kHostVip, native_port));
        client_io.delivered.clear();
        host_io.delivered.clear();
        host_io.sent.clear();
        host.close_channel(lobby, now + 400);
    }

    client_io.succeed = false;
    assert(client.on_game_send(lobby, Endpoint::v4(0xFFFFFFFFu, 62900), kLobbyReq, sizeof(kLobbyReq), 2099) == SR_DROPPED);
    client_io.sent.clear();
    client_io.succeed = true;
    Endpoint extra_slot = Endpoint::v4(0xFFFFFFFFu, 62904);
    assert(client.on_game_send(lobby, extra_slot, kLobbyReq, sizeof(kLobbyReq), 2100) == SR_HANDLED);
    if (bridge_base) assert(client_io.sent.empty());
    else {
        assert(client_io.sent.size() == 1 && client_io.sent.front().endpoint.port == 62904);
        client_io.sent.clear();
    }

    const Endpoint room = Endpoint::v4(kHostVip, advertised_port);
    assert(client.on_game_send(game, room, kLobbyReq, sizeof(kLobbyReq), 2200) == SR_HANDLED);
    assert(client_io.sent.size() == 1);
    assert(client_io.sent[0].bytes[6] == MSG_JOIN_REQ);
    assert(client_io.sent[0].endpoint == (bridge_base ? guest_data : Endpoint::v4(loopback, advertised_port)));
}

/* A pinned pure-IPv6 client binds its companion to a wildcard address and lets
 * the system choose each datagram's source; the host (also wildcard-bound) can
 * answer a discovery from a different global address of the same host than the
 * invited one. The reply must still be accepted as the configured host. */
static Endpoint v6_ep(const char *text, uint16_t port) {
    Endpoint e;
    e.family = 2;
    e.port = port;
    assert(inet_pton(AF_INET6, text, e.addr) == 1);
    return e;
}

static void test_pure_ipv6_alias_response() {
    const uint16_t advertised_port = 62056;
    const Endpoint invited = v6_ep("2001:db8::1", 62900);
    const Endpoint alias_source = v6_ep("2001:db8::2", 62900);
    const int lobby = 1;

    TestIO client_io;
    OverlayEngine client(&client_io);
    EngineConfig cfg;
    cfg.mode = ICV6_MODE_IPV6;
    cfg.host_eps = {invited};
    cfg.host_port = advertised_port;
    cfg.game_port = advertised_port;
    client.set_config(cfg);
    client.open_channel(lobby, CHAN_LOBBY_CLIENT, 50000, 0);
    /* A direct (IPv6-only pinned) companion is what makes the engine strict. */
    client.open_channel(2, CHAN_GAME, advertised_port, 0, true);

    uint8_t response[kDiscoverRespHdr + 8];
    memset(response, 0, sizeof(response));
    write_hdr(response, MSG_DISCOVER_RESP, HF_HOST_ORIGIN);
    put_vip(response + 8, kHostVip);
    put16(response + 12, advertised_port);
    memcpy(response + kDiscoverRespHdr, kLobbyResp, sizeof(kLobbyResp));
    /* The reply arrives from another address of the host's adapter. */
    client.on_real_receive(lobby, alias_source, response, sizeof(response), 100);
    assert(client_io.delivered.size() == 1);
    /* The room is presented as the host VIP on the discovery port it replied from. */
    assert(client_io.delivered[0].endpoint == Endpoint::v4(kHostVip, alias_source.port));
    assert(memcmp(client_io.delivered[0].bytes.data(), kLobbyResp, sizeof(kLobbyResp)) == 0);
    /* A reply from a foreign IPv4 endpoint on the direct companion is still dropped. */
    client_io.delivered.clear();
    client.on_real_receive(lobby, Endpoint::v4(0x0A000001u, 62900), response, sizeof(response), 200);
    assert(client_io.delivered.empty());
}

/* Round-3 audit P1-2, engine level: a manually configured host that resolved to
 * no endpoint must not fan out to the subnet/limited broadcast, must report the
 * failure once, and a target switch must retire the delayed raw copies that
 * would otherwise replay 4-byte lobby packets to the old broadcast. */
static void test_manual_host_no_fanout() {
    const uint32_t subnet = 0xC0A802FFu;      /* 192.168.2.255 directed broadcast */
    const uint32_t host_ip = 0x0A000009u;     /* 10.0.0.9 resolved host */
    const int lobby = 1;

    TestIO io;
    OverlayEngine client(&io);
    EngineConfig cfg;
    cfg.role = ICV6_ROLE_CLIENT;
    cfg.mode = ICV6_MODE_AUTO;
    cfg.fanout = true;
    cfg.manual_host = true;
    cfg.host_eps = {};                  /* resolution produced no endpoint */
    cfg.bcast_v4 = {subnet};
    client.set_config(cfg);
    client.open_channel(lobby, CHAN_LOBBY_CLIENT, 50000, 0);

    uint8_t req[sizeof(kLobbyReq)];
    memcpy(req, kLobbyReq, sizeof(kLobbyReq));
    for (int offset : {0, 10, 99}) {
        const Endpoint bcast = Endpoint::v4(0xFFFFFFFFu, static_cast<uint16_t>(62900 + offset));
        assert(client.on_game_send(lobby, bcast, req, 4, 1000) == SR_DROPPED);
    }
    assert(io.sent.empty());                        /* no directed/limited broadcast */
    assert(io.errors.size() == 1);                  /* one report per episode, not per retry */
    io.errors.clear();
    client.tick(1300);
    assert(io.sent.empty());                        /* no delayed raw copy either */

    /* Target resolves: an explicit host gets the discovery request; nothing is
     * replayed to the old broadcast address. */
    cfg.host_eps = {Endpoint::v4(host_ip, 62056)};
    client.set_config(cfg);
    const Endpoint bcast = Endpoint::v4(0xFFFFFFFFu, 62900);
    assert(client.on_game_send(lobby, bcast, req, 4, 2000) == SR_HANDLED);
    assert(io.sent.size() == 1 && io.sent[0].endpoint == Endpoint::v4(host_ip, 62900));
    io.sent.clear();
    client.tick(2400);
    /* Only the scheduled raw copy to the new host (4-byte lobby request). */
    assert(io.sent.size() == 1 && io.sent[0].endpoint == Endpoint::v4(host_ip, 62900));
    assert(io.sent[0].bytes.size() == 4);
    assert(io.errors.empty());                      /* resolved target does not report */

    /* Search mode keeps fanout: vlan_broadcast broadcasts to subnet + limited. */
    cfg.mode = ICV6_MODE_VLAN_BROADCAST;
    cfg.manual_host = false;
    cfg.host_eps = {};
    client.set_config(cfg);
    io.sent.clear();
    assert(client.on_game_send(lobby, bcast, req, 4, 3000) == SR_HANDLED);
    assert(io.sent.size() == 2);
    assert(io.sent[0].endpoint == Endpoint::v4(subnet, 62900));
    assert(io.sent[1].endpoint == Endpoint::v4(0xFFFFFFFFu, 62900));
}

static void test_auto_target_changes() {
    TestIO io;
    OverlayEngine engine(&io);
    EngineConfig cfg;
    cfg.role = ICV6_ROLE_CLIENT;
    cfg.mode = ICV6_MODE_AUTO;
    cfg.fanout = true;
    cfg.bcast_v4 = {0xc00002ff};
    engine.set_config(cfg);
    engine.open_channel(1, CHAN_LOBBY_CLIENT, 50000, 0);
    const auto dst = Endpoint::v4(INADDR_BROADCAST, 62900);
    uint8_t req[sizeof(kLobbyReq)];
    memcpy(req, kLobbyReq, sizeof(kLobbyReq));
    uint64_t now = 1000;
    auto verify = [&](const EngineConfig &next, size_t expected) {
        engine.set_config(cfg);
        io.sent.clear();
        assert(engine.on_game_send(1, dst, req, 4, now) == SR_HANDLED);
        assert(io.sent.size() == 2);
        io.sent.clear();
        engine.set_config(next);
        engine.tick(now + 300);
        assert(io.sent.size() == expected);
        now += 1000;
    };
    verify(cfg, 2);
    auto next = cfg;
    next.manual_host = true;
    verify(next, 0);
    next.fanout = false;
    verify(next, 0);
    next.manual_host = false;
    verify(next, 0);
    next = cfg;
    next.bcast_v4.clear();
    verify(next, 0);
}

int main() {
    test_auto_target_changes();
    test_config();
    test_discovery(0);
    test_discovery(46301);
    test_discovery(46320);
    test_pure_ipv6_alias_response();
    test_manual_host_no_fanout();
    puts("Discovery port regression checks passed (direct, default override, custom override)");
}
