package input

// TouchEvent represents a logical 640x480 touchscreen state change or sample.
type TouchEvent struct {
	X            int
	Y            int
	RawX         int
	RawY         int
	Pressed      bool
	JustPressed  bool
	JustReleased bool
}

// ButtonEvent represents a hardware GPIO button press/release/long-press.
type ButtonEvent struct {
	Code      uint16
	Pressed   bool
	LongPress bool
}

// KeyEvent represents a physical USB/BLE keyboard key action matching evdev_kbd.py.
type KeyEvent struct {
	Code    uint16
	Key     string
	Text    string
	Ctrl    bool
	Alt     bool
	Shift   bool
	Meta    bool
	Pressed bool
	Repeat  bool
}

// Reader yields hardware touch, physical button, and external keyboard events.
type Reader interface {
	TouchCh() <-chan TouchEvent
	ButtonCh() <-chan ButtonEvent
	KeyCh() <-chan KeyEvent
	Close() error
}
