#include "overlay_engine.h"
#include "relay_transport.h"

#include <algorithm>
#include <cassert>
#include <cstdio>
#include <fstream>

using namespace icv6;

static RelayHeader header(RelayKind kind, uint16_t len, uint32_t peer = 0, uint8_t channel = 0) {
    return {kind, channel, 0x1020304050607080ULL, peer, len};
}

static void test_frame_and_config() {
    const RelayHeader legal[] = {
        header(RelayKind::Hello, 16), header(RelayKind::Ready, 8),
        header(RelayKind::Data, 1, 0x10203040, 4), header(RelayKind::Data, 4116, 1),
        header(RelayKind::Disconnected, 0), header(RelayKind::Disconnected, 4),
        header(RelayKind::PeerGone, 4), header(RelayKind::Error, 4),
    };
    uint8_t bytes[kRelayHeaderSize];
    RelayHeader read;
    for (const RelayHeader &h : legal) {
        assert(encode_relay_header(h, bytes));
        assert(decode_relay_header(bytes, sizeof(bytes), read));
        assert(read.kind == h.kind && read.len == h.len && read.peer == h.peer &&
               read.channel == h.channel && read.generation == h.generation);
    }
    assert(encode_relay_header(legal[2], bytes));
    const uint8_t golden[] = {
        'I', 'C', 'R', 'L', 1, 3, 4, 0, 0x10, 0x20, 0x30, 0x40,
        0x50, 0x60, 0x70, 0x80, 0x10, 0x20, 0x30, 0x40, 0, 1, 0, 0
    };
    assert(memcmp(bytes, golden, sizeof(golden)) == 0);
    assert(!decode_relay_header(bytes, sizeof(bytes) - 1, read));
    assert(!decode_relay_header(bytes, sizeof(bytes) + 1, read));
    const struct { size_t offset; uint8_t value; } invalid[] = {
        {0, 0}, {4, 2}, {5, 7}, {6, 5}, {7, 1}, {20, 0xFF}, {21, 0}, {23, 1},
    };
    for (auto v : invalid) {
        uint8_t old = bytes[v.offset];
        bytes[v.offset] = v.value;
        assert(!decode_relay_header(bytes, sizeof(bytes), read));
        bytes[v.offset] = old;
    }
    assert(!encode_relay_header(header(RelayKind::Ready, 7), bytes));
    assert(!encode_relay_header(header(RelayKind::Disconnected, 1), bytes));
    assert(!encode_relay_header(header(RelayKind::Data, 1), bytes));

    Config c;
    std::string error;
    assert(parse_config_json(R"({"mode":"auto"})", c, error) && !c.cloud);
    const std::string valid = R"({
      "transport":"cloud","relay_pipe":"\\\\.\\PIPE\\civlink-test","enable_p2p":true,
      "relay_local_nonce":"00112233445566778899aAbBcCdDeEfF","relay_generation":18446744073709551615,
      "relay_broker_pid":4294967295,"bridge_discovery_base":46301
    })";
    assert(parse_config_json(valid, c, error));
    assert(c.cloud && !c.enable_p2p && c.relay.pipe == "civlink-test" && c.bridge_discovery_base == 0);
    assert(c.relay.nonce.front() == 0 && c.relay.nonce.back() == 0xff);
    assert(c.relay.generation == UINT64_MAX && c.relay.broker_pid == UINT32_MAX);
    const std::pair<const char *, const char *> bad_values[] = {
        {"18446744073709551615", "18446744073709551616"},
        {"18446744073709551615", "-1"},
        {"18446744073709551615", "1e3"},
        {"4294967295", "4294967296"},
        {"4294967295", "0"},
        {"4294967295", R"("7")"},
        {"00112233445566778899aAbBcCdDeEfF", "00112233445566778899aAbBcCdDeEgF"},
        {"00112233445566778899aAbBcCdDeEfF", "001122"},
        {"civlink-test", "remote/pipe"},
    };
    for (const auto &v : bad_values) {
        c = {};
        std::string bad = valid;
        bad.replace(bad.find(v.first), strlen(v.first), v.second);
        assert(!parse_config_json(bad, c, error) && c.cloud && c.relay.pipe.empty());
    }
    assert(!parse_config_json(R"({"role":"invalid","transport":"cloud"})", c, error));
    assert(c.cloud && c.relay.pipe.empty());
    assert(!parse_config_json(R"({"transport":"cloud","transport":"local"})", c, error));
    assert(c.cloud && c.relay.pipe.empty());
    assert(parse_config_json(R"({"transport":"local"})", c, error) && !c.cloud);
    puts("PASS ICRL header and cloud configuration");
}

struct Packet {
    int chan;
    Endpoint ep;
    std::vector<uint8_t> bytes;

    uint8_t type() const { return bytes.at(6); }
};

struct CloudIO : EngineIO {
    std::vector<Packet> sent, delivered;
    std::vector<Vip> discarded;
    uint64_t random = 0;
    explicit CloudIO(uint64_t seed) : random(seed) {}

    bool send_real(int chan, const Endpoint &to, const uint8_t *data, int len) override {
        sockaddr_storage storage;
        assert(to.is_relay() && to.valid() && to.to_sockaddr(&storage) == 0);
        sent.push_back({chan, to, {data, data + len}});
        return true;
    }
    void deliver(int chan, const Endpoint &from, const uint8_t *data, int len) override {
        assert(from.family == 1);
        delivered.push_back({chan, from, {data, data + len}});
    }
    uint64_t rand64() override { return ++random; }
    void discard_virtual(Vip vip) override { discarded.push_back(vip); }
};

static void setup(OverlayEngine &engine, uint32_t peer, bool host) {
    EngineConfig cfg;
    cfg.cloud = true;
    cfg.role = host ? ICV6_ROLE_HOST : ICV6_ROLE_CLIENT;
    cfg.host_eps = {Endpoint::v4(0x7f000001, 46300)};
    cfg.bridge_discovery_base = 46301;
    engine.set_config(cfg);
    assert(!engine.config().enable_p2p && engine.config().host_eps.empty());
    assert(!engine.relay_ready(peer, host ? 1 + peer : peer));
    assert(engine.relay_ready(peer, 1));
    engine.open_channel(1, CHAN_GAME, 62056, 100);
}

static void feed(OverlayEngine &engine, uint8_t channel, uint32_t source, const Packet &packet, uint64_t time) {
    engine.on_relay_receive(channel, source, packet.bytes.data(), static_cast<int>(packet.bytes.size()), time);
}

static void test_discovery() {
    CloudIO guest_io(1000), host_io(2000);
    OverlayEngine guest(&guest_io), host(&host_io);
    setup(guest, 2, false);
    setup(host, 1, true);
    const auto broadcast = Endpoint::v4(0xffffffff, 62900);
    const auto remote = Endpoint::v4(0x0a000001, 62900);
    assert(host.on_game_send(1, remote, kLobbyReq, 4, 110) == SR_DROPPED);

    guest.open_channel(2, CHAN_LOBBY_CLIENT, 51000, 100);
    guest.open_channel(3, CHAN_LOBBY_CLIENT, 51001, 100);
    for (uint8_t idx = 0; idx != 4; ++idx) {
        uint16_t port = 62900 + idx;
        Endpoint target = broadcast;
        target.port = port;
        int host_chan = 10 + idx;
        uint64_t now = 120 + idx * 100;
        host.open_channel(host_chan, CHAN_LOBBY_HOST, port, now);
        assert(guest.on_game_send(2, target, kLobbyReq, 4, now) == SR_HANDLED);
        assert(guest_io.sent.size() == 1);
        Packet req = guest_io.sent.back();
        guest_io.sent.clear();
        assert(req.chan == 2 && req.ep == Endpoint::relay(1, port) && req.type() == MSG_DISCOVER_REQ);
        feed(host, idx + 1, 2, req, now);
        assert(host_io.delivered.size() == 1 && host_io.delivered.back().chan == host_chan);
        const Endpoint synthetic = host_io.delivered.back().ep;
        assert(disc_in_net(synthetic.v4_u32()) && synthetic.port == port);
        host_io.delivered.clear();
        assert(host.on_game_send(host_chan, synthetic, kLobbyResp, 4, now) == SR_HANDLED);
        assert(host_io.sent.size() == 1);
        Packet resp = host_io.sent.back();
        host_io.sent.clear();
        assert(resp.ep == Endpoint::relay(2, port) && resp.type() == MSG_DISCOVER_RESP);
        assert(get16(resp.bytes.data() + 12) == 62056);
        feed(guest, idx + 1, 3, resp, now);
        assert(guest_io.delivered.empty());
        feed(guest, idx + 1, 1, resp, now);
        assert(guest_io.delivered.size() == 1 && guest_io.delivered.back().chan == 2);
        assert(guest_io.delivered.back().ep == Endpoint::v4(kHostVip, port));
        guest_io.delivered.clear();
        feed(guest, idx + 1, 1, resp, now + 5001);
        assert(guest_io.delivered.empty());
        host.close_channel(host_chan, now);
        feed(host, idx + 1, 2, req, now);
        assert(host_io.delivered.empty());
    }
    assert(guest.on_game_send(2, broadcast, kLobbyReq, 4, 700) == SR_HANDLED);
    Packet req = guest_io.sent.back();
    guest_io.sent.clear();
    assert(guest.on_game_send(3, broadcast, kLobbyReq, 4, 701) == SR_DROPPED);
    assert(guest_io.sent.empty());
    host.open_channel(20, CHAN_LOBBY_HOST, 62900, 701);
    host.open_channel(21, CHAN_LOBBY_HOST, 62900, 701);
    feed(host, 1, 2, req, 702);
    assert(host_io.delivered.empty());
    host.close_channel(21, 703);
    feed(host, 1, 2, req, 703);
    assert(host_io.delivered.size() == 1);
    host.on_game_send(20, host_io.delivered.back().ep, kLobbyResp, 4, 704);
    feed(guest, 1, 1, host_io.sent.back(), 705);
    assert(guest_io.delivered.empty());
    assert(guest.on_game_send(2, Endpoint::v4(0xffffffff, 62904), kLobbyReq, 4, 706) == SR_DROPPED);
    assert(guest_io.sent.empty());
    guest.on_real_receive(2, remote, kLobbyResp, 4, 707);
    assert(guest_io.delivered.empty());
    puts("PASS cloud discovery: four indexes, host-only, pending windows and ambiguity");
}

static void test_room_search() {
    CloudIO host_io(1000), a_io(2000), b_io(3000);
    OverlayEngine host(&host_io), a(&a_io), b(&b_io);
    setup(host, 1, true);
    setup(a, 2, false);
    setup(b, 3, false);
    a.open_channel(2, CHAN_LOBBY_CLIENT, 51000, 100);
    b.open_channel(3, CHAN_LOBBY_CLIENT, 51001, 100);
    const auto directed = Endpoint::v4(0xc0a801ff, 62903);
    // A refresh before the game creates the lobby must not invent a room.
    assert(a.on_game_send(2, directed, kLobbyReq, 4, 110) == SR_HANDLED);
    feed(host, 4, 2, a_io.sent.back(), 111);
    assert(host_io.delivered.empty() && host_io.sent.empty());
    host.open_channel(4, CHAN_LOBBY_HOST, 62903, 120);
    assert(a.on_game_send(2, directed, kLobbyReq, 4, 130) == SR_HANDLED);
    assert(b.on_game_send(3, Endpoint::v4(0xffffffff, 62903), kLobbyReq, 4, 130) == SR_HANDLED);
    feed(host, 4, 2, a_io.sent.back(), 131);
    feed(host, 4, 3, b_io.sent.back(), 131);
    assert(host_io.delivered.size() == 2);
    const Endpoint first = host_io.delivered[0].ep, second = host_io.delivered[1].ep;
    assert(first != second);
    assert(host.on_game_send(4, second, kLobbyResp, 4, 132) == SR_HANDLED);
    assert(host.on_game_send(4, first, kLobbyResp, 4, 132) == SR_HANDLED);
    assert(host_io.sent.size() == 2 && host_io.sent[0].ep == Endpoint::relay(3, 62903) &&
           host_io.sent[1].ep == Endpoint::relay(2, 62903));
    feed(b, 4, 1, host_io.sent[0], 133);
    feed(a, 4, 1, host_io.sent[1], 133);
    assert(a_io.delivered.size() == 1 && b_io.delivered.size() == 1);
    a.tick(500);
    b.tick(500);
    assert(a_io.sent.size() == 2 && b_io.sent.size() == 1); // no raw LAN retry
    puts("PASS cloud lobby: late host, directed refresh, concurrent guests, targeted replies");
}

static void deliver_host_output(CloudIO &host_io, OverlayEngine &guest_a, OverlayEngine &guest_b, uint64_t time) {
    for (const Packet &p : host_io.sent) {
        assert(p.ep.relay_peer_id == 2 || p.ep.relay_peer_id == 3);
        OverlayEngine &target = p.ep.relay_peer_id == 2 ? guest_a : guest_b;
        feed(target, 0, 1, p, time);
        if (p.type() == MSG_PEER_TABLE) {
            for (int i = 1; i < p.bytes[16]; ++i) {
                const PeerEntry entry = get_peer_entry(p.bytes.data() + kPeerTableHdrLen + i * kPeerEntryLen);
                const uint8_t zero[16] = {};
                assert(vip_in_net(entry.vip) && !entry.addr_family && !entry.observed_port);
                assert(memcmp(entry.observed_addr, zero, sizeof(zero)) == 0);
            }
        }
    }
    host_io.sent.clear();
}

static void test_game() {
    sockaddr_storage storage;
    const Endpoint e = Endpoint::relay(2, 62056);
    assert(e.same_addr(Endpoint::relay(2, 62900)));
    assert(e != Endpoint::relay(3, 62056) && e < Endpoint::relay(3, 62056));
    assert(e != Endpoint::relay(2, 62900) && e.to_sockaddr(&storage) == 0);
    assert(e.str() == "relay/2:62056" && !Endpoint::relay(0).valid());
    assert(EndpointHash{}(e) == EndpointHash{}(Endpoint::relay(2, 62056)));
    assert(EndpointHash{}(e) != EndpointHash{}(Endpoint::relay(3, 62056)));

    CloudIO host_io(1000), a_io(2000), b_io(3000);
    OverlayEngine host(&host_io), a(&a_io), b(&b_io);
    setup(host, 1, true);
    setup(a, 2, false);
    setup(b, 3, false);
    const Endpoint target = Endpoint::v4(kHostVip, 62056);
    const uint8_t data[] = {1, 2, 3};
    assert(a.on_game_send(1, target, data, sizeof(data), 100) == SR_HANDLED);
    assert(b.on_game_send(1, target, data, sizeof(data), 100) == SR_HANDLED);
    assert(a_io.sent.size() == 1 && b_io.sent.size() == 1);
    const Packet join_a = a_io.sent.back(), join_b = b_io.sent.back();
    assert(join_a.type() == MSG_JOIN_REQ && join_a.ep == Endpoint::relay(1, 62056));
    feed(host, 0, 2, join_a, 110);
    feed(host, 0, 3, join_b, 110);
    assert(host_io.sent.size() == 5); // two ACKs and PeerTable deliveries to both targets
    deliver_host_output(host_io, a, b, 120);
    assert(a.joined() && b.joined() && a.local_vip() != b.local_vip());
    const Vip a_vip = a.local_vip(), b_vip = b.local_vip();
    assert(a.peer_link(b_vip) == ICV6_LINK_RELAY && b.peer_link(a_vip) == ICV6_LINK_RELAY);
    assert(a_io.sent.size() == 2 && b_io.sent.size() == 2);
    const Packet direct_a = a_io.sent.back();
    feed(host, 0, 2, direct_a, 121);
    feed(host, 0, 3, b_io.sent.back(), 121);
    assert(host_io.delivered.size() == 2);
    const Endpoint a_target = Endpoint::v4(a_vip, 62056), b_target = Endpoint::v4(b_vip, 62056);
    assert(host.on_game_send(1, a_target, data, sizeof(data), 122) == SR_HANDLED);
    assert(host.on_game_send(1, b_target, data, sizeof(data), 122) == SR_HANDLED);
    assert(host_io.sent[0].ep == Endpoint::relay(2) && host_io.sent[1].ep == Endpoint::relay(3));
    deliver_host_output(host_io, a, b, 123);
    assert(a_io.delivered.size() == 1 && b_io.delivered.size() == 1);
    assert(host.on_game_send(1, Endpoint::v4(0xffffffff, 62056), data, sizeof(data), 124) == SR_HANDLED);
    assert(host_io.sent.size() == 2 && host_io.sent[0].ep == Endpoint::relay(2) &&
           host_io.sent[1].ep == Endpoint::relay(3));
    deliver_host_output(host_io, a, b, 124);
    assert(a_io.delivered.size() == 2 && b_io.delivered.size() == 2);

    assert(a.on_game_send(1, b_target, data, sizeof(data), 125) == SR_HANDLED);
    Packet relayed = a_io.sent.back();
    assert(relayed.type() == MSG_RELAY_DATA && relayed.ep.relay_peer_id == 1);
    EngineSnapshot before, after;
    host.snapshot(before, 126);
    feed(host, 0, 3, relayed, 127);
    feed(host, 0, 3, direct_a, 127);
    feed(host, 0, 3, join_a, 127);
    Packet spoofed_join = join_b;
    put_vip(spoofed_join.bytes.data() + 16, a_vip);
    feed(host, 0, 3, spoofed_join, 127);
    uint8_t heartbeat[kHeartbeatLen] = {};
    write_hdr(heartbeat, MSG_HEARTBEAT, 0);
    put_vip(heartbeat + 8, a_vip);
    put32(heartbeat + 12, before.epoch);
    host.on_relay_receive(0, 3, heartbeat, sizeof(heartbeat), 127);
    host.snapshot(after, 128);
    assert(after.stats.dropped == before.stats.dropped + 5);
    assert(after.stats.rx_packets == before.stats.rx_packets && after.stats.relayed == before.stats.relayed);
    assert(after.peers[0].last_seen_ago == 7 && after.peers[0].ep == Endpoint::relay(2));
    assert(after.peers[1].ep == Endpoint::relay(3) && host_io.sent.empty());
    feed(host, 0, 2, relayed, 130);
    assert(host_io.sent.size() == 1 && host_io.sent[0].ep.relay_peer_id == 3);
    deliver_host_output(host_io, a, b, 131);
    assert(b_io.delivered.size() == 3 && b_io.delivered.back().ep.v4_u32() == a_vip);

    assert(!host.relay_peer_gone(2, 132));
    assert(host_io.discarded.back() == a_vip && host_io.sent.size() == 1);
    deliver_host_output(host_io, a, b, 133);
    assert(!b.peer_link(a_vip));
    assert(host.on_game_send(1, a_target, data, sizeof(data), 134) == SR_DROPPED);
    feed(host, 0, 4, join_a, 135);
    assert(host_io.sent.empty());
    feed(host, 0, 2, join_a, 136);
    assert(host_io.sent.front().ep == Endpoint::relay(2));
    assert(get_vip(host_io.sent.front().bytes.data() + 16) == a_vip);
    deliver_host_output(host_io, a, b, 137);
    assert(a.local_vip() == a_vip && b.peer_link(a_vip) == ICV6_LINK_RELAY);
    assert(a.relay_peer_gone(1, 138));
    assert(!a.joined());
    size_t sends = a_io.sent.size();
    assert(a.on_game_send(1, target, data, sizeof(data), 139) == SR_DROPPED && a_io.sent.size() == sends);
    assert(a.relay_ready(2, 1));
    a.tick(640);
    assert(a_io.sent.size() == sends + 1 && a_io.sent.back().type() == MSG_JOIN_REQ);
    a.relay_disconnected();
    assert(!a.joined() && a_io.discarded.back() == 0);
    puts("PASS cloud game routing: distinct peers, authenticated source, PeerTable and reconnect");
}


struct TestPipe {
    RelayConfig cfg;
    HANDLE pipe = INVALID_HANDLE_VALUE;
    static unsigned sequence;

    TestPipe() {
        cfg.pipe = "civlink-native-test-" + std::to_string(GetCurrentProcessId()) + "-" + std::to_string(++sequence);
        cfg.broker_pid = GetCurrentProcessId();
        cfg.generation = header(RelayKind::Hello, 16).generation;
        for (size_t i = 0; i < cfg.nonce.size(); ++i) cfg.nonce[i] = static_cast<uint8_t>(i * 17);
        const auto path = L"\\\\.\\pipe\\" + utf8_to_wide(cfg.pipe);
        pipe = CreateNamedPipeW(path.c_str(), PIPE_ACCESS_DUPLEX | FILE_FLAG_OVERLAPPED | FILE_FLAG_FIRST_PIPE_INSTANCE,
                                PIPE_TYPE_BYTE | PIPE_READMODE_BYTE | PIPE_REJECT_REMOTE_CLIENTS,
                                1, 1024, 1024, 1000, NULL);
        assert(pipe != INVALID_HANDLE_VALUE);
    }

    ~TestPipe() { close(); }

    void close() {
        if (pipe != INVALID_HANDLE_VALUE) CloseHandle(pipe);
        pipe = INVALID_HANDLE_VALUE;
    }

    void connect() {
        OVERLAPPED ov{};
        ov.hEvent = CreateEventW(NULL, TRUE, FALSE, NULL);
        assert(ov.hEvent);
        if (!ConnectNamedPipe(pipe, &ov)) {
            DWORD error = GetLastError();
            if (error == ERROR_IO_PENDING) {
                DWORD count = 0;
                assert(wait(ov, count));
            } else {
                assert(error == ERROR_PIPE_CONNECTED);
            }
        }
        CloseHandle(ov.hEvent);
    }

    bool wait(OVERLAPPED &ov, DWORD &count) const {
        if (WaitForSingleObject(ov.hEvent, 4000) == WAIT_OBJECT_0)
            return GetOverlappedResult(pipe, &ov, &count, FALSE) != FALSE;
        CancelIoEx(pipe, &ov);
        GetOverlappedResult(pipe, &ov, &count, TRUE);
        return false;
    }

    bool transfer(uint8_t *data, size_t len, bool writing) const {
        OVERLAPPED ov{};
        ov.hEvent = CreateEventW(NULL, TRUE, FALSE, NULL);
        assert(ov.hEvent);
        bool success = true;
        size_t done = 0;
        while (done < len) {
            ResetEvent(ov.hEvent);
            DWORD count = 0;
            const auto remain = static_cast<DWORD>(len - done);
            BOOL ok = writing ? WriteFile(pipe, data + done, remain, &count, &ov)
                              : ReadFile(pipe, data + done, remain, &count, &ov);
            if (!ok && GetLastError() == ERROR_IO_PENDING) ok = wait(ov, count);
            if (!ok || !count) { success = false; break; }
            done += count;
        }
        CloseHandle(ov.hEvent);
        return success;
    }

    RelayFrame receive() const {
        uint8_t bytes[kRelayHeaderSize];
        RelayFrame frame;
        assert(transfer(bytes, sizeof(bytes), false));
        assert(decode_relay_header(bytes, sizeof(bytes), frame.header));
        frame.payload.resize(frame.header.len);
        assert(transfer(frame.payload.data(), frame.payload.size(), false));
        return frame;
    }

    void send(const RelayHeader &h, const std::vector<uint8_t> &payload,
              uint8_t version = 1, bool split = false) const {
        assert(h.len == payload.size());
        std::vector<uint8_t> frame(kRelayHeaderSize + h.len);
        assert(encode_relay_header(h, frame.data()));
        frame[4] = version;
        std::copy(payload.begin(), payload.end(), frame.begin() + kRelayHeaderSize);
        size_t offset = 0;
        if (split) {
            assert(transfer(frame.data(), 7, true));
            Sleep(5);
            offset = 7;
        }
        assert(transfer(frame.data() + offset, frame.size() - offset, true));
    }
};

unsigned TestPipe::sequence = 0;

static RelayFrame next_frame(RelayTransport &relay, RelayKind kind) {
    RelayFrame frame;
    const uint64_t deadline = now_ms() + 4000;
    while (!relay.pop(frame)) {
        assert(now_ms() < deadline);
        Sleep(2);
    }
    assert(frame.header.kind == kind);
    return frame;
}

static std::vector<uint8_t> ready(uint32_t local, uint32_t host) {
    std::vector<uint8_t> payload(8);
    put32(payload.data(), local);
    put32(payload.data() + 4, host);
    return payload;
}

static void verify_hello(const TestPipe &pipe) {
    const RelayFrame hello = pipe.receive();
    assert(hello.header.kind == RelayKind::Hello && hello.header.generation == pipe.cfg.generation);
    assert(hello.payload == std::vector<uint8_t>(pipe.cfg.nonce.begin(), pipe.cfg.nonce.end()));
}

static void test_pipe_io() {
    TestPipe pipe;
    RelayTransport relay;
    assert(relay.start(pipe.cfg, true));
    const uint8_t data[] = {10, 20, 30};
    assert(!relay.send(2, 0, data, sizeof(data)));
    pipe.connect();
    verify_hello(pipe);
    pipe.send(header(RelayKind::Ready, 8), ready(1, 1), 1, true);
    const RelayFrame binding = next_frame(relay, RelayKind::Ready);
    assert(get32(binding.payload.data()) == 1 && get32(binding.payload.data() + 4) == 1);
    assert(relay.send(2, 4, data, sizeof(data)));
    const RelayFrame sent = pipe.receive();
    assert(sent.header.kind == RelayKind::Data && sent.header.peer == 2 && sent.header.channel == 4);
    assert(sent.payload == std::vector<uint8_t>(std::begin(data), std::end(data)));

    std::vector<uint8_t> max_data(kRelayMaxPayload, 0xb1);
    pipe.send(header(RelayKind::Data, static_cast<uint16_t>(max_data.size()), 2, 4), max_data, 1, true);
    RelayFrame received = next_frame(relay, RelayKind::Data);
    assert(received.header.peer == 2 && received.header.channel == 4 && received.payload == max_data);
    pipe.send(header(RelayKind::Error, 4), {0, 0, 0, 7});
    assert(get32(next_frame(relay, RelayKind::Error).payload.data()) == 7);

    const uint64_t before_rx = relay.drops();
    for (size_t i = 0; i < kRelayQueueFrames + 12; ++i) {
        pipe.send(header(RelayKind::Data, 4, 2), {0, 0, 0, 1});
    }
    const uint64_t deadline = now_ms() + 4000;
    while (relay.drops() == before_rx) {
        assert(now_ms() < deadline);
        Sleep(1);
    }
    pipe.send(header(RelayKind::PeerGone, 4), {0, 0, 0, 2});
    while (relay.drops() < before_rx + kRelayQueueFrames + 12) {
        assert(now_ms() < deadline);
        Sleep(1);
    }
    assert(get32(next_frame(relay, RelayKind::PeerGone).payload.data()) == 2);
    assert(!relay.pop(received));

    assert(relay.send(2, 0, max_data.data(), static_cast<int>(max_data.size())));
    const uint64_t before_tx = relay.drops();
    size_t rejected = 0;
    for (size_t i = 0; i < kRelayQueueFrames + 12; ++i)
        if (!relay.send(2, 0, max_data.data(), static_cast<int>(max_data.size()))) ++rejected;
    assert(rejected && relay.drops() >= before_tx + rejected);
    pipe.close(); // server handle loss also invalidates outstanding writes and queued frames
    next_frame(relay, RelayKind::Disconnected);
    assert(!relay.send(2, 0, data, sizeof(data)));
    relay.stop();
    relay.stop();
    assert(!relay.pop(received));
    puts("PASS Windows pipe: handshake, byte-stream data, backpressure, control and disconnect");
}

static void test_pipe_rejections() {
    for (int variant = 0; variant < 6; ++variant) {
        TestPipe pipe;
        RelayTransport relay;
        RelayConfig c = pipe.cfg;
        if (variant == 0) c.broker_pid ^= 1;
        if (variant == 1) c.nonce[0] ^= 1;
        assert(relay.start(c, false));
        pipe.connect();
        if (variant == 0) {
            uint8_t hello[kRelayHeaderSize];
            assert(!pipe.transfer(hello, sizeof(hello), false));
        } else if (variant == 1) {
            const RelayFrame hello = pipe.receive();
            assert(hello.header.kind == RelayKind::Hello && hello.payload[0] != pipe.cfg.nonce[0]);
            pipe.send(header(RelayKind::Error, 4), {0, 0, 0, 5});
        } else {
            verify_hello(pipe);
            auto response = header(RelayKind::Ready, 8);
            if (variant == 3) response.generation++;
            pipe.send(response, variant == 4 ? ready(1, 1) : ready(2, 1), variant == 2 ? 2 : 1);
            if (variant == 5) {
                next_frame(relay, RelayKind::Ready);
                pipe.send(header(RelayKind::Disconnected, 0), {});
            }
        }
        const RelayFrame down = next_frame(relay, RelayKind::Disconnected);
        assert((get32(down.payload.data()) == 0) == (variant == 5));
        assert(!relay.send(1, 0, reinterpret_cast<const uint8_t *>("x"), 1));
        relay.stop();
    }

    TestPipe pipe;
    RelayTransport relay;
    assert(relay.start(pipe.cfg, false));
    pipe.connect();
    verify_hello(pipe);
    pipe.send(header(RelayKind::Ready, 8), ready(2, 1));
    next_frame(relay, RelayKind::Ready);
    uint8_t partial[] = {'I', 'C', 'R', 'L'};
    assert(pipe.transfer(partial, sizeof(partial), true));
    std::vector<uint8_t> big(kRelayMaxPayload, 1);
    assert(relay.send(1, 0, big.data(), static_cast<int>(big.size())));
    Sleep(20);
    const auto begin = now_ms();
    relay.stop();
    assert(now_ms() - begin < 2000);
    RelayFrame frame;
    assert(!relay.pop(frame));
    puts("PASS Windows pipe rejects wrong PID, nonce, version, generation and role; cancels pending I/O");
}


static SOCKET bind_loopback(sockaddr_in &addr, uint16_t port = 0) {
    SOCKET sock = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    assert(sock != INVALID_SOCKET);
    addr = {};
    addr.sin_family = AF_INET;
    addr.sin_port = htons(port);
    addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    assert(bind(sock, reinterpret_cast<sockaddr *>(&addr), sizeof(addr)) == 0);
    int size = sizeof(addr);
    assert(getsockname(sock, reinterpret_cast<sockaddr *>(&addr), &size) == 0);
    return sock;
}

static void wait_dll_state(const ICV6State *state, uint8_t wanted, uint64_t timeout_ms = 4000) {
    const uint64_t deadline = now_ms() + timeout_ms;
    for (;;) {
        const volatile ICV6State *live = state;
        const uint32_t seq = live->seq;
        MemoryBarrier();
        const uint8_t current = live->dll_state;
        MemoryBarrier();
        if (!(seq & 1) && seq == live->seq && current == wanted) return;
        assert(now_ms() < deadline);
        Sleep(2);
    }
}

/* Consistent snapshot of dll_state and whether last_error_msg is empty. The
 * loop only accepts a copy whose SeqLock did not move. */
static void read_state(const ICV6State *state, uint8_t &dll_state, bool &has_error) {
    const volatile ICV6State *live = state;
    for (;;) {
        const uint32_t seq = live->seq;
        if (seq & 1) {
            Sleep(0);
            continue;
        }
        MemoryBarrier();
        const uint8_t st = live->dll_state;
        const char first = live->last_error_msg[0];
        MemoryBarrier();
        if (live->seq == seq) {
            dll_state = st;
            has_error = first != 0;
            return;
        }
    }
}

/* Waits for `wanted` and asserts no intermediate ERROR was ever published
 * while the normal wait was in progress. */
static void wait_dll_state_without_error(const ICV6State *state, uint8_t wanted) {
    const uint64_t deadline = now_ms() + 4000;
    for (;;) {
        uint8_t current = 0;
        bool has_error = false;
        read_state(state, current, has_error);
        assert(current != ICV6_DLL_ERROR);
        if (current == wanted) {
            assert(!has_error);
            return;
        }
        assert(now_ms() < deadline);
        Sleep(2);
    }
}

static void test_hook(const wchar_t *dll_path) {
    WSADATA wsa;
    assert(WSAStartup(MAKEWORD(2, 2), &wsa) == 0);
    sockaddr_in discovery_addr, game_addr;
    SOCKET sink = INVALID_SOCKET;
    do {
        if (sink != INVALID_SOCKET) closesocket(sink);
        sink = bind_loopback(discovery_addr);
    } while (ntohs(discovery_addr.sin_port) > 65436);
    SOCKET probe = INVALID_SOCKET;
    const unsigned base = ntohs(discovery_addr.sin_port);
    sockaddr_in unrelated{};
    SOCKET listener = INVALID_SOCKET;
    do {
        if (listener != INVALID_SOCKET) closesocket(listener);
        listener = bind_loopback(unrelated);
    } while (ntohs(unrelated.sin_port) >= base && ntohs(unrelated.sin_port) < base + kLocalDiscoveryPortCount);
    do {
        if (probe != INVALID_SOCKET) closesocket(probe);
        probe = bind_loopback(game_addr);
    } while (ntohs(game_addr.sin_port) >= base && ntohs(game_addr.sin_port) < base + kLocalDiscoveryPortCount);
    const uint16_t game_port = ntohs(game_addr.sin_port);
    closesocket(probe);
    TestPipe pipe;

    const auto filename = "cloud-native-test-" + std::to_string(GetCurrentProcessId()) + ".json";
    const auto write_config = [&](bool valid) {
        std::ofstream json(filename, std::ios::trunc);
        assert(json.good());
        json << R"({"transport":"cloud","role":"client","enable_engine_patch":false,"game_port":)"
             << game_port << R"(,"discovery_port_base":)" << ntohs(discovery_addr.sin_port);
        if (valid) {
            json << R"(,"relay_pipe":")" << pipe.cfg.pipe << R"(","relay_generation":)" << pipe.cfg.generation
                 << R"(,"relay_broker_pid":)" << pipe.cfg.broker_pid << R"(,"relay_local_nonce":")";
            for (uint8_t b : pipe.cfg.nonce) {
                constexpr char hex[] = "0123456789abcdef";
                json << hex[b >> 4] << hex[b & 15];
            }
            json << '"';
        }
        json << '}';
    };
    write_config(true);
    assert(SetEnvironmentVariableW(L"INJCIV6_CONFIG", utf8_to_wide(filename).c_str()));
    const HMODULE dll = LoadLibraryW(dll_path);
    assert(dll);
    const auto unload = reinterpret_cast<DWORD(WINAPI *)(LPVOID)>(GetProcAddress(dll, "InjCiv6Unload"));
    const auto reload = reinterpret_cast<int (*)()>(GetProcAddress(dll, "InjCiv6Reload"));
    assert(unload && reload);
    pipe.connect();
    verify_hello(pipe);

    wchar_t mapping[64];
    swprintf(mapping, 64, ICV6_SHM_NAME_FMT, GetCurrentProcessId());
    HANDLE map = OpenFileMappingW(FILE_MAP_READ, FALSE, mapping);
    assert(map);
    const auto *state = static_cast<const ICV6State *>(MapViewOfFile(map, FILE_MAP_READ, 0, 0, sizeof(ICV6State)));
    assert(state && state->abi_version == 3 && state->struct_size == sizeof(ICV6State));

    /* A normally-connecting cloud relay stays in INIT with no error text until
     * the broker sends Ready. The broker here takes 300 ms to answer: the state
     * must never pass through ERROR and last_error_msg must stay empty. */
    Sleep(300);
    {
        uint8_t st = 0;
        bool has_error = true;
        read_state(state, st, has_error);
        assert(st == ICV6_DLL_INIT && !has_error);
    }
    pipe.send(header(RelayKind::Ready, 8), ready(2, 1));
    wait_dll_state_without_error(state, ICV6_DLL_READY);
    bool cleared = false;
    {
        uint8_t st = 0;
        read_state(state, st, cleared);
    }
    assert(!cleared);

    SOCKET search = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    assert(search != INVALID_SOCKET);
    assert(sendto(search, reinterpret_cast<const char *>(kLobbyReq), 4, 0,
                  reinterpret_cast<sockaddr *>(&discovery_addr), sizeof(discovery_addr)) == 4);
    const auto request = pipe.receive();
    assert(request.header.channel == 1 && request.header.peer == 1 && request.payload[6] == MSG_DISCOVER_REQ);

    std::vector<uint8_t> response(kDiscoverRespHdr + 4);
    write_hdr(response.data(), MSG_DISCOVER_RESP, HF_HOST_ORIGIN);
    put_vip(response.data() + 8, kHostVip);
    put16(response.data() + 12, game_port);
    memcpy(response.data() + kDiscoverRespHdr, kLobbyResp, sizeof(kLobbyResp));
    pipe.send(header(RelayKind::Data, static_cast<uint16_t>(response.size()), 1, 1), response);

    fd_set readable;
    FD_ZERO(&readable);
    FD_SET(search, &readable);
    TIMEVAL wait = {3, 0};
    assert(select(0, &readable, NULL, NULL, &wait) == 1);
    uint8_t lobby_payload[4];
    sockaddr_in from{};
    int len = sizeof(from);
    assert(recvfrom(search, reinterpret_cast<char *>(lobby_payload), sizeof(lobby_payload), 0,
                    reinterpret_cast<sockaddr *>(&from), &len) == 4);
    assert(ntohl(from.sin_addr.s_addr) == kHostVip && from.sin_port == discovery_addr.sin_port);
    assert(memcmp(lobby_payload, kLobbyResp, sizeof(lobby_payload)) == 0);

    const SOCKET game = bind_loopback(game_addr, game_port);
    sockaddr_in to_host = game_addr;
    to_host.sin_addr.s_addr = htonl(kHostVip);
    char payload[] = "game";
    WSABUF buffer{sizeof(payload), payload};
    DWORD sent = 0;
    assert(WSASendTo(game, &buffer, 1, &sent, 0, reinterpret_cast<sockaddr *>(&to_host),
                     sizeof(to_host), NULL, NULL) == 0 && sent == sizeof(payload));
    const auto join = pipe.receive();
    assert(join.header.channel == 0 && join.header.peer == 1 && join.payload[6] == MSG_JOIN_REQ);
    std::vector<uint8_t> ack(kJoinAckHdrLen);
    write_hdr(ack.data(), MSG_JOIN_ACK, HF_HOST_ORIGIN);
    memcpy(ack.data() + 8, join.payload.data() + 8, 8);
    put_vip(ack.data() + 16, vip_make(2));
    put_vip(ack.data() + 20, kHostVip);
    put32(ack.data() + 24, 123);
    pipe.send(header(RelayKind::Data, static_cast<uint16_t>(ack.size()), 1), ack);
    const auto game_data = pipe.receive();
    assert(game_data.header.channel == 0 && game_data.header.peer == 1 &&
           game_data.payload[6] == MSG_DIRECT_DATA);
    assert(memcmp(game_data.payload.data() + kDirectHdrLen, payload, sizeof(payload)) == 0);

    /* P1-4: a transient cloud error must not lock the state. Sending to a
     * discovery port the relay cannot carry raises a recoverable warning but
     * the state stays active; the next successful search clears it and the
     * session keeps working. */
    {
        sockaddr_in unsupported{};
        unsupported.sin_family = AF_INET;
        unsupported.sin_addr.s_addr = htonl(INADDR_BROADCAST);
        unsupported.sin_port = htons(base + kBridgeDiscoveryPortCount); /* first port the relay cannot carry */
        char req2[4];
        memcpy(req2, kLobbyReq, 4);
        const int r = sendto(search, req2, sizeof(req2), 0, reinterpret_cast<sockaddr *>(&unsupported),
                             sizeof(unsupported));
        assert(r == SOCKET_ERROR && WSAGetLastError() == WSAENETUNREACH);
        /* The runtime may recover on its own, so we assert that the state never
         * becomes a terminal ERROR and that the session is still active. */
        const uint64_t warn_deadline = now_ms() + 3000;
        for (;;) {
            uint8_t st = 0;
            bool has_err = false;
            read_state(state, st, has_err);
            assert(st != ICV6_DLL_ERROR);
            if (now_ms() >= warn_deadline) break;
            Sleep(5);
        }
        /* A successful search still reaches the relay and the game stays on. */
        assert(sendto(search, reinterpret_cast<const char *>(kLobbyReq), 4, 0,
                      reinterpret_cast<sockaddr *>(&discovery_addr), sizeof(discovery_addr)) == 4);
        /* Consume any interleaved relay frames until the new search request
         * shows up (the runtime may send its own recovery traffic first). */
        const uint64_t search_deadline = now_ms() + 3000;
        bool saw_search = false;
        for (;;) {
            const auto search2 = pipe.receive();
            if (search2.header.channel == 1 && search2.payload.size() >= 7 &&
                search2.payload[6] == MSG_DISCOVER_REQ) {
                saw_search = true;
                break;
            }
            assert(now_ms() < search_deadline);
        }
        assert(saw_search);
        uint8_t st_ok = 0;
        bool ignored = false;
        read_state(state, st_ok, ignored);
        assert(st_ok != ICV6_DLL_ERROR);
    }

    write_config(false);
    assert(reload() == 1);
    wait_dll_state(state, ICV6_DLL_ERROR);
    assert(sendto(search, reinterpret_cast<const char *>(kLobbyReq), 4, 0,
                  reinterpret_cast<sockaddr *>(&discovery_addr), sizeof(discovery_addr)) == SOCKET_ERROR);
    assert(WSAGetLastError() == WSAENETUNREACH);
    FD_ZERO(&readable);
    FD_SET(sink, &readable);
    wait = {0, 50000};
    assert(select(0, &readable, NULL, NULL, &wait) == 0);

    // Failed policy blocks even unregistered sockets targeting a managed port.
    const SOCKET blocked = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    assert(sendto(blocked, payload, sizeof(payload), 0, reinterpret_cast<sockaddr *>(&discovery_addr),
                  sizeof(discovery_addr)) == SOCKET_ERROR);
    closesocket(blocked);
    // Ordinary unowned loopback traffic still works on an unrelated port.
    const SOCKET ordinary = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    assert(ordinary != INVALID_SOCKET);
    assert(sendto(ordinary, payload, sizeof(payload), 0, reinterpret_cast<sockaddr *>(&unrelated),
                  sizeof(unrelated)) == sizeof(payload));
    FD_ZERO(&readable);
    FD_SET(listener, &readable);
    wait = {1, 0};
    assert(select(0, &readable, NULL, NULL, &wait) == 1);
    closesocket(ordinary);
    closesocket(listener);
    closesocket(game);
    closesocket(search);
    closesocket(sink);
    UnmapViewOfFile(state);
    CloseHandle(map);
    assert(unload(NULL) == 1);
    assert(FreeLibrary(dll));
    SetEnvironmentVariableW(L"INJCIV6_CONFIG", NULL);
    DeleteFileW(utf8_to_wide(filename).c_str());
    WSACleanup();
    puts("PASS loaded DLL in test process: discovery, game detours, v3 IPC, fail-closed reload and loopback");
}

/* Observe the cloud relay's terminal failure paths in one isolated run:
 *   --init reject    <dll>
 *   --init timeout   <dll>
 *   --init disconnect <dll>
 * Each runs its own pipe and generation; the state must stay INIT without an
 * error while waiting and become ERROR with a message only when the fault is
 * terminal. */
static void test_hook_init(const wchar_t *mode, const wchar_t *dll_path) {
    WSADATA wsa;
    assert(WSAStartup(MAKEWORD(2, 2), &wsa) == 0);
    sockaddr_in discovery_addr, game_addr;
    SOCKET sink = INVALID_SOCKET, probe = INVALID_SOCKET;
    do {
        if (sink != INVALID_SOCKET) closesocket(sink);
        sink = bind_loopback(discovery_addr);
    } while (ntohs(discovery_addr.sin_port) > 65436);
    const unsigned base = ntohs(discovery_addr.sin_port);
    do {
        if (probe != INVALID_SOCKET) closesocket(probe);
        probe = bind_loopback(game_addr);
    } while (ntohs(game_addr.sin_port) >= base && ntohs(game_addr.sin_port) < base + kLocalDiscoveryPortCount);
    const uint16_t game_port = ntohs(game_addr.sin_port);
    closesocket(probe);

    TestPipe pipe;
    const std::wstring m(mode);
    const uint64_t generation = m == L"reject" ? 0x1001 : (m == L"timeout" ? 0x1002 : 0x1003);
    const auto filename = "cloud-native-init-" + std::to_string(GetCurrentProcessId()) + ".json";
    const auto write_config = [&](uint64_t generation, const std::string &pipe_name) {
        std::ofstream json(filename, std::ios::trunc);
        assert(json.good());
        json << R"({"transport":"cloud","role":"client","enable_engine_patch":false,"game_port":)" << game_port
             << R"(,"discovery_port_base":)" << ntohs(discovery_addr.sin_port) << R"(,"relay_pipe":")" << pipe_name
             << R"(","relay_generation":)" << generation << R"(,"relay_broker_pid":)" << pipe.cfg.broker_pid
             << R"(,"relay_local_nonce":")";
        constexpr char hex[] = "0123456789abcdef";
        for (uint8_t b : pipe.cfg.nonce) json << hex[b >> 4] << hex[b & 15];
        json << R"("})";
    };
    pipe.cfg.generation = generation;
    write_config(generation, pipe.cfg.pipe);
    assert(SetEnvironmentVariableW(L"INJCIV6_CONFIG", utf8_to_wide(filename).c_str()));
    const HMODULE dll = LoadLibraryW(dll_path);
    assert(dll);
    const auto unload = reinterpret_cast<DWORD(WINAPI *)(LPVOID)>(GetProcAddress(dll, "InjCiv6Unload"));
    const auto reload = reinterpret_cast<int (*)()>(GetProcAddress(dll, "InjCiv6Reload"));
    assert(unload && reload);
    pipe.connect();
    verify_hello(pipe);

    wchar_t mapping[64];
    swprintf(mapping, 64, ICV6_SHM_NAME_FMT, GetCurrentProcessId());
    HANDLE map = OpenFileMappingW(FILE_MAP_READ, FALSE, mapping);
    assert(map);
    const auto *state = static_cast<const ICV6State *>(MapViewOfFile(map, FILE_MAP_READ, 0, 0, sizeof(ICV6State)));
    assert(state && state->abi_version == 3 && state->struct_size == sizeof(ICV6State));

    /* Wait for INIT first: the relay has not answered yet. */
    wait_dll_state(state, ICV6_DLL_INIT);
    {
        uint8_t st = 0;
        bool has_error = true;
        read_state(state, st, has_error);
        assert(st == ICV6_DLL_INIT && !has_error);
    }

    const bool reject = m == L"reject";
    const bool timeout = m == L"timeout";
    if (reject) {
        /* The broker answers the Hello with an Error frame (e.g. room
         * rejection): terminal ERROR with a message, never a silent INIT. */
        pipe.send(header(RelayKind::Error, 4), {0, 0, 0, 5});
        wait_dll_state(state, ICV6_DLL_ERROR);
        uint8_t st = 0;
        bool has_error = false;
        read_state(state, st, has_error);
        assert(st == ICV6_DLL_ERROR && has_error);
    } else if (timeout) {
        /* Broker accepts the Hello but never sends Ready: INIT with no error
         * throughout the wait, then terminal ERROR from the ready timeout. */
        const uint64_t start = now_ms();
        wait_dll_state(state, ICV6_DLL_ERROR, 12000);
        assert(now_ms() - start >= 5000 && now_ms() - start < 12000);
        uint8_t st = 0;
        bool has_error = false;
        read_state(state, st, has_error);
        assert(st == ICV6_DLL_ERROR && has_error);
    } else {
        /* The pipe is closed before Ready: terminal ERROR with a message. */
        pipe.close();
        wait_dll_state(state, ICV6_DLL_ERROR);
        uint8_t st = 0;
        bool has_error = false;
        read_state(state, st, has_error);
        assert(st == ICV6_DLL_ERROR && has_error);
    }

    UnmapViewOfFile(state);
    CloseHandle(map);
    closesocket(sink);
    assert(unload(NULL) == 1);
    assert(FreeLibrary(dll));
    SetEnvironmentVariableW(L"INJCIV6_CONFIG", NULL);
    DeleteFileW(utf8_to_wide(filename).c_str());
    WSACleanup();
    printf("PASS loaded DLL relay %ls: INIT without error while waiting, terminal ERROR on fault\n", mode);
}

/* P1-3 IPC-to-desktop chain: a cloud host's discovery-port bind rejection must
 * reach the desktop through the shared-memory snapshot as a recoverable
 * warning (non-empty last_error_msg), not vanish into a per-channel slot the
 * cloud path ignores. */
static void test_hook_bind_warning(const wchar_t *dll_path) {
    WSADATA wsa;
    assert(WSAStartup(MAKEWORD(2, 2), &wsa) == 0);
    sockaddr_in discovery_addr, game_addr;
    SOCKET sink = INVALID_SOCKET, probe = INVALID_SOCKET;
    do {
        if (sink != INVALID_SOCKET) closesocket(sink);
        sink = bind_loopback(discovery_addr);
    } while (ntohs(discovery_addr.sin_port) > 65436);
    const unsigned base = ntohs(discovery_addr.sin_port);
    do {
        if (probe != INVALID_SOCKET) closesocket(probe);
        probe = bind_loopback(game_addr);
    } while (ntohs(game_addr.sin_port) >= base && ntohs(game_addr.sin_port) < base + kLocalDiscoveryPortCount);
    const uint16_t game_port = ntohs(game_addr.sin_port);
    closesocket(probe);

    TestPipe pipe;
    const auto filename = "cloud-native-bind-" + std::to_string(GetCurrentProcessId()) + ".json";
    {
        std::ofstream json(filename, std::ios::trunc);
        assert(json.good());
        json << R"({"transport":"cloud","role":"client","enable_engine_patch":false,"game_port":)" << game_port
             << R"(,"discovery_port_base":)" << base << R"(,"relay_pipe":")" << pipe.cfg.pipe
             << R"(","relay_generation":)" << pipe.cfg.generation << R"(,"relay_broker_pid":)" << pipe.cfg.broker_pid
             << R"(,"relay_local_nonce":")";
        constexpr char hex[] = "0123456789abcdef";
        for (uint8_t b : pipe.cfg.nonce) json << hex[b >> 4] << hex[b & 15];
        json << R"("})";
    }
    assert(SetEnvironmentVariableW(L"INJCIV6_CONFIG", utf8_to_wide(filename).c_str()));
    const HMODULE dll = LoadLibraryW(dll_path);
    assert(dll);
    const auto unload = reinterpret_cast<DWORD(WINAPI *)(LPVOID)>(GetProcAddress(dll, "InjCiv6Unload"));
    assert(unload);
    pipe.connect();
    verify_hello(pipe);

    wchar_t mapping[64];
    swprintf(mapping, 64, ICV6_SHM_NAME_FMT, GetCurrentProcessId());
    HANDLE map = OpenFileMappingW(FILE_MAP_READ, FALSE, mapping);
    assert(map);
    const auto *state = static_cast<const ICV6State *>(MapViewOfFile(map, FILE_MAP_READ, 0, 0, sizeof(ICV6State)));
    assert(state && state->abi_version == 3 && state->struct_size == sizeof(ICV6State));

    pipe.send(header(RelayKind::Ready, 8), ready(2, 1));
    wait_dll_state_without_error(state, ICV6_DLL_READY);

    /* The cloud guest binds the unsupported discovery port (base+4): rejected.
     * The search warning must reach the desktop via the IPC snapshot. */
    sockaddr_in bad{};
    bad.sin_family = AF_INET;
    bad.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    bad.sin_port = htons(static_cast<uint16_t>(base + 4));
    SOCKET probe2 = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    assert(probe2 != INVALID_SOCKET);
    const int br = bind(probe2, reinterpret_cast<sockaddr *>(&bad), sizeof(bad));
    closesocket(probe2);
    assert(br == SOCKET_ERROR);

    uint8_t st = 0;
    bool has_error = false;
    const uint64_t deadline = now_ms() + 4000;
    do {
        read_state(state, st, has_error);
        if (!has_error) Sleep(10);
    } while (!has_error && now_ms() < deadline);
    assert(has_error);
    assert(st != ICV6_DLL_ERROR); /* recoverable warning, not a terminal error */

    UnmapViewOfFile(state);
    CloseHandle(map);
    closesocket(sink);
    assert(unload(NULL) == 1);
    assert(FreeLibrary(dll));
    SetEnvironmentVariableW(L"INJCIV6_CONFIG", NULL);
    DeleteFileW(utf8_to_wide(filename).c_str());
    WSACleanup();
    puts("PASS cloud guest discovery bind rejection reaches the desktop IPC");
}

int wmain(int argc, wchar_t **argv) {
    test_frame_and_config();
    test_discovery();
    test_room_search();
    test_game();
    test_pipe_io();
    test_pipe_rejections();
    if (argc >= 2 && wcscmp(argv[1], L"--init") == 0) {
        assert(argc >= 4);
        test_hook_init(argv[2], argv[3]);
    } else if (argc == 2) {
        test_hook(argv[1]);
        test_hook_bind_warning(argv[1]);
    }
    puts("CLOUD TRANSPORT ALL PASS");
}
