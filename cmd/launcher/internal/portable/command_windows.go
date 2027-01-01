// Package portable prepares CivLink's private profile without changing the parent environment.
package portable

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func Command(dir string, args []string) (*exec.Cmd, error) {
	cmd := exec.Command(filepath.Join(dir, "CivLink.exe"), args...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	for key, name := range map[string]string{"APPDATA": "Roaming", "LOCALAPPDATA": "Local"} {
		path := filepath.Join(dir, "profile", name)
		if err := os.MkdirAll(path, 0700); err != nil {
			return nil, fmt.Errorf("无法创建便携配置目录，请检查写入权限：%w", err)
		}
		cmd.Env = append(cmd.Env, key+"="+path)
	}
	return cmd, nil
}
