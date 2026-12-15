package pikpak

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func checkAndroidHeaders(t *testing.T, r *http.Request, device string) {
	t.Helper()
	if r.Header.Get("User-Agent") != androidUA || r.Header.Get("X-Client-Id") != androidID || r.Header.Get("X-Device-Id") != device {
		t.Fatalf("wrong client identity: %v", r.Header)
	}
	if r.Header.Get("Authorization") != "" || r.Header.Get("X-Captcha-Token") != "" {
		t.Fatal("auth headers leaked on bootstrap request")
	}
}

func TestAndroidSignIn(t *testing.T) {
	var calls int
	c := NewWithTransport(Session{Device: "fixed-device"}, nil, mock(func(r *http.Request) *http.Response {
		calls++
		checkAndroidHeaders(t, r, "fixed-device")
		switch calls {
		case 1:
			if r.URL.Host != "user.mypikpak.com" || r.URL.Path != "/v1/shield/captcha/init" || r.URL.RawQuery != "" {
				t.Fatal(r.URL)
			}
			body := payload(t, r)
			meta, _ := body["meta"].(map[string]any)
			if body["client_id"] != androidID || body["device_id"] != "fixed-device" ||
				body["action"] != "POST:https://user.mypikpak.com/v1/auth/signin" || meta["username"] != "me@example.com" {
				t.Fatal(body)
			}
			if len(body) != 4 || len(meta) != 1 {
				t.Fatal("unexpected signin captcha fields", body)
			}
			return ok(`{"captcha_token":"captcha"}`)
		case 2:
			if r.URL.Host != "user.mypikpak.com" || r.URL.Path != "/v1/auth/signin" || r.URL.RawQuery != "" {
				t.Fatal(r.URL)
			}
			body := payload(t, r)
			if body["client_id"] != androidID || body["client_secret"] != androidKey || body["grant_type"] != "password" ||
				body["username"] != "me@example.com" || body["password"] != "secret" || body["captcha_token"] != "captcha" {
				t.Fatal(body)
			}
			return ok(`{"access_token":"access","refresh_token":"refresh","sub":"user1"}`)
		default:
			t.Fatal("unexpected request")
			return nil
		}
	}))
	if err := c.SignIn(t.Context(), "me@example.com", "secret"); err != nil || calls != 2 {
		t.Fatal(calls, err)
	}
	if c.session.Access != "access" || c.session.Refresh != "refresh" || c.session.UserID != "user1" ||
		c.session.Captcha != "captcha" || c.session.Profile != profileAndroid {
		t.Fatalf("wrong session: %+v", c.session)
	}
}

func TestAndroidRefresh(t *testing.T) {
	c := NewWithTransport(Session{Device: "fixed-device", UserID: "user1", Access: "old", Refresh: "refresh", Captcha: "captcha"},
		func(s Session) error { return nil }, mock(func(r *http.Request) *http.Response {
			checkAndroidHeaders(t, r, "fixed-device")
			if r.URL.Host != "user.mypikpak.com" || r.URL.Path != "/v1/auth/token" || r.URL.RawQuery != "" {
				t.Fatal(r.URL)
			}
			body := payload(t, r)
			if body["client_id"] != androidID || body["client_secret"] != androidKey || body["grant_type"] != "refresh_token" || body["refresh_token"] != "refresh" {
				t.Fatal(body)
			}
			if len(body) != 4 {
				t.Fatal("unexpected refresh fields", body)
			}
			return ok(`{"access_token":"new","refresh_token":"rotated"}`)
		}))
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.session.Access != "new" || c.session.Refresh != "rotated" || c.session.UserID != "user1" ||
		c.session.Captcha != "captcha" || c.session.Profile != profileAndroid {
		t.Fatalf("wrong session: %+v", c.session)
	}
}

func TestAndroidCaptchaRefreshPayload(t *testing.T) {
	var saved []Session
	var calls int
	c := NewWithTransport(Session{Device: "fixed-device", UserID: "user1", Access: "access", Refresh: "refresh", Captcha: "rejected"},
		func(s Session) error { saved = append(saved, s); return nil }, mock(func(r *http.Request) *http.Response {
			calls++
			switch calls {
			case 1:
				if r.URL.Path != "/drive/v1/files" || r.Header.Get("X-Captcha-Token") != "rejected" {
					t.Fatal("first request did not carry cached captcha")
				}
				return response(400, `{"error_code":9,"error":"captcha_invalid"}`)
			case 2:
				checkAndroidHeaders(t, r, "fixed-device")
				if r.URL.Path != "/v1/shield/captcha/init" || r.URL.Query().Get("client_id") != androidID || len(r.URL.Query()) != 1 {
					t.Fatal(r.URL)
				}
				body := payload(t, r)
				meta, _ := body["meta"].(map[string]any)
				if body["action"] != "GET:/drive/v1/files" || body["captcha_token"] != "rejected" ||
					body["client_id"] != androidID || body["device_id"] != "fixed-device" ||
					body["redirect_uri"] != "ttps://api.mypikpak.com/v1/auth/callback" {
					t.Fatal(body)
				}
				ts, _ := meta["timestamp"].(string)
				sig := androidID + androidVersion + androidPackage + "fixed-device" + ts
				for _, salt := range androidSalts {
					sum := md5.Sum([]byte(sig + salt))
					sig = hex.EncodeToString(sum[:])
				}
				if meta["captcha_sign"] != "1."+sig || meta["user_id"] != "user1" || meta["package_name"] != androidPackage || meta["client_version"] != androidVersion {
					t.Fatal(meta)
				}
				if len(meta) != 5 || len(body) != 6 {
					t.Fatal("unexpected captcha fields", body)
				}
				return ok(`{"captcha_token":"fresh"}`)
			case 3:
				if r.Header.Get("Authorization") != "Bearer access" || r.Header.Get("X-Captcha-Token") != "fresh" {
					t.Fatal("retry did not use fresh captcha")
				}
				return ok(`{"files":[]}`)
			default:
				t.Fatal("unexpected request")
				return nil
			}
		}))
	if _, _, err := c.List(t.Context(), "", 0, 1); err != nil || calls != 3 {
		t.Fatal(calls, err)
	}
	if len(saved) != 1 || saved[0].Captcha != "fresh" || saved[0].Access != "access" {
		t.Fatalf("wrong saved session: %+v", saved)
	}
}

func TestAndroidCaptchaRejectedTwice(t *testing.T) {
	calls := 0
	c := NewWithTransport(Session{Device: "fixed-device", UserID: "user1", Access: "access", Refresh: "refresh", Captcha: "rejected"}, nil, mock(func(r *http.Request) *http.Response {
		calls++
		switch calls {
		case 1, 3:
			if r.URL.Path != "/drive/v1/files" {
				t.Fatal("unexpected endpoint")
			}
			return response(400, `{"error_code":9,"error":"captcha_invalid","error_description":"captcha_token expired: secret"}`)
		case 2:
			if r.URL.Path != "/v1/shield/captcha/init" || payload(t, r)["captcha_token"] != "rejected" {
				t.Fatal("did not resend rejected token")
			}
			return ok(`{"captcha_token":"new"}`)
		default:
			t.Fatal("replayed again")
			return nil
		}
	}))
	var saves []Session
	c.save = func(s Session) error { saves = append(saves, s); return nil }
	_, _, err := c.List(t.Context(), "", 0, 1)
	if !errors.Is(err, ErrAuth) || !strings.Contains(err.Error(), "已过期") || strings.Contains(err.Error(), "secret") || calls != 3 {
		t.Fatal(calls, err)
	}
	if len(saves) != 2 || saves[0].Captcha != "new" || saves[1].Captcha != "" {
		t.Fatalf("wrong persisted sequence: %+v", saves)
	}
	if c.session.Captcha != "" {
		t.Fatal("rejected captcha kept in memory")
	}
}

func TestAndroidCaptchaRefusalStops(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		hint   string
	}{
		{400, `{"error_code":4002,"error":"captcha_invalid","error_description":"meta.username expect secret"}`, "未被接受"},
		{400, `{"error_code":9,"error":"captcha_invalid","error_description":"Aborted - Your operation is too frequent, secret"}`, "操作频繁"},
		{429, `{"error_code":9,"error":"captcha_invalid"}`, "操作频繁"},
		{429, `{"error_code":4122}`, "操作频繁"},
		{503, `{"error_code":9,"error":"captcha_invalid"}`, "未被接受"},
		{500, `{"error_code":4121}`, "500"},
	} {
		calls := 0
		c := NewWithTransport(Session{Device: "fixed-device", Access: "old", Refresh: "refresh", Captcha: "challenge"}, nil, mock(func(*http.Request) *http.Response {
			calls++
			return response(tc.status, tc.body)
		}))
		err := c.call(t.Context(), "POST", files, nil, object{}, nil)
		if calls != 1 || err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), tc.hint) {
			t.Fatal(calls, err)
		}
	}
}
