package web

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/holll/115driver/pkg/driver"
	"github.com/holll/cloudmove/internal/accounts"
)

// A single short-lived, one-use login exchange bound to the browser session.
type pairing struct {
	mu                     sync.Mutex
	owner, id, name, proxy string
	until, next            time.Time
	client                 *driver.Pan115Client
	qr                     *driver.QRCodeSession
}

func (p *pairing) start(owner, name, proxy string, rt http.RoundTripper) (obj, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.qr = nil
	c := driver.New(driver.UA(driver.UA115Browser), driver.WithClient(&http.Client{Transport: rt, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}))
	q, e := c.QRCodeStart()
	if e != nil || q == nil || q.UID == "" || q.QrcodeContent == "" {
		return nil, errors.New("无法获取 115 登录二维码")
	}
	b, e := q.QRCode()
	if e != nil {
		return nil, errors.New("二维码生成失败")
	}
	p.id = rand.Text()
	p.owner = owner
	p.name = name
	p.proxy = proxy
	p.until = time.Now().Add(3 * time.Minute)
	p.next = time.Time{}
	p.client = c
	p.qr = q
	return obj{"id": p.id, "image": "data:image/png;base64," + base64.StdEncoding.EncodeToString(b)}, nil
}
func (p *pairing) poll(ctx context.Context, a *accounts.Store, owner, id string) (obj, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !same(p.id, id) || !same(p.owner, owner) || p.qr == nil || time.Now().After(p.until) {
		return nil, errors.New("二维码已失效，请重新获取")
	}
	if time.Now().Before(p.next) {
		return obj{"status": "waiting"}, nil
	}
	p.next = time.Now().Add(2 * time.Second)
	state, err := p.client.QRCodeStatus(p.qr)
	if err != nil || state == nil {
		return nil, errors.New("无法查询扫码结果，请稍后再试")
	}
	if state.IsWaiting() {
		return obj{"status": "waiting"}, nil
	}
	if state.IsScanned() {
		return obj{"status": "scanned"}, nil
	}
	q := p.qr
	p.qr = nil
	if !state.IsAllowed() || ctx.Err() != nil {
		return nil, errors.New("扫码已取消或超时")
	}
	cr, err := p.client.QRCodeLogin(q)
	if err != nil || cr == nil {
		return nil, accounts.ErrLogin
	}
	err = a.Connect(ctx, accounts.Login{Info: accounts.Info{Name: p.name, Kind: "115"}, Token: cr.Cookie(), Proxy: p.proxy})
	return obj{"status": "done"}, err
}
