package pikpak

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

type Task struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	FileName string `json:"file_name"`
	Phase    string `json:"phase"`
	Progress int    `json:"progress"`
	Message  string `json:"message,omitempty"`
}

func (c *Client) AddTask(ctx context.Context, raw, dir, name string) (Task, error) {
	u, err := url.Parse(raw)
	if err != nil || !((u.Scheme == "magnet" && u.Query().Get("xt") != "") || ((u.Scheme == "http" || u.Scheme == "https") && u.Host != "")) {
		return Task{}, errors.New("请提供有效的 HTTP(S) 或 magnet 链接")
	}
	id, err := c.Dir(ctx, dir)
	if err != nil {
		return Task{}, err
	}
	var out struct {
		Task Task `json:"task"`
	}
	err = c.call(ctx, "POST", files, nil, object{"kind": "drive#file", "name": name, "upload_type": "UPLOAD_TYPE_URL", "url": object{"url": raw}, "parent_id": id, "folder_type": ""}, &out)
	if err == nil && out.Task.ID == "" {
		err = errors.New("服务端未返回任务 ID，请用 offline list 核对")
	}
	return out.Task, err
}
func (c *Client) Tasks(ctx context.Context) ([]Task, error) {
	tasks := []Task{}
	q := url.Values{"type": {"offline"}, "limit": {"100"}, "thumbnail_size": {"SIZE_SMALL"}, "with": {"reference_resource"}, "filters": {`{"phase":{"in":"PHASE_TYPE_RUNNING,PHASE_TYPE_ERROR,PHASE_TYPE_COMPLETE,PHASE_TYPE_PENDING"}}`}}
	err := pages(func(token string) (string, error) {
		var p struct {
			Tasks []Task `json:"tasks"`
			Next  string `json:"next_page_token"`
		}
		q.Set("page_token", token)
		if err := c.call(ctx, "GET", drive+"/tasks", q, nil, &p); err != nil {
			return "", err
		}
		tasks = append(tasks, p.Tasks...)
		return p.Next, nil
	})
	return tasks, err
}
func (c *Client) RemoveTask(ctx context.Context, id string) error {
	if id == "" || strings.Contains(id, ",") {
		return errors.New("请指定单个任务 ID")
	}
	return c.call(ctx, "DELETE", drive+"/tasks", url.Values{"task_ids": {id}, "delete_files": {"false"}}, nil, nil)
}
