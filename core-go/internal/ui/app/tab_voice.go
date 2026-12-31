package app

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"strings"

	"pinea-core/internal/ui/gfx"
	"pinea-core/internal/voice"
)

func (a *App) voiceChatListRect() image.Rectangle {
	subY := gfx.ContentY + 6
	return image.Rect(10, subY+40, gfx.ScreenW-10, gfx.ScreenH-gfx.BottomBarH-56)
}

func (a *App) renderVoiceTab(img *image.RGBA, hits *[]gfx.HitRegion) {
	var vst voice.Status
	if a.voice != nil {
		vst = a.voice.Status()
	}

	a.mu.Lock()
	sessID := a.activeSessID
	sessTitle := sessID
	for _, s := range a.sessions {
		if s.ID == sessID {
			sessTitle = s.Title
			break
		}
	}
	if sessTitle == "" {
		sessTitle = "默认会话"
	}
	items := append([]ChatItem(nil), a.chatItems...)
	scrollPx := a.chatScrollPx
	runState := a.runState
	activeRun := a.activeRunID
	if a.pttHeld && (!vst.IsListening || (vst.StateText != "" && vst.StateText != "录音中")) {
		a.pttHeld = false
	}
	pttHeld := a.pttHeld
	vadOn := strings.EqualFold(vst.Trigger, "vad")
	muted := vst.Muted
	a.mu.Unlock()

	// Top session sub-bar
	subY := gfx.ContentY + 6
	sessBtn := image.Rect(10, subY, 248, subY+34)
	gfx.DrawButton(img, a.fc, sessBtn, "会话: "+sessTitle, gfx.BGSurface, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: sessBtn, Action: "open_session_modal"})

	scrollUp := image.Rect(254, subY, 294, subY+34)
	scrollDn := image.Rect(298, subY, 338, subY+34)
	gfx.DrawButton(img, a.fc, scrollUp, "▲", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 6)
	gfx.DrawButton(img, a.fc, scrollDn, "▼", gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 6)
	*hits = append(*hits,
		gfx.HitRegion{Rect: scrollUp, Action: "chat_scroll_up"},
		gfx.HitRegion{Rect: scrollDn, Action: "chat_scroll_down"},
	)

	if activeRun != "" && (runState == "running" || runState == "waiting_approval") {
		stopBtn := image.Rect(344, subY, 482, subY+34)
		gfx.DrawButton(img, a.fc, stopBtn, "停止任务", gfx.DangerDark, gfx.White, &gfx.DangerRed, gfx.FontSM, 8)
		*hits = append(*hits, gfx.HitRegion{Rect: stopBtn, Action: "cancel_active_run"})
	} else {
		stateLbl := firstNonEmpty(vst.StateText, "空闲")
		badgeFg := gfx.AccentCyan
		if vst.LastError != "" && stateLbl == "空闲" {
			stateLbl = "语音异常"
			badgeFg = gfx.DangerRed
		}
		gfx.DrawBadgeMax(img, a.fc, 346, subY+4, 134, stateLbl, gfx.BGSurface, badgeFg, gfx.FontXS)
	}

	inputBtn := image.Rect(488, subY, gfx.ScreenW-10, subY+34)
	gfx.DrawButton(img, a.fc, inputBtn, "文字输入", gfx.AccentBlue, gfx.White, &gfx.AccentBlue, gfx.FontSM, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: inputBtn, Action: "open_chat_text_input"})

	// Message list viewport with strict clip & pixel scrolling
	listRect := a.voiceChatListRect()
	gfx.FillRoundedRect(img, listRect, 10, gfx.BGInput, &gfx.BorderSubtle, 1)

	chatClip := image.Rect(listRect.Min.X+4, listRect.Min.Y+4, listRect.Max.X-10, listRect.Max.Y-4)

	if len(items) == 0 {
		a.mu.Lock()
		a.chatMaxScroll = 0
		a.chatScrollPx = 0
		a.mu.Unlock()
		a.fc.DrawSingleLineClipped(img, chatClip.Inset(8), "按住下方「按住说话」或点「文字输入」开始操作电脑", gfx.FontMD, gfx.TextMuted, gfx.AlignCenter)
	} else {
		type laidOutItem struct {
			item   ChatItem
			isTool bool
			lines  []string
			outerW int
			outerH int
		}
		const (
			bubblePadX = 12
			bubblePadY = 9
			itemGap    = 8
			lineGap    = 4
		)
		maxBubbleW := chatClip.Dx() - 36
		textMaxW := max1(maxBubbleW - 2*bubblePadX)
		step := a.fc.LineStep(gfx.FontMD, lineGap)
		lh := a.fc.LineHeight(gfx.FontMD)

		laid := make([]laidOutItem, len(items))
		totalH := 8
		for i, it := range items {
			if it.Role == "tool" || it.ToolName != "" {
				hasDetail := it.ToolDetail != "" && !strings.EqualFold(strings.TrimSpace(it.ToolDetail), strings.TrimSpace(it.ToolName))
				cardH := 42
				if hasDetail {
					cardH = 58
				}
				laid[i] = laidOutItem{item: it, isTool: true, outerW: chatClip.Dx() - 8, outerH: cardH}
				totalH += cardH + itemGap
				continue
			}
			lines, trunc := a.fc.WrapTextInfo(firstNonEmpty(it.Text, "(空消息)"), gfx.FontMD, textMaxW, 32)
			if trunc && len(lines) > 0 {
				lines = append(lines, "(点击气泡查看全文)")
			}
			if len(lines) == 0 {
				lines = []string{""}
			}
			maxLW := 0
			for _, l := range lines {
				w, _ := a.fc.MeasureText(l, gfx.FontMD)
				if w > maxLW {
					maxLW = w
				}
			}
			ow := maxLW + 2*bubblePadX
			if ow < 96 {
				ow = 96
			}
			if ow > maxBubbleW {
				ow = maxBubbleW
			}
			oh := 2*bubblePadY + (len(lines)-1)*step + lh
			laid[i] = laidOutItem{item: it, lines: lines, outerW: ow, outerH: oh}
			totalH += oh + itemGap
		}

		maxScroll := totalH - chatClip.Dy()
		if maxScroll < 0 {
			maxScroll = 0
		}
		if scrollPx < 0 {
			scrollPx = 0
		} else if scrollPx > maxScroll {
			scrollPx = maxScroll
		}
		a.mu.Lock()
		a.chatMaxScroll = maxScroll
		a.chatScrollPx = scrollPx
		a.mu.Unlock()

		yCursor := chatClip.Max.Y - 4 + scrollPx
		for i := len(laid) - 1; i >= 0; i-- {
			li := laid[i]
			boxTop := yCursor - li.outerH
			boxBot := yCursor
			yCursor = boxTop - itemGap

			if boxTop >= chatClip.Max.Y || boxBot <= chatClip.Min.Y {
				continue
			}

			if li.isTool {
				cr := image.Rect(chatClip.Min.X+4, boxTop, chatClip.Max.X-4, boxBot)
				gfx.FillRoundedRectClipped(img, chatClip, cr, 8, gfx.BGSurface, &gfx.AccentTealDark, 1)
				lbl := fmt.Sprintf("[工具] %s  %s", firstNonEmpty(li.item.ToolName, "exec"), li.item.ToolStatus)
				hasDetail := li.item.ToolDetail != "" && !strings.EqualFold(strings.TrimSpace(li.item.ToolDetail), strings.TrimSpace(li.item.ToolName))
				if hasDetail {
					topRect := image.Rect(cr.Min.X+10, cr.Min.Y+4, cr.Max.X-10, cr.Min.Y+28).Intersect(chatClip)
					if !topRect.Empty() {
						a.fc.DrawSingleLineClipped(img, topRect, lbl, gfx.FontSM, gfx.AccentCyan, gfx.AlignLeft)
					}
					detailLine := strings.ReplaceAll(strings.TrimSpace(li.item.ToolDetail), "\n", " ")
					botRect := image.Rect(cr.Min.X+10, cr.Min.Y+29, cr.Max.X-10, cr.Max.Y-4).Intersect(chatClip)
					if !botRect.Empty() {
						a.fc.DrawSingleLineClipped(img, botRect, detailLine, gfx.FontXS, gfx.TextSecondary, gfx.AlignLeft)
					}
				} else {
					textRect := image.Rect(cr.Min.X+10, cr.Min.Y+4, cr.Max.X-10, cr.Max.Y-4).Intersect(chatClip)
					if !textRect.Empty() {
						a.fc.DrawSingleLineClipped(img, textRect, lbl, gfx.FontSM, gfx.AccentCyan, gfx.AlignLeft)
					}
				}
				visHit := cr.Intersect(chatClip)
				if !visHit.Empty() {
					*hits = append(*hits, gfx.HitRegion{Rect: visHit, Action: "open_tool_detail", Data: li.item})
				}
				continue
			}

			var br image.Rectangle
			var fill, border color.RGBA
			if li.item.Role == "user" {
				br = image.Rect(chatClip.Max.X-4-li.outerW, boxTop, chatClip.Max.X-4, boxBot)
				fill = gfx.AccentTealDark
				border = gfx.AccentTeal
			} else {
				br = image.Rect(chatClip.Min.X+4, boxTop, chatClip.Min.X+4+li.outerW, boxBot)
				fill = gfx.BGElevated
				border = gfx.BorderSubtle
			}
			gfx.FillRoundedRectClipped(img, chatClip, br, 10, fill, &border, 1)

			textClip := image.Rect(br.Min.X+bubblePadX, br.Min.Y+2, br.Max.X-bubblePadX, br.Max.Y-2).Intersect(chatClip)
			if !textClip.Empty() {
				for idx, line := range li.lines {
					ty := br.Min.Y + bubblePadY + idx*step
					if ty >= textClip.Max.Y || ty+lh <= textClip.Min.Y {
						continue
					}
					a.fc.DrawTextClipped(img, textClip, br.Min.X+bubblePadX, ty, line, gfx.FontMD, gfx.TextPrimary)
				}
			}
			visHit := br.Intersect(chatClip)
			if !visHit.Empty() {
				*hits = append(*hits, gfx.HitRegion{Rect: visHit, Action: "open_tool_detail", Data: li.item})
			}
		}

		// Right-edge scrollbar indicator when content exceeds viewport height
		if maxScroll > 0 {
			track := image.Rect(listRect.Max.X-7, listRect.Min.Y+8, listRect.Max.X-3, listRect.Max.Y-8)
			gfx.FillRoundedRect(img, track, 2, gfx.BGSurface, nil, 0)
			thumbH := max1(track.Dy() * chatClip.Dy() / max1(totalH))
			if thumbH < 18 {
				thumbH = 18
			}
			if thumbH > track.Dy() {
				thumbH = track.Dy()
			}
			frac := float64(maxScroll-scrollPx) / float64(maxScroll)
			thumbY := track.Min.Y + int(frac*float64(track.Dy()-thumbH))
			thumb := image.Rect(track.Min.X, thumbY, track.Max.X, thumbY+thumbH)
			gfx.FillRoundedRect(img, thumb, 2, gfx.AccentTeal, nil, 0)
		}
	}

	// Bottom Voice Control Bar
	barY := gfx.ScreenH - gfx.BottomBarH - 50
	pttRect := image.Rect(10, barY, 366, barY+44)
	if pttHeld {
		levelHint := "声音偏小"
		if vst.CurrentRMS >= 50 {
			levelHint = "音量正常"
		}
		lbl := fmt.Sprintf("正在录音 %.1fs · %s", vst.RecordingSec, levelHint)
		gfx.DrawButton(img, a.fc, pttRect, lbl, gfx.DangerRed, gfx.White, &gfx.White, gfx.FontLG, 10)
	} else if vst.Transcribing {
		gfx.DrawButton(img, a.fc, pttRect, "正在识别语音...", gfx.AccentBlue, gfx.White, &gfx.AccentCyan, gfx.FontLG, 10)
	} else if vadOn {
		gfx.DrawButton(img, a.fc, pttRect, "按住说话 (VAD 待命)", gfx.AccentTealDark, gfx.White, &gfx.AccentTeal, gfx.FontLG, 10)
	} else {
		gfx.DrawButton(img, a.fc, pttRect, "按住说话 (PTT)", gfx.AccentTealDark, gfx.White, &gfx.AccentTeal, gfx.FontLG, 10)
	}
	*hits = append(*hits, gfx.HitRegion{Rect: pttRect, Action: "ptt_press"})

	vadRect := image.Rect(374, barY, 496, barY+44)
	vadLbl := "VAD:关"
	vadCol := gfx.BGSurface
	if vadOn {
		vadLbl = "VAD:开"
		vadCol = gfx.AccentBlue
	}
	gfx.DrawButton(img, a.fc, vadRect, vadLbl, vadCol, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 10)
	*hits = append(*hits, gfx.HitRegion{Rect: vadRect, Action: "toggle_vad"})

	muteRect := image.Rect(504, barY, gfx.ScreenW-10, barY+44)
	muteLbl := "播报:开"
	muteCol := gfx.BGSurface
	if muted {
		muteLbl = "已静音"
		muteCol = gfx.DangerDark
	}
	gfx.DrawButton(img, a.fc, muteRect, muteLbl, muteCol, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 10)
	*hits = append(*hits, gfx.HitRegion{Rect: muteRect, Action: "toggle_mute"})
}

func (a *App) stopPTTHeld(ctx context.Context) {
	a.mu.Lock()
	a.pttHeld = false
	a.dirty = true
	a.mu.Unlock()
	if a.voice != nil {
		go func() {
			txt, err := a.voice.StopPTT()
			if err != nil {
				a.ShowToast("识别失败: " + err.Error())
			} else if txt == "" {
				a.ShowToast("未识别到有效语音")
			}
			a.NotifyDirty()
			_ = ctx
		}()
	}
}

func (a *App) dispatchVoiceHit(ctx context.Context, hit gfx.HitRegion) bool {
	switch hit.Action {
	case "ptt_press":
		if a.voice != nil {
			if err := a.voice.StartPTT(); err != nil {
				a.ShowToast(err.Error())
				return true
			}
			a.mu.Lock()
			a.pttHeld = true
			a.dirty = true
			a.mu.Unlock()
		}
		return true
	case "toggle_vad":
		if a.voice != nil {
			cur := a.voice.Status().Trigger
			next := "vad"
			if strings.EqualFold(cur, "vad") {
				next = "ptt"
			}
			a.voice.ApplyConfig(map[string]any{"trigger": next})
			if a.cli != nil {
				go func() {
					c, cancel := context.WithTimeout(ctx, 3*timeOutSec)
					defer cancel()
					_, _ = a.cli.SetVoiceConfig(c, map[string]any{"trigger": next})
				}()
			}
			a.NotifyDirty()
		}
		return true
	case "toggle_mute":
		if a.voice != nil {
			a.voice.SetMuted(!a.voice.Status().Muted)
			a.NotifyDirty()
		}
		return true
	case "chat_scroll_up":
		a.mu.Lock()
		a.chatScrollPx += 120
		if a.chatScrollPx > a.chatMaxScroll {
			a.chatScrollPx = a.chatMaxScroll
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "chat_scroll_down":
		a.mu.Lock()
		a.chatScrollPx -= 120
		if a.chatScrollPx < 0 {
			a.chatScrollPx = 0
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "cancel_active_run":
		a.mu.Lock()
		rid := a.activeRunID
		a.mu.Unlock()
		if a.cli != nil && rid != "" {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*timeOutSec)
				defer cancel()
				_ = a.cli.CancelRun(c, rid)
				a.ShowToast("已请求中止任务")
			}()
		}
		return true
	case "open_tool_detail":
		if it, ok := hit.Data.(ChatItem); ok {
			a.mu.Lock()
			cp := it
			a.selectedTool = &cp
			a.toolScroll = 0
			a.activeModal = "tool_detail"
			a.dirty = true
			a.mu.Unlock()
		}
		return true
	case "open_session_modal":
		a.mu.Lock()
		a.sessionPage = 0
		a.activeModal = "session"
		a.dirty = true
		a.mu.Unlock()
		return true
	case "open_chat_text_input":
		a.openLocalTextEditor("发送文字指令", "chat", "tab_voice", "")
		return true
	}
	return false
}
