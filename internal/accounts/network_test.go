package accounts

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestRoutesAndVaultMigration(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLOUDMOVE_PIKPAK_PROXY", "socks5h://user:private@localhost:1080")
	t.Setenv("CLOUDMOVE_115_PROXY", "direct")
	t.Setenv("CLOUDMOVE_BAIDU_PROXY", "")
	s, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := s.Transport("pikpak", "")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := rt.(*http.Transport).Proxy(nil)
	if u.Scheme != "socks5h" || u.Port() != "1080" {
		t.Fatal("wrong proxy")
	}
	rt, _ = s.Transport("115", "")
	if rt.(*http.Transport).Proxy != nil {
		t.Fatal("115 not direct")
	}
	rt, _ = s.Transport("baidu", "")
	if rt != http.DefaultTransport {
		t.Fatal("unexpected change to system defaults")
	}
	rt, _ = s.Transport("pikpak", "direct")
	if rt.(*http.Transport).Proxy != nil {
		t.Fatal("override ignored")
	}
	if err = s.commit("old", record{Kind: "baidu", Identity: "hash", Token: "retired"}); err != nil {
		t.Fatal(err)
	}
	if err = s.commit("new", record{Kind: "baidu", Identity: "newhash", Cookie: "BDUSS=private; STOKEN=private", Proxy: "https://user:private@localhost:7890"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s, err = New(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if s.records["old"].Identity != "hash" || s.records["old"].Token != "" || len(s.List()) != 1 || s.List()[0].Network != "proxy" {
			t.Fatal("invalid migration")
		}
		data, _ := os.ReadFile(s.file)
		info, _ := json.Marshal([]any{s.Network(), s.List()})
		if bytes.Contains(data, []byte("private")) || bytes.Contains(info, []byte("private")) || bytes.Contains(info, []byte("localhost")) {
			t.Fatal("private data in output")
		}
	}
	for _, v := range []string{"ftp://user:private@localhost", "http://:55", "http://localhost:0", "http://user:private@host:99999", "http://test/path", "http://localhost?private", "   ", "socks5://user:%0Dprivate@host:9"} {
		if _, err := s.Transport("pikpak", v); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal("invalid proxy or leak")
		}
	}
	t.Setenv("CLOUDMOVE_BAIDU_PROXY", "not-a-proxy")
	if _, err := New(dir, nil); err == nil {
		t.Fatal("fallback to direct")
	}
}
func TestLoginUsesSelectedProxy(t *testing.T) {
	requests := make(chan string, 10)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected proxy request")
		}
		requests <- r.Host
		w.WriteHeader(403)
	}))
	defer proxy.Close()
	for _, kind := range []string{"115", "baidu", "pikpak"} {
		t.Setenv("CLOUDMOVE_"+strings.ToUpper(kind)+"_PROXY", proxy.URL)
		s, err := New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		l := Login{Info: Info{Name: "demo", Kind: kind}}
		switch kind {
		case "115":
			l.Token = "UID=123_A1_4; CID=test; SEID=test"
		case "baidu":
			l.Cookie = "BDUSS=test; STOKEN=test"
		case "pikpak":
			l.Token = "fake"
		}
		if err := s.Connect(t.Context(), l); err == nil || len(s.List()) != 0 {
			t.Fatal("denied proxy accepted")
		}
		select {
		case host := <-requests:
			if !strings.HasSuffix(host, ":443") {
				t.Error(host)
			}
		default:
			t.Fatalf("no CONNECT from %s", kind)
		}
		if len(requests) != 0 {
			t.Fatal("repeated request", kind)
		}
	}
}
