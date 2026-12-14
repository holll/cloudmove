package accounts

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Read once at startup, not on every request. Overrides are applied to a
// private transport, never http.DefaultTransport or process-wide variables.
type routes map[string]string

func deploymentRoutes() (routes, error) {
	out := routes{}
	for _, kind := range []string{"115", "pikpak", "baidu"} {
		key := "CLOUDMOVE_" + strings.ToUpper(kind) + "_PROXY"
		v := os.Getenv(key)
		if _, err := proxyURL(v); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		out[kind] = v
	}
	return out, nil
}

var errProxy = errors.New("代理配置无效，请填写 http、https、socks5 或 socks5h 地址，例如 http://127.0.0.1:7890")

// Parsing errors may contain the raw userinfo; never return them to the UI.
func proxyURL(raw string) (*url.URL, error) {
	if raw == "" || raw == "direct" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || strings.ContainsAny(raw, "?#\r\n\t ") || (u.Path != "" && u.Path != "/") {
		return nil, errProxy
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, errProxy
	}
	if u.Port() != "" {
		p, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || p == 0 {
			return nil, errProxy
		}
	}
	if u.User != nil {
		user := u.User.Username()
		pass, _ := u.User.Password()
		if user == "" || strings.ContainsAny(user+pass, "\r\n\x00") || (strings.HasPrefix(u.Scheme, "socks") && (len(user) > 255 || len(pass) > 255)) {
			return nil, errProxy
		}
	}
	return u, nil
}

func (s *Store) route(kind, override string) string {
	if override != "" {
		return override
	}
	return s.defaults[kind]
}
func label(raw string) string {
	switch raw {
	case "":
		return "system"
	case "direct":
		return "direct"
	default:
		return "proxy"
	}
}

// Network returns only mode indicators, not endpoints, usernames or passwords.
func (s *Store) Network() map[string]string {
	out := map[string]string{}
	for k, v := range s.defaults {
		out[k] = label(v)
	}
	return out
}

func (s *Store) Transport(kind, override string) (http.RoundTripper, error) {
	raw := s.route(kind, override)
	if raw == "" {
		return http.DefaultTransport, nil
	}
	u, err := proxyURL(raw)
	if err != nil {
		return nil, err
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("当前网络传输层不支持独立代理")
	}
	tr := base.Clone()
	tr.Proxy = nil
	if u != nil {
		tr.Proxy = http.ProxyURL(u)
	}
	return tr, nil
}
