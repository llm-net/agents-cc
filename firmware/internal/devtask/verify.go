package devtask

// 验证（docs/firmware/devtask.md#隔离与验证）：确定性检查（内核：diff 非空、改动都在「范围」内、没碰「禁区」与固定
// 禁改清单、检查命令）与审查对话（新开一段只读会话，对照任务书审 diff 与报告，经 review_verdict 给结论，
// 随即关闭、归档）。两者都完成才组成 task_verified 决策包；检查失败时仍起审查，让编排对话一次看全。审查者
// 与执行者永不是同一段会话；一个空间同时至多 maxReviewers 段审查对话，其余排队。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/devchat"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// verifyWorker 跑确定性检查、取 diff，再起审查对话。
func (k *Kernel) verifyWorker(ctx context.Context, ws *store.Workspace, taskID string) {
	t, err := k.task(ctx, ws.ID, taskID)
	if err != nil || t.Status != store.DevTaskVerifying {
		return
	}
	round := t.Rounds
	ck := Checks{Round: round, Files: []string{}}
	var stat, diff string
	var truncated bool
	if t.Kind == "research" {
		ck.Skipped, ck.Passed = true, true
	} else {
		settings, _ := k.st.GetDevTaskSettings(ctx, ws.ID)
		ch, err := k.collectChanges(ctx, *ws, t)
		if err != nil {
			ck.Error = err.Error()
		} else {
			ck.Files, ck.Added, ck.Deleted = ch.files, ch.added, ch.deleted
			if ck.Files == nil {
				ck.Files = []string{}
			}
			ck.Empty = len(ch.files) == 0
			ck.OutOfScope, ck.Forbidden = scopeViolations(ch.files, t.Scope, t.Forbidden)
			if settings.CheckCmd != "" && !ck.Empty {
				r := k.runCommand(ctx, ws.HostID, t.Worktree, settings.CheckCmd, settings.CheckTimeout)
				ck.Command = &r
			}
			ck.Passed = !ck.Empty && len(ck.OutOfScope) == 0 && len(ck.Forbidden) == 0 &&
				(ck.Command == nil || (ck.Command.ExitCode == 0 && !ck.Command.TimedOut && ck.Command.Error == ""))
			if !ck.Empty && shaRE.MatchString(ch.mergeBase) {
				if stat, diff, truncated, err = k.diffText(ctx, *ws, t, ch.mergeBase); err != nil {
					stat = "（取 diff 失败：" + err.Error() + "）"
				}
			}
		}
	}
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	if t, err = k.task(ctx, ws.ID, taskID); err != nil || t.Status != store.DevTaskVerifying || t.Rounds != round {
		return
	}
	t.Checks = mustJSON(ck)
	if err := k.save(ctx, t); err != nil {
		return
	}
	k.event(ctx, t, "checks", ActorKernel, checksSummary(&ck), map[string]any{"passed": ck.Passed, "round": round, "files": len(ck.Files)})
	k.startReview(ctx, sp, ws, t, k.reviewBrief(t, &ck, stat, diff, truncated))
}

// checksSummary 是检查结论的一句话。
func checksSummary(ck *Checks) string {
	switch {
	case ck.Skipped:
		return "调研任务，没有改动要检查"
	case ck.Error != "":
		return "检查没跑成：" + clip(ck.Error, 300)
	}
	var parts []string
	if ck.Passed {
		parts = append(parts, "通过")
	} else {
		parts = append(parts, "未通过")
	}
	if ck.Empty {
		parts = append(parts, "diff 为空")
	} else {
		parts = append(parts, fmt.Sprintf("改动 %d 个文件 +%d −%d", len(ck.Files), ck.Added, ck.Deleted))
	}
	if len(ck.OutOfScope) > 0 {
		parts = append(parts, "越出范围："+clip(strings.Join(ck.OutOfScope, "、"), 200))
	}
	if len(ck.Forbidden) > 0 {
		parts = append(parts, "碰了禁区："+clip(strings.Join(ck.Forbidden, "、"), 200))
	}
	if c := ck.Command; c != nil {
		switch {
		case c.Error != "":
			parts = append(parts, "检查命令："+c.Error)
		case c.TimedOut:
			parts = append(parts, "检查命令超时")
		default:
			parts = append(parts, fmt.Sprintf("检查命令退出码 %d", c.ExitCode))
		}
	}
	return strings.Join(parts, "；")
}

// reviewerProfile 是审查用的配置：单设了审查配置就用它，否则沿用编排对话的配置；都没有 nil。
func (k *Kernel) reviewerProfile(ctx context.Context, wsID string) *store.DevTaskProfile {
	profiles, err := k.st.ListDevTaskProfiles(ctx, wsID)
	if err != nil {
		return nil
	}
	if p := roleProfile(profiles, store.DevTaskRoleReviewer); p != nil && p.Enabled {
		return p
	}
	return roleProfile(profiles, store.DevTaskRoleOrchestrator)
}

// startReview 起一段审查对话（没有空位就排队）。调用方持 sp.mu。
func (k *Kernel) startReview(ctx context.Context, sp *space, ws *store.Workspace, t *store.DevTask, brief string) {
	if sp.reviewers >= maxReviewers {
		sp.reviewQ = append(sp.reviewQ, pendingReview{taskID: t.ID, round: t.Rounds, brief: brief})
		return
	}
	p := k.reviewerProfile(ctx, ws.ID)
	if p == nil {
		rv := Review{Round: t.Rounds, Verdict: "skipped", Summary: "没有审查配置（也没有编排对话配置），跳过审查", At: time.Now()}
		t.Review = mustJSON(rv)
		_ = k.save(ctx, t)
		k.event(ctx, t, "review", ActorKernel, rv.Summary, map[string]any{"verdict": rv.Verdict, "round": t.Rounds})
		k.maybeVerified(ctx, sp, ws, t)
		return
	}
	if t.ReviewerChatID != "" {
		// 上一段审查对话（重启前那一轮没审完的）归档：审查者与执行者永不同段，审查也每轮新开。
		old := t.ReviewerChatID
		_ = k.st.ArchiveDevChat(context.WithoutCancel(ctx), old, true)
		go k.chats.StopFor(context.Background(), old, "审查重开")
	}
	dir := t.Worktree
	if t.Kind == "research" {
		dir = ""
	}
	row, err := k.st.CreateDevChatWith(ctx, store.NewDevChat{WorkspaceID: ws.ID, Tool: p.Tool, ViaGate: p.ViaGate, Role: store.DevChatRoleReviewer,
		TaskID: t.ID, Dir: dir, ProfileID: p.ID, Title: fmt.Sprintf("审查 #%d · 第 %d 轮", t.Seq, t.Rounds), Model: p.Model, Effort: p.Effort})
	if err != nil {
		rv := Review{Round: t.Rounds, Verdict: "none", Summary: "建审查对话失败：" + err.Error(), Inferred: true, At: time.Now()}
		t.Review = mustJSON(rv)
		_ = k.save(ctx, t)
		k.event(ctx, t, "review", ActorKernel, rv.Summary, map[string]any{"verdict": rv.Verdict, "round": t.Rounds})
		k.maybeVerified(ctx, sp, ws, t)
		return
	}
	sp.reviewers++
	sp.review[t.ID] = &reviewState{}
	t.ReviewerChatID = row.ID
	if err := k.save(ctx, t); err != nil {
		return
	}
	if err := k.chats.Submit(context.WithoutCancel(ctx), ws, row, devchat.Prompt{Text: brief}); err != nil {
		k.log.Warn("给审查对话投指令失败", "task_id", t.ID, "error", err.Error())
	}
}

// releaseReviewer 腾出一个审查空位，起排队的下一段。调用方持 sp.mu。
func (k *Kernel) releaseReviewer(ctx context.Context, sp *space, ws *store.Workspace) {
	if sp.reviewers > 0 {
		sp.reviewers--
	}
	for len(sp.reviewQ) > 0 && sp.reviewers < maxReviewers {
		next := sp.reviewQ[0]
		sp.reviewQ = sp.reviewQ[1:]
		t, err := k.task(ctx, ws.ID, next.taskID)
		if err != nil || t.Status != store.DevTaskVerifying || t.Rounds != next.round {
			continue
		}
		k.startReview(ctx, sp, ws, t, next.brief)
	}
}

// finishReviewer 收掉任务当前的审查对话：归档、关进程、腾空位。调用方持 sp.mu。
func (k *Kernel) finishReviewer(ctx context.Context, sp *space, ws *store.Workspace, t *store.DevTask) {
	if t.ReviewerChatID != "" {
		id := t.ReviewerChatID
		_ = k.st.ArchiveDevChat(context.WithoutCancel(ctx), id, true)
		go k.chats.StopFor(context.Background(), id, "审查结束")
	}
	if _, ok := sp.review[t.ID]; ok {
		delete(sp.review, t.ID)
		k.releaseReviewer(ctx, sp, ws)
	}
}

// reviewerTurnDone 是审查对话一轮结束：给了结论就收掉；没给就追问一次，再没有就把末条回复当结论（none）。
func (k *Kernel) reviewerTurnDone(row store.DevChat, res devchat.TurnResult) {
	ctx := k.bg
	sp := k.lock(row.WorkspaceID)
	defer sp.mu.Unlock()
	t, err := k.task(ctx, row.WorkspaceID, row.TaskID)
	if err != nil || t.ReviewerChatID != row.ID {
		return
	}
	ws, err := k.workspace(ctx, row.WorkspaceID)
	if err != nil {
		return
	}
	if t.Status != store.DevTaskVerifying {
		k.finishReviewer(ctx, sp, ws, t)
		return
	}
	if rv := parseReview(t.Review); rv != nil && rv.Round == t.Rounds {
		k.finishReviewer(ctx, sp, ws, t)
		k.maybeVerified(ctx, sp, ws, t)
		return
	}
	rs := sp.review[t.ID]
	if rs == nil {
		rs = &reviewState{}
		sp.review[t.ID] = rs
	}
	if res.Started && res.Outcome.Status == devchat.OutcomeCompleted && !rs.asked {
		rs.asked = true
		if err := k.chats.Submit(context.WithoutCancel(ctx), ws, &row, devchat.Prompt{Text: "还没收到结论。请用 review_verdict 给出结论（verdict 为 approve 或 reject，附 findings 与 summary）。"}); err == nil {
			return
		}
	}
	summary := strings.TrimSpace(res.LastMessage)
	if summary == "" {
		summary = strings.TrimSpace(res.Outcome.Error)
	}
	if summary == "" {
		summary = "（审查者没有给出结论）"
	}
	rv := Review{Round: t.Rounds, Verdict: "none", Summary: summary, Inferred: true, At: time.Now()}
	t.Review = mustJSON(rv)
	if err := k.save(ctx, t); err != nil {
		return
	}
	k.event(ctx, t, "review", ActorKernel, "审查者没有用 review_verdict 给结论："+clip(summary, 300), map[string]any{"verdict": rv.Verdict, "round": t.Rounds, "inferred": true})
	k.finishReviewer(ctx, sp, ws, t)
	k.maybeVerified(ctx, sp, ws, t)
}

// SubmitVerdict 是 review_verdict：记下审查结论（这一轮结束后审查对话随即关闭）。
func (k *Kernel) SubmitVerdict(ctx context.Context, wsID, taskID, chatID string, rv Review) (string, error) {
	if rv.Verdict != "approve" && rv.Verdict != "reject" {
		return "", invalid("verdict 须是 approve 或 reject")
	}
	rv.Summary = strings.TrimSpace(rv.Summary)
	if rv.Summary == "" {
		return "", invalid("summary 不能为空")
	}
	if len(rv.Findings) > 100 {
		return "", invalid("findings 至多 100 条")
	}
	sp := k.lock(wsID)
	defer sp.mu.Unlock()
	t, err := k.task(ctx, wsID, taskID)
	if err != nil {
		return "", err
	}
	if t.ReviewerChatID != chatID || t.Status != store.DevTaskVerifying {
		return "", badState("任务 %s 现在不等你的审查结论", label(t))
	}
	rv.Round, rv.Inferred, rv.At = t.Rounds, false, time.Now()
	t.Review = mustJSON(rv)
	if err := k.save(ctx, t); err != nil {
		return "", err
	}
	k.event(ctx, t, "review", ActorReviewer, clip(rv.Summary, 300), map[string]any{"verdict": rv.Verdict, "round": t.Rounds, "findings": len(rv.Findings)})
	return "结论已收到，请直接结束这一轮。", nil
}

// maybeVerified 在检查与审查都完成后收口：组成 task_verified 决策包；检查不过且返修轮次已到上限时直接阻塞、
// 通知主对话。调用方持 sp.mu。
func (k *Kernel) maybeVerified(ctx context.Context, sp *space, ws *store.Workspace, t *store.DevTask) {
	if t.Status != store.DevTaskVerifying {
		return
	}
	ck, rv := parseChecks(t.Checks), parseReview(t.Review)
	if ck == nil || rv == nil || ck.Round != t.Rounds || rv.Round != t.Rounds {
		return
	}
	settings, _ := k.st.GetDevTaskSettings(ctx, ws.ID)
	if !ck.Passed && t.Rounds >= settings.MaxFixRounds {
		k.block(ctx, sp, ws, t, fmt.Sprintf("返修 %d 轮（上限 %d）后检查仍未通过：%s", t.Rounds, settings.MaxFixRounds, checksSummary(ck)), "", ActorKernel)
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "任务 %s 第 %d 轮验证完成（返修上限 %d）：\n", label(t), t.Rounds, settings.MaxFixRounds)
	fmt.Fprintf(&b, "- 检查：%s\n", checksSummary(ck))
	fmt.Fprintf(&b, "- 审查：%s — %s", rv.Verdict, clip(rv.Summary, 600))
	if len(rv.Findings) > 0 {
		fmt.Fprintf(&b, "（发现 %d 条）", len(rv.Findings))
	}
	b.WriteString("\n")
	if rep := parseReport(t.Report); rep != nil {
		fmt.Fprintf(&b, "- 执行者报告：%s\n", clip(rep.Summary, 600))
	}
	switch {
	case !ck.Passed:
		b.WriteString("检查未通过，不能 task_accept：用 task_request_fix（附反馈）返修，或 task_block。")
	case rv.Verdict != "approve":
		b.WriteString("检查通过、审查没有给 approve：可以 task_request_fix 返修，或给出理由 task_accept，或 task_block。")
	default:
		b.WriteString("先 task_get 看详情，再 task_accept（附提交说明）/ task_request_fix（附反馈）/ task_block。")
	}
	k.decide(ctx, sp, ws, t, DecisionVerified, b.String())
}
