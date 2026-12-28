package wan

import (
	"golang.org/x/sys/windows/registry"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
)

// Only the GitHub download uses the user's Windows HTTPS proxy setting.
func manualProxy(conf, skip, host string) string {
	for _, item := range strings.Split(skip, ";") {
		if match, _ := path.Match(strings.ToLower(strings.TrimSpace(item)), strings.ToLower(host)); match {
			return ""
		}
	}
	for _, item := range strings.Split(conf, ";") {
		addr := strings.TrimSpace(item)
		if protocol, value, ok := strings.Cut(addr, "="); ok {
			if !strings.EqualFold(protocol, "https") {
				continue
			}
			addr = strings.TrimSpace(value)
		}
		if addr == "" {
			continue
		}
		if !strings.Contains(addr, "://") {
			addr = "http://" + addr
		}
		u, e := url.Parse(addr)
		if e == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" {
			return u.String()
		}
	}
	return ""
}
func downloadClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	client := &http.Client{Transport: transport}
	if os.Getenv("HTTPS_PROXY") != "" || os.Getenv("NO_PROXY") != "" {
		return client
	}
	k, e := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if e != nil {
		return client
	}
	defer k.Close()
	enabled, _, _ := k.GetIntegerValue("ProxyEnable")
	if enabled != 1 {
		return client
	}
	conf, _, _ := k.GetStringValue("ProxyServer")
	skip, _, _ := k.GetStringValue("ProxyOverride")
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		server := manualProxy(conf, skip, req.URL.Hostname())
		if server == "" {
			return nil, nil
		}
		return url.Parse(server)
	}
	return client
}
