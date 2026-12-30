#include "icv6_config.h"
#include "overlay_engine.h"

#include <cassert>

using namespace icv6;

struct Datagram {
    Endpoint endpoint;
    std::vector<uint8_t> bytes;
};

struct TestIO : EngineIO {
    std::vector<Datagram> sent;
    std::vector<Datagram> delivered;

    bool send_real(int, const Endpoint &to, const uint8_t *data, int len) override {
        sent.push_back({to, {data, data + len}});
        return true;
    }
    void deliver(int, const Endpoint &from, const uint8_t *data, int len) override {
        delivered.push_back({from, {data, data + len}});
    }
    uint64_t rand64() override { return 1; }
};

static void test_config() {
    Config config;
    std::string err;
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

int main() {
    test_config();
    test_discovery(0);
    test_discovery(46301);
    test_discovery(46320);
    puts("Discovery port regression checks passed (direct, default override, custom override)");
}
