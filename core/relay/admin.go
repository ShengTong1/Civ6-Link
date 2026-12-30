package relay

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// Read-only room management over HTTP on the loopback interface.
//
// The relay keeps a zero-dependency, default-off management listener that is
// only ever bound to a loopback address. It exposes four GET endpoints under
// /v1, never mutates server state, and never renders credentials, keys,
// request ids or member addresses. All state is copied under Server.mu by
// AdminSnapshot and encoded after the lock is released, so a slow client can
// never stall the UDP data plane.
const (
	// AdminDefaultListen is the suggested loopback address for the management
	// listener. It is only used when --admin-listen is passed explicitly; the
	// listener is off by default.
	AdminDefaultListen = "127.0.0.1:34801"
	// adminRequestBodyLimit bounds how much of an unexpected request body is
	// drained before the connection is closed.
	adminRequestBodyLimit = 1 << 10
	// adminMaxResponseBytes is the hard cap on an encoded response body. The
	// default limits (64 rooms, 512 members) stay far below it.
	adminMaxResponseBytes = 256 << 10
)

// AdminTimeouts bounds one management request and the lifetime of idle
// connections. Every field is wired into http.Server so a stuck client can
// neither block the relay nor hold a goroutine indefinitely.
type AdminTimeouts struct {
	ReadHeader, Read, Write, Idle time.Duration
	Request                       time.Duration
	MaxHeaderBytes                int
}

// DefaultAdminTimeouts returns the production defaults: a 2 second request
// budget and conservative header/keep-alive limits.
func DefaultAdminTimeouts() AdminTimeouts {
	return AdminTimeouts{
		ReadHeader: 2 * time.Second, Read: 2 * time.Second, Write: 2 * time.Second,
		Idle: 30 * time.Second, Request: 2 * time.Second, MaxHeaderBytes: 16 << 10,
	}
}

// AdminLimits is the read-only view of ServerConfig limits shown by /v1/stats.
type AdminLimits struct {
	MaxRooms     int           `json:"max_rooms"`
	MaxMembers   int           `json:"max_members"`
	RoomCapacity int           `json:"room_capacity"`
	RoomPPS      int           `json:"room_pps"`
	RoomBPS      int           `json:"room_bps"`
	RoomTTL      time.Duration `json:"-"`
	InviteTTL    time.Duration `json:"-"`
	IdleTimeout  time.Duration `json:"-"`
	ResumeGrace  time.Duration `json:"-"`
}

// AdminLimitsJSON is the wire form of AdminLimits with durations in seconds.
type AdminLimitsJSON struct {
	MaxRooms     int     `json:"max_rooms"`
	MaxMembers   int     `json:"max_members"`
	RoomCapacity int     `json:"room_capacity"`
	RoomPPS      int     `json:"room_pps"`
	RoomBPS      int     `json:"room_bps"`
	RoomTTL      float64 `json:"room_ttl_s"`
	InviteTTL    float64 `json:"invite_ttl_s"`
	IdleTimeout  float64 `json:"idle_timeout_s"`
	ResumeGrace  float64 `json:"resume_grace_s"`
}

// AdminMember is one member row of a room, copied under Server.mu.
type AdminMember struct {
	PeerID         uint32
	Host           bool
	Online         bool
	LastSeen       time.Time
	Generation     uint32
	IdleDeadlineAt time.Time
	ExpiresAt      time.Time
}

// AdminRoom is one room row, copied under Server.mu. It never carries the
// room's join credential or any member key.
type AdminRoom struct {
	ID              RoomID
	Epoch           uint64
	ExpiresAt       time.Time
	InviteExpiresAt time.Time
	State           string
	Capacity        int
	Online          int
	// RoomTTL is the configured maximum room lifetime. Room does not store
	// its creation time, so created_at is derived as ExpiresAt - RoomTTL,
	// which is exact for rooms created under the current configuration.
	RoomTTL time.Duration
	Members []AdminMember
}

// AdminSnapshot is the consistent, lock-free view returned by
// Server.AdminSnapshot. All slices are newly allocated.
type AdminSnapshot struct {
	Now    time.Time
	Stats  ServerStats
	Limits AdminLimits
	Rooms  []AdminRoom
}

const AdminRoomActive = "active"

// AdminLocalAddr validates --admin-listen. Only a numeric IP literal that is a
// loopback address is accepted: 127.0.0.0/8 for IPv4 and ::1 for IPv6, with a
// numeric port in 0..65535 (0 picks a free port, used by tests). Hostnames,
// unspecified addresses (0.0.0.0, ::), private and public addresses are all
// rejected so the listener can never be exposed by accident.
func AdminLocalAddr(listen string) (netip.AddrPort, error) {
	if listen == "" {
		return netip.AddrPort{}, errors.New("management listener address is empty")
	}
	if len(listen) > 128 {
		return netip.AddrPort{}, errors.New("management listener address is too long")
	}
	addr, err := netip.ParseAddrPort(listen)
	if err != nil || addr.Addr().Zone() != "" {
		return netip.AddrPort{}, errors.New("management listener requires a numeric loopback IP and a port, for example " + AdminDefaultListen)
	}
	if !addr.Addr().IsLoopback() {
		return netip.AddrPort{}, errors.New("management listener only accepts loopback addresses (127.0.0.1 or [::1]); refusing a non-loopback bind")
	}
	return addr, nil
}

// AdminServer is the read-only management HTTP endpoint.
type AdminServer struct {
	server   *Server
	version  string
	started  time.Time
	audit    *slog.Logger
	timeouts AdminTimeouts
	listen   net.Listener
	http     *http.Server
	done     chan struct{}
}

// AdminOptions configures an AdminServer. Version is the release string shown
// by /v1/health. Audit receives one structured line per /v1/* request; nil
// discards it. Timeouts zero values select DefaultAdminTimeouts.
type AdminOptions struct {
	Version  string
	Audit    *slog.Logger
	Timeouts AdminTimeouts
}

// AdminRouter exposes the read-only handler without opening a listener. It is
// shared by ListenAdmin and the tests. fullRoomID controls whether responses
// carry the complete room id instead of the default masked prefix.
func AdminRouter(server *Server, opts AdminOptions, fullRoomID func(*http.Request) bool) http.Handler {
	a := &AdminServer{server: server, version: opts.Version, started: time.Now().UTC(), audit: opts.Audit, timeouts: opts.Timeouts}
	if a.timeouts.Request <= 0 {
		a.timeouts = DefaultAdminTimeouts()
	}
	if fullRoomID == nil {
		fullRoomID = func(*http.Request) bool { return false }
	}
	handler := http.Handler(http.HandlerFunc(a.serveHTTP))
	// Recover panics into a 500 without leaking a stack trace.
	handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":"internal"}`+"\n")
			}
		}()
		a.serveHTTP(w, r)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		handler.ServeHTTP(recorder, r)
		if recorder.status == 0 {
			recorder.status = http.StatusOK
		}
		a.logAccess(r, recorder.status, recorder.bytes, time.Since(start))
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wrote {
		return
	}
	r.status = code
	r.wrote = true
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if !r.wrote {
		r.status = http.StatusOK
		r.wrote = true
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += n
	return n, err
}

// logAccess writes one structured audit line per /v1/* request. It records the
// remote host (loopback only), path, status and duration. Query strings,
// headers and response bodies are never logged.
func (a *AdminServer) logAccess(r *http.Request, status, bytes int, d time.Duration) {
	if a.audit == nil {
		return
	}
	remote := r.RemoteAddr
	if host, _, err := net.SplitHostPort(remote); err == nil {
		remote = host
	}
	a.audit.Info("admin", "remote", remote, "method", r.Method, "path", r.URL.Path,
		"status", status, "bytes", bytes, "duration_ms", float64(d.Microseconds())/1000)
}

// ListenAdmin binds the management listener on a loopback address and serves
// until Close. The caller must close the returned AdminServer.
func (s *Server) ListenAdmin(listen string, opts AdminOptions) (*AdminServer, error) {
	addr, err := AdminLocalAddr(listen)
	if err != nil {
		return nil, err
	}
	if opts.Timeouts.Request <= 0 {
		opts.Timeouts = DefaultAdminTimeouts()
	}
	a := &AdminServer{server: s, version: opts.Version, started: time.Now().UTC(), audit: opts.Audit, timeouts: opts.Timeouts}
	handler := AdminRouter(s, opts, func(r *http.Request) bool {
		return adminLocalRequest(r)
	})
	network := "tcp4"
	if addr.Addr().Is6() || addr.Addr().Is4In6() {
		network = "tcp6"
	}
	// Validate again on the actual bound address: the listener cannot end up on
	// anything other than loopback even if resolution behaved unexpectedly.
	ln, err := net.Listen(network, addr.String())
	if err != nil {
		return nil, err
	}
	bound, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !bound.IP.IsLoopback() {
		_ = ln.Close()
		return nil, errors.New("management listener bound a non-loopback address; refusing to serve")
	}
	a.listen = ln
	a.http = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: a.timeouts.ReadHeader,
		ReadTimeout:       a.timeouts.Read,
		WriteTimeout:      a.timeouts.Write,
		IdleTimeout:       a.timeouts.Idle,
		MaxHeaderBytes:    a.timeouts.MaxHeaderBytes,
	}
	a.done = make(chan struct{})
	go func() {
		defer close(a.done)
		_ = a.http.Serve(ln)
	}()
	return a, nil
}

// LocalAddr reports the bound management address.
func (a *AdminServer) LocalAddr() net.Addr { return a.listen.Addr() }

// Done is closed when the management listener stops.
func (a *AdminServer) Done() <-chan struct{} { return a.done }

// Close gracefully stops the management listener within the context deadline.
func (a *AdminServer) Close(ctx context.Context) error {
	if a.http == nil {
		return nil
	}
	err := a.http.Shutdown(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		_ = a.http.Close()
	}
	<-a.done
	return nil
}

// adminLocalRequest permits the full room id only for a request whose client
// address is loopback (which is always the case for this loopback listener) and
// which explicitly asks for it with ?full=1. It is documented in
// docs/SERVER_DEPLOY.md.
func adminLocalRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() {
		return false
	}
	return r.URL.Query().Get("full") == "1"
}

// serveHTTP is the single dispatch point. Only GET is served; every other
// method is rejected before reaching any handler.
func (a *AdminServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		a.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	// Bound the lifetime of this request. Snapshot copies are pure memory, so
	// the timeout mostly guards against a pathologically slow client.
	ctx, cancel := context.WithTimeout(r.Context(), a.timeouts.Request)
	defer cancel()
	r = r.WithContext(ctx)
	if r.Body != nil {
		_, _ = io.CopyN(io.Discard, r.Body, adminRequestBodyLimit)
		_ = r.Body.Close()
	}

	path := r.URL.Path
	switch {
	case path == "/v1/health":
		a.handleHealth(w, r)
	case path == "/v1/stats":
		a.handleStats(w, r)
	case path == "/v1/rooms":
		a.handleRooms(w, r)
	case strings.HasPrefix(path, "/v1/rooms/"):
		id := strings.TrimPrefix(path, "/v1/rooms/")
		if id == "" || strings.Contains(id, "/") {
			a.writeError(w, http.StatusNotFound, "not_found")
			return
		}
		a.handleRoom(w, r, id)
	default:
		a.writeError(w, http.StatusNotFound, "not_found")
	}
}

func (a *AdminServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	a.writeJSON(w, http.StatusOK, struct {
		OK        bool   `json:"ok"`
		Version   string `json:"version"`
		StartedAt string `json:"started_at"`
	}{true, a.version, a.started.Format(time.RFC3339)})
}

type adminStatsJSON struct {
	Stats   ServerStats     `json:"stats"`
	UptimeS float64         `json:"uptime_s"`
	Limits  AdminLimitsJSON `json:"limits"`
}

func (a *AdminServer) handleStats(w http.ResponseWriter, r *http.Request) {
	snap := a.server.AdminSnapshot(time.Now().UTC())
	uptime := snap.Now.Sub(a.started).Seconds()
	if uptime < 0 {
		uptime = 0
	}
	a.writeJSON(w, http.StatusOK, adminStatsJSON{
		Stats:   snap.Stats,
		UptimeS: uptime,
		Limits:  limitsJSON(snap.Limits),
	})
}

type adminRoomJSON struct {
	RoomID          string            `json:"room_id"`
	Masked          bool              `json:"room_id_masked"`
	Epoch           uint64            `json:"epoch"`
	CreatedAt       string            `json:"created_at"`
	ExpiresAt       string            `json:"expires_at"`
	InviteExpiresAt string            `json:"invite_expires_at"`
	Members         int               `json:"members"`
	Online          int               `json:"online"`
	State           string            `json:"state"`
	Capacity        int               `json:"capacity"`
	MembersDetail   []adminMemberJSON `json:"members_detail,omitempty"`
}

type adminMemberJSON struct {
	PeerID         uint32  `json:"peer_id"`
	IsHost         bool    `json:"is_host"`
	Online         bool    `json:"online"`
	LastSeenAgeS   float64 `json:"last_seen_age_s"`
	Generation     uint32  `json:"generation"`
	IdleDeadlineAt string  `json:"idle_deadline_at"`
	ExpiresAt      string  `json:"expires_at"`
}

// maskRoomID keeps the first 8 hex characters (4 bytes) of the 16-byte room
// id. The remaining 12 bytes are replaced with an ellipsis so the masked form
// can never be mistaken for a complete id. The strategy is fixed and covered
// by admin_test.go.
func maskRoomID(id RoomID) string {
	return hex.EncodeToString(id[:4]) + "…"
}

func roomJSON(r AdminRoom, now time.Time, full, detail bool) adminRoomJSON {
	created := r.ExpiresAt.Add(-r.RoomTTL)
	out := adminRoomJSON{
		RoomID:          hex.EncodeToString(r.ID[:]),
		Masked:          !full,
		Epoch:           r.Epoch,
		CreatedAt:       created.UTC().Format(time.RFC3339),
		ExpiresAt:       r.ExpiresAt.UTC().Format(time.RFC3339),
		InviteExpiresAt: r.InviteExpiresAt.UTC().Format(time.RFC3339),
		Members:         len(r.Members),
		Online:          r.Online,
		State:           r.State,
		Capacity:        r.Capacity,
	}
	if !full {
		out.RoomID = maskRoomID(r.ID)
	}
	if detail {
		out.MembersDetail = make([]adminMemberJSON, 0, len(r.Members))
		for _, m := range r.Members {
			age := now.Sub(m.LastSeen).Seconds()
			if age < 0 {
				age = 0
			}
			out.MembersDetail = append(out.MembersDetail, adminMemberJSON{
				PeerID: m.PeerID, IsHost: m.Host, Online: m.Online,
				LastSeenAgeS:   round3(age),
				Generation:     m.Generation,
				IdleDeadlineAt: m.IdleDeadlineAt.UTC().Format(time.RFC3339),
				ExpiresAt:      m.ExpiresAt.UTC().Format(time.RFC3339),
			})
		}
	}
	return out
}

func round3(v float64) float64 { return float64(int64(v*1000+0.5)) / 1000 }

func limitsJSON(l AdminLimits) AdminLimitsJSON {
	return AdminLimitsJSON{
		MaxRooms: l.MaxRooms, MaxMembers: l.MaxMembers, RoomCapacity: l.RoomCapacity,
		RoomPPS: l.RoomPPS, RoomBPS: l.RoomBPS,
		RoomTTL: l.RoomTTL.Seconds(), InviteTTL: l.InviteTTL.Seconds(),
		IdleTimeout: l.IdleTimeout.Seconds(), ResumeGrace: l.ResumeGrace.Seconds(),
	}
}

func (a *AdminServer) handleRooms(w http.ResponseWriter, r *http.Request) {
	snap := a.server.AdminSnapshot(time.Now().UTC())
	full := adminLocalRequest(r)
	rooms := make([]adminRoomJSON, 0, len(snap.Rooms))
	for _, room := range snap.Rooms {
		rooms = append(rooms, roomJSON(room, snap.Now, full, false))
	}
	body := struct {
		Rooms     []adminRoomJSON `json:"rooms"`
		Count     int             `json:"count"`
		Truncated bool            `json:"truncated"`
	}{rooms, len(rooms), false}
	a.writeJSON(w, http.StatusOK, body)
}

func (a *AdminServer) handleRoom(w http.ResponseWriter, r *http.Request, id string) {
	roomID, ok := parseRoomID(id)
	if !ok {
		a.writeError(w, http.StatusBadRequest, "invalid_room_id")
		return
	}
	snap := a.server.AdminSnapshot(time.Now().UTC())
	full := adminLocalRequest(r)
	for _, room := range snap.Rooms {
		if room.ID == roomID {
			a.writeJSON(w, http.StatusOK, roomJSON(room, snap.Now, full, true))
			return
		}
	}
	a.writeError(w, http.StatusNotFound, "room_not_found")
}

// parseRoomID accepts exactly 32 lowercase hex characters; a masked id
// (containing an ellipsis), an uppercase spelling or any other length is
// rejected as invalid, not "not found".
func parseRoomID(s string) (RoomID, bool) {
	var id RoomID
	if len(s) != 32 {
		return id, false
	}
	if _, err := hex.Decode(id[:], []byte(s)); err != nil {
		return id, false
	}
	if hex.EncodeToString(id[:]) != s {
		return id, false
	}
	return id, true
}

func (a *AdminServer) writeError(w http.ResponseWriter, status int, code string) {
	a.writeJSON(w, status, struct {
		Error string `json:"error"`
	}{code})
}

func (a *AdminServer) writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"internal"}`+"\n")
		return
	}
	if len(raw)+1 > adminMaxResponseBytes {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"internal"}`+"\n")
		return
	}
	raw = append(raw, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
