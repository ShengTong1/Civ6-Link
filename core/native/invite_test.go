package native

import (
	"strings"
	"testing"
)

func TestSteamLink(t *testing.T) {
	good := "steam://joinlobby/289070/109775241012345678/76561198000000000"
	for _, s := range []string{good, "  " + good + "\n", strings.TrimPrefix(good, "steam://joinlobby/289070/"), strings.Replace(good, "289070", "440", 1), good + "/", good + "%0a", good + "?foo=1", "steam://run/289070", "steam://joinlobby/289070/0/1", "steam://joinlobby/289070/18446744073709551616/1", good + "\n" + good, good + " --foo", "https://example.org"} {
		got, e := Lobby(s)
		if strings.TrimSpace(s) == good {
			if e != nil || got != good {
				t.Fatal("valid link not preserved")
			}
		} else if e == nil || got != "" {
			t.Fatalf("unsafe link accepted: %q", s)
		}
	}
}
func TestGameCode(t *testing.T) {
	for _, s := range []string{"AB12cd", " a1B-56 ", "ICV6-ABCD-1234", "CLAN1-abcdef", "10.1.1.1", "steam://run/289070", "123", "A BCD", "0000\nabc", strings.Repeat("B", 33)} {
		got, e := GameCode(s)
		if s == "AB12cd" || s == " a1B-56 " {
			if e != nil || got != strings.TrimSpace(s) {
				t.Fatal(s)
			}
		} else if e == nil {
			t.Fatal(s)
		}
	}
}
