package sim

import (
	"strings"
	"testing"
)

func TestOverlaySummary(t *testing.T) {
	line := "CL-OVERLAY-1 9 1456 0 1151 49 48 55 55"
	s, e := overlayReport([]byte("internal data\r\n" + line + "\r\n"))
	if e != nil || strings.Contains(s, "internal") || !strings.Contains(s, "49/60") || !strings.Contains(s, "1151") {
		t.Fatal(s, e)
	}
	for _, invalid := range []string{"", line + " extra", line + "garbage", line + "\nFAIL", strings.Replace(line, "1456", "10", 1), strings.Replace(line, " 0 ", " 1 ", 1), strings.Replace(line, "55", "61", 1)} {
		if _, err := overlayReport([]byte(invalid)); err == nil {
			t.Fatal(invalid)
		}
	}
}
