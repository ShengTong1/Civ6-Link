#pragma once

#include "icv6_config.h"
#include "icv6_util.h"

#include <array>
#include <deque>
#include <vector>

namespace icv6 {

constexpr size_t kRelayHeaderSize = 24;
constexpr size_t kRelayMaxPayload = 4116;
constexpr size_t kRelayQueueFrames = 256;
constexpr size_t kRelayQueueBytes = 1024 * 1024;

enum class RelayKind : uint8_t { Hello = 1, Ready, Data, Disconnected, PeerGone, Error };

struct RelayHeader {
    RelayKind kind = RelayKind::Disconnected;
    uint8_t channel = 0;
    uint64_t generation = 0;
    uint32_t peer = 0;
    uint16_t len = 0;
};

struct RelayFrame {
    RelayHeader header;
    std::vector<uint8_t> payload;
};

bool decode_relay_header(const uint8_t *data, size_t len, RelayHeader &header);
bool encode_relay_header(const RelayHeader &header, uint8_t *data);

/* Single pipe owner. The runtime polls incoming events and engine callers only
 * enqueue. No pipe I/O or waits run under the queue/engine lock. */
class RelayTransport {
public:
    ~RelayTransport();
    bool start(const RelayConfig &config, bool host);
    void stop();
    bool send(uint32_t peer, uint8_t channel, const uint8_t *data, int len);
    bool pop(RelayFrame &frame);
    uint64_t drops() const;

private:
    struct DataQueue {
        std::deque<RelayFrame> frames;
        size_t bytes = 0;
        bool push(RelayFrame &&frame);
        bool pop(RelayFrame &frame);
        size_t discard(uint32_t peer = 0);
    };

    static DWORD WINAPI thread_entry(LPVOID self);
    void run();
    DWORD exchange(HANDLE pipe, HANDLE read_event, HANDLE write_event);
    bool accept(RelayFrame &&frame);
    void disconnect(DWORD error);

    mutable CritSec mutex_;
    HANDLE thread_ = NULL;
    HANDLE stop_ = NULL;
    HANDLE wake_ = NULL;
    RelayConfig config_;
    bool host_ = false;
    bool ready_ = false, stopping_ = true;
    bool disconnected_ = false;
    DWORD error_ = 0;
    uint32_t local_peer_ = 0, host_peer_ = 0;
    DataQueue incoming_, outgoing_;
    std::deque<RelayFrame> control_;
    uint64_t drops_ = 0;
};

} // namespace icv6
