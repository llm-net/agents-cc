package antigravityauth

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"
)

// credential 是封存载荷的 JSON 形态（只在 [Auth.JSON] / [ParseAuthJSON] 之间往返）。
type credential struct {
	Access    string    `json:"access_token"`
	Refresh   string    `json:"refresh_token"`
	ExpiresAt time.Time `json:"expires_at"`
	UserID    string    `json:"user_id"`
	Email     string    `json:"email"`
	ProjectID string    `json:"project_id"`
	Tier      string    `json:"tier,omitempty"`
}

// Auth 是一份 Antigravity 订阅句柄，不可变。字段全部未导出：json.Marshal 得到 {}，
// 只有 [Auth.JSON] 这条路会序列化出封存载荷。
type Auth struct{ data credential }

// AccessToken / Expiry / JSON 满足 agentauth.Handle。
func (a *Auth) AccessToken() string { return a.data.Access }
func (a *Auth) Expiry() time.Time   { return a.data.ExpiresAt }
func (a *Auth) JSON() (string, error) {
	b, err := json.Marshal(a.data)
	if err != nil {
		return "", errors.New("序列化 Antigravity 凭据失败")
	}
	return string(b), nil
}

// ProjectID 是 Code Assist 分配给这个账号的项目（生成与额度请求都要带）。
func (a *Auth) ProjectID() string { return a.data.ProjectID }

// Email 是 Google 账号邮箱（管理台展示用，不是密钥物料）。
func (a *Auth) Email() string { return a.data.Email }

// UserID 是 Google 账号的稳定 ID。
func (a *Auth) UserID() string { return a.data.UserID }

// Tier 是 Google 返回的原始档位标识（如 g1-pro-tier），不据此推断套餐或额度。
func (a *Auth) Tier() string { return a.data.Tier }

// String 自遮蔽（§15.1）。值接收者：Auth 与 *Auth、%v / %+v 都走这里。
func (a Auth) String() string {
	email := a.data.Email
	if email == "" {
		email = "(未知)"
	}
	return "antigravityauth.Auth{email=" + email + ", 令牌已遮蔽}"
}

// GoString 挡 %#v（走 GoStringer 不走 Stringer）。
func (a Auth) GoString() string { return a.String() }

// LogValue 让 slog 拿到的也是遮蔽后的值。
func (a Auth) LogValue() slog.Value { return slog.StringValue(a.String()) }

// ParseAuthJSON 解析封存载荷。缺令牌、缺项目或缺身份都按不完整拒绝：只有重新连接一条路。
func ParseAuthJSON(raw string) (*Auth, error) {
	var data credential
	if json.Unmarshal([]byte(raw), &data) != nil || !validToken(data.Access) || !validToken(data.Refresh) ||
		data.UserID == "" || data.ProjectID == "" || data.ExpiresAt.IsZero() {
		return nil, errors.New("Antigravity 凭据不完整，请在管理台重新连接该订阅")
	}
	return &Auth{data: data}, nil
}

func validToken(s string) bool {
	return s != "" && len(s) <= 64*1024 && !strings.ContainsAny(s, "\r\n\x00")
}
