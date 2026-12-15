package pikpak

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// VIP exposes only the membership fields, never the raw account payload.
type VIP struct {
	Type   string `json:"type"`
	Status string `json:"status"`
	Expire string `json:"expire"`
}

func (c *Client) VIP(ctx context.Context) (VIP, error) {
	var fields map[string]json.RawMessage
	if err := c.call(ctx, "GET", drive+"/privilege/vip", nil, nil, &fields); err != nil {
		return VIP{}, err
	}
	if raw, ok := fields["data"]; ok {
		var data map[string]json.RawMessage
		if err := json.Unmarshal(raw, &data); err != nil {
			return VIP{}, err
		}
		fields = data
	}
	value := func(keys ...string) string {
		for _, k := range keys {
			raw := fields[k]
			if len(raw) == 0 || string(raw) == "null" {
				continue
			}
			var text string
			if json.Unmarshal(raw, &text) == nil {
				return text
			}
			if raw[0] != '{' && raw[0] != '[' {
				return string(raw)
			}
		}
		return ""
	}
	v := VIP{Type: value("type", "vip_type"), Status: value("status", "vip_status", "is_vip"), Expire: value("expire", "expire_at", "expire_time")}
	if v == (VIP{}) {
		keys := []string{}
		for key := range fields {
			keys = append(keys, key)
		}
		return v, errors.New("未识别会员信息，响应字段：" + strings.Join(keys, ", "))
	}
	return v, nil
}
