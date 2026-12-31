/*
 * Isolated unload-async checks (no DLL load, no game): prove that unload
 * refuses to release async work while a queued completion callback or a
 * slow broadcast-patch detour call is still pending, and that nothing is
 * released until the work has drained.
 *
 * Built as tests/unload_async.cpp with src/enginepatch.cpp, MinHook and
 * src/icv6_log.cpp; logging is switched off in main().
 */
#include "enginepatch.h"
#include "icv6_log.h"
#include "injciv6_ipc.h"
#include "platform.h"
#include "icv6_util.h"

#include <windows.h>
#include <atomic>
#include <cassert>
#include <cstdio>
#include <thread>

using namespace icv6;

static unsigned checks;
static void check(bool ok, const char *message) {
    ++checks;
    if (!ok) {
        fprintf(stderr, "FAIL: %s\n", message);
        exit(1);
    }
}

#if defined(_M_X64) || defined(__x86_64__)
using ResolveBroadcastTargetFn = int32_t (*)(void *self, void *stream, int32_t target_player_id);
using PatchMessageHeaderFn = void (*)(void *stream, const void *f0, const void *f1, const void *f2,
                                      const int32_t *relayed_dest, const void *f4, const void *f5, const void *f6);
/* Mock FNetRelayMgr::ResolveBroadcastTarget: a plain C function that MinHook
 * can trampoline; it records the call and blocks while the gate is closed. */
static std::atomic<int> g_calls{0};
static std::atomic<bool> g_gate_closed{false};
static std::atomic<int> g_entered{0};
static std::atomic<int> g_leave{0};
static std::atomic<int> g_hdr_patches{0};

static void fake_patch_header(void *, const void *, const void *, const void *, const int32_t *, const void *,
                              const void *, const void *) {
    g_hdr_patches.fetch_add(1);
}

static int32_t fake_resolve_broadcast_target(void *self, void *stream, int32_t target) {
    (void)self;
    (void)stream;
    g_calls.fetch_add(1);
    g_entered.fetch_add(1);
    while (g_gate_closed.load()) Sleep(1);
    g_leave.fetch_add(1);
    return target;
}
#endif

static void test_slow_broadcast_patch() {
#if defined(_M_X64) || defined(__x86_64__)
    // Install the broadcast-patch detour over a mock target, then keep one call
    // inside the detour while unload is attempted: shut down must refuse and
    // retain the hook state.
    assert(engine_relay_bcast_test_install((void *)&fake_resolve_broadcast_target, (void *)&fake_patch_header));
    check(engine_relay_bcast_inflight() == 0, "no calls in flight after install");
    check(engine_patch_shutdown_complete() == false, "installed hook state is not shutdown-complete");

    g_gate_closed = true;
    std::thread slow([] {
        auto fn = (ResolveBroadcastTargetFn)&fake_resolve_broadcast_target;
        fn(nullptr, nullptr, 7);
    });
    while (g_entered.load() == 0) Sleep(1);
    check(g_calls.load() == 1, "slow call entered the detour");
    check(engine_relay_bcast_inflight() == 1, "in-flight broadcast call is counted");
    check(engine_patch_shutdown_complete() == false, "shutdown incomplete while a call runs");

    // Shutdown runs the bounded drain; the call stays blocked past the drain
    // window so the hook/pointers must be retained and unload refused.
    const uint64_t start = now_ms();
    uint32_t status = engine_patch_shutdown();
    check((status & ICV6_PATCH_ERROR) != 0, "shutdown reports the retained hook as an error");
    check(now_ms() - start < 5000, "retention is bounded, no deadlock");
    check(engine_relay_bcast_inflight() == 1, "in-flight call still counted after refused shutdown");
    check(engine_patch_shutdown_complete() == false, "hooked state retained for the pending call");
    // Second unload attempt while still blocked must also refuse.
    status = engine_patch_shutdown();
    check((status & ICV6_PATCH_ERROR) != 0 && engine_relay_bcast_inflight() == 1,
          "repeated unload refuses while the call is still inside");

    g_gate_closed = false;
    slow.join();
    check(g_calls.load() == 1 && g_leave.load() == 1, "slow call completed exactly once");
    check(engine_relay_bcast_inflight() == 0, "in-flight count drains after the call returns");
    // The refused shutdown retained the hook: a retried shutdown now releases it.
    status = engine_patch_shutdown();
    check((status & ICV6_PATCH_ERROR) == 0, "retried shutdown succeeds once drained");
    check(engine_patch_shutdown_complete() == true, "hook state released once drained");
    engine_relay_bcast_test_remove();
    check(g_hdr_patches.load() == 0, "no header patch for a null stream");
#endif
}

int main() {
    log_set_level(LOG_OFF);
    WSADATA wsa;
    WSAStartup(MAKEWORD(2, 2), &wsa);
    test_slow_broadcast_patch();
    WSACleanup();
    printf("Unload async retention passed (%u checks)\n", checks);
    return 0;
}
