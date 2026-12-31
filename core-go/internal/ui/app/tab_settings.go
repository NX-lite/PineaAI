package app

import (
	"context"
	"fmt"
	"image"
	"strings"
	"time"

	"pinea-core/internal/ui/gfx"
)

var settingsSubtabs = []struct {
	id    string
	label string
}{
	{"accounts", "账号"},
	{"agent", "Agent"},
	{"voice", "语音"},
	{"network", "网络"},
	{"system", "系统"},
}

var asrProviderOrder = []string{"sensevoice_npu", "openai"}
var ttsProviderOrder = []string{"melotts_npu", "openbmb_voxcpm", "openai"}

func (a *App) renderSettingsTab(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	sub := a.settingsSubtab
	a.mu.Unlock()

	y0 := gfx.ContentY + 6
	sw := (gfx.ScreenW - 20 - (len(settingsSubtabs)-1)*6) / len(settingsSubtabs)
	x := 10
	for _, st := range settingsSubtabs {
		r := image.Rect(x, y0, x+sw, y0+36)
		fill, bdr := gfx.BGSurface, gfx.BorderSubtle
		if st.id == sub {
			fill, bdr = gfx.AccentTealDark, gfx.AccentTeal
		}
		gfx.DrawButton(img, a.fc, r, st.label, fill, gfx.TextPrimary, &bdr, gfx.FontSM, 7)
		*hits = append(*hits, gfx.HitRegion{Rect: r, Action: "settings_subtab", Arg: st.id})
		x += sw + 6
	}

	body := image.Rect(10, y0+42, gfx.ScreenW-10, gfx.ScreenH-gfx.BottomBarH-6)
	gfx.FillRoundedRect(img, body, 10, gfx.BGInput, &gfx.BorderSubtle, 1)

	switch sub {
	case "accounts":
		a.renderSettingsAccounts(img, body, hits)
	case "agent":
		a.renderSettingsAgent(img, body, hits)
	case "voice":
		a.renderSettingsVoice(img, body, hits)
	case "network":
		a.renderSettingsNetwork(img, body, hits)
	case "system":
		a.renderSettingsSystem(img, body, hits)
	}
}

func (a *App) renderSettingsAccounts(img *image.RGBA, body image.Rectangle, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	accs := append([]AccountItem(nil), a.accounts...)
	page := a.accPage
	a.mu.Unlock()

	const perPage = 4
	totalPages := (len(accs) + perPage - 1) / perPage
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
	a.accPage = page
	a.mu.Unlock()

	y := body.Min.Y + 8
	addBtn := image.Rect(body.Min.X+10, y, body.Min.X+198, y+36)
	gfx.DrawButton(img, a.fc, addBtn, "+ 扫码/添加账号", gfx.AccentTealDark, gfx.White, &gfx.AccentTeal, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: addBtn, Action: "open_brand_grid"})

	statusR := image.Rect(body.Min.X+206, y, body.Max.X-164, y+36)
	if len(accs) <= perPage {
		statusR = image.Rect(body.Min.X+206, y, body.Max.X-10, y+36)
	}
	a.fc.DrawSingleLineClipped(img, statusR, fmt.Sprintf("已配置 %d 个账号 (%d/%d页)", len(accs), page+1, totalPages), gfx.FontSM, gfx.TextSecondary, gfx.AlignLeft)

	if len(accs) > perPage {
		prevR := image.Rect(body.Max.X-156, y, body.Max.X-86, y+36)
		nextR := image.Rect(body.Max.X-80, y, body.Max.X-10, y+36)
		gfx.DrawButton(img, a.fc, prevR, "上页", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 7)
		gfx.DrawButton(img, a.fc, nextR, "下页", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 7)
		*hits = append(*hits,
			gfx.HitRegion{Rect: prevR, Action: "acc_prev_page"},
			gfx.HitRegion{Rect: nextR, Action: "acc_next_page"},
		)
	}

	y += 44
	start := page * perPage
	for i := start; i < len(accs) && i < start+perPage && y+48 <= body.Max.Y; i++ {
		acc := accs[i]
		row := image.Rect(body.Min.X+10, y, body.Max.X-148, y+46)
		fill, bdr := gfx.BGSurface, gfx.BorderSubtle
		if acc.Active {
			fill, bdr = gfx.AccentTealDark, gfx.AccentTeal
		}
		lbl := fmt.Sprintf("%s (%s) · %s", acc.Name, acc.Provider, firstNonEmpty(acc.Model, "默认模型"))
		gfx.DrawButton(img, a.fc, row, lbl, fill, gfx.TextPrimary, &bdr, gfx.FontSM, 8)
		*hits = append(*hits, gfx.HitRegion{Rect: row, Action: "activate_account", Arg: acc.ID})

		editR := image.Rect(body.Max.X-140, y, body.Max.X-10, y+46)
		gfx.DrawButton(img, a.fc, editR, "配置/模型", gfx.BGElevated, gfx.AccentCyan, &gfx.BorderSubtle, gfx.FontSM, 8)
		*hits = append(*hits, gfx.HitRegion{Rect: editR, Action: "open_account_edit", Arg: acc.ID})
		y += 54
	}
}

func (a *App) renderSettingsAgent(img *image.RGBA, body image.Rectangle, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	cfg := a.agentConfig
	skillsN := len(a.skillsList)
	toolsN := len(a.toolsList)
	a.mu.Unlock()

	confirmHigh := true
	autoApprove := true
	instr := ""
	if cfg != nil {
		if b, ok := cfg["confirm_high_risk"].(bool); ok {
			confirmHigh = b
		}
		if b, ok := cfg["auto_approve_safe"].(bool); ok {
			autoApprove = b
		}
		instr = firstNonEmpty(asStr(cfg["system_prompt"]), asStr(cfg["system_instructions"]))
	}

	y := body.Min.Y + 10
	b1 := image.Rect(body.Min.X+12, y, body.Min.X+292, y+42)
	b1Lbl := "高危确认: 开"
	b1Col := gfx.AccentTealDark
	if !confirmHigh {
		b1Lbl = "高危确认: 关"
		b1Col = gfx.DangerDark
	}
	gfx.DrawButton(img, a.fc, b1, b1Lbl, b1Col, gfx.White, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: b1, Action: "toggle_agent_confirm"})

	b2 := image.Rect(body.Min.X+306, y, body.Max.X-12, y+42)
	b2Lbl := "只读自动放行: 关"
	b2Col := gfx.BGSurface
	if autoApprove {
		b2Lbl = "只读自动放行: 开"
		b2Col = gfx.AccentBlue
	}
	gfx.DrawButton(img, a.fc, b2, b2Lbl, b2Col, gfx.White, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: b2, Action: "toggle_agent_auto"})

	y += 50
	infoCard := image.Rect(body.Min.X+12, y, body.Max.X-12, y+68)
	gfx.FillRoundedRect(img, infoCard, 8, gfx.BGSurface, &gfx.BorderSubtle, 1)
	a.fc.DrawSingleLineClipped(img, image.Rect(infoCard.Min.X+10, infoCard.Min.Y+6, infoCard.Max.X-10, infoCard.Min.Y+34),
		fmt.Sprintf("预载入 MCP 工具: %d 项  |  内置 Skills: %d 项", toolsN, skillsN), gfx.FontSM, gfx.AccentCyan, gfx.AlignLeft)
	a.fc.DrawSingleLineClipped(img, image.Rect(infoCard.Min.X+10, infoCard.Min.Y+36, infoCard.Max.X-10, infoCard.Max.Y-6),
		"运行时: Go pinea-gateway + Rust pinea-freehand (ACP)", gfx.FontXS, gfx.TextSecondary, gfx.AlignLeft)

	y += 76
	instrBox := image.Rect(body.Min.X+12, y, body.Max.X-12, body.Max.Y-54)
	gfx.FillRoundedRect(img, instrBox, 8, gfx.BGSurface, &gfx.BorderSubtle, 1)
	a.fc.DrawSingleLineClipped(img, image.Rect(instrBox.Min.X+10, instrBox.Min.Y+6, instrBox.Max.X-10, instrBox.Min.Y+28),
		"系统指令 (System Instructions):", gfx.FontXS, gfx.TextSecondary, gfx.AlignLeft)
	preview := firstNonEmpty(instr, "(未设置自定义指令，使用默认松果 KVM 提示词)")
	instrTextR := image.Rect(instrBox.Min.X+10, instrBox.Min.Y+32, instrBox.Max.X-10, instrBox.Max.Y-6)
	a.fc.DrawWrappedText(img, instrTextR, preview, gfx.FontSM, gfx.TextPrimary, 4, 0)

	editBtn := image.Rect(body.Min.X+12, body.Max.Y-46, body.Min.X+230, body.Max.Y-6)
	gfx.DrawButton(img, a.fc, editBtn, "编辑系统指令", gfx.AccentBlue, gfx.White, &gfx.AccentBlue, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: editBtn, Action: "edit_agent_instr"})
}

func (a *App) renderSettingsVoice(img *image.RGBA, body image.Rectangle, hits *[]gfx.HitRegion) {
	vst := a.voice.Status()
	y := body.Min.Y + 10
	asrBtn := image.Rect(body.Min.X+12, y, body.Min.X+292, y+42)
	ttsBtn := image.Rect(body.Min.X+306, y, body.Max.X-12, y+42)
	gfx.DrawButton(img, a.fc, asrBtn, "ASR: "+vst.ASRProvider, gfx.BGSurface, gfx.TextPrimary, &gfx.AccentTeal, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, ttsBtn, "TTS: "+vst.TTSProvider, gfx.BGSurface, gfx.TextPrimary, &gfx.AccentTeal, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: asrBtn, Action: "cycle_voice_asr"},
		gfx.HitRegion{Rect: ttsBtn, Action: "cycle_voice_tts"},
	)

	y += 50
	trigBtn := image.Rect(body.Min.X+12, y, body.Min.X+292, y+42)
	autoBtn := image.Rect(body.Min.X+306, y, body.Max.X-12, y+42)
	tLbl := "触发模式: 按住说话 (PTT)"
	if strings.EqualFold(vst.Trigger, "vad") {
		tLbl = "触发模式: 自动 VAD"
	}
	aLbl := "自动语音回复: 开"
	aCol := gfx.AccentTealDark
	if !vst.AutoTTSReply {
		aLbl = "自动语音回复: 关"
		aCol = gfx.BGSurface
	}
	gfx.DrawButton(img, a.fc, trigBtn, tLbl, gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, autoBtn, aLbl, aCol, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: trigBtn, Action: "toggle_vad"},
		gfx.HitRegion{Rect: autoBtn, Action: "toggle_auto_tts"},
	)

	y += 50
	volDown := image.Rect(body.Min.X+12, y, body.Min.X+96, y+42)
	volBox := image.Rect(body.Min.X+102, y, body.Min.X+226, y+42)
	volUp := image.Rect(body.Min.X+232, y, body.Min.X+316, y+42)
	testASR := image.Rect(body.Min.X+326, y, body.Min.X+462, y+42)
	testTTS := image.Rect(body.Min.X+470, y, body.Max.X-12, y+42)
	gfx.DrawButton(img, a.fc, volDown, "音量-", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	gfx.FillRoundedRect(img, volBox, 8, gfx.BGSurface, &gfx.BorderSubtle, 1)
	a.fc.DrawSingleLineClipped(img, volBox.Inset(4), fmt.Sprintf("音量 %d%%", int(vst.Volume*100+0.5)), gfx.FontSM, gfx.AccentCyan, gfx.AlignCenter)
	gfx.DrawButton(img, a.fc, volUp, "音量+", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, testASR, "ASR自检", gfx.AccentBlue, gfx.White, &gfx.AccentBlue, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, testTTS, "TTS测试", gfx.AccentTealDark, gfx.White, &gfx.AccentTeal, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: volDown, Action: "voice_vol_down"},
		gfx.HitRegion{Rect: volUp, Action: "voice_vol_up"},
		gfx.HitRegion{Rect: testASR, Action: "voice_test_asr"},
		gfx.HitRegion{Rect: testTTS, Action: "voice_test_tts"},
	)

	y += 52
	infoBox := image.Rect(body.Min.X+12, y, body.Max.X-12, body.Max.Y-10)
	gfx.FillRoundedRect(img, infoBox, 8, gfx.BGSurface, &gfx.BorderSubtle, 1)
	npuText := "NPU 按需: 空闲 (常驻 Python = 0 MiB)"
	if vst.NPUActive {
		npuText = "NPU 按需: 活跃 (空闲 60s 自动卸载)"
	}
	statusStr := fmt.Sprintf("%s  |  状态: %s", npuText, firstNonEmpty(vst.StateText, "空闲"))
	a.fc.DrawSingleLineClipped(img, image.Rect(infoBox.Min.X+10, infoBox.Min.Y+8, infoBox.Max.X-10, infoBox.Min.Y+32), statusStr, gfx.FontSM, gfx.AccentCyan, gfx.AlignLeft)
	msgR := image.Rect(infoBox.Min.X+10, infoBox.Min.Y+36, infoBox.Max.X-10, infoBox.Max.Y-8)
	if vst.LastError != "" {
		a.fc.DrawWrappedText(img, msgR, "最近错误: "+vst.LastError, gfx.FontXS, gfx.DangerRed, 4, 0)
	} else if vst.LastTranscript != "" {
		a.fc.DrawWrappedText(img, msgR, "最近识别: "+vst.LastTranscript, gfx.FontXS, gfx.TextPrimary, 4, 0)
	} else {
		a.fc.DrawWrappedText(img, msgR, "提示: 可点击「ASR自检」或「TTS测试」验证本机麦克风、NPU 与播报链路。", gfx.FontXS, gfx.TextSecondary, 4, 0)
	}
}

func (a *App) renderSettingsNetwork(img *image.RGBA, body image.Rectangle, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	nw := a.networkInfo
	lanMCP := a.lanMCPEnabled
	ctrlMode := a.controlMode
	reqs := append([]ControlRequestItem(nil), a.controlReqs...)
	proxyOn := false
	if a.proxyConfig != nil {
		if b, ok := a.proxyConfig["enabled"].(bool); ok {
			proxyOn = b
		}
	}
	a.mu.Unlock()

	ip := "192.0.2.10"
	if nw != nil {
		if s := firstNonEmpty(asStr(nw["ip"]), asStr(nw["usb_ip"]), asStr(nw["wifi_ip"])); s != "" {
			ip = s
		}
	}
	webURL := "http://" + ip + ":8080"

	// Left Web Companion QR
	qrRect := image.Rect(body.Min.X+16, body.Min.Y+12, body.Min.X+182, body.Min.Y+178)
	gfx.DrawQRCode(img, qrRect, webURL)
	a.fc.DrawSingleLineClipped(img, image.Rect(body.Min.X+12, body.Min.Y+184, body.Min.X+196, body.Min.Y+208), "Web 伴侣扫码:", gfx.FontXS, gfx.TextSecondary, gfx.AlignLeft)
	a.fc.DrawWrappedText(img, image.Rect(body.Min.X+12, body.Min.Y+212, body.Min.X+196, body.Max.Y-10), webURL, gfx.FontSM, gfx.AccentCyan, 4, 0)

	// Right controls
	rx := body.Min.X + 204
	y := body.Min.Y + 12
	mcpBtn := image.Rect(rx, y, body.Max.X-12, y+40)
	mcpLbl := "LAN MCP: 关"
	mcpCol := gfx.BGSurface
	if lanMCP {
		mcpLbl = "LAN MCP: 开"
		mcpCol = gfx.AccentTealDark
	}
	gfx.DrawButton(img, a.fc, mcpBtn, mcpLbl, mcpCol, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: mcpBtn, Action: "toggle_lan_mcp"})

	y += 48
	prxBtn := image.Rect(rx, y, body.Max.X-12, y+40)
	prxLbl := "网络代理: 关"
	if proxyOn {
		prxLbl = "网络代理: 开"
	}
	gfx.DrawButton(img, a.fc, prxBtn, prxLbl, gfx.BGSurface, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: prxBtn, Action: "toggle_proxy"})

	y += 48
	ctrlBtn := image.Rect(rx, y, body.Max.X-12, y+40)
	gfx.DrawButton(img, a.fc, ctrlBtn, "控制模式: "+firstNonEmpty(ctrlMode, "local")+" (点击收回)", gfx.BGElevated, gfx.AccentAmber, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: ctrlBtn, Action: "revoke_control"})

	y += 50
	if len(reqs) > 0 {
		rq := reqs[0]
		a.fc.DrawSingleLineClipped(img, image.Rect(rx, y, body.Max.X-12, y+26), "待审批接管: "+rq.Client, gfx.FontSM, gfx.AccentAmber, gfx.AlignLeft)
		appR := image.Rect(rx, y+30, rx+184, y+70)
		rejR := image.Rect(rx+194, y+30, body.Max.X-12, y+70)
		gfx.DrawButton(img, a.fc, appR, "允许接管", gfx.AccentGreen, gfx.Black, &gfx.AccentGreen, gfx.FontSM, 8)
		gfx.DrawButton(img, a.fc, rejR, "拒绝", gfx.DangerDark, gfx.White, &gfx.DangerRed, gfx.FontSM, 8)
		*hits = append(*hits,
			gfx.HitRegion{Rect: appR, Action: "approve_control_req", Arg: rq.ID},
			gfx.HitRegion{Rect: rejR, Action: "reject_control_req", Arg: rq.ID},
		)
	}
}

func (a *App) renderSettingsSystem(img *image.RGBA, body image.Rectangle, hits *[]gfx.HitRegion) {
	totalMB, availMB, selfRSS := readMemInfoLine()
	a.mu.Lock()
	bl := a.backlightPct
	diag := a.diagInfo
	a.mu.Unlock()

	gwMB := 0.0
	if diag != nil {
		switch m := diag["memory_mb"].(type) {
		case float64:
			gwMB = m
		case map[string]any:
			if rss, ok := m["rss"].(float64); ok {
				gwMB = rss
			}
		}
	}

	y := body.Min.Y + 12
	statBox := image.Rect(body.Min.X+12, y, body.Max.X-12, y+100)
	gfx.FillRoundedRect(img, statBox, 8, gfx.BGSurface, &gfx.BorderSubtle, 1)
	a.fc.DrawSingleLineClipped(img, image.Rect(statBox.Min.X+12, statBox.Min.Y+8, statBox.Max.X-12, statBox.Min.Y+36),
		fmt.Sprintf("系统可用内存: %.1f / %.1f MiB", availMB, totalMB), gfx.FontMD, gfx.AccentGreen, gfx.AlignLeft)
	a.fc.DrawSingleLineClipped(img, image.Rect(statBox.Min.X+12, statBox.Min.Y+40, statBox.Max.X-12, statBox.Min.Y+66),
		fmt.Sprintf("pinea-ui 常驻 RSS: %.2f MiB  |  gateway: %.2f MiB", selfRSS, gwMB), gfx.FontSM, gfx.AccentCyan, gfx.AlignLeft)
	a.fc.DrawSingleLineClipped(img, image.Rect(statBox.Min.X+12, statBox.Min.Y+68, statBox.Max.X-12, statBox.Max.Y-6),
		"显示后端: "+a.disp.BackendName()+"  |  常驻 Python: 0 MiB", gfx.FontXS, gfx.TextSecondary, gfx.AlignLeft)

	y += 112
	blDown := image.Rect(body.Min.X+12, y, body.Min.X+112, y+44)
	blShow := image.Rect(body.Min.X+120, y, body.Min.X+310, y+44)
	blUp := image.Rect(body.Min.X+318, y, body.Min.X+418, y+44)
	gfx.DrawButton(img, a.fc, blDown, "亮度 -", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	gfx.FillRoundedRect(img, blShow, 8, gfx.BGSurface, &gfx.BorderSubtle, 1)
	a.fc.DrawSingleLineClipped(img, blShow.Inset(4), fmt.Sprintf("背光 %d%%", bl), gfx.FontSM, gfx.TextPrimary, gfx.AlignCenter)
	gfx.DrawButton(img, a.fc, blUp, "亮度 +", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: blDown, Action: "backlight_down"},
		gfx.HitRegion{Rect: blUp, Action: "backlight_up"},
	)

	logsBtn := image.Rect(body.Min.X+430, y, body.Max.X-12, y+44)
	gfx.DrawButton(img, a.fc, logsBtn, "查看系统日志", gfx.AccentBlue, gfx.White, &gfx.AccentBlue, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: logsBtn, Action: "open_logs"})

	y += 58
	refBtn := image.Rect(body.Min.X+12, y, body.Min.X+280, y+44)
	gfx.DrawButton(img, a.fc, refBtn, "刷新状态与账号", gfx.BGSurface, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: refBtn, Action: "refresh_all"})
}

func (a *App) dispatchSettingsHit(ctx context.Context, hit gfx.HitRegion) bool {
	switch hit.Action {
	case "settings_subtab":
		a.mu.Lock()
		a.settingsSubtab = hit.Arg
		a.dirty = true
		a.mu.Unlock()
		a.refreshSettingsAsync(ctx)
		return true
	case "acc_prev_page":
		a.mu.Lock()
		if a.accPage > 0 {
			a.accPage--
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "acc_next_page":
		a.mu.Lock()
		maxP := (len(a.accounts) + 3) / 4
		if a.accPage+1 < maxP {
			a.accPage++
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "activate_account":
		accID := hit.Arg
		if a.cli != nil && accID != "" {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, err := a.cli.ActivateAccount(c, accID)
				if err == nil {
					a.ShowToast("已切换账号")
					a.refreshAllAsync(ctx)
				}
			}()
		}
		return true
	case "toggle_agent_confirm":
		a.mu.Lock()
		cur := true
		if a.agentConfig == nil {
			a.agentConfig = map[string]any{}
		}
		if b, ok := a.agentConfig["confirm_high_risk"].(bool); ok {
			cur = b
		}
		nxt := !cur
		a.agentConfig["confirm_high_risk"] = nxt
		a.dirty = true
		a.mu.Unlock()
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				if _, err := a.cli.SetAgentConfig(c, map[string]any{"confirm_high_risk": nxt}); err != nil {
					a.ShowToast("保存失败: " + err.Error())
				}
				a.refreshSettingsAsync(ctx)
			}()
		}
		return true
	case "toggle_agent_auto":
		a.mu.Lock()
		cur := true
		if a.agentConfig == nil {
			a.agentConfig = map[string]any{}
		}
		if b, ok := a.agentConfig["auto_approve_safe"].(bool); ok {
			cur = b
		}
		nxt := !cur
		a.agentConfig["auto_approve_safe"] = nxt
		a.dirty = true
		a.mu.Unlock()
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				if _, err := a.cli.SetAgentConfig(c, map[string]any{"auto_approve_safe": nxt}); err != nil {
					a.ShowToast("保存失败: " + err.Error())
				}
				a.refreshSettingsAsync(ctx)
			}()
		}
		return true
	case "edit_agent_instr":
		a.mu.Lock()
		cur := ""
		if a.agentConfig != nil {
			cur = firstNonEmpty(asStr(a.agentConfig["system_prompt"]), asStr(a.agentConfig["system_instructions"]))
		}
		a.mu.Unlock()
		a.openLocalTextEditor("编辑系统指令", "agent_instr", "", cur)
		return true
	case "cycle_voice_asr":
		if a.voice != nil {
			cur := a.voice.Status().ASRProvider
			nxt := nextInSlice(asrProviderOrder, cur)
			a.voice.ApplyConfig(map[string]any{"asr_provider": nxt})
			if a.cli != nil {
				go func() {
					c, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					_, _ = a.cli.SetVoiceConfig(c, map[string]any{"asr_provider": nxt})
				}()
			}
			a.NotifyDirty()
		}
		return true
	case "cycle_voice_tts":
		if a.voice != nil {
			cur := a.voice.Status().TTSProvider
			nxt := nextInSlice(ttsProviderOrder, cur)
			a.voice.ApplyConfig(map[string]any{"tts_provider": nxt})
			if a.cli != nil {
				go func() {
					c, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					_, _ = a.cli.SetVoiceConfig(c, map[string]any{"tts_provider": nxt})
				}()
			}
			a.NotifyDirty()
		}
		return true
	case "toggle_auto_tts":
		if a.voice != nil {
			nxt := !a.voice.Status().AutoTTSReply
			a.voice.ApplyConfig(map[string]any{"auto_tts_reply": nxt})
			if a.cli != nil {
				go func() {
					c, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					_, _ = a.cli.SetVoiceConfig(c, map[string]any{"auto_tts_reply": nxt})
				}()
			}
			a.NotifyDirty()
		}
		return true
	case "voice_vol_down", "voice_vol_up":
		if a.voice != nil {
			v := a.voice.Status().Volume
			if hit.Action == "voice_vol_down" {
				v -= 0.1
			} else {
				v += 0.1
			}
			if v < 0.1 {
				v = 0.1
			} else if v > 1.5 {
				v = 1.5
			}
			a.voice.ApplyConfig(map[string]any{"volume": v})
			a.NotifyDirty()
		}
		return true
	case "voice_test_asr":
		if a.voice != nil {
			a.ShowToast("正在进行麦克风与 ASR 自检...")
			go func() {
				c, cancel := context.WithTimeout(ctx, 65*time.Second)
				defer cancel()
				res, err := a.voice.TestASR(c)
				if err != nil {
					a.ShowToast("ASR 自检失败: " + err.Error())
				} else {
					msg, _ := res["message"].(string)
					if msg == "" {
						msg = "麦克风与 ASR 自检正常"
					}
					a.ShowToast(msg)
				}
				a.NotifyDirty()
			}()
		}
		return true
	case "voice_test_tts", "voice_test_beep":
		if a.voice != nil {
			a.ShowToast("正在进行语音合成与播报测试...")
			go func() {
				c, cancel := context.WithTimeout(ctx, 40*time.Second)
				defer cancel()
				res, err := a.voice.TestTTS(c, "松果语音播报自检正常")
				if err != nil {
					a.ShowToast("TTS 测试失败: " + err.Error())
				} else {
					msg, _ := res["message"].(string)
					if msg == "" {
						msg = "语音播报测试正常"
					}
					a.ShowToast(msg)
				}
				a.NotifyDirty()
			}()
		}
		return true
	case "toggle_lan_mcp":
		a.mu.Lock()
		nxt := !a.lanMCPEnabled
		a.lanMCPEnabled = nxt
		a.dirty = true
		a.mu.Unlock()
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, _ = a.cli.SetLANMCP(c, nxt)
			}()
		}
		return true
	case "toggle_proxy":
		a.mu.Lock()
		cur := false
		if a.proxyConfig != nil {
			cur, _ = a.proxyConfig["enabled"].(bool)
		}
		a.mu.Unlock()
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, _ = a.cli.SetProxyConfig(c, map[string]any{"enabled": !cur})
				a.refreshSettingsAsync(ctx)
			}()
		}
		return true
	case "revoke_control":
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_ = a.cli.RevokeControl(c)
				a.ShowToast("已切回本机控制")
				a.refreshSettingsAsync(ctx)
			}()
		}
		return true
	case "approve_control_req":
		if a.cli != nil && hit.Arg != "" {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_ = a.cli.ApproveControlRequest(c, hit.Arg)
				a.refreshSettingsAsync(ctx)
			}()
		}
		return true
	case "reject_control_req":
		if a.cli != nil && hit.Arg != "" {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_ = a.cli.RejectControlRequest(c, hit.Arg)
				a.refreshSettingsAsync(ctx)
			}()
		}
		return true
	case "backlight_down", "backlight_up":
		a.mu.Lock()
		bl := a.backlightPct
		if hit.Action == "backlight_down" {
			bl -= 10
		} else {
			bl += 10
		}
		if bl < 10 {
			bl = 10
		} else if bl > a.cfg.MaxBacklightPct && a.cfg.MaxBacklightPct > 0 {
			bl = a.cfg.MaxBacklightPct
		} else if bl > 100 {
			bl = 100
		}
		a.backlightPct = bl
		a.dirty = true
		a.mu.Unlock()
		if a.disp != nil {
			_ = a.disp.SetBacklight(bl)
		}
		return true
	case "refresh_all":
		a.refreshAllAsync(ctx)
		a.refreshSettingsAsync(ctx)
		a.ShowToast("已刷新")
		return true
	default:
		return a.dispatchSettingsModalHit(ctx, hit)
	}
}

func nextInSlice(items []string, cur string) string {
	for i, it := range items {
		if it == cur {
			return items[(i+1)%len(items)]
		}
	}
	return items[0]
}
