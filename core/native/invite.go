// Package native validates platform input without launching external programs.
package native

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

const Launch = "steam://rungameid/289070"
const prefix = "steam://joinlobby/289070/"

var link = regexp.MustCompile("^" + prefix + "([1-9][0-9]{0,19})/([1-9][0-9]{0,19})$")
var code = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9-]{3,31}$")

func Lobby(raw string) (string, error) {
	bad := errors.New("需要完整的文明 VI Steam 大厅链接，不能使用 IP、分享码或其他游戏的邀请。")
	m := link.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) != 3 {
		return "", bad
	}
	for _, part := range m[1:] {
		if _, e := strconv.ParseUint(part, 10, 64); e != nil {
			return "", bad
		}
	}
	return prefix + m[1] + "/" + m[2], nil
}

// GameCode checks text for copying. Only the game verifies actual room codes.
func GameCode(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	u := strings.ToUpper(s)
	if !code.MatchString(s) || strings.HasPrefix(u, "ICV6-") || strings.HasPrefix(u, "CLAN1-") {
		return "", errors.New("请只填写游戏内显示的加入码。CivLink 网络测试码不能用来入局。")
	}
	return s, nil
}
