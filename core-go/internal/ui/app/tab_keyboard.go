package app

import (
	"context"
	"fmt"
	"image"
	"strings"
	"time"

	"pinea-core/internal/ui/gfx"
)

var defaultQuickPhrases = []string{
	"截图分析当前界面",
	"总结最近修改",
	"停止当前操作",
	"查看系统状态",
	"检查最近报错日志",
	"帮我点击确认按钮",
	"打开终端执行检查",
	"保存当前工作进度",
}

var (
	kbdRowsLower = [][]string{
		{"q", "w", "e", "r", "t", "y", "u", "i", "o", "p"},
		{"a", "s", "d", "f", "g", "h", "j", "k", "l"},
		{"SHIFT", "z", "x", "c", "v", "b", "n", "m", "DEL"},
		{"123", "SPACE", ".", "ENTER"},
	}
	kbdRowsUpper = [][]string{
		{"Q", "W", "E", "R", "T", "Y", "U", "I", "O", "P"},
		{"A", "S", "D", "F", "G", "H", "J", "K", "L"},
		{"shift", "Z", "X", "C", "V", "B", "N", "M", "DEL"},
		{"123", "SPACE", ",", "ENTER"},
	}
	kbdRowsSym = [][]string{
		{"1", "2", "3", "4", "5", "6", "7", "8", "9", "0"},
		{"-", "/", ":", ";", "(", ")", "$", "&", "@", "\""},
		{"ABC", ".", ",", "?", "!", "'", "[", "]", "DEL"},
		{"SYM+", "SPACE", "=", "ENTER"},
	}
	kbdRowsSymAlt = [][]string{
		{"[", "]", "{", "}", "#", "%", "^", "*", "+", "="},
		{"_", "\\", "|", "~", "<", ">", "`", "'", "\"", ";"},
		{"ABC", "!", "@", "#", "$", "%", "^", "&", "*", "DEL"},
		{"123", "SPACE", "/", "ENTER"},
	}
	kbdSpecialPages = [][]struct {
		key   string
		label string
	}{
		{
			{"esc", "Esc"}, {"tab", "Tab"}, {"enter", "Enter"}, {"backspace", "Bksp"},
			{"delete", "Del"}, {"home", "Home"}, {"end", "End"}, {"page_up", "PgUp"},
			{"page_down", "PgDn"}, {"up", "Up"}, {"down", "Down"}, {"left", "Left"},
		},
		{
			{"right", "Right"}, {"f1", "F1"}, {"f2", "F2"}, {"f3", "F3"},
			{"f4", "F4"}, {"f5", "F5"}, {"f6", "F6"}, {"f7", "F7"},
			{"f8", "F8"}, {"f9", "F9"}, {"f10", "F10"}, {"f11", "F11"},
		},
		{
			{"f12", "F12"}, {"space", "Space"}, {"esc", "Esc"}, {"enter", "Enter"},
		},
	}
)

func (a *App) openLocalTextEditor(title, target, retModal, initial string) {
	a.mu.Lock()
	a.textInputTitle = title
	a.textInputTarget = target
	a.textInputReturn = retModal
	a.textInputBuf = initial
	a.activeModal = "text_input"
	a.dirty = true
	a.mu.Unlock()
}

func (a *App) renderKeyboardTab(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	local := a.kbdLocalTarget
	buf := a.textInputBuf
	a.mu.Unlock()

	y := gfx.ContentY + 4
	targetBtn := image.Rect(10, y, 166, y+34)
	tgtLbl := "输出: 远控HID"
	tgtCol := gfx.BGSurface
	if local {
		tgtLbl = "输出: 本机文本"
		tgtCol = gfx.AccentBlue
	}
	gfx.DrawButton(img, a.fc, targetBtn, tgtLbl, tgtCol, gfx.White, &gfx.BorderSubtle, gfx.FontSM, 7)
	*hits = append(*hits, gfx.HitRegion{Rect: targetBtn, Action: "kbd_toggle_target"})

	if local {
		inputBox := image.Rect(174, y, 520, y+34)
		gfx.FillRoundedRect(img, inputBox, 7, gfx.BGInput, &gfx.AccentTeal, 1)
		shown := a.fc.TruncateTailText(buf+"_", gfx.FontSM, inputBox.Dx()-16)
		a.fc.DrawSingleLineClipped(img, inputBox.Inset(6), shown, gfx.FontSM, gfx.TextPrimary, gfx.AlignLeft)
		sendBtn := image.Rect(528, y, gfx.ScreenW-10, y+34)
		gfx.DrawButton(img, a.fc, sendBtn, "发送AI", gfx.AccentTealDark, gfx.White, &gfx.AccentTeal, gfx.FontSM, 7)
		*hits = append(*hits, gfx.HitRegion{Rect: sendBtn, Action: "kbd_commit_local"})
	} else {
		hintR := image.Rect(174, y, gfx.ScreenW-10, y+34)
		a.fc.DrawSingleLineClipped(img, hintR, "点击按键直接通过 USB/BT HID 发送给电脑", gfx.FontXS, gfx.TextSecondary, gfx.AlignLeft)
	}

	a.drawKeyboardMatrix(img, image.Rect(10, y+40, gfx.ScreenW-10, gfx.ScreenH-gfx.BottomBarH-6), hits)
}

func (a *App) renderTextInputModal(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	title := firstNonEmpty(a.textInputTitle, "输入文本")
	buf := a.textInputBuf
	a.mu.Unlock()

	body := gfx.DrawModalFrame(img, a.fc, image.Rect(12, 18, gfx.ScreenW-12, gfx.ScreenH-14), title, gfx.AccentBlue, hits)

	inputBox := image.Rect(body.Min.X, body.Min.Y, body.Max.X-154, body.Min.Y+40)
	gfx.FillRoundedRect(img, inputBox, 8, gfx.BGInput, &gfx.AccentTeal, 1)
	shown := a.fc.TruncateTailText(buf+"|", gfx.FontMD, inputBox.Dx()-16)
	a.fc.DrawSingleLineClipped(img, inputBox.Inset(8), shown, gfx.FontMD, gfx.TextPrimary, gfx.AlignLeft)

	clrBtn := image.Rect(body.Max.X-146, body.Min.Y, body.Max.X-78, body.Min.Y+40)
	okBtn := image.Rect(body.Max.X-72, body.Min.Y, body.Max.X, body.Min.Y+40)
	gfx.DrawButton(img, a.fc, clrBtn, "清空", gfx.BGElevated, gfx.TextSecondary, &gfx.BorderSubtle, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, okBtn, "确认", gfx.AccentTealDark, gfx.White, &gfx.AccentTeal, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: clrBtn, Action: "text_clear"},
		gfx.HitRegion{Rect: okBtn, Action: "text_commit"},
	)

	a.drawKeyboardMatrix(img, image.Rect(body.Min.X, body.Min.Y+46, body.Max.X, body.Max.Y), hits)
}

func (a *App) drawKeyboardMatrix(img *image.RGBA, area image.Rectangle, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	mode := a.kbdMode
	spPage := a.kbdSpecialPage
	ctrl, alt, shift, meta := a.kbdCtrl, a.kbdAlt, a.kbdShift, a.kbdMeta
	a.mu.Unlock()

	// Row 0: Mode switches + sticky modifiers (32px)
	y := area.Min.Y
	modeButtons := []struct {
		id, label string
	}{
		{"lower", "ABC"},
		{"sym", "123"},
		{"special", "特殊键"},
		{"phrases", "常用短语"},
	}
	bx := area.Min.X
	for _, mb := range modeButtons {
		r := image.Rect(bx, y, bx+76, y+32)
		fill, bdr := gfx.BGSurface, gfx.BorderSubtle
		if mode == mb.id || (mb.id == "lower" && mode == "upper") || (mb.id == "sym" && mode == "sym_alt") {
			fill, bdr = gfx.AccentTealDark, gfx.AccentTeal
		}
		gfx.DrawButton(img, a.fc, r, mb.label, fill, gfx.TextPrimary, &bdr, gfx.FontXS, 6)
		*hits = append(*hits, gfx.HitRegion{Rect: r, Action: "kbd_mode", Arg: mb.id})
		bx += 80
	}

	mods := []struct {
		id, label string
		on        bool
	}{
		{"ctrl", "Ctrl", ctrl},
		{"alt", "Alt", alt},
		{"shift", "Shift", shift},
		{"meta", "Meta", meta},
	}
	mx := area.Max.X - len(mods)*68
	for _, m := range mods {
		r := image.Rect(mx, y, mx+64, y+32)
		fill, bdr := gfx.BGSurface, gfx.BorderSubtle
		if m.on {
			fill, bdr = gfx.AccentBlue, gfx.AccentCyan
		}
		gfx.DrawButton(img, a.fc, r, m.label, fill, gfx.TextPrimary, &bdr, gfx.FontXS, 6)
		*hits = append(*hits, gfx.HitRegion{Rect: r, Action: "kbd_mod", Arg: m.id})
		mx += 68
	}

	keyArea := image.Rect(area.Min.X, y+38, area.Max.X, area.Max.Y)
	if mode == "phrases" {
		cols := 2
		rows := 4
		cw := (keyArea.Dx() - 8) / cols
		ch := (keyArea.Dy() - (rows-1)*8) / rows
		for idx, phrase := range defaultQuickPhrases {
			if idx >= cols*rows {
				break
			}
			rIdx := idx / cols
			cIdx := idx % cols
			kx0 := keyArea.Min.X + cIdx*(cw+8)
			ky0 := keyArea.Min.Y + rIdx*(ch+8)
			kr := image.Rect(kx0, ky0, kx0+cw, ky0+ch)
			gfx.DrawButton(img, a.fc, kr, phrase, gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontMD, 8)
			*hits = append(*hits, gfx.HitRegion{Rect: kr, Action: "kbd_phrase", Arg: phrase})
		}
		return
	}

	if mode == "special" {
		if spPage < 0 || spPage >= len(kbdSpecialPages) {
			spPage = 0
		}
		items := kbdSpecialPages[spPage]
		cols := 4
		rows := 4
		cw := (keyArea.Dx() - 24) / cols
		ch := (keyArea.Dy() - 24) / rows
		for i, sp := range items {
			rIdx := i / cols
			cIdx := i % cols
			kx0 := keyArea.Min.X + cIdx*(cw+8)
			ky0 := keyArea.Min.Y + rIdx*(ch+8)
			kr := image.Rect(kx0, ky0, kx0+cw, ky0+ch)
			gfx.DrawButton(img, a.fc, kr, sp.label, gfx.BGElevated, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
			*hits = append(*hits, gfx.HitRegion{Rect: kr, Action: "kbd_special", Arg: sp.key})
		}
		// Page switcher row on bottom row col 0..1
		navY := keyArea.Min.Y + 3*(ch+8)
		prevR := image.Rect(keyArea.Min.X, navY, keyArea.Min.X+cw*2+8, navY+ch)
		nextR := image.Rect(keyArea.Min.X+cw*2+16, navY, keyArea.Max.X, navY+ch)
		gfx.DrawButton(img, a.fc, prevR, "上一页", gfx.BGSurface, gfx.AccentCyan, &gfx.BorderSubtle, gfx.FontSM, 8)
		gfx.DrawButton(img, a.fc, nextR, fmt.Sprintf("下一页 (%d/%d)", spPage+1, len(kbdSpecialPages)), gfx.BGSurface, gfx.AccentCyan, &gfx.BorderSubtle, gfx.FontSM, 8)
		*hits = append(*hits,
			gfx.HitRegion{Rect: prevR, Action: "kbd_sp_prev"},
			gfx.HitRegion{Rect: nextR, Action: "kbd_sp_next"},
		)
		return
	}

	var layout [][]string
	switch mode {
	case "upper":
		layout = kbdRowsUpper
	case "sym":
		layout = kbdRowsSym
	case "sym_alt":
		layout = kbdRowsSymAlt
	default:
		layout = kbdRowsLower
	}

	rowH := (keyArea.Dy() - (len(layout)-1)*6) / len(layout)
	for ri, row := range layout {
		ry := keyArea.Min.Y + ri*(rowH+6)
		// Compute weights for wide keys
		totalW := 0
		weights := make([]int, len(row))
		for ki, tok := range row {
			w := 10
			switch tok {
			case "SHIFT", "shift", "DEL", "123", "ABC", "SYM+":
				w = 15
			case "ENTER":
				w = 18
			case "SPACE":
				w = 42
			}
			weights[ki] = w
			totalW += w
		}
		gap := 5
		avail := keyArea.Dx() - (len(row)-1)*gap
		curX := keyArea.Min.X
		for ki, tok := range row {
			kw := (avail * weights[ki]) / totalW
			if ki == len(row)-1 {
				kw = keyArea.Max.X - curX
			}
			kr := image.Rect(curX, ry, curX+kw, ry+rowH)
			fill, bdr, fg := gfx.BGElevated, gfx.BorderSubtle, gfx.TextPrimary
			switch tok {
			case "ENTER":
				fill, bdr = gfx.AccentTealDark, gfx.AccentTeal
			case "DEL":
				fill = gfx.DangerDark
			case "SHIFT", "shift", "123", "ABC", "SYM+":
				fill = gfx.BGSurface
			}
			lbl := tok
			if tok == "SPACE" {
				lbl = "空格"
			} else if tok == "SHIFT" || tok == "shift" {
				lbl = "⇧"
			} else if tok == "DEL" {
				lbl = "退格"
			} else if tok == "ENTER" {
				lbl = "⏎"
			}
			gfx.DrawButton(img, a.fc, kr, lbl, fill, fg, &bdr, gfx.FontMD, 7)
			*hits = append(*hits, gfx.HitRegion{Rect: kr, Action: "kbd_key", Arg: tok})
			curX += kw + gap
		}
	}
}

func (a *App) commitTextInput(ctx context.Context) {
	a.mu.Lock()
	txt := a.textInputBuf
	target := a.textInputTarget
	retModal := a.textInputReturn
	editAcc := a.editAccountID
	a.activeModal = ""
	if retModal == "account_edit" || retModal == "auth_session" {
		a.activeModal = retModal
	}
	a.dirty = true
	a.mu.Unlock()

	switch target {
	case "chat", "":
		a.sendChatTextAsync(ctx, txt)
		a.mu.Lock()
		a.textInputBuf = ""
		a.dirty = true
		a.mu.Unlock()
	case "acc_model":
		if a.cli != nil && editAcc != "" {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, _ = a.cli.UpdateAccountModel(c, editAcc, strings.TrimSpace(txt), "")
				a.refreshSettingsAsync(ctx)
			}()
		}
	case "acc_url":
		if a.cli != nil && editAcc != "" {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, _ = a.cli.UpdateAccount(c, editAcc, map[string]any{"base_url": strings.TrimSpace(txt)})
				a.refreshSettingsAsync(ctx)
			}()
		}
	case "acc_key":
		if a.cli != nil && editAcc != "" {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, _ = a.cli.UpdateAccount(c, editAcc, map[string]any{"api_key": strings.TrimSpace(txt)})
				a.refreshSettingsAsync(ctx)
			}()
		}
	case "agent_instr":
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, _ = a.cli.SetAgentConfig(c, map[string]any{"system_prompt": txt})
				a.refreshSettingsAsync(ctx)
			}()
		}
	case "auth_code":
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				res, err := a.cli.SubmitAuthCode(c, strings.TrimSpace(txt))
				if err != nil {
					a.ShowToast("验证失败: " + err.Error())
				} else if st, err2 := a.cli.AuthStatus(c); err2 == nil {
					a.mu.Lock()
					a.authSession = st
					a.dirty = true
					a.mu.Unlock()
				}
				_ = res
				a.refreshSettingsAsync(ctx)
			}()
		}
	case "map_claim":
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				_, err := a.cli.ClaimMAPBinding(c, strings.TrimSpace(txt))
				if err != nil {
					a.ShowToast("绑定失败: " + err.Error())
				} else {
					a.ShowToast("MAP 绑定成功")
				}
				a.refreshSettingsAsync(ctx)
			}()
		}
	}
}

func (a *App) sendChatTextAsync(ctx context.Context, text string) {
	txt := strings.TrimSpace(text)
	if txt == "" || a.cli == nil {
		return
	}
	a.mu.Lock()
	sid := a.activeSessID
	a.mu.Unlock()
	go func() {
		c, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		_, err := a.cli.SendChat(c, sid, txt)
		if err != nil {
			a.ShowToast("发送失败: " + err.Error())
		} else {
			a.ShowToast("已发送指令")
			a.refreshMessagesForActiveSession(ctx)
		}
	}()
}

func (a *App) dispatchKeyboardHit(ctx context.Context, hit gfx.HitRegion) bool {
	switch hit.Action {
	case "kbd_toggle_target":
		a.mu.Lock()
		a.kbdLocalTarget = !a.kbdLocalTarget
		a.textInputTarget = "chat"
		a.dirty = true
		a.mu.Unlock()
		return true
	case "kbd_commit_local", "text_commit":
		a.commitTextInput(ctx)
		return true
	case "text_clear":
		a.mu.Lock()
		a.textInputBuf = ""
		a.dirty = true
		a.mu.Unlock()
		return true
	case "kbd_mode":
		a.mu.Lock()
		a.kbdMode = hit.Arg
		a.dirty = true
		a.mu.Unlock()
		return true
	case "kbd_mod":
		a.mu.Lock()
		switch hit.Arg {
		case "ctrl":
			a.kbdCtrl = !a.kbdCtrl
		case "alt":
			a.kbdAlt = !a.kbdAlt
		case "shift":
			a.kbdShift = !a.kbdShift
		case "meta":
			a.kbdMeta = !a.kbdMeta
		}
		a.dirty = true
		a.mu.Unlock()
		return true
	case "kbd_sp_prev":
		a.mu.Lock()
		a.kbdSpecialPage = (a.kbdSpecialPage + len(kbdSpecialPages) - 1) % len(kbdSpecialPages)
		a.dirty = true
		a.mu.Unlock()
		return true
	case "kbd_sp_next":
		a.mu.Lock()
		a.kbdSpecialPage = (a.kbdSpecialPage + 1) % len(kbdSpecialPages)
		a.dirty = true
		a.mu.Unlock()
		return true
	case "kbd_phrase":
		a.mu.Lock()
		isLocal := a.activeModal == "text_input" || (a.activeTab == TabKeyboard && a.kbdLocalTarget)
		a.mu.Unlock()
		if isLocal {
			a.mu.Lock()
			a.textInputBuf += hit.Arg
			a.dirty = true
			a.mu.Unlock()
		} else {
			a.sendChatTextAsync(ctx, hit.Arg)
		}
		return true
	case "kbd_special":
		a.handleKeyPressToken(ctx, hit.Arg)
		return true
	case "kbd_key":
		tok := hit.Arg
		switch tok {
		case "SHIFT", "shift":
			a.mu.Lock()
			if a.kbdMode == "lower" {
				a.kbdMode = "upper"
			} else {
				a.kbdMode = "lower"
			}
			a.dirty = true
			a.mu.Unlock()
			return true
		case "123":
			a.mu.Lock()
			a.kbdMode = "sym"
			a.dirty = true
			a.mu.Unlock()
			return true
		case "ABC":
			a.mu.Lock()
			a.kbdMode = "lower"
			a.dirty = true
			a.mu.Unlock()
			return true
		case "SYM+":
			a.mu.Lock()
			a.kbdMode = "sym_alt"
			a.dirty = true
			a.mu.Unlock()
			return true
		case "DEL":
			a.handleKeyPressToken(ctx, "backspace")
			return true
		case "SPACE":
			a.handleKeyPressToken(ctx, " ")
			return true
		case "ENTER":
			a.handleKeyPressToken(ctx, "enter")
			return true
		default:
			a.handleKeyPressToken(ctx, tok)
			return true
		}
	}
	return false
}

func (a *App) handleKeyPressToken(ctx context.Context, tok string) {
	a.mu.Lock()
	isLocal := a.activeModal == "text_input" || (a.activeTab == TabKeyboard && a.kbdLocalTarget)
	ctrl, alt, shift, meta := a.kbdCtrl, a.kbdAlt, a.kbdShift, a.kbdMeta
	a.kbdCtrl, a.kbdAlt, a.kbdShift, a.kbdMeta = false, false, false, false
	a.dirty = true
	a.mu.Unlock()

	if isLocal {
		a.mu.Lock()
		switch tok {
		case "backspace":
			rs := []rune(a.textInputBuf)
			if len(rs) > 0 {
				a.textInputBuf = string(rs[:len(rs)-1])
			}
		case "enter":
			a.mu.Unlock()
			a.commitTextInput(ctx)
			return
		case "tab":
			a.textInputBuf += "\t"
		case "esc":
			// ignore
		default:
			if len([]rune(tok)) == 1 {
				a.textInputBuf += tok
			}
		}
		a.mu.Unlock()
		return
	}

	var mods []string
	if ctrl {
		mods = append(mods, "ctrl")
	}
	if alt {
		mods = append(mods, "alt")
	}
	if shift {
		mods = append(mods, "shift")
	}
	if meta {
		mods = append(mods, "meta")
	}
	if len(mods) > 0 {
		key := tok
		if key == " " {
			key = "space"
		}
		a.sendHIDAsync(ctx, map[string]any{"action": "hotkey", "keys": append(mods, strings.ToLower(key))})
		return
	}
	switch tok {
	case "enter", "backspace", "tab", "esc", "delete", "home", "end", "page_up", "page_down",
		"up", "down", "left", "right", "space", "f1", "f2", "f3", "f4", "f5", "f6",
		"f7", "f8", "f9", "f10", "f11", "f12":
		a.sendHIDAsync(ctx, map[string]any{"action": "key", "key": tok})
	default:
		a.sendHIDAsync(ctx, map[string]any{"action": "type", "text": tok})
	}
}
