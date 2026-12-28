#include "relay_transport.h"
#include "overlay_proto.h"

#include <algorithm>

namespace icv6 {
namespace {

constexpr DWORD kConnectMs = 5000;
constexpr DWORD kFrameMs = 5000;
constexpr size_t kMaxControlFrames = 32;
constexpr char kMagicRelay[] = "ICRL";

bool valid_header(const RelayHeader &h) {
    if (h.channel > kBridgeDiscoveryPortCount || h.len > kRelayMaxPayload) return false;
    if (h.kind == RelayKind::Data) return h.peer != 0 && h.len != 0;
    if (h.channel != 0) return false;
    switch (h.kind) {
    case RelayKind::Hello: return h.peer == 0 && h.len == 16;
    case RelayKind::Ready: return h.len == 8;
    case RelayKind::Disconnected: return h.len == 0 || h.len == 4;
    case RelayKind::PeerGone:
    case RelayKind::Error: return h.len == 4;
    default: return false;
    }
}

struct PipeIO {
    OVERLAPPED ov{};
    DWORD offset = 0;
    DWORD size = 0;
    uint64_t started = 0;
    bool pending = false;

    explicit PipeIO(HANDLE event) { ov.hEvent = event; }

    bool issue(HANDLE pipe, uint8_t *buffer, bool write) {
        ResetEvent(ov.hEvent);
        DWORD count = 0;
        BOOL ok = write ? WriteFile(pipe, buffer + offset, size - offset, &count, &ov)
                        : ReadFile(pipe, buffer + offset, size - offset, &count, &ov);
        pending = ok || GetLastError() == ERROR_IO_PENDING;
        if (ok) SetEvent(ov.hEvent);
        return pending;
    }

    bool complete(HANDLE pipe, bool &finished) {
        DWORD count = 0;
        pending = false;
        if (!GetOverlappedResult(pipe, &ov, &count, FALSE) || !count) return false;
        offset += count;
        finished = offset == size;
        return true;
    }

    void cancel(HANDLE pipe) {
        if (!pending) return;
        CancelIoEx(pipe, &ov);
        // The kernel must release the OVERLAPPED and its buffer before destruction.
        DWORD count = 0;
        GetOverlappedResult(pipe, &ov, &count, TRUE);
        pending = false;
    }
};

} // namespace

bool decode_relay_header(const uint8_t *data, size_t len, RelayHeader &out) {
    if (len != kRelayHeaderSize || memcmp(data, kMagicRelay, 4) != 0 || data[4] != 1 ||
        data[7] != 0 || get16(data + 22) != 0) return false;
    RelayHeader h{static_cast<RelayKind>(data[5]), data[6], get64(data + 8), get32(data + 16), get16(data + 20)};
    if (!valid_header(h)) return false;
    out = h;
    return true;
}

bool encode_relay_header(const RelayHeader &h, uint8_t *data) {
    if (!valid_header(h)) return false;
    memcpy(data, kMagicRelay, 4);
    data[4] = 1;
    data[5] = static_cast<uint8_t>(h.kind);
    data[6] = h.channel;
    data[7] = 0;
    put64(data + 8, h.generation);
    put32(data + 16, h.peer);
    put16(data + 20, h.len);
    put16(data + 22, 0);
    return true;
}

bool RelayTransport::DataQueue::push(RelayFrame &&frame) {
    const size_t size = kRelayHeaderSize + frame.payload.size();
    if (frames.size() >= kRelayQueueFrames || bytes + size > kRelayQueueBytes) return false;
    bytes += size;
    frames.push_back(std::move(frame));
    return true;
}

bool RelayTransport::DataQueue::pop(RelayFrame &frame) {
    if (frames.empty()) return false;
    bytes -= kRelayHeaderSize + frames.front().payload.size();
    frame = std::move(frames.front());
    frames.pop_front();
    return true;
}

size_t RelayTransport::DataQueue::discard(uint32_t peer) {
    const size_t before = frames.size();
    auto new_end = std::remove_if(frames.begin(), frames.end(), [&](const RelayFrame &frame) {
        if (peer && frame.header.peer != peer) return false;
        bytes -= kRelayHeaderSize + frame.payload.size();
        return true;
    });
    frames.erase(new_end, frames.end());
    return before - frames.size();
}

RelayTransport::~RelayTransport() { stop(); }

bool RelayTransport::start(const RelayConfig &config, bool host) {
    stop();
    if (config.pipe.empty() || !config.broker_pid) return false;
    config_ = config;
    host_ = host;
    stop_ = CreateEventW(NULL, TRUE, FALSE, NULL);
    HANDLE wake = CreateEventW(NULL, FALSE, FALSE, NULL);
    {
        CsGuard lock(mutex_);
        wake_ = wake;
        stopping_ = false;
    }
    if (stop_ && wake) thread_ = CreateThread(NULL, 0, thread_entry, this, 0, NULL);
    if (thread_) return true;
    stop();
    return false;
}

void RelayTransport::stop() {
    {
        CsGuard lock(mutex_);
        ready_ = false;
        stopping_ = true;
    }
    if (stop_) SetEvent(stop_);
    if (thread_) {
        WaitForSingleObject(thread_, INFINITE);
        CloseHandle(thread_);
        thread_ = NULL;
    }
    if (stop_) CloseHandle(stop_);
    stop_ = NULL;
    CsGuard lock(mutex_);
    if (wake_) CloseHandle(wake_);
    wake_ = NULL;
    ready_ = disconnected_ = false;
    drops_ += incoming_.discard() + outgoing_.discard();
    control_.clear();
}

bool RelayTransport::send(uint32_t peer, uint8_t channel, const uint8_t *data, int len) {
    CsGuard lock(mutex_);
    if (!ready_ || !data || len < 1 || len > static_cast<int>(kRelayMaxPayload) ||
        channel > kBridgeDiscoveryPortCount || !peer || peer == local_peer_ || (!host_ && peer != host_peer_)) {
        ++drops_;
        return false;
    }
    RelayHeader h{RelayKind::Data, channel, config_.generation, peer, static_cast<uint16_t>(len)};
    if (!outgoing_.push({h, {data, data + len}})) {
        ++drops_;
        return false;
    }
    SetEvent(wake_);
    return true;
}

bool RelayTransport::pop(RelayFrame &frame) {
    CsGuard lock(mutex_);
    if (disconnected_) {
        disconnected_ = false;
        frame = {{RelayKind::Disconnected, 0, config_.generation, 0, 4}, std::vector<uint8_t>(4)};
        put32(frame.payload.data(), error_);
        return true;
    }
    if (control_.empty()) return incoming_.pop(frame);
    frame = std::move(control_.front());
    control_.pop_front();
    return true;
}

uint64_t RelayTransport::drops() const {
    CsGuard lock(mutex_);
    return drops_;
}

DWORD WINAPI RelayTransport::thread_entry(LPVOID self) {
    static_cast<RelayTransport *>(self)->run();
    return 0;
}

void RelayTransport::disconnect(DWORD error) {
    CsGuard lock(mutex_);
    ready_ = false;
    disconnected_ = true;
    error_ = error;
    drops_ += incoming_.discard() + outgoing_.discard();
    if (error && !stopping_) ++drops_;
    control_.clear();
}

void RelayTransport::run() {
    const std::wstring path = L"\\\\.\\pipe\\" + utf8_to_wide(config_.pipe);
    HANDLE pipe = INVALID_HANDLE_VALUE;
    uint64_t deadline = now_ms() + kConnectMs;
    DWORD error = ERROR_TIMEOUT;
    while (WaitForSingleObject(stop_, 0) == WAIT_TIMEOUT && now_ms() < deadline) {
        pipe = CreateFileW(path.c_str(), GENERIC_READ | GENERIC_WRITE, 0, NULL, OPEN_EXISTING,
                           FILE_FLAG_OVERLAPPED | SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION, NULL);
        if (pipe != INVALID_HANDLE_VALUE) break;
        error = GetLastError();
        if (error != ERROR_FILE_NOT_FOUND && error != ERROR_PIPE_BUSY) break;
        if (WaitForSingleObject(stop_, 25) != WAIT_TIMEOUT) break;
    }
    if (pipe != INVALID_HANDLE_VALUE) {
        ULONG pid = 0;
        DWORD mode = PIPE_READMODE_BYTE;
        if (!GetNamedPipeServerProcessId(pipe, &pid) || pid != config_.broker_pid) {
            error = ERROR_ACCESS_DENIED;
        } else if (!SetNamedPipeHandleState(pipe, &mode, NULL, NULL)) {
            error = GetLastError();
        } else {
            HANDLE read_event = CreateEventW(NULL, TRUE, FALSE, NULL);
            HANDLE write_event = CreateEventW(NULL, TRUE, FALSE, NULL);
            error = read_event && write_event ? exchange(pipe, read_event, write_event) : GetLastError();
            if (read_event) CloseHandle(read_event);
            if (write_event) CloseHandle(write_event);
        }
        CloseHandle(pipe);
    }
    disconnect(error);
}

bool RelayTransport::accept(RelayFrame &&frame) {
    const auto &h = frame.header;
    CsGuard lock(mutex_);
    if (stopping_) return false;
    if (!ready_) {
        if (h.kind != RelayKind::Ready) return false;
        const uint32_t local = get32(frame.payload.data());
        const uint32_t host = get32(frame.payload.data() + 4);
        if (!local || !host || (local == host) != host_) return false;
        local_peer_ = local;
        host_peer_ = host;
        ready_ = true;
    } else if (h.kind == RelayKind::Data) {
        if (h.peer == local_peer_ || (!host_ && h.peer != host_peer_)) {
            ++drops_;
            return true;
        }
        if (!incoming_.push(std::move(frame))) ++drops_;
        return true;
    } else if (h.kind == RelayKind::PeerGone) {
        const uint32_t peer = get32(frame.payload.data());
        if (!peer || peer == local_peer_) return false;
        drops_ += incoming_.discard(peer) + outgoing_.discard(peer);
    } else if (h.kind != RelayKind::Error) {
        return false;
    }
    if (control_.size() >= kMaxControlFrames) return false;
    control_.push_back(std::move(frame));
    return true;
}

DWORD RelayTransport::exchange(HANDLE pipe, HANDLE read_event, HANDLE write_event) {
    std::array<uint8_t, kRelayHeaderSize + kRelayMaxPayload> wire_in{}, wire_out{};
    PipeIO read(read_event), write(write_event);
    read.size = kRelayHeaderSize;
    const RelayHeader hello{RelayKind::Hello, 0, config_.generation, 0, 16};
    encode_relay_header(hello, wire_out.data());
    memcpy(wire_out.data() + kRelayHeaderSize, config_.nonce.data(), config_.nonce.size());
    write.size = kRelayHeaderSize + hello.len;
    write.started = now_ms();
    RelayHeader header;
    DWORD status = ERROR_BROKEN_PIPE;
    bool handshake = false;
    const uint64_t handshake_start = now_ms();
    const HANDLE waits[] = {stop_, read_event, write_event, wake_};

    while (WaitForSingleObject(stop_, 0) == WAIT_TIMEOUT) {
        const uint64_t now = now_ms();
        if ((!handshake && now - handshake_start >= kFrameMs) ||
            (read.started && now - read.started >= kFrameMs) ||
            (write.started && now - write.started >= kFrameMs)) {
            status = ERROR_TIMEOUT;
            break;
        }
        if (!read.pending && !read.issue(pipe, wire_in.data(), false)) break;
        if (!write.pending && !write.size) {
            RelayFrame frame;
            {
                CsGuard lock(mutex_);
                outgoing_.pop(frame);
            }
            if (!frame.payload.empty()) {
                encode_relay_header(frame.header, wire_out.data());
                memcpy(wire_out.data() + kRelayHeaderSize, frame.payload.data(), frame.payload.size());
                write.size = kRelayHeaderSize + frame.header.len;
                write.started = now;
            }
        }
        if (!write.pending && write.size && !write.issue(pipe, wire_out.data(), true)) break;
        DWORD signaled = WaitForMultipleObjects(4, waits, FALSE, 50);
        if (signaled == WAIT_OBJECT_0 || signaled == WAIT_FAILED) break;

        if (read.pending && WaitForSingleObject(read_event, 0) == WAIT_OBJECT_0) {
            bool complete = false;
            if (!read.complete(pipe, complete)) break;
            if (!read.started) read.started = now_ms();
            if (complete && read.size == kRelayHeaderSize) {
                if (!decode_relay_header(wire_in.data(), kRelayHeaderSize, header) ||
                    header.generation != config_.generation) {
                    status = ERROR_INVALID_DATA;
                    break;
                }
                read.size += header.len;
                complete = header.len == 0;
            }
            if (complete) {
                const uint8_t *payload = wire_in.data() + kRelayHeaderSize;
                if (header.kind == RelayKind::Disconnected) {
                    status = handshake ? (header.len ? get32(payload) : 0) : ERROR_INVALID_DATA;
                    break;
                }
                if (!handshake && header.kind == RelayKind::Error) {
                    status = get32(payload);
                    if (!status) status = ERROR_ACCESS_DENIED;
                    break;
                }
                if (!accept({header, {payload, payload + header.len}})) {
                    status = ERROR_INVALID_DATA;
                    break;
                }
                handshake = true;
                read.offset = 0;
                read.size = kRelayHeaderSize;
                read.started = 0;
            }
        }
        if (write.pending && WaitForSingleObject(write_event, 0) == WAIT_OBJECT_0) {
            bool complete = false;
            if (!write.complete(pipe, complete)) break;
            if (complete) {
                write.offset = write.size = 0;
                write.started = 0;
                ResetEvent(write_event);
            }
        }
    }
    read.cancel(pipe);
    write.cancel(pipe);
    return status;
}

} // namespace icv6
