package pikpak

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"
)

const folder = "drive#folder"
const files = drive + "/files"

type DownloadLink struct {
	URL    string `json:"url"`
	Token  string `json:"token"`
	Expire string `json:"expire"`
}

type MediaVariant struct {
	MediaID   string       `json:"media_id"`
	MediaName string       `json:"media_name"`
	IsOrigin  bool         `json:"is_origin"`
	Category  string       `json:"category"`
	Link      DownloadLink `json:"link"`
}

type File struct {
	ID       string                  `json:"id"`
	Parent   string                  `json:"parent_id"`
	Name     string                  `json:"name"`
	Kind     string                  `json:"kind"`
	Size     json.Number             `json:"size"`
	Hash     string                  `json:"hash"`
	Modified string                  `json:"modified_time"`
	Created  string                  `json:"created_time"`
	Link     string                  `json:"web_content_link"`
	Links    map[string]DownloadLink `json:"links"`
	Medias   []MediaVariant          `json:"medias"`
}

func (f File) IsDir() bool  { return f.Kind == folder }
func (f File) Bytes() int64 { n, _ := f.Size.Int64(); return n }

type User struct {
	ID    string `json:"sub"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

func (c *Client) Me(ctx context.Context) (User, error) {
	var me User
	err := c.call(ctx, "GET", user+"/user/me", nil, nil, &me)
	if me.ID == "" {
		me.ID = c.session.UserID
	}
	if err == nil && me.ID == "" && me.Email == "" {
		err = errors.New("账号信息为空")
	}
	return me, err
}

type Quota struct {
	Limit json.Number `json:"limit"`
	Usage json.Number `json:"usage"`
	Trash json.Number `json:"usage_in_trash"`
}

func (c *Client) Space(ctx context.Context) (Quota, error) {
	var out struct {
		Quota Quota `json:"quota"`
	}
	err := c.call(ctx, "GET", "https://api-drive.mypikpak.com/drive/v1/about", nil, nil, &out)
	if err == nil && out.Quota.Usage == "" {
		err = errors.New("未返回空间信息")
	}
	return out.Quota, err
}

// Each page is consumed before requesting the next one. Servers occasionally
// repeat tokens; never loop forever, even when resolving a missing path.
func pages(fetch func(string) (string, error)) error {
	seen := map[string]bool{}
	for token := ""; ; {
		if seen[token] {
			return errors.New("PikPak 返回重复分页标记")
		}
		seen[token] = true
		next, err := fetch(token)
		if err != nil || next == "" {
			return err
		}
		token = next
	}
}
func (c *Client) children(ctx context.Context, id string, visit func(File) bool) error {
	q := url.Values{"parent_id": {id}, "limit": {"100"}, "with_audit": {"true"}, "thumbnail_size": {"SIZE_LARGE"}, "filters": {`{"phase":{"eq":"PHASE_TYPE_COMPLETE"},"trashed":{"eq":false}}`}}
	return pages(func(token string) (string, error) {
		q.Set("page_token", token)
		var p struct {
			Files []File `json:"files"`
			Next  string `json:"next_page_token"`
		}
		if err := c.call(ctx, "GET", files, q, nil, &p); err != nil {
			return "", err
		}
		for _, f := range p.Files {
			if f.ID == "" || f.Kind == "" {
				return "", errors.New("目录项缺少 ID 或类型")
			}
			if !visit(f) {
				return "", nil
			}
		}
		return p.Next, nil
	})
}

// ForEachChild visits every direct child of id in API order, reading each page
// once from its continuation token. Returning an error from visit stops the
// traversal and is returned unchanged; no later page is requested.
func (c *Client) ForEachChild(ctx context.Context, id string, visit func(File) error) error {
	var visitErr error
	err := c.children(ctx, id, func(f File) bool {
		if err := visit(f); err != nil {
			visitErr = err
			return false
		}
		return true
	})
	if visitErr != nil {
		return visitErr
	}
	return err
}
func (c *Client) List(ctx context.Context, id string, offset, limit int) ([]File, bool, error) {
	if offset < 0 || limit < 1 || limit > 500 {
		return nil, false, errors.New("offset 须非负，limit 须在 1–500 之间")
	}
	result := make([]File, 0, limit)
	more := false
	err := c.children(ctx, id, func(f File) bool {
		if offset > 0 {
			offset--
			return true
		}
		if len(result) == limit {
			more = true
			return false
		}
		result = append(result, f)
		return true
	})
	return result, more, err
}

func validName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}
func splitPath(p string) ([]string, error) {
	if p == "" {
		return nil, errors.New("远端路径不能为空")
	}
	var names []string
	for _, n := range strings.Split(p, "/") {
		if n == "" {
			continue
		}
		if !validName(n) {
			return nil, fmt.Errorf("无效路径段 %q", n)
		}
		names = append(names, n)
	}
	return names, nil
}
func (c *Client) lookup(ctx context.Context, parent, name string) (File, error) {
	var match File
	duplicate := false
	err := c.children(ctx, parent, func(f File) bool {
		if f.Name != name {
			return true
		}
		if match.ID != "" {
			duplicate = true
			return false
		}
		match = f
		return true
	})
	if err != nil {
		return File{}, err
	}
	if duplicate {
		return File{}, fmt.Errorf("存在同名项 %q，请通过 id:<文件ID> 指定", name)
	}
	if match.ID == "" {
		return File{}, fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	return match, nil
}
func (c *Client) Detail(ctx context.Context, id string) (File, error) {
	if !validName(id) || strings.ContainsAny(id, "?#") {
		return File{}, errors.New("无效文件 ID")
	}
	var f File
	err := c.call(ctx, "GET", files+"/"+url.PathEscape(id), url.Values{"usage": {"FETCH"}, "_magic": {"2021"}, "thumbnail_size": {"SIZE_LARGE"}}, nil, &f)
	if err == nil && (f.ID != id || f.Kind == "") {
		err = errors.New("文件详情 ID 或类型不符")
	}
	return f, err
}
func (c *Client) Resolve(ctx context.Context, p string) (File, error) {
	if id, ok := strings.CutPrefix(p, "id:"); ok {
		return c.Detail(ctx, id)
	}
	names, err := splitPath(p)
	if err != nil {
		return File{}, err
	}
	node := File{Kind: folder, Name: "/"}
	for _, name := range names {
		if !node.IsDir() {
			return File{}, fmt.Errorf("%q 不是目录", node.Name)
		}
		node, err = c.lookup(ctx, node.ID, name)
		if err != nil {
			return File{}, err
		}
	}
	if strings.HasSuffix(p, "/") && !node.IsDir() {
		return File{}, errors.New("目标不是目录")
	}
	return node, nil
}
func (c *Client) Dir(ctx context.Context, p string) (string, error) {
	f, err := c.Resolve(ctx, p)
	if err != nil {
		return "", err
	}
	if !f.IsDir() {
		return "", fmt.Errorf("%q 不是目录", p)
	}
	return f.ID, nil
}
func (c *Client) ensureDir(ctx context.Context, parent, name string, existOK, create bool) (string, error) {
	f, err := c.lookup(ctx, parent, name)
	if err == nil {
		if !existOK || !f.IsDir() {
			return "", fmt.Errorf("同名项已存在: %q", name)
		}
		return f.ID, nil
	}
	if !create || !errors.Is(err, ErrNotFound) {
		return "", err
	}
	var out struct {
		ID   string `json:"id"`
		File File   `json:"file"`
	}
	if err = c.call(ctx, "POST", files, nil, object{"kind": folder, "parent_id": parent, "name": name}, &out); err != nil {
		return "", err
	}
	if out.File.ID != "" {
		return out.File.ID, nil
	}
	if out.ID == "" {
		return "", errors.New("新建目录未返回 ID")
	}
	return out.ID, nil
}
func (c *Client) Mkdir(ctx context.Context, p string, parents bool) (string, error) {
	names, err := splitPath(p)
	if err != nil {
		return "", err
	}
	if len(names) == 0 || strings.HasPrefix(p, "id:") {
		return "", errors.New("请指定新目录路径")
	}
	var id string
	for i, name := range names {
		last := i == len(names)-1
		id, err = c.ensureDir(ctx, id, name, parents || !last, parents || last)
		if err != nil {
			return "", err
		}
	}
	return id, nil
}
func (c *Client) Change(ctx context.Context, op, p, target string) error {
	f, err := c.Resolve(ctx, p)
	if err != nil {
		return err
	}
	if f.ID == "" {
		return errors.New("不允许操作根目录")
	}
	switch op {
	case "rename":
		if !validName(target) {
			return errors.New("请指定新名称而不是路径")
		}
		return c.call(ctx, "PATCH", files+"/"+url.PathEscape(f.ID), nil, object{"name": target}, nil)
	case "mv", "cp":
		dest, err := c.Dir(ctx, target)
		if err != nil {
			return err
		}
		if f.ID == dest {
			return errors.New("目标不能是自身")
		}
		action := map[string]string{"mv": "Move", "cp": "Copy"}[op]
		return c.call(ctx, "POST", files+":batch"+action, nil, object{"ids": []string{f.ID}, "to": object{"parent_id": dest}}, nil)
	default:
		return errors.New("未知文件操作")
	}
}
func (c *Client) Trash(ctx context.Context, f File) error {
	if f.ID == "" {
		return errors.New("不允许删除根目录")
	}
	return c.call(ctx, "POST", files+":batchTrash", nil, object{"ids": []string{f.ID}}, nil)
}

type Match struct {
	Path string
	File File
}

// Search visits a bounded number of directories, not an unbounded full-drive scan.
func (c *Client) Search(ctx context.Context, start, keyword string, limit, budget int) ([]Match, bool, error) {
	if keyword == "" || budget < 1 || limit < 1 {
		return nil, false, errors.New("关键词不能为空，搜索上限须为正数")
	}
	id, err := c.Dir(ctx, start)
	if err != nil {
		return nil, false, err
	}
	type dir struct{ id, p string }
	queue := []dir{{id, start}}
	seen := map[string]bool{id: true}
	matches := []Match{}
	truncated := false
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		err = c.children(ctx, cur.id, func(f File) bool {
			p := path.Join(cur.p, f.Name)
			if strings.Contains(strings.ToLower(f.Name), strings.ToLower(keyword)) {
				matches = append(matches, Match{p, f})
				if len(matches) >= limit {
					truncated = true
					return false
				}
			}
			if f.IsDir() && !seen[f.ID] {
				if len(seen) < budget {
					queue = append(queue, dir{f.ID, p})
					seen[f.ID] = true
				} else {
					truncated = true
				}
			}
			return true
		})
		if err != nil {
			return nil, false, err
		}
		if len(matches) >= limit {
			break
		}
	}
	return matches, truncated, nil
}
