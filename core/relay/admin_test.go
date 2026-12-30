package relay

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// adminHarness runs a relay server plus its read-only admin listener on
// loopback ephemeral ports and records the structured audit log.
type adminHarness struct {
	t        *testing.T
	server   *Server
	endpoint string
	base     string
	admin    *AdminServer
	mu       sync.Mutex
	lines    []string
}

type syncBuffer struct {
	mu    *sync.Mutex
	lines *[]string
}

func (b syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	*b.lines = append(*b.lines, string(p))
	return len(p), nil
}

func (h *adminHarness) Logs() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.lines, "")
}

func startAdminHarness(t *testing.T, cfg ServerConfig) *adminHarness {
	t.Helper()
	cfg.Admin = Credential{42}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := s.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(listener.Close)
	h := &adminHarness{t: t, server: s, endpoint: listener.LocalAddr().String()}
	logger := slog.New(slog.NewJSONHandler(syncBuffer{&h.mu, &h.lines}, nil))
	admin, err := s.ListenAdmin("127.0.0.1:0", AdminOptions{Version: "test-version", Audit: logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = admin.Close(ctx)
	})
	h.admin = admin
	h.base = "http://" + admin.LocalAddr().String()
	return h
}

func (h *adminHarness) get(path string) (*http.Response, []byte) {
	h.t.Helper()
	resp, err := http.Get(h.base + path)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp, body
}

func (h *adminHarness) getJSON(path string) (int, map[string]any) {
	h.t.Helper()
	resp, body := h.get(path)
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		h.t.Fatalf("GET %s: %v (%q)", path, err, body)
	}
	return resp.StatusCode, decoded
}

// rooms returns the decoded rooms array from /v1/rooms[?full=1].
func (h *adminHarness) rooms(query string) []map[string]any {
	h.t.Helper()
	code, body := h.getJSON("/v1/rooms" + query)
	if code != http.StatusOK {
		h.t.Fatalf("rooms status %d: %v", code, body)
	}
	raw, _ := body["rooms"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		out = append(out, r.(map[string]any))
	}
	return out
}

func (h *adminHarness) detail(id string) map[string]any {
	h.t.Helper()
	code, body := h.getJSON("/v1/rooms/" + id + "?full=1")
	if code != http.StatusOK {
		h.t.Fatalf("detail status %d: %v", code, body)
	}
	return body
}

func membersOf(detail map[string]any) []map[string]any {
	raw, _ := detail["members_detail"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, m := range raw {
		out = append(out, m.(map[string]any))
	}
	return out
}

func TestAdminHealthAndHeaders(t *testing.T) {
	h := startAdminHarness(t, ServerConfig{})
	resp, body := h.get("/v1/health")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("content-type %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control %q", got)
	}
	var health struct {
		OK        bool   `json:"ok"`
		Version   string `json:"version"`
		StartedAt string `json:"started_at"`
	}
	if err := json.Unmarshal(body, &health); err != nil || !health.OK || health.Version != "test-version" || health.StartedAt == "" {
		t.Fatalf("health body: %q %v", body, err)
	}
	if _, err := time.Parse(time.RFC3339, health.StartedAt); err != nil {
		t.Fatalf("started_at %q: %v", health.StartedAt, err)
	}
	// Unknown paths are 404 JSON errors.
	if code, body := h.getJSON("/v1/nope"); code != http.StatusNotFound || body["error"] != "not_found" {
		t.Fatalf("unknown path: %d %v", code, body)
	}
	if code, _ := h.getJSON("/v1/"); code != http.StatusNotFound {
		t.Fatalf("/v1/ status %d", code)
	}
}

func TestAdminStatsMatchesSnapshot(t *testing.T) {
	h := startAdminHarness(t, ServerConfig{RoomCapacity: 4, RoomTTL: time.Hour, InviteTTL: time.Minute, IdleTimeout: 5 * time.Second, ResumeGrace: 2 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	createTest(t, ctx, h.endpoint, h.server.cfg.Admin)
	_, body := h.get("/v1/stats")
	var stats struct {
		Stats   ServerStats `json:"stats"`
		UptimeS float64     `json:"uptime_s"`
		Limits  struct {
			MaxRooms     int     `json:"max_rooms"`
			MaxMembers   int     `json:"max_members"`
			RoomCapacity int     `json:"room_capacity"`
			RoomRPS      int     `json:"room_pps"`
			RoomBPS      int     `json:"room_bps"`
			RoomTTL      float64 `json:"room_ttl_s"`
			InviteTTL    float64 `json:"invite_ttl_s"`
			IdleTimeout  float64 `json:"idle_timeout_s"`
			ResumeGrace  float64 `json:"resume_grace_s"`
		} `json:"limits"`
	}
	if err := json.Unmarshal(body, &stats); err != nil {
		t.Fatal(err)
	}
	want := h.server.Snapshot()
	if stats.Stats.Rooms != want.Rooms || stats.Stats.Members != want.Members || stats.Stats.Online != want.Online ||
		stats.Stats.Created != want.Created || stats.Stats.Received != want.Received || stats.Stats.Limited != want.Limited {
		t.Fatalf("stats mismatch: http=%+v snapshot=%+v", stats.Stats, want)
	}
	if stats.Stats.Rooms != 1 || stats.Stats.Members != 1 || stats.Stats.Online != 1 || stats.Stats.Created != 1 {
		t.Fatalf("room stats: %+v", stats.Stats)
	}
	if stats.UptimeS < 0 || stats.Limits.MaxRooms != 64 || stats.Limits.MaxMembers != 512 ||
		stats.Limits.RoomCapacity != 4 || stats.Limits.RoomTTL != 3600 || stats.Limits.InviteTTL != 60 ||
		stats.Limits.IdleTimeout != 5 || stats.Limits.ResumeGrace != 2 {
		t.Fatalf("limits or uptime wrong: %+v", stats)
	}
}

func TestAdminRoomsListingAndDetail(t *testing.T) {
	h := startAdminHarness(t, ServerConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	// Two rooms, each with one host and one guest, over real loopback clients.
	_, roomA := createTest(t, ctx, h.endpoint, h.server.cfg.Admin)
	joinTest(t, ctx, h.endpoint, roomA)
	_, roomB := createTest(t, ctx, h.endpoint, h.server.cfg.Admin)
	joinTest(t, ctx, h.endpoint, roomB)

	code, list := h.getJSON("/v1/rooms")
	if code != http.StatusOK {
		t.Fatalf("rooms status %d", code)
	}
	if list["truncated"] != false || list["count"].(float64) != 2 {
		t.Fatalf("rooms meta: %+v", list)
	}
	rooms := h.rooms("")
	if len(rooms) != 2 {
		t.Fatalf("room count %d", len(rooms))
	}
	for _, room := range rooms {
		if room["members"].(float64) != 2 || room["online"].(float64) != 2 {
			t.Fatalf("members/online: %+v", room)
		}
		if room["state"] != "active" || room["capacity"].(float64) != 16 || room["epoch"].(float64) == 0 {
			t.Fatalf("room fields: %+v", room)
		}
		if _, ok := room["members_detail"]; ok {
			t.Fatalf("listing must not include members_detail: %+v", room)
		}
		for _, field := range []string{"created_at", "expires_at", "invite_expires_at"} {
			if _, err := time.Parse(time.RFC3339, room[field].(string)); err != nil {
				t.Fatalf("%s: %v", field, err)
			}
		}
		// Default: room_id is masked to 8 hex characters plus an ellipsis.
		id := room["room_id"].(string)
		if room["room_id_masked"] != true || len(id) != 8+len("…") || !strings.HasSuffix(id, "…") {
			t.Fatalf("masked room_id: %q masked=%v", id, room["room_id_masked"])
		}
		if _, err := hex.DecodeString(id[:8]); err != nil {
			t.Fatalf("mask keeps hex prefix: %q", id)
		}
	}
	// ?full=1 returns the complete 32-hex room id for local callers.
	full := h.rooms("?full=1")
	for _, room := range full {
		id := room["room_id"].(string)
		if room["room_id_masked"] != false || len(id) != 32 {
			t.Fatalf("full room_id: %q masked=%v", id, room["room_id_masked"])
		}
		if _, err := hex.DecodeString(id); err != nil {
			t.Fatalf("full id not hex: %q", id)
		}
	}
	// Every masked id is the prefix of its full counterpart.
	prefixes := map[string]bool{}
	for _, room := range full {
		prefixes[room["room_id"].(string)[:8]+"…"] = true
	}
	for _, room := range rooms {
		if !prefixes[room["room_id"].(string)] {
			t.Fatalf("masked id %q has no full match", room["room_id"])
		}
	}
	// Detail adds members_detail with online/last_seen/generation/deadlines.
	detail := h.detail(full[0]["room_id"].(string))
	members := membersOf(detail)
	if len(members) != 2 {
		t.Fatalf("members_detail: %+v", detail)
	}
	hosts := 0
	for _, m := range members {
		if m["is_host"] == true {
			hosts++
		}
		if m["online"] != true || m["peer_id"].(float64) == 0 || m["generation"].(float64) == 0 {
			t.Fatalf("member detail: %+v", m)
		}
		if _, ok := m["last_seen_age_s"].(float64); !ok {
			t.Fatalf("last_seen_age_s missing: %+v", m)
		}
		if _, err := time.Parse(time.RFC3339, m["idle_deadline_at"].(string)); err != nil {
			t.Fatalf("idle_deadline_at: %v", err)
		}
		if _, err := time.Parse(time.RFC3339, m["expires_at"].(string)); err != nil {
			t.Fatalf("expires_at: %v", err)
		}
	}
	if hosts != 1 {
		t.Fatalf("host count %d", hosts)
	}
	// Detail without ?full=1 still masks the id.
	code, masked := h.getJSON("/v1/rooms/" + full[0]["room_id"].(string))
	if code != http.StatusOK || masked["room_id_masked"] != true || len(masked["room_id"].(string)) != 8+len("…") {
		t.Fatalf("detail default mask: %d %+v", code, masked)
	}
}

func TestAdminErrorsAndMethodLimits(t *testing.T) {
	h := startAdminHarness(t, ServerConfig{})
	// Only GET is served; every other method is 405 with Allow: GET.
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"} {
		req, err := http.NewRequest(method, h.base+"/v1/rooms", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "GET" {
			t.Fatalf("%s status %d allow %q", method, resp.StatusCode, resp.Header.Get("Allow"))
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s missing no-store", method)
		}
		// HEAD carries no body by definition; other methods carry the JSON error.
		if method != http.MethodHead && !strings.Contains(string(body), `"method_not_allowed"`) {
			t.Fatalf("%s body %q", method, body)
		}
	}
	// POST to a room path is also 405, never a mutation.
	req, _ := http.NewRequest("POST", h.base+"/v1/rooms/"+strings.Repeat("ab", 16), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST room status %d", resp.StatusCode)
	}
	// Nonexistent valid id -> 404 room_not_found.
	missing := strings.Repeat("ab", 16)
	code, body := h.getJSON("/v1/rooms/" + missing)
	if code != http.StatusNotFound || body["error"] != "room_not_found" {
		t.Fatalf("missing room: %d %+v", code, body)
	}
	// Malformed ids -> 400 invalid_room_id.
	for _, bad := range []string{"zz", strings.Repeat("g", 32), "0123456789abcdef0123456789abcde",
		"0123456789abcdef0123456789abcdefff", "deadbeef…", "0123456789ABCDEF0123456789ABCDEF"} {
		code, body := h.getJSON("/v1/rooms/" + url.PathEscape(bad))
		if code != http.StatusBadRequest || body["error"] != "invalid_room_id" {
			t.Fatalf("bad id %q: %d %+v", bad, code, body)
		}
	}
	// A nested path under /v1/rooms/ is not found, not a room lookup.
	if code, _ := h.getJSON("/v1/rooms/" + missing + "/extra"); code != http.StatusNotFound {
		t.Fatalf("nested path status %d", code)
	}
	if code, _ := h.getJSON("/v1/rooms/"); code != http.StatusNotFound {
		t.Fatalf("empty id status %d", code)
	}
}

func TestAdminMemberLifecycle(t *testing.T) {
	// Short IdleTimeout/ResumeGrace prove online -> offline -> removed without
	// long waits; the client heartbeat is kept above the idle timeout only for
	// the initial join, then the guest socket is closed.
	h := startAdminHarness(t, ServerConfig{IdleTimeout: 300 * time.Millisecond, ResumeGrace: 300 * time.Millisecond, RoomTTL: time.Hour})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, room := createTest(t, ctx, h.endpoint, h.server.cfg.Admin)
	guest, state := joinTest(t, ctx, h.endpoint, room)

	onlineOf := func(peer uint32) (found, online bool, age float64) {
		rooms := h.rooms("?full=1")
		if len(rooms) != 1 {
			return false, false, 0
		}
		detail := h.detail(rooms[0]["room_id"].(string))
		for _, m := range membersOf(detail) {
			if uint32(m["peer_id"].(float64)) == peer {
				return true, m["online"] == true, m["last_seen_age_s"].(float64)
			}
		}
		return false, false, 0
	}
	if found, online, _ := onlineOf(state.PeerID); !found || !online {
		t.Fatalf("guest not online after join: found=%v online=%v", found, online)
	}
	// Stop the guest's heartbeats. After IdleTimeout it is offline but still
	// occupies a slot; after IdleTimeout + ResumeGrace it is removed.
	guest.Close()
	waitFor(t, func() bool {
		found, online, _ := onlineOf(state.PeerID)
		return found && !online
	})
	// last_seen_age_s must keep growing while the offline member is retained.
	_, _, ageA := onlineOf(state.PeerID)
	time.Sleep(120 * time.Millisecond)
	_, _, ageB := onlineOf(state.PeerID)
	if ageB <= ageA {
		t.Fatalf("last_seen_age_s did not grow: %f -> %f", ageA, ageB)
	}
	waitFor(t, func() bool {
		found, _, _ := onlineOf(state.PeerID)
		return !found
	})
	// The host stays; the room still lists one member, online.
	rooms := h.rooms("")
	if len(rooms) != 1 || rooms[0]["members"].(float64) != 1 || rooms[0]["online"].(float64) != 1 {
		t.Fatalf("after guest removal: %+v", rooms)
	}
	// The host ends the room: it disappears from /v1/rooms.
	host := dialTestCtx(t, ctx, h.endpoint, h.server.cfg.Admin)
	if _, err := host.CreateRoom(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(h.rooms("")) == 2 })
	if err := host.EndRoom(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(h.rooms("")) == 1 })
}

func TestAdminGenerationAfterResumeAndNoSecrets(t *testing.T) {
	h := startAdminHarness(t, ServerConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	host, room := createTest(t, ctx, h.endpoint, h.server.cfg.Admin)
	guest, state := joinTest(t, ctx, h.endpoint, room)
	_ = host

	generationOf := func(peer uint32) uint32 {
		rooms := h.rooms("?full=1")
		if len(rooms) != 1 {
			return 0
		}
		detail := h.detail(rooms[0]["room_id"].(string))
		for _, m := range membersOf(detail) {
			if uint32(m["peer_id"].(float64)) == peer {
				return uint32(m["generation"].(float64))
			}
		}
		return 0
	}
	before := generationOf(state.PeerID)
	if before == 0 || before != state.Generation {
		t.Fatalf("generation before resume: api=%d session=%d", before, state.Generation)
	}
	// A socket failure makes the client RESUME, which bumps the generation.
	guest.mu.Lock()
	oldSocket := guest.socket
	oldSocket.Close()
	guest.mu.Unlock()
	waitFor(t, func() bool { return guest.Snapshot().Generation == state.Generation+1 })
	after := generationOf(state.PeerID)
	if after != before+1 {
		t.Fatalf("generation after resume: before=%d after=%d", before, after)
	}
	// The resume credential, join capability, admin credential and any boot
	// secret must never appear in any response body or the audit log.
	secretValues := []string{
		hex.EncodeToString(h.server.cfg.Admin[:]),
		hex.EncodeToString(state.ResumeCapability[:]),
		hex.EncodeToString(room.JoinCapability[:]),
		hex.EncodeToString(h.server.secret[:]),
	}
	for _, path := range []string{"/v1/health", "/v1/stats", "/v1/rooms", "/v1/rooms?full=1"} {
		_, body := h.get(path)
		for _, secret := range secretValues {
			if strings.Contains(string(body), secret) {
				t.Fatalf("secret leaked in %s", path)
			}
		}
	}
	logs := h.Logs()
	for _, secret := range secretValues {
		if strings.Contains(logs, secret) {
			t.Fatalf("secret leaked in audit log")
		}
	}
}

func TestAdminNonLoopbackRejected(t *testing.T) {
	s := newTestServer(t, ServerConfig{})
	for _, addr := range []string{"0.0.0.0:34801", "[::]:34801", "192.168.1.5:34801", "10.0.0.1:34801",
		"8.8.8.8:34801", "172.16.0.1:34801", "localhost:34801", "example.com:34801", "", "127.0.0.1",
		"127.0.0.1:notaport", "127.0.0.1:99999", "[:]:34801"} {
		if _, err := s.ListenAdmin(addr, AdminOptions{}); err == nil {
			t.Fatalf("non-loopback or malformed address accepted: %q", addr)
		}
	}
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0", "127.0.0.2:0"} {
		a, err := s.ListenAdmin(addr, AdminOptions{})
		if err != nil {
			t.Fatalf("loopback address %q rejected: %v", addr, err)
		}
		bound, ok := a.LocalAddr().(*net.TCPAddr)
		if !ok || !bound.IP.IsLoopback() {
			t.Fatalf("bound non-loopback for %q: %v", addr, a.LocalAddr())
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = a.Close(ctx)
		cancel()
	}
}

func TestAdminAuditLogShape(t *testing.T) {
	h := startAdminHarness(t, ServerConfig{})
	// A query parameter named like a secret must never appear in the log.
	_, _ = h.get("/v1/rooms?full=1&secret=audit-sentinel")
	_ = h.rooms("?full=1")
	logs := h.Logs()
	if !strings.Contains(logs, `"msg":"admin"`) {
		t.Fatalf("audit line missing: %q", logs)
	}
	if strings.Contains(logs, "audit-sentinel") || strings.Contains(logs, "full=1") {
		t.Fatalf("query leaked into audit log: %q", logs)
	}
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	var entry map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatalf("audit line not JSON: %v", err)
	}
	for _, field := range []string{"remote", "path", "status", "duration_ms", "bytes", "method"} {
		if _, ok := entry[field]; !ok {
			t.Fatalf("audit line missing %s: %+v", field, entry)
		}
	}
	if entry["remote"] != "127.0.0.1" || entry["path"] != "/v1/rooms" || entry["status"].(float64) != 200 || entry["method"] != "GET" {
		t.Fatalf("audit line fields: %+v", entry)
	}
}

func TestAdminConcurrentWithDataPlane(t *testing.T) {
	h := startAdminHarness(t, ServerConfig{PeerPPS: 100000, PeerBPS: 1 << 30, RoomPPS: 100000, RoomBPS: 1 << 30})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	host, room := createTest(t, ctx, h.endpoint, h.server.cfg.Admin)
	guest, state := joinTest(t, ctx, h.endpoint, room)
	_ = state
	const n = 1000
	payload := bytes.Repeat([]byte{7}, 128)
	// Drain host receive path; count and verify each forwarded frame.
	received := make(chan int, n)
	go func() {
		count := 0
		for count < n {
			msg, err := host.RecvICV6(ctx)
			if err != nil {
				break
			}
			if bytes.Equal(msg.Payload, payload) {
				count++
			}
		}
		received <- count
	}()
	var wg sync.WaitGroup
	errs := make(chan error, 2*n)
	// 1000 GET /v1/rooms spread over 64 keep-alive workers. The worker pool
	// (rather than 1000 simultaneous TCP connects) keeps the Windows ephemeral
	// port range from exhausting, which would otherwise fail connects before
	// they ever reach the server under test.
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	defer client.CloseIdleConnections()
	jobs := make(chan struct{}, n)
	for i := 0; i < n; i++ {
		jobs <- struct{}{}
	}
	close(jobs)
	workers := 64
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				resp, err := client.Get(h.base + "/v1/rooms")
				if err != nil {
					errs <- fmt.Errorf("admin GET: %w", err)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					errs <- fmt.Errorf("admin status %d", resp.StatusCode)
				}
			}
		}()
	}
	// 1000 DATA frames from the guest to the host concurrently.
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := guest.SendICV6(room.PeerID, 0, payload); err != nil {
				errs <- fmt.Errorf("send: %w", err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	select {
	case got := <-received:
		if got != n {
			t.Fatalf("forwarded frames lost: %d/%d", got, n)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for forwarded frames: %v", ctx.Err())
	}
	if t.Failed() {
		return
	}
}

// TestAdminRoomExpiry proves an expired room disappears from /v1/rooms and
// that /v1/rooms/{id} then answers 404. The server clock is advanced through
// handle(), exactly as the UDP data path would.
func TestAdminRoomExpiry(t *testing.T) {
	cfg := ServerConfig{RoomTTL: time.Second, InviteTTL: time.Second}
	cfg.Admin = Credential{42}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := &adminHarness{t: t, server: s}
	admin, err := s.ListenAdmin("127.0.0.1:0", AdminOptions{Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = admin.Close(ctx)
	})
	h.base = "http://" + admin.LocalAddr().String()
	now := time.Now()
	addr := netip.MustParseAddrPort("127.0.0.1:5001")
	pkt, _ := testHandshake(t, s, Create, Session{}, s.cfg.Admin, addr, now)
	host := requireSession(t, pkt)
	if len(h.rooms("?full=1")) != 1 {
		t.Fatal("room not listed after CREATE")
	}
	// Advance past RoomTTL and let cleanup expire the room.
	s.mu.Lock()
	s.cleanup(now.Add(2 * time.Second))
	s.mu.Unlock()
	if rooms := h.rooms(""); len(rooms) != 0 {
		t.Fatalf("expired room still listed: %+v", rooms)
	}
	id := hex.EncodeToString(host.RoomID[:])
	if code, body := h.getJSON("/v1/rooms/" + id); code != http.StatusNotFound || body["error"] != "room_not_found" {
		t.Fatalf("expired room detail: %d %+v", code, body)
	}
}

// --- shared test helpers (kept local to this file) ---

func dialTestCtx(t *testing.T, ctx context.Context, endpoint string, admin Credential) *Client {
	t.Helper()
	c, err := Dial(ctx, ClientConfig{Endpoint: endpoint, Admin: admin, Heartbeat: 5 * time.Second, ReconnectAfter: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}
