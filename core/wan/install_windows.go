package wan

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"time"
)

const archiveName = "easytier-windows-x86_64-v2.7.2.zip"
const archiveSHA = "db80fa6721df18cd2a11df9a9ee5061fc39d6ce2ffca005f213eb2b5d9c8bc95"
const archiveURL = "https://github.com/EasyTier/EasyTier/releases/download/v2.7.2/" + archiveName

func cacheDir() (string, error) {
	base, e := os.UserCacheDir()
	if e != nil || base == "" {
		return "", errors.New("用户目录不可用")
	}
	return filepath.Join(base, "CivLink", "EasyTier-2.7.2"), nil
}
func extract(src io.Reader) error {
	blob, e := io.ReadAll(io.LimitReader(src, 48<<20))
	if e != nil {
		return e
	}
	digest := sha256.Sum256(blob)
	if hex.EncodeToString(digest[:]) != archiveSHA {
		return errors.New("官方压缩包校验失败，未安装。")
	}
	archive, e := zip.NewReader(bytes.NewReader(blob), int64(len(blob)))
	if e != nil {
		return e
	}
	dir, e := cacheDir()
	if e != nil {
		return e
	}
	if e = os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	for _, entry := range archive.File {
		name := path.Base(entry.Name)
		expected, ok := hashes[name]
		if !ok {
			continue
		}
		f, e := entry.Open()
		if e != nil {
			return e
		}
		data, e := io.ReadAll(io.LimitReader(f, 32<<20))
		f.Close()
		sum := sha256.Sum256(data)
		if e != nil || hex.EncodeToString(sum[:]) != expected {
			return errors.New("组件不匹配，未安装。")
		}
		tmp, e := os.CreateTemp(dir, ".component-*")
		if e != nil {
			return e
		}
		_, e = tmp.Write(data)
		end := tmp.Close()
		if e == nil && end == nil {
			e = os.Rename(tmp.Name(), filepath.Join(dir, name))
		}
		if e != nil || end != nil {
			os.Remove(tmp.Name())
			return errors.New("写入网络组件失败，请关闭旧组网窗口后重试。")
		}
	}
	_, e = stage(true)
	return e
}

// Prepare runs only on an explicit user action in the non-elevated desktop.
func Prepare(ctx context.Context) error {
	if _, e := stage(true); e == nil {
		return nil
	}
	if Elevated() {
		return errors.New("请从普通用户窗口准备网络组件。")
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	f, e := os.Open(filepath.Join(filepath.Dir(exe), archiveName))
	if e == nil {
		defer f.Close()
		return extract(f)
	}
	sub, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, e := http.NewRequestWithContext(sub, http.MethodGet, archiveURL, nil)
	if e != nil {
		return e
	}
	client := downloadClient()
	defer client.CloseIdleConnections()
	res, e := client.Do(req)
	if e != nil {
		return errors.New("官方组件下载失败，支持将官方 ZIP 放在程序旁再试。详见 README。")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errors.New("未能取得官方组件，请稍后重试。")
	}
	return extract(res.Body)
}
