package ipc

import (
	"testing"
	"unsafe"
)

func TestStateLayoutMatchesHeader(t *testing.T) {
	if got := unsafe.Sizeof(rawPeer{}); got != PeerSize {
		t.Fatalf("rawPeer size = %d, want %d", got, PeerSize)
	}
	if got := unsafe.Sizeof(rawState{}); got != StateSize {
		t.Fatalf("rawState size = %d, want %d", got, StateSize)
	}
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"magic", unsafe.Offsetof(rawState{}.Magic), 0},
		{"abi_version", unsafe.Offsetof(rawState{}.AbiVersion), 4},
		{"struct_size", unsafe.Offsetof(rawState{}.StructSize), 8},
		{"seq", unsafe.Offsetof(rawState{}.Seq), 12},
		{"pid", unsafe.Offsetof(rawState{}.Pid), 16},
		{"dll_state", unsafe.Offsetof(rawState{}.DllState), 20},
		{"role", unsafe.Offsetof(rawState{}.Role), 24},
		{"mode", unsafe.Offsetof(rawState{}.Mode), 25},
		{"game_kind", unsafe.Offsetof(rawState{}.GameKind), 26},
		{"flags", unsafe.Offsetof(rawState{}.Flags), 28},
		{"local_vip", unsafe.Offsetof(rawState{}.LocalVip), 32},
		{"host_vip", unsafe.Offsetof(rawState{}.HostVip), 36},
		{"patch_status", unsafe.Offsetof(rawState{}.PatchStatus), 40},
		{"config_reload_count", unsafe.Offsetof(rawState{}.ConfigReloadCount), 44},
		{"config_seq", unsafe.Offsetof(rawState{}.ConfigSeq), 48},
		{"host_epoch", unsafe.Offsetof(rawState{}.HostEpoch), 52},
		{"last_wsa_error", unsafe.Offsetof(rawState{}.LastWsaError), 56},
		{"peer_count", unsafe.Offsetof(rawState{}.PeerCount), 60},
		{"start_time_unix_ms", unsafe.Offsetof(rawState{}.StartTimeUnixMs), 64},
		{"last_update_unix_ms", unsafe.Offsetof(rawState{}.LastUpdateUnixMs), 72},
		{"tx_packets", unsafe.Offsetof(rawState{}.TxPackets), 80},
		{"rx_packets", unsafe.Offsetof(rawState{}.RxPackets), 88},
		{"dll_version", unsafe.Offsetof(rawState{}.DllVersion), 144},
		{"log_head", unsafe.Offsetof(rawState{}.LogHead), 148},
		{"host_rtt_ms", unsafe.Offsetof(rawState{}.HostRttMs), 152},
		{"host_address", unsafe.Offsetof(rawState{}.HostAddress), 160},
		{"log_path", unsafe.Offsetof(rawState{}.LogPath), 288},
		{"last_error_msg", unsafe.Offsetof(rawState{}.LastErrorMsg), 808},
		{"peers", unsafe.Offsetof(rawState{}.Peers), 1088},
		{"log_lines", unsafe.Offsetof(rawState{}.LogLinesBuf), 5184},
		{"peer.vip", unsafe.Offsetof(rawPeer{}.Vip), 0},
		{"peer.link_type", unsafe.Offsetof(rawPeer{}.LinkType), 4},
		{"peer.state", unsafe.Offsetof(rawPeer{}.State), 5},
		{"peer.is_host", unsafe.Offsetof(rawPeer{}.IsHost), 6},
		{"peer.addr_family", unsafe.Offsetof(rawPeer{}.AddrFamily), 7},
		{"peer.port", unsafe.Offsetof(rawPeer{}.Port), 8},
		{"peer.rtt_ms", unsafe.Offsetof(rawPeer{}.RttMs), 10},
		{"peer.last_seen_ago_ms", unsafe.Offsetof(rawPeer{}.LastSeenAgoMs), 12},
		{"peer.tx_packets", unsafe.Offsetof(rawPeer{}.TxPackets), 16},
		{"peer.real_addr", unsafe.Offsetof(rawPeer{}.RealAddr), 48},
		{"peer.real_addr_str", unsafe.Offsetof(rawPeer{}.RealAddrStr), 64},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("offset %s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

func TestPatchSummary(t *testing.T) {
	cases := []struct {
		name      string
		status    uint32
		hit, miss bool
		want      string
	}{
		{"none", 0, false, false, "尚未检测到补丁结果"},
		{"disabled", PatchDisabled, false, false, "引擎补丁未启用（配置关闭）"},
		{"not civ6", PatchNotCiv6, false, false, "目标不是文明 VI，引擎补丁跳过"},
		{"error", PatchError, false, false, "引擎补丁写入失败"},
		{"all applied", PatchNetIntroApplied | PatchEnetApplied | PatchRelayBcastApplied, true, false, "AOB NetIntro 命中 / ENet 命中 / 广播中继 命中"},
		{"partial nomatch", PatchNetIntroApplied | PatchEnetNoMatch | PatchRelayBcastApplied, true, true, "AOB NetIntro 命中 / ENet 未命中 / 广播中继 命中"},
		{"only nomatch", PatchNetIntroNoMatch | PatchEnetNoMatch, false, true, "AOB NetIntro 未命中 / ENet 未命中 / 广播中继 未检测"},
	}
	for _, c := range cases {
		s := &Snapshot{PatchStatus: c.status}
		got, hit, miss := s.PatchSummary()
		if got != c.want || hit != c.hit || miss != c.miss {
			t.Errorf("%s: got %q hit=%v miss=%v, want %q hit=%v miss=%v", c.name, got, hit, miss, c.want, c.hit, c.miss)
		}
	}
}

func TestDllStateText(t *testing.T) {
	want := map[int]string{
		DllInit: "DLL 初始化中", DllReady: "DLL 已就绪（Hook 已生效）", DllHostActive: "房主会话已开启",
		DllClientActive: "客机会话已开启", DllError: "DLL 报错", DllUnloading: "DLL 正在卸载", 99: "DLL 状态未知",
	}
	for v, w := range want {
		if got := (&Snapshot{DllState: v}).DllStateText(); got != w {
			t.Errorf("DllState %d = %q, want %q", v, got, w)
		}
	}
}

func TestPeerLinkText(t *testing.T) {
	want := []string{"未知线路", "直连 P2P", "经房主中继", "房主直连", "原生局域网", "未知线路"}
	for i, w := range want {
		if got := (Peer{LinkType: i}).LinkText(); got != w {
			t.Errorf("LinkType %d = %q, want %q", i, got, w)
		}
	}
}
