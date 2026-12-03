package store

import (
	"context"
	"errors"
	"testing"
)

// 第五个钉：antigravity_account_id 写得进、读得回，provider 不符整份拒，
// 删账号后 Key 策略里的钉随之置空。
func TestDevToolConfigAntigravityPin(t *testing.T) {
	s, _ := mustOpen(t)
	ctx := context.Background()
	key := mustKey(t, s, "digest-devtools-ag")
	ag := mustAgent(t, s, AgentProviderAntigravity, `{"access_token":"fake"}`)
	cursor := mustAgent(t, s, AgentProviderCursor, fakeCursorAuthJSON)

	next, changed, err := s.ReplaceDevToolConfig(ctx, DevToolConfig{KeyID: key.ID, AntigravityAccountID: ag.ID})
	if err != nil || !changed || next.AntigravityAccountID != ag.ID || next.SubscriptionAccount(AgentProviderAntigravity) != ag.ID {
		t.Fatalf("replace=%+v changed=%v err=%v", next, changed, err)
	}
	got, err := s.GetDevToolConfig(ctx, key.ID)
	if err != nil || got.AntigravityAccountID != ag.ID {
		t.Fatalf("read back=%+v err=%v", got, err)
	}
	if _, changed, _ := s.ReplaceDevToolConfig(ctx, got); changed {
		t.Fatal("equal save must not bump revision")
	}
	if _, _, err := s.ReplaceDevToolConfig(ctx, DevToolConfig{KeyID: key.ID, AntigravityAccountID: cursor.ID}); !errors.Is(err, ErrDevToolAccountInvalid) {
		t.Fatalf("cursor row pinned as antigravity: %v", err)
	}
	if err := s.DeleteAgentAccount(ctx, ag.ID); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetDevToolConfig(ctx, key.ID)
	if err != nil || got.AntigravityAccountID != 0 {
		t.Fatalf("pin must be cleared with the account: %+v err=%v", got, err)
	}
	// Antigravity 没有默认模型语义：仓储入口归零。
	acct, err := s.UpsertAgentAccount(ctx, NewAgentAccount{Provider: AgentProviderAntigravity, AuthJSON: `{"x":1}`, DefaultModel: "gemini-3.8-flash-high"})
	if err != nil || acct.DefaultModel != "" {
		t.Fatalf("default model=%q err=%v", acct.DefaultModel, err)
	}
}
