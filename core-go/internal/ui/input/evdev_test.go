package input

import (
	"encoding/binary"
	"testing"
)

func makeRawBytes(typ, code uint16, val int32) []byte {
	b := make([]byte, inputEventSize)
	binary.LittleEndian.PutUint64(b[0:8], 100)
	binary.LittleEndian.PutUint64(b[8:16], 200)
	binary.LittleEndian.PutUint16(b[16:18], typ)
	binary.LittleEndian.PutUint16(b[18:20], code)
	binary.LittleEndian.PutUint32(b[20:24], uint32(val))
	return b
}

func TestMTStateTypeBTouch(t *testing.T) {
	st := NewMTState(func(rx, ry int) (int, int) {
		return 639 - ry, rx
	})
	feed := func(typ, code uint16, val int32) (TouchEvent, bool) {
		ev, ok := decodeInputEvent(makeRawBytes(typ, code, val))
		if !ok {
			t.Fatal("decode failed")
		}
		return st.Feed(ev)
	}

	feed(evABS, absMTSlot, 0)
	feed(evABS, absMTTrackID, 1)
	feed(evABS, absMTPosX, 100)
	feed(evABS, absMTPosY, 200)
	feed(evKEY, btnTouch, 1)
	te, ok := feed(evSYN, synReport, 0)
	if !ok {
		t.Fatal("expected press touch event")
	}
	if !te.Pressed || !te.JustPressed || te.JustReleased {
		t.Fatalf("unexpected press state: %+v", te)
	}
	if te.X != 439 || te.Y != 100 {
		t.Fatalf("unexpected mapped coords: (%d,%d)", te.X, te.Y)
	}

	// Release
	feed(evABS, absMTTrackID, -1)
	feed(evKEY, btnTouch, 0)
	te2, ok := feed(evSYN, synReport, 0)
	if !ok {
		t.Fatal("expected release touch event")
	}
	if te2.Pressed || !te2.JustReleased {
		t.Fatalf("unexpected release state: %+v", te2)
	}
	// Stationary jitter within <=2px while pressed is suppressed; >=3px drag & release pass through.
	feed(evABS, absMTSlot, 0)
	feed(evABS, absMTTrackID, 2)
	feed(evABS, absMTPosX, 100)
	feed(evABS, absMTPosY, 200)
	feed(evKEY, btnTouch, 1)
	pEv, ok := feed(evSYN, synReport, 0)
	if !ok || !pEv.JustPressed {
		t.Fatalf("expected second press event, got ok=%v %+v", ok, pEv)
	}
	feed(evABS, absMTPosX, 101)
	feed(evABS, absMTPosY, 202)
	if jEv, jOK := feed(evSYN, synReport, 0); jOK {
		t.Fatalf("expected <=2px stationary jitter suppressed, got %+v", jEv)
	}
	feed(evABS, absMTPosX, 106)
	feed(evABS, absMTPosY, 200)
	mEv, mOK := feed(evSYN, synReport, 0)
	if !mOK || !mEv.Pressed || mEv.JustPressed {
		t.Fatalf("expected >=3px move to pass through, got ok=%v %+v", mOK, mEv)
	}
	feed(evABS, absMTTrackID, -1)
	feed(evKEY, btnTouch, 0)
	rEv, rOK := feed(evSYN, synReport, 0)
	if !rOK || !rEv.JustReleased {
		t.Fatalf("expected release event, got ok=%v %+v", rOK, rEv)
	}
}

func TestKbdStateModifiers(t *testing.T) {
	k := &KbdState{}
	// Shift + a -> 'A'
	k.Feed(rawInputEvent{Type: evKEY, Code: keyLeftShift, Value: keyPress})
	ev, ok := k.Feed(rawInputEvent{Type: evKEY, Code: 30, Value: keyPress})
	if !ok || !ev.Shift || ev.Text != "A" {
		t.Fatalf("expected shifted A, got %+v ok=%v", ev, ok)
	}
	k.Feed(rawInputEvent{Type: evKEY, Code: keyLeftShift, Value: keyRelease})

	// Ctrl + c
	k.Feed(rawInputEvent{Type: evKEY, Code: keyLeftCtrl, Value: keyPress})
	ev2, ok := k.Feed(rawInputEvent{Type: evKEY, Code: 46, Value: keyPress})
	if !ok || !ev2.Ctrl || ev2.Key != "c" {
		t.Fatalf("expected Ctrl+c, got %+v ok=%v", ev2, ok)
	}
}
