package pikpak

import (
	"crypto/sha1"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDownload(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		success    bool
	}{{"doc", "abc", true}, {"../escape", "abc", false}, {"doc", "x", false}} {
		dir := t.TempDir()
		dest := filepath.Join(dir, "doc")
		c := stub(t, func(r *http.Request) *http.Response {
			if r.URL.Host == "cdn.example.org" {
				if r.Header.Get("Authorization") != "" || r.Header.Get("X-Captcha-Token") != "" {
					t.Fatal("leaked header")
				}
				return ok(tc.body)
			}
			return ok(fmt.Sprintf(`{"name":%q,"kind":"drive#file","id":"doc","size":"3","web_content_link":"https://cdn.example.org/doc?signature=secret"}`, tc.name))
		})
		got, err := c.Download(t.Context(), "id:doc", dir)
		if tc.success {
			if err != nil || got != dest {
				t.Fatal(got, err)
			}
			if _, err := c.Download(t.Context(), "id:doc", dir); err == nil {
				t.Fatal("overwrite")
			}
			if b, e := os.ReadFile(dest); e != nil || string(b) != "abc" {
				t.Fatal(string(b), e)
			}
		} else {
			if err == nil {
				t.Fatal("expected failure")
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Fatal(entries)
			}
		}
	}
}
func TestGCIDAndUpload(t *testing.T) {
	dir := t.TempDir()
	data := strings.Repeat("x", 256<<10) + "a"
	file := filepath.Join(dir, "doc")
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	first := sha1.Sum([]byte(data[:256<<10]))
	second := sha1.Sum([]byte("a"))
	expected := fmt.Sprintf("%X", sha1.Sum(append(first[:], second[:]...)))
	c := stub(t, func(r *http.Request) *http.Response {
		body := payload(t, r)
		if body["hash"] != expected || body["name"] != "doc" {
			t.Fatal(body)
		}
		return ok(`{"file":{"id":"found"}}`)
	})
	done, err := c.Upload(t.Context(), []string{file}, "/")
	if err != nil || len(done) != 1 || !done[0].Rapid {
		t.Fatal(done, err)
	}
}
func TestOSS(t *testing.T) {
	for _, mode := range []string{"small", "multi", "abort"} {
		t.Run(mode, func(t *testing.T) {
			size := int64(3)
			if mode != "small" {
				size = 17 << 20
			}
			f, err := os.CreateTemp(t.TempDir(), "test")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err = f.Truncate(size); err != nil {
				t.Fatal(err)
			}
			var putBytes, previous int64
			var callbacks int
			var finished, aborted bool
			c := stub(t, func(r *http.Request) *http.Response {
				if r.URL.Host != "bucket.mypikpak.com" || r.Header.Get("X-OSS-Security-Token") != "token" || r.URL.Scheme != "https" {
					t.Fatalf("unexpected OSS request: %s", r.URL)
				}
				switch r.Method {
				case "POST":
					if r.URL.Query().Get("uploadId") == "" {
						return ok(`<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>file</Key><UploadId>myjob</UploadId></InitiateMultipartUploadResult>`)
					}
					finished = true
					return ok(`<CompleteMultipartUploadResult><Bucket>bucket</Bucket><Key>file</Key></CompleteMultipartUploadResult>`)
				case "DELETE":
					aborted = true
					return response(204, "")
				case "PUT":
					if mode == "abort" {
						return response(403, `<Error><Code>AccessDenied</Code></Error>`)
					}
					n, err := io.Copy(io.Discard, r.Body)
					if err != nil {
						t.Fatal(err)
					}
					putBytes += n
					resp := ok("")
					resp.Header.Set("ETag", `"test"`)
					return resp
				default:
					t.Fatal(r.Method)
					return nil
				}
			})
			err = c.put(t.Context(), ossParams{KeyID: "key", Secret: "secret", Token: "token", Bucket: "bucket", Endpoint: "https://upload-a10b.mypikpak.net", Key: "file"}, f, size, func(n int64) {
				if n <= previous || n > size {
					t.Errorf("invalid OSS upload progress: %d -> %d", previous, n)
				}
				previous = n
				callbacks++
			})
			if mode == "abort" {
				if err == nil || !aborted || finished || callbacks != 0 {
					t.Fatal(err, aborted, finished)
				}
				return
			}
			if previous != size || (mode == "multi" && callbacks <= 2) {
				t.Fatalf("progress %d, events %d", previous, callbacks)
			}
			if err != nil || putBytes != size || aborted || finished != (mode == "multi") {
				t.Fatal(err, putBytes, aborted, finished)
			}
		})
	}
}

func TestUploadCaptchaStop(t *testing.T) {
	for _, stage := range []string{"解析上传目标目录", "初始化上传"} {
		t.Run(stage, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "probe.bin")
			if err := os.WriteFile(file, []byte("probe"), 0600); err != nil {
				t.Fatal(err)
			}
			var requests []string
			c := stub(t, func(r *http.Request) *http.Response {
				requests = append(requests, r.Method+" "+r.URL.Path)
				if r.Method == "GET" && stage == "初始化上传" {
					return ok(`{"id":"folder","name":"test","kind":"drive#folder"}`)
				}
				return response(400, `{"error_code":9,"error":"captcha_invalid"}`)
			})
			c.NoRetry = true
			var saved Session
			c.save = func(s Session) error { saved = s; return nil }
			done, err := c.Upload(t.Context(), []string{file}, "id:folder")
			if err == nil || len(done) != 0 || !strings.Contains(err.Error(), stage) || !strings.Contains(err.Error(), "captcha_invalid") {
				t.Fatal(done, err)
			}
			want := "GET /drive/v1/files/folder"
			if stage == "初始化上传" {
				want += ",POST /drive/v1/files"
			}
			if strings.Join(requests, ",") != want {
				t.Fatal(requests)
			}
			if saved.Access != "old" || saved.Refresh != "refresh" || saved.Captcha != "" || c.session.Captcha != "" {
				t.Fatal("must invalidate only the rejected captcha token")
			}
		})
	}
}

func TestDownloadRequest(t *testing.T) {
	calls := 0
	c := stub(t, func(r *http.Request) *http.Response {
		calls++
		switch r.URL.Host {
		case "api-drive.mypikpak.com":
			return ok(`{"id":"file","kind":"drive#file","name":"file","size":1,"web_content_link":"https://first.invalid/file?s=secret"}`)
		case "first.invalid", "second.invalid":
			for _, key := range []string{"Cookie", "Authorization", "X-Device-Id", "X-Captcha-Token", "Referer"} {
				if r.Header.Get(key) != "" {
					t.Fatalf("leaked %s", key)
				}
			}
			if r.Header.Get("User-Agent") != androidUA {
				t.Fatalf("CDN User-Agent = %q", r.Header.Get("User-Agent"))
			}
			redirect := response(302, "")
			target := "https://second.invalid/data"
			if r.URL.Host == "second.invalid" {
				target = "http://insecure.invalid/"
			}
			redirect.Header.Set("Location", target)
			return redirect
		default:
			t.Fatal("unexpected redirect")
			return nil
		}
	})
	req, client, err := c.DownloadRequest(t.Context(), "id:file")
	if err != nil || req.URL.Query().Get("s") != "secret" || req.Header.Get("Accept-Encoding") != "identity" || calls != 1 {
		t.Fatal("request not prepared independently")
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal("download failed")
	}
	defer res.Body.Close()
	if res.StatusCode != 302 || calls != 3 {
		t.Fatal("unexpected redirect count or downgrade")
	}
}

func TestDownloadTargetsPreferUnrestrictedLinks(t *testing.T) {
	file := func(links string) string {
		base := `{"id":"file","kind":"drive#file","name":"file","size":1,"web_content_link":"https://web.invalid/download?x_limited=1&s=secret"`
		if links != "" {
			base += "," + links
		}
		return base + "}"
	}
	cases := []struct {
		name        string
		detail      string
		wantHosts   []string
		wantLimited []bool
	}{
		{
			name: "prefers unrestricted raw media",
			detail: file(`"links":{"application/octet-stream":{"url":"https://octet.invalid/download?s=secret"}},"medias":[
				{"media_id":"m1","is_origin":true,"category":"category_transcode","link":{"url":"https://transcode.invalid/download?s=secret"}},
				{"media_id":"m2","is_origin":true,"category":"category_origin","link":{"url":"https://origin.invalid/download?s=secret"}}]`),
			wantHosts:   []string{"origin.invalid", "octet.invalid", "web.invalid"},
			wantLimited: []bool{false, false, true},
		},
		{
			name:        "falls back to octet stream",
			detail:      file(`"links":{"application/octet-stream":{"url":"https://octet.invalid/download?s=secret"}}`),
			wantHosts:   []string{"octet.invalid", "web.invalid"},
			wantLimited: []bool{false, true},
		},
		{
			name: "puts limited raw media last",
			detail: file(`"links":{"application/octet-stream":{"url":"https://octet.invalid/download?s=secret"}},
				"web_content_link":"https://web.invalid/download?s=secret","medias":[
				{"media_id":"m2","is_origin":true,"category":"category_origin","link":{"url":"https://origin.invalid/download?x_limited=1&s=secret"}}]`),
			wantHosts:   []string{"octet.invalid", "web.invalid", "origin.invalid"},
			wantLimited: []bool{false, false, true},
		},
		{
			name: "rejects transcoded original alias",
			detail: file(`"web_content_link":"https://web.invalid/download?x_limited=1&s=secret","links":{"application/octet-stream":{"url":"https://octet.invalid/original/file?s=secret"}},"medias":[
				{"media_id":"m1","is_origin":false,"category":"category_transcode","link":{"url":"https://transcode.invalid/transcoded/file?s=secret"}},
				{"media_id":"m2","is_origin":true,"category":"category_origin","link":{"url":"https://alias.invalid/transcoded/file?s=secret"}}]`),
			wantHosts:   []string{"octet.invalid", "web.invalid"},
			wantLimited: []bool{false, true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := stub(t, func(r *http.Request) *http.Response {
				if r.URL.Host != "api-drive.mypikpak.com" {
					t.Fatalf("unexpected request %s", r.URL.Host)
				}
				return ok(tc.detail)
			})
			targets, err := c.DownloadTargets(t.Context(), "id:file")
			if err != nil {
				t.Fatal(err)
			}
			if len(targets) != len(tc.wantHosts) {
				t.Fatalf("got %d targets, want %d", len(targets), len(tc.wantHosts))
			}
			for i, target := range targets {
				if target.Host != tc.wantHosts[i] || target.Request.URL.Hostname() != tc.wantHosts[i] || target.Limited != tc.wantLimited[i] {
					t.Fatalf("target %d = host %q, request host %q, limited %v; want %q, %v", i, target.Host, target.Request.URL.Hostname(), target.Limited, tc.wantHosts[i], tc.wantLimited[i])
				}
				if target.Label == "" {
					t.Fatalf("target %d has no label", i)
				}
			}
		})
	}
}
