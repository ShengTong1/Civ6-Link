package wan

import "testing"

func TestDownloadProxy(t *testing.T) {
	for _, tc := range []struct{ conf, skip, want string }{
		{"127.0.0.1:8000", "", "http://127.0.0.1:8000"},
		{"http=localhost:1;https=localhost:2", "", "http://localhost:2"},
		{"http=localhost:1", "", ""},
		{"localhost:3", "*.com;localhost", ""},
		{"localhost:4", "github.com", ""},
		{"https://localhost:8", "<local>", "https://localhost:8"},
		{"file:///not-valid", "", ""},
	} {
		got := manualProxy(tc.conf, tc.skip, "github.com")
		if got != tc.want {
			t.Errorf("%q != %q", got, tc.want)
		}
	}
}
