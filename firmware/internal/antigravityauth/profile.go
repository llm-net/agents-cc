package antigravityauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

func newFormRequest(ctx context.Context, target string, form url.Values) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req, nil
}

// completeProfile 补齐账号身份与 Code Assist 项目。
//
// 身份只认 Google 已验证的邮箱；项目先按 loadCodeAssist 读，没有才用 Google 标为默认的
// 档位调一次 onboardUser——不猜付费档位。onboardUser 未完成时返回 [ErrPending]，由管理员
// 再点一次驱动下一次查询（设备没有后台轮询）。
func (c *Client) completeProfile(ctx context.Context, auth *Auth) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.userInfo, nil)
	if err != nil {
		return errors.New("构造 Google 账号查询失败")
	}
	req.Header.Set("Authorization", "Bearer "+auth.data.Access)
	var user struct {
		ID       string `json:"id"`
		Email    string `json:"email"`
		Verified bool   `json:"verified_email"`
	}
	if err := c.do(req, "查询 Google 账号", &user, false); err != nil {
		return err
	}
	if user.ID == "" || user.Email == "" || !user.Verified {
		return errors.New("Google 没有返回已验证的账号身份")
	}
	auth.data.UserID, auth.data.Email = user.ID, user.Email

	var load struct {
		Project     json.RawMessage `json:"cloudaicompanionProject"`
		PaidTier    json.RawMessage `json:"paidTier"`
		CurrentTier json.RawMessage `json:"currentTier"`
		Allowed     []struct {
			ID      string `json:"id"`
			Default bool   `json:"isDefault"`
		} `json:"allowedTiers"`
	}
	metadata := map[string]string{"ideType": "ANTIGRAVITY", "platform": "PLATFORM_UNSPECIFIED", "pluginType": "GEMINI"}
	if err := c.codeAssist(ctx, c.prod, auth.data.Access, "loadCodeAssist", map[string]any{"metadata": metadata}, &load); err != nil {
		return err
	}
	if auth.data.Tier = idOf(load.PaidTier); auth.data.Tier == "" {
		auth.data.Tier = idOf(load.CurrentTier)
	}
	if auth.data.ProjectID = idOf(load.Project); auth.data.ProjectID != "" {
		return nil
	}
	var tier string
	for _, t := range load.Allowed {
		if t.Default {
			tier = strings.TrimSpace(t.ID)
			break
		}
	}
	if tier == "" {
		return errors.New("Google 没有为这个账号分配 Antigravity 项目：请先用该账号登录一次官方 Antigravity 完成开通，再重新连接")
	}
	var onboard struct {
		Done     bool `json:"done"`
		Response struct {
			Project json.RawMessage `json:"cloudaicompanionProject"`
		} `json:"response"`
	}
	if err := c.codeAssist(ctx, c.daily, auth.data.Access, "onboardUser", map[string]any{"tier_id": tier, "metadata": metadata}, &onboard); err != nil {
		return err
	}
	if !onboard.Done {
		return ErrPending
	}
	if auth.data.ProjectID = idOf(onboard.Response.Project); auth.data.ProjectID == "" {
		return errors.New("Google 没有返回 Antigravity 项目：请先用该账号登录一次官方 Antigravity 完成开通，再重新连接")
	}
	if auth.data.Tier == "" {
		auth.data.Tier = tier
	}
	return nil
}

// idOf 读 Code Assist 里「字符串或 {id} 对象」两种写法的标识。
func idOf(raw json.RawMessage) string {
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return strings.TrimSpace(id)
	}
	var obj struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return strings.TrimSpace(obj.ID)
	}
	return ""
}
