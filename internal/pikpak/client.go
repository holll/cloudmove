// Package pikpak implements a path-oriented client for PikPak's private API
// using the first-party Android client identity, as used by Piko/pikpak-kotlin.
// A Client holds a mutable session; use it serially.
package pikpak

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// First-party Android client identity. These are public client parameters, not
// user credentials; they must stay paired with the matching captcha salts.
const (
	drive          = "https://api-drive.mypikpak.com/drive/v1"
	user           = "https://user.mypikpak.com/v1"
	androidID      = "YNxT9w7GMdWvEOKa"
	androidKey     = "dbw2OtmVEeuUvIptb1Coyg" // public Android client parameter, not a user credential
	androidVersion = "1.21.0"
	androidPackage = "com.pikcloud.pikpak"
	androidUA      = "ANDROID-com.pikcloud.pikpak/1.21.0"
	profileAndroid = "android-default"
)

// Salt cascade embedded in the official Android client (Piko/pikpak-kotlin).
var androidSalts = []string{
	"",
	"E32cSkYXC2bciKJGxRsE8ZgwmH/YwkvpD6/O9guSOa2irCwciH4xPHaH",
	"QtqgfMgHP2TFl",
	"zOKgHT56L7nIzFzDpUGhpWFrgP53m3G6ML",
	"S",
	"THxpsktzfFXizUv7DK1y/N7NZ1WhayViluBEvAJJ8bA1Wr6",
	"y9PXH3xGUhG/zQI8CaapRw2LhldCaFM9CRlKpZXJvj+pifu",
	"+RaaG7T8FRTI4cP019N5y9ofLyHE9ySFUr",
	"6Pf1l8UTeuzYldGtb/d",
}

var (
	ErrAuth     = errors.New("认证失败")
	ErrNotFound = errors.New("路径不存在")
	ErrNetwork  = errors.New("网络请求失败")
)

type Session struct {
	Device  string `json:"device_id"`
	UserID  string `json:"user_id"`
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Captcha string `json:"captcha_token"`
	// Profile records which first-party client identity minted the session.
	Profile string `json:"client_profile,omitempty"`
}

type Client struct {
	session Session
	save    func(Session) error
	http    *http.Client
	// NoRetry returns the first error without refreshing or replaying the request.
	NoRetry bool
}

func New(s Session, save func(Session) error) *Client {
	return NewWithTransport(s, save, nil)
}

// NewWithTransport uses rt for every API, CDN and OSS request. A nil rt
// preserves net/http defaults; an explicit transport never falls back to them.
func NewWithTransport(s Session, save func(Session) error, rt http.RoundTripper) *Client {
	if s.Device == "" {
		var id [16]byte
		rand.Read(id[:])
		s.Device = hex.EncodeToString(id[:])
	}
	if s.Profile == "" {
		s.Profile = profileAndroid
	}
	return &Client{session: s, save: save, http: &http.Client{Transport: rt, Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (c *Client) persist(s Session) error {
	if c.save != nil {
		if err := c.save(s); err != nil {
			return fmt.Errorf("保存会话: %w", err)
		}
	}
	c.session = s
	return nil
}

type object = map[string]any
type apiError struct {
	Status    int    `json:"-"`
	Code      int    `json:"error_code"`
	Name      string `json:"error"`
	hint      string
	throttled bool
}

func (e *apiError) Error() string {
	// Never include a raw response or request body (may contain tokens).
	return fmt.Sprintf("PikPak HTTP %d，错误码 %d (%q)%s", e.Status, e.Code, e.Name, e.hint)
}

// Only retain fixed messages: error_description can contain account data or URLs.
func (e *apiError) classify(description string) {
	desc := strings.ToLower(description)
	e.throttled = e.Status == http.StatusTooManyRequests || e.Code == 10 || strings.Contains(desc, "too frequent") || strings.Contains(desc, "too many requests")
	switch {
	case e.throttled:
		e.hint = "，操作频繁，请停止请求并稍后再试"
	case strings.Contains(desc, "captcha_token expired") || strings.Contains(desc, "captcha token expired"):
		e.hint = "，验证令牌已过期"
	case e.Code == 9 || e.Name == "captcha_invalid":
		e.hint = "，验证令牌未被接受，请勿反复重试"
	case e.Code == 4126:
		e.hint = "，请重新登录"
	}
}
func (c *Client) request(ctx context.Context, method, endpoint string, query url.Values, body, result any, auth bool) error {
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.URL.RawQuery = query.Encode()
	req.Header.Set("User-Agent", androidUA)
	req.Header.Set("X-Device-Id", c.session.Device)
	req.Header.Set("X-Client-Id", androidID)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth && c.session.Access != "" {
		req.Header.Set("Authorization", "Bearer "+c.session.Access)
	}
	if auth && c.session.Captcha != "" {
		req.Header.Set("X-Captcha-Token", c.session.Captcha)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNetwork, err)
	}
	defer res.Body.Close()
	const maxBytes = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNetwork, err)
	}
	if len(raw) > maxBytes {
		return errors.New("PikPak 响应超过 16 MiB")
	}
	e := apiError{Status: res.StatusCode}
	envelope := struct {
		*apiError
		Description string `json:"error_description"`
	}{apiError: &e}
	if len(raw) > 0 {
		if err = json.Unmarshal(raw, &envelope); err != nil && res.StatusCode/100 == 2 {
			return fmt.Errorf("PikPak 响应无效: %w", err)
		}
	}
	if e.Status/100 != 2 || e.Code != 0 || e.Name != "" {
		e.classify(envelope.Description)
		return &e
	}
	if result != nil {
		if err = json.Unmarshal(raw, result); err != nil {
			return fmt.Errorf("解析 PikPak 响应: %w", err)
		}
	}
	return nil
}

// signInCaptcha performs the unsigned first captcha/init used before password
// sign-in. The Android client does not complete an interactive challenge here.
func (c *Client) signInCaptcha(ctx context.Context, email string) (string, error) {
	payload := object{
		"client_id": androidID,
		"device_id": c.session.Device,
		"action":    "POST:https://user.mypikpak.com/v1/auth/signin",
		"meta":      object{"username": email},
	}
	var out struct {
		Token string `json:"captcha_token"`
	}
	if err := c.request(ctx, "POST", user+"/shield/captcha/init", nil, payload, &out, false); err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", fmt.Errorf("%w: 验证令牌为空", ErrAuth)
	}
	return out.Token, nil
}

// refreshCaptcha replaces the rejected X-Captcha-Token for a specific action.
// The signature uses the Android client metadata and salt cascade.
func (c *Client) refreshCaptcha(ctx context.Context, action string) error {
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	sig := androidID + androidVersion + androidPackage + c.session.Device + ts
	for _, salt := range androidSalts {
		sum := md5.Sum([]byte(sig + salt))
		sig = hex.EncodeToString(sum[:])
	}
	payload := object{
		"action":        action,
		"captcha_token": c.session.Captcha,
		"client_id":     androidID,
		"device_id":     c.session.Device,
		"meta": object{
			"captcha_sign":   "1." + sig,
			"user_id":        c.session.UserID,
			"package_name":   androidPackage,
			"client_version": androidVersion,
			"timestamp":      ts,
		},
		// Byte-for-byte copy of the Go reference used by Piko. The server only
		// checks that the field is present, so keep the missing "h".
		"redirect_uri": "ttps://api.mypikpak.com/v1/auth/callback",
	}
	var out struct {
		Token string `json:"captcha_token"`
	}
	if err := c.request(ctx, "POST", user+"/shield/captcha/init", url.Values{"client_id": {androidID}}, payload, &out, false); err != nil {
		return err
	}
	if out.Token == "" {
		return fmt.Errorf("%w: 验证令牌为空", ErrAuth)
	}
	s := c.session
	s.Captcha = out.Token
	return c.persist(s)
}

func (c *Client) SignIn(ctx context.Context, email, password string) error {
	if !strings.Contains(email, "@") || password == "" {
		return fmt.Errorf("%w: 请提供邮箱和密码", ErrAuth)
	}
	captcha, err := c.signInCaptcha(ctx, email)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAuth, err)
	}
	return c.exchange(ctx, "signin", object{
		"client_id":     androidID,
		"client_secret": androidKey,
		"grant_type":    "password",
		"username":      email,
		"password":      password,
		"captcha_token": captcha,
	}, captcha)
}
func (c *Client) Refresh(ctx context.Context) error {
	if c.session.Refresh == "" {
		return fmt.Errorf("%w: 请先登录 PikPak", ErrAuth)
	}
	return c.exchange(ctx, "token", object{
		"client_id":     androidID,
		"client_secret": androidKey,
		"grant_type":    "refresh_token",
		"refresh_token": c.session.Refresh,
	}, c.session.Captcha)
}
func (c *Client) exchange(ctx context.Context, method string, params object, captcha string) error {
	var reply struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Sub     string `json:"sub"`
	}
	err := c.request(ctx, "POST", user+"/auth/"+method, nil, params, &reply, false)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAuth, err)
	}
	if reply.Access == "" {
		return fmt.Errorf("%w: 服务端未返回完整令牌", ErrAuth)
	}
	s := c.session
	if method == "signin" && reply.Refresh == "" {
		return fmt.Errorf("%w: 服务端未返回完整令牌", ErrAuth)
	}
	if reply.Refresh != "" {
		s.Refresh = reply.Refresh
	}
	if reply.Sub != "" {
		s.UserID = reply.Sub
	}
	s.Access = reply.Access
	s.Captcha = captcha
	s.Profile = profileAndroid
	return c.persist(s)
}

// Retry only explicit authentication rejections, never ambiguous write failures.
// Following Piko/pikpak-kotlin, a captcha is requested only after the server
// rejects one with error_code 9, then the same request is replayed once.
func (c *Client) call(ctx context.Context, method, endpoint string, q url.Values, body, result any) error {
	refreshed, captchaRetried := false, false
	if c.session.Access == "" {
		if c.NoRetry {
			return fmt.Errorf("%w: 缺少访问令牌，已禁止自动刷新", ErrAuth)
		}
		if err := c.Refresh(ctx); err != nil {
			return err
		}
		refreshed = true
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return err
	}
	action := method + ":" + u.Path
	for {
		err = c.request(ctx, method, endpoint, q, body, result, true)
		if err == nil {
			return nil
		}
		var e *apiError
		if !errors.As(err, &e) {
			return err
		}
		switch {
		case e.Code == 9 || e.Name == "captcha_invalid":
			// Only code 9 authorizes recovery. Other captcha errors (e.g. 4002)
			// can mean throttling or a manual challenge.
			if c.NoRetry || captchaRetried || e.Code != 9 || e.throttled || e.Status >= 500 {
				if c.session.Captcha != "" {
					s := c.session
					s.Captcha = ""
					if saveErr := c.persist(s); saveErr != nil {
						return errors.Join(ErrAuth, e, saveErr)
					}
				}
				return fmt.Errorf("%w: %w", ErrAuth, e)
			}
			if err = c.refreshCaptcha(ctx, action); err != nil {
				return fmt.Errorf("%w: %w", ErrAuth, err)
			}
			captchaRetried = true
		case e.throttled || e.Status >= 500:
			return err
		case e.Code == 4121 || e.Code == 4122 || e.Code == 16 || (e.Status == 401 && e.Code == 0):
			if c.NoRetry || refreshed {
				return fmt.Errorf("%w: %w", ErrAuth, e)
			}
			if err = c.Refresh(ctx); err != nil {
				return err
			}
			refreshed = true
		case e.Status == 404:
			return fmt.Errorf("%w: %w", ErrNotFound, e)
		default:
			return err
		}
	}
}
