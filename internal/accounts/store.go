// Package accounts keeps cloud credentials separate from task metadata.
package accounts

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/holll/cloudmove/internal/baidu"
	"github.com/holll/cloudmove/internal/drive"
	"github.com/holll/cloudmove/internal/pan115"
	"github.com/holll/cloudmove/internal/pik"
	"github.com/holll/cloudmove/internal/pikpak"
)

// Secret creates a private random capability once. A partial or empty existing
// file is never silently regenerated: it may protect an existing vault.
func Secret(file string) (string, error) {
	b, err := os.ReadFile(file)
	if err == nil {
		s := strings.TrimSpace(string(b))
		if len(s) != 64 {
			return "", errors.New("密钥长度错误")
		}
		if _, err := hex.DecodeString(s); err != nil {
			return "", errors.New("密钥格式错误")
		}
		return s, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	raw := make([]byte, 32)
	if _, err = rand.Read(raw); err != nil {
		return "", err
	}
	s := hex.EncodeToString(raw)
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(s + "\n")
	if err == nil {
		err = f.Sync()
	}
	return s, errors.Join(err, f.Close())
}

type Info struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Network string `json:"network,omitempty"`
}
type Login struct {
	Info
	Email    string `json:"email"`
	Password string `json:"password"`
	Token    string `json:"token"`
	Cookie   string `json:"cookie"`
	Proxy    string `json:"proxy"`
}
type record struct {
	Kind, Identity, Token string
	Cookie                string          `json:",omitempty"`
	Proxy                 string          `json:",omitempty"`
	Pik                   *pikpak.Session `json:",omitempty"`
}
type Store struct {
	mu       sync.Mutex
	file     string
	aead     cipher.AEAD
	defaults routes
	records  map[string]record
	active   map[string]*serial
	changed  chan struct{}
	auth     sync.Mutex
}

var alias = regexp.MustCompile(`^[\p{L}\p{N}_-]{1,40}$`)
var ErrLogin = errors.New("网盘认证失败，请检查凭据、代理或网络；如需人机验证，请先在官方客户端完成验证，不要连续重试")

func New(dir string, local drive.Driver) (*Store, error) {
	defaults, err := deploymentRoutes()
	if err != nil {
		return nil, err
	}
	key, err := Secret(filepath.Join(dir, "vault.key"))
	if err != nil {
		return nil, err
	}
	raw, _ := hex.DecodeString(key)
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	s := &Store{defaults: defaults, file: filepath.Join(dir, "accounts.enc"), aead: aead, records: map[string]record{}, active: map[string]*serial{}}
	b, err := os.ReadFile(s.file)
	if err == nil {
		plain, err := aead.Open(nil, nil, b, nil)
		if err != nil || json.Unmarshal(plain, &s.records) != nil || s.records == nil {
			return nil, errors.New("账号库损坏或密钥不匹配")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// Legacy Baidu tokens are not cookies. Retire credentials but keep the
	// alias/identity binding so existing jobs cannot target a different user.
	dirty := false
	for name, r := range s.records {
		if r.Kind == "baidu" && r.Token != "" {
			r.Token = ""
			s.records[name] = r
			dirty = true
		}
		rt, e := s.Transport(r.Kind, r.Proxy)
		if e != nil {
			return nil, e
		}
		var d drive.Driver
		switch {
		case r.Pik != nil && r.Kind == "pikpak":
			d = pik.Open(*r.Pik, s.saver(name), rt)
		case r.Token != "" && r.Kind == "115":
			d, err = pan115.Open(r.Token, rt)
			if err != nil {
				return nil, errors.New("115 会话无法恢复")
			}
		case r.Cookie != "" && r.Kind == "baidu":
			d = baidu.Open(r.Cookie, rt)
		default:
			continue
		}
		s.active[name] = &serial{d: d}
	}
	if dirty {
		if err := s.save(s.records); err != nil {
			return nil, err
		}
	}
	if local != nil {
		s.active["本地"] = &serial{d: local}
	}
	return s, nil
}

// commit is called with mu held. Persist before exposing new credentials.
func (s *Store) commit(name string, r record) error {
	next := maps.Clone(s.records)
	next[name] = r
	return s.save(next)
}
func (s *Store) save(next map[string]record) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	encrypted := s.aead.Seal(nil, nil, raw, nil)
	tmp, err := os.CreateTemp(filepath.Dir(s.file), ".vault-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(encrypted)
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), s.file); err == nil {
		s.records = next
	}
	return err
}
func (s *Store) saver(name string) func(pikpak.Session) error {
	return func(session pikpak.Session) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		r := s.records[name]
		if r.Pik == nil {
			return errors.New("会话已经断开")
		}
		r.Pik = &session
		return s.commit(name, r)
	}
}
func (s *Store) Check(info Info) error {
	if !alias.MatchString(info.Name) || info.Name == "本地" {
		return errors.New("请使用 1–40 个字母、汉字、数字、下划线或短横线，本地为保留名")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[info.Name] != nil {
		return errors.New("该账号名称已连接")
	}
	if old, ok := s.records[info.Name]; ok && (old.Kind != info.Kind || old.Identity == "") {
		return errors.New("该名称已绑定其他账号，请使用新名称")
	}
	return nil
}
func (s *Store) Connect(ctx context.Context, l Login) error {
	if !s.auth.TryLock() {
		return errors.New("正在验证另一个账号")
	}
	defer s.auth.Unlock()
	if err := s.Check(l.Info); err != nil {
		return err
	}
	token := strings.TrimSpace(l.Token)
	var d drive.Driver
	var err error
	r := record{Kind: l.Kind, Proxy: l.Proxy}
	rt, err := s.Transport(l.Kind, l.Proxy)
	if err != nil {
		return err
	}
	if l.Kind != "baidu" && l.Cookie != "" {
		return errors.New("登录方式不匹配")
	}
	switch l.Kind {
	case "pikpak":
		if (token == "" && (strings.TrimSpace(l.Email) == "" || l.Password == "")) || (token != "" && (l.Email != "" || l.Password != "")) {
			return errors.New("请使用邮箱和密码或单独使用刷新令牌")
		}
		// Stage login callbacks in memory. Only validated sessions reach disk.
		_, err = pik.Login(ctx, strings.TrimSpace(l.Email), l.Password, token, func(v pikpak.Session) error { r.Pik = &v; return nil }, rt)
		if err != nil || r.Pik == nil || r.Pik.UserID == "" {
			return ErrLogin
		}
		d = pik.Open(*r.Pik, s.saver(l.Name), rt)
		r.Identity = r.Pik.UserID
	case "115", "baidu":
		if l.Email != "" || l.Password != "" {
			return errors.New("请仅使用 Cookie 登录")
		}
		if l.Kind == "baidu" {
			token = strings.TrimSpace(l.Cookie)
			ck := &http.Request{Header: http.Header{"Cookie": {token}}}
			bd, bderr := ck.Cookie("BDUSS")
			st, sterr := ck.Cookie("STOKEN")
			if l.Token != "" || bderr != nil || sterr != nil || bd.Value == "" || st.Value == "" {
				return errors.New("请使用包含 BDUSS 和 STOKEN 的百度网盘 Cookie")
			}
		}
		if token == "" || strings.ContainsAny(token, "\r\n\x00") {
			return errors.New("登录凭据不能为空或包含换行")
		}
		if l.Kind == "115" {
			d, err = pan115.Login(ctx, token, rt)
			r.Token = token
		} else {
			d, err = baidu.Login(ctx, token, rt)
			r.Cookie = token
		}
		if err != nil || d == nil {
			return ErrLogin
		}
		if ident, ok := d.(interface{ Identity() string }); ok {
			r.Identity = ident.Identity()
		}
	default:
		return errors.New("不支持的网盘")
	}
	if ctx.Err() != nil {
		return errors.New("登录超时")
	}
	if r.Identity == "" {
		return ErrLogin
	}
	r.Identity = fmt.Sprintf("%x", sha256.Sum256([]byte(l.Kind+":"+r.Identity)))
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.records[l.Name]; ok && old.Identity != r.Identity {
		return errors.New("此名称已绑定其他账号，为避免误传请改用新名称")
	}
	for name, existing := range s.records {
		if s.active[name] != nil && r.Identity == existing.Identity {
			return errors.New("该网盘账号已经连接，请勿重复绑定")
		}
	}
	if err = s.commit(l.Name, r); err != nil {
		return errors.New("会话写入失败，请检查数据目录")
	}
	s.active[l.Name] = &serial{d: d}
	s.notifyChange()
	return nil
}
func (s *Store) Disconnect(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.active[name]
	if a == nil || name == "本地" {
		return errors.New("没有可断开的账号")
	}
	if !a.mu.TryLock() {
		return errors.New("账号使用中")
	}
	defer a.mu.Unlock()
	old := s.records[name]
	if err := s.commit(name, record{Kind: old.Kind, Identity: old.Identity}); err != nil {
		return errors.New("无法保存账号信息")
	}
	a.disconnected.Store(true)
	delete(s.active, name)
	s.notifyChange()
	return nil
}

// Changes closes when the visible account registry changes. Watch it before
// taking a snapshot so a racing update causes another read.
func (s *Store) Changes() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

// notifyChange is called with mu held after persisting the account change.
func (s *Store) notifyChange() {
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

func (s *Store) List() []Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.list()
}

// State returns account names and removal capabilities under the same lock.
func (s *Store) State() ([]Info, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.list()
	removable := []string{}
	for _, a := range list {
		if s.active[a.Name].CanRemoveSource() {
			removable = append(removable, a.Name)
		}
	}
	return list, removable
}

func (s *Store) list() []Info {
	out := make([]Info, 0, len(s.active))
	for _, n := range slices.Sorted(maps.Keys(s.active)) {
		k := s.records[n].Kind
		if n == "本地" {
			k = "local"
		}
		info := Info{Name: n, Kind: k}
		if k != "local" {
			info.Network = label(s.route(k, s.records[n].Proxy))
		}
		out = append(out, info)
	}
	return out
}
func (s *Store) Lookup(name string) (drive.Driver, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.active[name]; a != nil {
		return a, nil
	}
	return nil, fmt.Errorf("请先连接网盘账号：%w", drive.ErrAuth)
}
