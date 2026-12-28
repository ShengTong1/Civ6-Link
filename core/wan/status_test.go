package wan

import (
	"strings"
	"testing"
	"time"
)

func TestRoomLines(t *testing.T) {
	data := []byte(`[{"hostname":"CL-Hub","cost":"p2p","tunnel_proto":"quic","lat_ms":"24.62"},
        {"ipv4":"10.216.73.8","cost":"Local"},
        {"ipv4":"10.216.73.2","cost":"relay(2)","lat_ms":"1000.00"},
        {"ipv4":"10.216.73.3","hostname":"PRIVATE","cost":"PRIVATE"}]`)
	p, err := Status(data, 8)
	if err != nil || !p.Online {
		t.Fatal(p, err)
	}
	view := p.Text(8)
	if !strings.Contains(view, "等待 1 号房主") || !strings.Contains(view, "2 号 中继") || !strings.Contains(view, "3 号 待确认") || strings.Contains(view, "1000") || strings.Contains(view, "PRIVATE") {
		t.Fatal(view)
	}
	p, err = Status([]byte(strings.Replace(string(data), ".3\"", ".1\"", 1)), 8)
	if err != nil || strings.Contains(p.Text(8), "等待 1 号房主") {
		t.Fatal(p, err)
	}
	p, err = Status([]byte(strings.Replace(string(data), ".3\"", ".8\"", 1)), 8)
	if err != nil || !p.Conflict || p.Online || strings.Contains(p.Text(8), "已连到") {
		t.Fatal(p, err)
	}
}

func TestAdapterGraceResets(t *testing.T) {
	var since time.Time
	now := time.Now()
	if adapterExpired(&since, now, false) || !adapterExpired(&since, now.Add(41*time.Second), false) {
		t.Fatal("startup")
	}
	if adapterExpired(&since, now.Add(time.Hour), true) || adapterExpired(&since, now.Add(2*time.Hour), false) {
		t.Fatal("transient adapter loss")
	}
}
