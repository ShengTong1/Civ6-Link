package lan

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestDelayedContact(t *testing.T) {
	var r Report
	calls := 0
	if !r.contact(context.Background(), func() bool { calls++; return calls == 3 }) || r.Attempts != 3 || r.Sent != 0 || r.Samples != 0 || r.Wait < time.Millisecond*70 {
		t.Fatal(r)
	}
	if !strings.Contains(r.Summary(), "3 次尝试") {
		t.Fatal("startup evidence absent")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var other Report
	if other.contact(ctx, func() bool { return true }) || other.Attempts != 0 {
		t.Fatal("cancelled contact")
	}
	var fail Report
	if fail.contact(context.Background(), func() bool { return false }) || fail.Attempts != 16 || !strings.Contains(fail.Summary(), "未启动质量测试") {
		t.Fatal(fail)
	}
}
