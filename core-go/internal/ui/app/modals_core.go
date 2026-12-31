package app

import (
	"context"
	"fmt"
	"image"
	"strings"
	"time"

	"pinea-core/internal/ui/gfx"
)

const timeOutSec = time.Second

func (a *App) renderPermissionModal(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	if len(a.pendingPerms) == 0 {
		a.mu.Unlock()
		return
	}
	p := a.pendingPerms[0]
	count := len(a.pendingPerms)
	scroll := a.permScroll
	a.mu.Unlock()

	borderCol := gfx.AccentAmber
	riskLabel := "中危操作"
	riskBg := gfx.AccentAmber
	riskFg := gfx.Black
	switch strings.ToLower(p.Risk) {
	case "high", "critical":
		borderCol = gfx.DangerRed
		riskLabel = "高危需确认"
		riskBg = gfx.DangerRed
		riskFg = gfx.White
	case "low":
		borderCol = gfx.AccentCyan
		riskLabel = "普通确认"
		riskBg = gfx.AccentBlue
		riskFg = gfx.White
	}

	title := fmt.Sprintf("权限审批 (%d)", count)
	body := gfx.DrawModalFrame(img, a.fc, image.Rect(24, 34, gfx.ScreenW-24, gfx.ScreenH-30), title, borderCol, hits)

	bw := gfx.DrawBadgeMax(img, a.fc, body.Min.X, body.Min.Y+2, 130, riskLabel, riskBg, riskFg, gfx.FontXS)
	lblRect := image.Rect(body.Min.X+bw+10, body.Min.Y, body.Max.X, body.Min.Y+36)
	a.fc.DrawSingleLineClipped(img, lblRect, p.Label, gfx.FontMD, gfx.TextPrimary, gfx.AlignLeft)

	detailText := firstNonEmpty(p.Summary, p.Command, p.Tool, "请求执行敏感操作")
	isRawMCPCmd := strings.HasPrefix(p.Command, "freehand mcp call ") || strings.HasPrefix(p.Command, "mcp:")
	if p.Summary != "" && p.Command != "" && p.Command != p.Summary && !isRawMCPCmd {
		detailText = p.Summary + "\n命令: " + p.Command
	}

	detailBox := image.Rect(body.Min.X, body.Min.Y+42, body.Max.X, body.Max.Y-66)
	gfx.FillRoundedRect(img, detailBox, 8, gfx.BGInput, &gfx.BorderSubtle, 1)
	inner := detailBox.Inset(10)
	step := a.fc.LineStep(gfx.FontSM, 4)
	lh := a.fc.LineHeight(gfx.FontSM)
	visLines := 1 + max1(inner.Dy()-lh)/max1(step)
	allLines, _ := a.fc.WrapTextInfo(detailText, gfx.FontSM, inner.Dx(), 0)
	if len(allLines) > visLines && visLines > 2 {
		// Reserve bottom 36px of detail area for scroll controls
		detailBox = image.Rect(body.Min.X, body.Min.Y+42, body.Max.X, body.Max.Y-102)
		gfx.FillRoundedRect(img, detailBox, 8, gfx.BGInput, &gfx.BorderSubtle, 1)
		inner = detailBox.Inset(10)
		visLines = 1 + max1(inner.Dy()-lh)/max1(step)
		allLines, _ = a.fc.WrapTextInfo(detailText, gfx.FontSM, inner.Dx(), 0)
	}
	maxScroll := len(allLines) - visLines
	if maxScroll < 0 {
		maxScroll = 0
	}
	if scroll < 0 {
		scroll = 0
	} else if scroll > maxScroll {
		scroll = maxScroll
	}
	a.mu.Lock()
	a.permScroll = scroll
	a.mu.Unlock()

	for i := 0; i < visLines && scroll+i < len(allLines); i++ {
		ty := inner.Min.Y + i*step
		a.fc.DrawTextClipped(img, inner, inner.Min.X, ty, allLines[scroll+i], gfx.FontSM, gfx.TextPrimary)
	}

	if maxScroll > 0 {
		sy := body.Max.Y - 96
		upR := image.Rect(body.Min.X, sy, body.Min.X+90, sy+32)
		dnR := image.Rect(body.Min.X+98, sy, body.Min.X+188, sy+32)
		infoR := image.Rect(body.Min.X+196, sy, body.Max.X, sy+32)
		gfx.DrawButton(img, a.fc, upR, "▲ 上翻", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontXS, 6)
		gfx.DrawButton(img, a.fc, dnR, "▼ 下翻", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontXS, 6)
		a.fc.DrawSingleLineClipped(img, infoR, fmt.Sprintf("第 %d-%d / %d 行", scroll+1, minIntVal(len(allLines), scroll+visLines), len(allLines)), gfx.FontXS, gfx.TextSecondary, gfx.AlignRight)
		*hits = append(*hits,
			gfx.HitRegion{Rect: upR, Action: "perm_scroll_up"},
			gfx.HitRegion{Rect: dnR, Action: "perm_scroll_down"},
		)
	}

	btnY := body.Max.Y - 54
	w3 := (body.Dx() - 20) / 3
	allowOnce := image.Rect(body.Min.X, btnY, body.Min.X+w3, body.Max.Y-2)
	allowSess := image.Rect(body.Min.X+w3+10, btnY, body.Min.X+w3*2+10, body.Max.Y-2)
	denyBtn := image.Rect(body.Min.X+w3*2+20, btnY, body.Max.X, body.Max.Y-2)

	gfx.DrawButton(img, a.fc, allowOnce, "允许一次", gfx.AccentGreen, gfx.Black, &gfx.AccentGreen, gfx.FontMD, 10)
	gfx.DrawButton(img, a.fc, allowSess, "本会话允许", gfx.AccentBlue, gfx.White, &gfx.AccentBlue, gfx.FontSM, 10)
	gfx.DrawButton(img, a.fc, denyBtn, "拒绝", gfx.DangerDark, gfx.White, &gfx.DangerRed, gfx.FontMD, 10)
	*hits = append(*hits,
		gfx.HitRegion{Rect: allowOnce, Action: "perm_allow_once", Arg: p.ID},
		gfx.HitRegion{Rect: allowSess, Action: "perm_allow_session", Arg: p.ID},
		gfx.HitRegion{Rect: denyBtn, Action: "perm_deny", Arg: p.ID},
	)
}

func (a *App) renderModal(img *image.RGBA, modal string, hits *[]gfx.HitRegion) {
	switch modal {
	case "tool_detail":
		a.renderToolDetailModal(img, hits)
	case "session":
		a.renderSessionModal(img, hits)
	case "remote_screen":
		a.renderRemoteScreenModal(img, hits)
	case "account_edit":
		a.renderAccountEditModal(img, hits)
	case "model_picker":
		a.renderModelPickerModal(img, hits)
	case "brand_grid":
		a.renderBrandGridModal(img, hits)
	case "auth_session":
		a.renderAuthSessionModal(img, hits)
	case "logs":
		a.renderLogsModal(img, hits)
	case "text_input":
		a.renderTextInputModal(img, hits)
	}
}

func (a *App) renderToolDetailModal(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	it := a.selectedTool
	scroll := a.toolScroll
	a.mu.Unlock()
	if it == nil {
		return
	}
	title := "对话详情"
	if it.ToolName != "" {
		title = "工具详情: " + it.ToolName
	} else if it.Role == "user" {
		title = "我的语音/输入指令"
	} else if it.Role == "assistant" {
		title = "松果AI 回复全文"
	}
	body := gfx.DrawModalFrame(img, a.fc, image.Rect(28, 34, gfx.ScreenW-28, gfx.ScreenH-32), title, gfx.AccentCyan, hits)
	box := image.Rect(body.Min.X, body.Min.Y+2, body.Max.X, body.Max.Y-50)
	gfx.FillRoundedRect(img, box, 8, gfx.BGInput, &gfx.BorderSubtle, 1)

	inner := box.Inset(10)
	step := a.fc.LineStep(gfx.FontSM, 4)
	lh := a.fc.LineHeight(gfx.FontSM)
	visLines := 1 + max1(inner.Dy()-lh)/max1(step)
	allLines, _ := a.fc.WrapTextInfo(firstNonEmpty(it.ToolDetail, it.Text, "(无详情)"), gfx.FontSM, inner.Dx(), 0)
	maxScroll := len(allLines) - visLines
	if maxScroll < 0 {
		maxScroll = 0
	}
	if scroll < 0 {
		scroll = 0
	} else if scroll > maxScroll {
		scroll = maxScroll
	}
	a.mu.Lock()
	a.toolScroll = scroll
	a.mu.Unlock()

	for i := 0; i < visLines && scroll+i < len(allLines); i++ {
		ty := inner.Min.Y + i*step
		a.fc.DrawTextClipped(img, inner, inner.Min.X, ty, allLines[scroll+i], gfx.FontSM, gfx.TextPrimary)
	}

	upR := image.Rect(body.Min.X, body.Max.Y-42, body.Min.X+96, body.Max.Y)
	dnR := image.Rect(body.Min.X+104, body.Max.Y-42, body.Min.X+200, body.Max.Y)
	posR := image.Rect(body.Min.X+208, body.Max.Y-42, body.Max.X-130, body.Max.Y)
	okBtn := image.Rect(body.Max.X-120, body.Max.Y-42, body.Max.X, body.Max.Y)
	gfx.DrawButton(img, a.fc, upR, "▲ 上翻", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, dnR, "▼ 下翻", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	a.fc.DrawSingleLineClipped(img, posR, fmt.Sprintf("%d-%d / %d 行", minIntVal(len(allLines), scroll+1), minIntVal(len(allLines), scroll+visLines), len(allLines)), gfx.FontXS, gfx.TextSecondary, gfx.AlignCenter)
	gfx.DrawButton(img, a.fc, okBtn, "关闭", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: upR, Action: "tool_scroll_up"},
		gfx.HitRegion{Rect: dnR, Action: "tool_scroll_down"},
		gfx.HitRegion{Rect: okBtn, Action: "close_modal"},
	)
}

func (a *App) renderSessionModal(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	sessions := append([]SessionInfo(nil), a.sessions...)
	activeID := a.activeSessID
	page := a.sessionPage
	a.mu.Unlock()

	const perPage = 5
	totalPages := (len(sessions) + perPage - 1) / perPage
	if totalPages < 1 {
		totalPages = 1
	}
	if page >= totalPages {
		page = totalPages - 1
	}
	if page < 0 {
		page = 0
	}
	a.mu.Lock()
	a.sessionPage = page
	a.mu.Unlock()

	body := gfx.DrawModalFrame(img, a.fc, image.Rect(30, 34, gfx.ScreenW-30, gfx.ScreenH-32), "会话管理", gfx.AccentTeal, hits)
	newBtn := image.Rect(body.Min.X, body.Min.Y, body.Min.X+166, body.Min.Y+38)
	gfx.DrawButton(img, a.fc, newBtn, "+ 新建会话", gfx.AccentTealDark, gfx.White, &gfx.AccentTeal, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: newBtn, Action: "session_create"})

	pageLblR := image.Rect(body.Min.X+174, body.Min.Y, body.Max.X-164, body.Min.Y+38)
	a.fc.DrawSingleLineClipped(img, pageLblR, fmt.Sprintf("共 %d 个 (%d/%d页)", len(sessions), page+1, totalPages), gfx.FontXS, gfx.TextSecondary, gfx.AlignCenter)
	prevR := image.Rect(body.Max.X-158, body.Min.Y, body.Max.X-82, body.Min.Y+38)
	nextR := image.Rect(body.Max.X-76, body.Min.Y, body.Max.X, body.Min.Y+38)
	gfx.DrawButton(img, a.fc, prevR, "上页", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 7)
	gfx.DrawButton(img, a.fc, nextR, "下页", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 7)
	*hits = append(*hits,
		gfx.HitRegion{Rect: prevR, Action: "session_prev_page"},
		gfx.HitRegion{Rect: nextR, Action: "session_next_page"},
	)

	y := body.Min.Y + 46
	start := page * perPage
	for i := start; i < len(sessions) && i < start+perPage && y+42 <= body.Max.Y; i++ {
		s := sessions[i]
		row := image.Rect(body.Min.X, y, body.Max.X-78, y+40)
		fill := gfx.BGElevated
		border := gfx.BorderSubtle
		if s.ID == activeID {
			fill = gfx.AccentTealDark
			border = gfx.AccentTeal
		}
		gfx.DrawButton(img, a.fc, row, s.Title, fill, gfx.TextPrimary, &border, gfx.FontSM, 8)
		*hits = append(*hits, gfx.HitRegion{Rect: row, Action: "session_select", Arg: s.ID})

		del := image.Rect(body.Max.X-70, y, body.Max.X, y+40)
		gfx.DrawButton(img, a.fc, del, "删除", gfx.DangerDark, gfx.White, &gfx.DangerRed, gfx.FontSM, 8)
		*hits = append(*hits, gfx.HitRegion{Rect: del, Action: "session_delete", Arg: s.ID})
		y += 46
	}
}

func minIntVal(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (a *App) dispatchCoreModalHit(ctx context.Context, hit gfx.HitRegion) bool {
	switch hit.Action {
	case "perm_scroll_up":
		a.mu.Lock()
		if a.permScroll > 0 {
			a.permScroll -= 3
			if a.permScroll < 0 {
				a.permScroll = 0
			}
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "perm_scroll_down":
		a.mu.Lock()
		a.permScroll += 3
		a.dirty = true
		a.mu.Unlock()
		return true
	case "tool_scroll_up":
		a.mu.Lock()
		if a.toolScroll > 0 {
			a.toolScroll -= 4
			if a.toolScroll < 0 {
				a.toolScroll = 0
			}
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "tool_scroll_down":
		a.mu.Lock()
		a.toolScroll += 4
		a.dirty = true
		a.mu.Unlock()
		return true
	case "session_prev_page":
		a.mu.Lock()
		if a.sessionPage > 0 {
			a.sessionPage--
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "session_next_page":
		a.mu.Lock()
		maxP := (len(a.sessions) + 4) / 5
		if a.sessionPage+1 < maxP {
			a.sessionPage++
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "perm_allow_once", "perm_allow_session", "perm_deny":
		approved := hit.Action != "perm_deny"
		scope := "once"
		if hit.Action == "perm_allow_session" {
			scope = "session"
		}
		pid := hit.Arg
		a.mu.Lock()
		filtered := a.pendingPerms[:0]
		for _, p := range a.pendingPerms {
			if p.ID != pid {
				filtered = append(filtered, p)
			}
		}
		a.pendingPerms = filtered
		a.permScroll = 0
		a.dirty = true
		a.mu.Unlock()
		if a.cli != nil && pid != "" {
			go func() {
				c, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				_, err := a.cli.ResolvePermission(c, pid, approved, scope)
				if err != nil {
					a.ShowToast("审批提交失败: " + err.Error())
				}
			}()
		}
		return true
	case "session_create":
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				res, err := a.cli.CreateSession(c, "桌面会话")
				if err == nil {
					if sid := asStr(res["session_id"]); sid != "" {
						a.mu.Lock()
						a.activeSessID = sid
						a.toolSessionID = sid
						a.chatItems = nil
						a.activeModal = ""
						a.dirty = true
						a.mu.Unlock()
						a.refreshAllAsync(ctx)
					}
				}
			}()
		}
		return true
	case "session_select":
		sid := hit.Arg
		a.mu.Lock()
		a.activeSessID = sid
		a.toolSessionID = sid
		a.chatItems = nil
		a.activeModal = ""
		a.dirty = true
		a.mu.Unlock()
		a.refreshMessagesForActiveSession(ctx)
		return true
	case "session_delete":
		sid := hit.Arg
		if a.cli != nil && sid != "" {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_ = a.cli.DeleteSession(c, sid)
				a.refreshAllAsync(ctx)
			}()
		}
		return true
	}
	return false
}
