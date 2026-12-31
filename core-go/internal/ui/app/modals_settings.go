package app

import (
	"context"
	"fmt"
	"image"
	"time"

	"pinea-core/internal/ui/gfx"
)

var authBrands = []struct {
	id    string
	name  string
	badge string
}{
	{"openbmb", "OpenBMB MAP", "松果CAM"},
	{"codex", "Codex [路由]", "路由"},
	{"opencode", "OpenCode", "Go/Zen"},
	{"antigravity", "Antigravity", ""},
	{"claude_code", "Claude Code", "路由"},
	{"github_copilot", "Copilot", "设备码"},
	{"workbuddy", "WorkBuddy", "腾讯云"},
	{"codebuddy", "CodeBuddy", "腾讯云"},
	{"zcode", "ZCode", "GLM"},
	{"qoder", "Qoder", "PAT/BYOK"},
	{"hermes", "Hermes", "Ultra"},
	{"openrouter", "OpenRouter", "Router"},
}

var fallbackModels = map[string][]string{
	"openbmb":        {"MiniCPM-V-4.7-35B-A3B", "MiniCPM-V-4.7-1B", "MiniCPM-o-5.5", "MiniCPM5-15B-A2.5B"},
	"codex":          {"gpt-5.2-codex", "gpt-5.3-codex", "gpt-5.1-codex", "gpt-4.1"},
	"opencode":       {"glm-5", "kimi-k2.5", "minimax-m2.5", "claude-sonnet-4-5"},
	"antigravity":    {"gemini-2.5-flash", "gemini-2.5-pro", "claude-sonnet-4-5"},
	"claude_code":    {"claude-sonnet-4-5", "claude-opus-4-5", "claude-haiku-4-5"},
	"github_copilot": {"openai/gpt-4.1-mini", "openai/gpt-4.1", "anthropic/claude-sonnet-4"},
	"workbuddy":      {"hunyuan-turbos-latest", "deepseek-v3", "glm-4.7"},
	"codebuddy":      {"hunyuan-turbos-latest", "deepseek-v3", "glm-4.7"},
	"zcode":          {"glm-4.7", "glm-4.5", "glm-5"},
	"qoder":          {"qwen3-coder-plus", "claude-sonnet-4-5", "gpt-4.1"},
	"hermes":         {"gemini-4-hydrogen", "gemini-2.5-pro", "gpt-5.2-codex"},
	"openrouter":     {"openai/gpt-4o-mini", "openai/gpt-4.1", "anthropic/claude-sonnet-4-5"},
}

func (a *App) findAccount(id string) *AccountItem {
	for i := range a.accounts {
		if a.accounts[i].ID == id {
			cp := a.accounts[i]
			return &cp
		}
	}
	return nil
}

func (a *App) renderAccountEditModal(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	acc := a.findAccount(a.editAccountID)
	a.mu.Unlock()
	if acc == nil {
		return
	}
	body := gfx.DrawModalFrame(img, a.fc, image.Rect(34, 36, gfx.ScreenW-34, gfx.ScreenH-32), "配置账号: "+acc.Name, gfx.AccentTeal, hits)

	y := body.Min.Y + 4
	a.fc.DrawSingleLineClipped(img, image.Rect(body.Min.X, y, body.Max.X, y+28),
		fmt.Sprintf("提供商: %s  |  已登录=%v  |  密钥=%v", acc.Provider, acc.LoggedIn, acc.HasKey),
		gfx.FontSM, gfx.TextSecondary, gfx.AlignLeft)
	y += 34

	modelBtn := image.Rect(body.Min.X, y, body.Max.X, y+44)
	gfx.DrawButton(img, a.fc, modelBtn, "选择模型: "+firstNonEmpty(acc.Model, "(未设置)"), gfx.BGElevated, gfx.AccentCyan, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: modelBtn, Action: "open_model_picker", Arg: acc.ID})

	y += 52
	urlBtn := image.Rect(body.Min.X, y, body.Max.X, y+44)
	gfx.DrawButton(img, a.fc, urlBtn, "Base URL: "+firstNonEmpty(acc.BaseURL, "(默认)"), gfx.BGSurface, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: urlBtn, Action: "edit_acc_url", Arg: acc.ID})

	y += 52
	keyBtn := image.Rect(body.Min.X, y, body.Max.X, y+44)
	gfx.DrawButton(img, a.fc, keyBtn, "设置 API Key", gfx.BGSurface, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: keyBtn, Action: "edit_acc_key", Arg: acc.ID})

	y += 58
	actBtn := image.Rect(body.Min.X, y, body.Min.X+260, y+44)
	delBtn := image.Rect(body.Min.X+274, y, body.Max.X, y+44)
	gfx.DrawButton(img, a.fc, actBtn, "设为当前使用账号", gfx.AccentTealDark, gfx.White, &gfx.AccentTeal, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, delBtn, "删除此账号", gfx.DangerDark, gfx.White, &gfx.DangerRed, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: actBtn, Action: "activate_account", Arg: acc.ID},
		gfx.HitRegion{Rect: delBtn, Action: "delete_account", Arg: acc.ID},
	)
}

func (a *App) renderModelPickerModal(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	acc := a.findAccount(a.pickerAccountID)
	page := a.modelPage
	a.mu.Unlock()
	if acc == nil {
		return
	}
	body := gfx.DrawModalFrame(img, a.fc, image.Rect(34, 36, gfx.ScreenW-34, gfx.ScreenH-32), "选择模型 ("+acc.Provider+")", gfx.AccentBlue, hits)

	models := fallbackModels[acc.Provider]
	if len(models) == 0 {
		models = []string{"gpt-4o-mini", "gpt-4.1", "claude-sonnet-4-5", "gemini-2.5-flash"}
	}
	const perPage = 4
	totalPages := (len(models) + perPage - 1) / perPage
	if page >= totalPages {
		page = totalPages - 1
	}
	if page < 0 {
		page = 0
	}
	a.mu.Lock()
	a.modelPage = page
	a.mu.Unlock()

	y := body.Min.Y + 4
	start := page * perPage
	for i := start; i < len(models) && i < start+perPage; i++ {
		m := models[i]
		r := image.Rect(body.Min.X, y, body.Max.X, y+42)
		fill, bdr := gfx.BGElevated, gfx.BorderSubtle
		if m == acc.Model {
			fill, bdr = gfx.AccentTealDark, gfx.AccentTeal
		}
		gfx.DrawButton(img, a.fc, r, m, fill, gfx.TextPrimary, &bdr, gfx.FontSM, 8)
		*hits = append(*hits, gfx.HitRegion{Rect: r, Action: "pick_model", Arg: m})
		y += 48
	}
	if totalPages > 1 {
		navY := body.Max.Y - 94
		prevR := image.Rect(body.Min.X, navY, body.Min.X+130, navY+38)
		nextR := image.Rect(body.Max.X-130, navY, body.Max.X, navY+38)
		gfx.DrawButton(img, a.fc, prevR, "上一页", gfx.BGSurface, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
		gfx.DrawButton(img, a.fc, nextR, "下一页", gfx.BGSurface, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
		a.fc.DrawSingleLineClipped(img, image.Rect(body.Min.X+140, navY, body.Max.X-140, navY+38), fmt.Sprintf("%d/%d", page+1, totalPages), gfx.FontSM, gfx.TextSecondary, gfx.AlignCenter)
		*hits = append(*hits,
			gfx.HitRegion{Rect: prevR, Action: "model_prev_page"},
			gfx.HitRegion{Rect: nextR, Action: "model_next_page"},
		)
	}
	custBtn := image.Rect(body.Min.X, body.Max.Y-44, body.Max.X, body.Max.Y)
	gfx.DrawButton(img, a.fc, custBtn, "手动输入模型名称", gfx.BGSurface, gfx.AccentCyan, &gfx.AccentBlue, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: custBtn, Action: "edit_acc_model_custom", Arg: acc.ID})
}

func (a *App) renderBrandGridModal(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	page := a.brandPage
	a.mu.Unlock()

	perPage := 8
	start := page * perPage
	if start >= len(authBrands) {
		start = 0
		page = 0
	}
	body := gfx.DrawModalFrame(img, a.fc, image.Rect(26, 32, gfx.ScreenW-26, gfx.ScreenH-28), "选择提供商扫码/登录", gfx.AccentTeal, hits)

	cw := (body.Dx() - 10) / 2
	ch := 50
	for i := 0; i < perPage && start+i < len(authBrands); i++ {
		b := authBrands[start+i]
		rIdx := i / 2
		cIdx := i % 2
		bx0 := body.Min.X + cIdx*(cw+10)
		by0 := body.Min.Y + 4 + rIdx*(ch+8)
		r := image.Rect(bx0, by0, bx0+cw, by0+ch)
		lbl := b.name
		if b.badge != "" {
			lbl += " · " + b.badge
		}
		gfx.DrawButton(img, a.fc, r, lbl, gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
		*hits = append(*hits, gfx.HitRegion{Rect: r, Action: "start_auth_brand", Arg: b.id})
	}

	navY := body.Max.Y - 42
	prevR := image.Rect(body.Min.X, navY, body.Min.X+180, body.Max.Y)
	nextR := image.Rect(body.Max.X-180, navY, body.Max.X, body.Max.Y)
	gfx.DrawButton(img, a.fc, prevR, "上一页", gfx.BGSurface, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, nextR, "下一页", gfx.BGSurface, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: prevR, Action: "brand_prev"},
		gfx.HitRegion{Rect: nextR, Action: "brand_next"},
	)
}

func (a *App) renderAuthSessionModal(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	prov := a.authProvider
	sess := a.authSession
	a.mu.Unlock()

	body := gfx.DrawModalFrame(img, a.fc, image.Rect(26, 32, gfx.ScreenW-26, gfx.ScreenH-28), "登录验证: "+prov, gfx.AccentBlue, hits)

	verifyURL := firstNonEmpty(asStr(sess["verification_uri_complete"]), asStr(sess["auth_url"]), asStr(sess["verification_uri"]), asStr(sess["url"]))
	userCode := firstNonEmpty(asStr(sess["user_code"]), asStr(sess["code"]))
	status := ""
	switch stVal := sess["status"].(type) {
	case string:
		status = stVal
	case map[string]any:
		status = firstNonEmpty(asStr(stVal["state"]), asStr(stVal["status"]))
	}
	status = firstNonEmpty(status, asStr(sess["state"]), "pending")
	accLabel := asStr(sess["account"])
	errMsg := asStr(sess["error"])

	rx := body.Min.X + 12
	if verifyURL != "" {
		qrRect := image.Rect(body.Min.X+6, body.Min.Y+8, body.Min.X+206, body.Min.Y+208)
		gfx.DrawQRCode(img, qrRect, verifyURL)
		rx = body.Min.X + 220
	}
	textRect := image.Rect(rx, body.Min.Y+8, body.Max.X-8, body.Max.Y-52)
	a.fc.DrawSingleLineClipped(img, image.Rect(textRect.Min.X, textRect.Min.Y, textRect.Max.X, textRect.Min.Y+28), "状态: "+status, gfx.FontMD, gfx.AccentCyan, gfx.AlignLeft)
	msgY := textRect.Min.Y + 34
	if accLabel != "" {
		a.fc.DrawSingleLineClipped(img, image.Rect(textRect.Min.X, msgY, textRect.Max.X, msgY+28), "绑定账号: "+accLabel, gfx.FontSM, gfx.AccentGreen, gfx.AlignLeft)
		msgY += 34
	} else if userCode != "" {
		a.fc.DrawSingleLineClipped(img, image.Rect(textRect.Min.X, msgY, textRect.Max.X, msgY+32), "配对码: "+userCode, gfx.FontLG, gfx.AccentAmber, gfx.AlignLeft)
		msgY += 38
	}
	msgBox := image.Rect(textRect.Min.X, msgY, textRect.Max.X, textRect.Max.Y)
	if errMsg != "" {
		a.fc.DrawWrappedText(img, msgBox, errMsg, gfx.FontSM, gfx.DangerRed, 4, 0)
	} else {
		msg := "手机或电脑扫码完成授权后点击刷新状态，或输入验证码/Claim码。"
		if status == "bound" {
			msg = "当前设备已绑定 OpenBMB MAP 账号，可输入新 Claim 码重新绑定。"
		}
		a.fc.DrawWrappedText(img, msgBox, msg, gfx.FontSM, gfx.TextSecondary, 4, 0)
	}

	btnY := body.Max.Y - 44
	pollBtn := image.Rect(body.Min.X, btnY, body.Min.X+160, body.Max.Y)
	codeBtn := image.Rect(body.Min.X+172, btnY, body.Min.X+356, body.Max.Y)
	cancBtn := image.Rect(body.Min.X+368, btnY, body.Max.X, body.Max.Y)
	gfx.DrawButton(img, a.fc, pollBtn, "刷新状态", gfx.AccentTealDark, gfx.White, &gfx.AccentTeal, gfx.FontSM, 8)
	if prov == "openbmb" {
		gfx.DrawButton(img, a.fc, codeBtn, "输入 Claim 码", gfx.AccentBlue, gfx.White, &gfx.AccentBlue, gfx.FontSM, 8)
		*hits = append(*hits, gfx.HitRegion{Rect: codeBtn, Action: "enter_map_claim"})
	} else {
		gfx.DrawButton(img, a.fc, codeBtn, "输入授权码", gfx.AccentBlue, gfx.White, &gfx.AccentBlue, gfx.FontSM, 8)
		*hits = append(*hits, gfx.HitRegion{Rect: codeBtn, Action: "enter_auth_code"})
	}
	gfx.DrawButton(img, a.fc, cancBtn, "取消", gfx.DangerDark, gfx.White, &gfx.DangerRed, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: pollBtn, Action: "poll_auth_status"},
		gfx.HitRegion{Rect: cancBtn, Action: "cancel_auth"},
	)
}

func (a *App) renderLogsModal(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	rawLines := append([]string(nil), a.logLines...)
	scroll := a.sysLogsScroll
	a.mu.Unlock()

	body := gfx.DrawModalFrame(img, a.fc, image.Rect(18, 24, gfx.ScreenW-18, gfx.ScreenH-22), "系统运行日志", gfx.AccentCyan, hits)
	box := image.Rect(body.Min.X, body.Min.Y, body.Max.X, body.Max.Y-48)
	gfx.FillRoundedRect(img, box, 8, gfx.BGInput, &gfx.BorderSubtle, 1)

	inner := box.Inset(8)
	step := a.fc.LineStep(gfx.FontXS, 4)
	lh := a.fc.LineHeight(gfx.FontXS)
	visLines := 1 + max1(inner.Dy()-lh)/max1(step)
	var wrapped []string
	for _, rl := range rawLines {
		wl, _ := a.fc.WrapTextInfo(rl, gfx.FontXS, inner.Dx(), 0)
		if len(wl) == 0 {
			wrapped = append(wrapped, "")
		} else {
			wrapped = append(wrapped, wl...)
		}
	}
	maxScroll := len(wrapped) - visLines
	if maxScroll < 0 {
		maxScroll = 0
	}
	if scroll < 0 {
		scroll = 0
	} else if scroll > maxScroll {
		scroll = maxScroll
	}
	a.mu.Lock()
	a.sysLogsScroll = scroll
	a.mu.Unlock()

	for i := 0; i < visLines && scroll+i < len(wrapped); i++ {
		ty := inner.Min.Y + i*step
		a.fc.DrawTextClipped(img, inner, inner.Min.X, ty, wrapped[scroll+i], gfx.FontXS, gfx.TextPrimary)
	}

	by := body.Max.Y - 42
	upR := image.Rect(body.Min.X, by, body.Min.X+80, body.Max.Y)
	dnR := image.Rect(body.Min.X+86, by, body.Min.X+166, body.Max.Y)
	tailR := image.Rect(body.Min.X+174, by, body.Min.X+246, body.Max.Y)
	refR := image.Rect(body.Min.X+254, by, body.Min.X+356, body.Max.Y)
	posR := image.Rect(body.Min.X+362, by, body.Max.X-104, body.Max.Y)
	clsR := image.Rect(body.Max.X-98, by, body.Max.X, body.Max.Y)
	gfx.DrawButton(img, a.fc, upR, "▲", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, dnR, "▼", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, tailR, "最新", gfx.BGSurface, gfx.AccentCyan, &gfx.BorderSubtle, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, refR, "刷新日志", gfx.AccentBlue, gfx.White, &gfx.AccentBlue, gfx.FontSM, 8)
	a.fc.DrawSingleLineClipped(img, posR, fmt.Sprintf("%d/%d", minIntVal(len(wrapped), scroll+visLines), len(wrapped)), gfx.FontXS, gfx.TextSecondary, gfx.AlignCenter)
	gfx.DrawButton(img, a.fc, clsR, "关闭", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: upR, Action: "logs_scroll_up"},
		gfx.HitRegion{Rect: dnR, Action: "logs_scroll_down"},
		gfx.HitRegion{Rect: tailR, Action: "logs_scroll_bottom"},
		gfx.HitRegion{Rect: refR, Action: "open_logs"},
		gfx.HitRegion{Rect: clsR, Action: "close_modal"},
	)
}

func (a *App) dispatchSettingsModalHit(ctx context.Context, hit gfx.HitRegion) bool {
	switch hit.Action {
	case "open_account_edit":
		a.mu.Lock()
		a.editAccountID = hit.Arg
		a.activeModal = "account_edit"
		a.dirty = true
		a.mu.Unlock()
		return true
	case "open_model_picker":
		a.mu.Lock()
		a.pickerAccountID = hit.Arg
		a.modelPage = 0
		a.activeModal = "model_picker"
		a.dirty = true
		a.mu.Unlock()
		return true
	case "model_prev_page":
		a.mu.Lock()
		if a.modelPage > 0 {
			a.modelPage--
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "model_next_page":
		a.mu.Lock()
		a.modelPage++
		a.dirty = true
		a.mu.Unlock()
		return true
	case "pick_model":
		a.mu.Lock()
		accID := a.pickerAccountID
		a.activeModal = "account_edit"
		a.dirty = true
		a.mu.Unlock()
		if a.cli != nil && accID != "" {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, _ = a.cli.UpdateAccountModel(c, accID, hit.Arg, "")
				a.refreshSettingsAsync(ctx)
			}()
		}
		return true
	case "edit_acc_model_custom":
		a.mu.Lock()
		a.editAccountID = hit.Arg
		acc := a.findAccount(hit.Arg)
		cur := ""
		if acc != nil {
			cur = acc.Model
		}
		a.mu.Unlock()
		a.openLocalTextEditor("输入自定义模型名", "acc_model", "account_edit", cur)
		return true
	case "edit_acc_url":
		a.mu.Lock()
		a.editAccountID = hit.Arg
		acc := a.findAccount(hit.Arg)
		cur := ""
		if acc != nil {
			cur = acc.BaseURL
		}
		a.mu.Unlock()
		a.openLocalTextEditor("编辑 Base URL", "acc_url", "account_edit", cur)
		return true
	case "edit_acc_key":
		a.mu.Lock()
		a.editAccountID = hit.Arg
		a.mu.Unlock()
		a.openLocalTextEditor("输入 API Key", "acc_key", "account_edit", "")
		return true
	case "delete_account":
		accID := hit.Arg
		a.mu.Lock()
		a.activeModal = ""
		a.dirty = true
		a.mu.Unlock()
		if a.cli != nil && accID != "" {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_ = a.cli.DeleteAccount(c, accID)
				a.refreshSettingsAsync(ctx)
			}()
		}
		return true
	case "open_brand_grid":
		a.mu.Lock()
		a.brandPage = 0
		a.activeModal = "brand_grid"
		a.dirty = true
		a.mu.Unlock()
		return true
	case "brand_prev":
		a.mu.Lock()
		if a.brandPage > 0 {
			a.brandPage--
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "brand_next":
		a.mu.Lock()
		if (a.brandPage+1)*8 < len(authBrands) {
			a.brandPage++
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "start_auth_brand":
		prov := hit.Arg
		a.mu.Lock()
		a.authProvider = prov
		a.authSession = map[string]any{"status": "starting"}
		a.activeModal = "auth_session"
		a.dirty = true
		a.mu.Unlock()
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 6*time.Second)
				defer cancel()
				var res map[string]any
				var err error
				if prov == "openbmb" {
					res, err = a.cli.GetMAPBinding(c)
				} else {
					res, err = a.cli.StartAuth(c, prov)
				}
				a.mu.Lock()
				if err != nil {
					a.authSession = map[string]any{"status": "error", "error": err.Error()}
				} else if res != nil {
					if sess, ok := res["session"].(map[string]any); ok {
						a.authSession = sess
					} else if stMap, ok := res["status"].(map[string]any); ok {
						a.authSession = stMap
					} else {
						a.authSession = res
					}
				}
				a.dirty = true
				a.mu.Unlock()
				a.NotifyDirty()
			}()
		}
		return true
	case "poll_auth_status":
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				st, err := a.cli.AuthStatus(c)
				a.mu.Lock()
				if err == nil && st != nil {
					if sess, ok := st["session"].(map[string]any); ok {
						a.authSession = sess
					} else {
						a.authSession = st
					}
				}
				a.dirty = true
				a.mu.Unlock()
				a.refreshSettingsAsync(ctx)
			}()
		}
		return true
	case "enter_auth_code":
		a.openLocalTextEditor("输入授权验证码", "auth_code", "auth_session", "")
		return true
	case "enter_map_claim":
		a.openLocalTextEditor("输入 MAP Claim 绑定码", "map_claim", "auth_session", "")
		return true
	case "cancel_auth":
		a.mu.Lock()
		a.activeModal = ""
		a.dirty = true
		a.mu.Unlock()
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_ = a.cli.CancelAuth(c)
			}()
		}
		return true
	case "open_logs":
		a.mu.Lock()
		a.logLines = fetchJournalLogs()
		a.sysLogsScroll = 1 << 20
		a.activeModal = "logs"
		a.dirty = true
		a.mu.Unlock()
		return true
	case "logs_scroll_up":
		a.mu.Lock()
		if a.sysLogsScroll > 0 {
			a.sysLogsScroll -= 4
			if a.sysLogsScroll < 0 {
				a.sysLogsScroll = 0
			}
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "logs_scroll_down":
		a.mu.Lock()
		a.sysLogsScroll += 4
		a.dirty = true
		a.mu.Unlock()
		return true
	case "logs_scroll_bottom":
		a.mu.Lock()
		a.sysLogsScroll = 1 << 20
		a.dirty = true
		a.mu.Unlock()
		return true
	}
	return false
}
