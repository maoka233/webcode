// Native event construction, separated so regression tests do not post input.
import CoreGraphics

struct InputEventPair {
    let down: CGEvent
    let up: CGEvent
}

func unicodeInputEvents(source: CGEventSource?, units: [UniChar]) -> InputEventPair? {
    guard !units.isEmpty,
          let down = CGEvent(keyboardEventSource: source, virtualKey: 0, keyDown: true),
          let up = CGEvent(keyboardEventSource: source, virtualKey: 0, keyDown: false) else { return nil }
    // An earlier shortcut may have changed the source's flags. Text input is
    // literal Unicode, never another Command/Control/Option shortcut.
    down.flags = []; up.flags = []
    units.withUnsafeBufferPointer { buffer in
        down.keyboardSetUnicodeString(stringLength: buffer.count, unicodeString: buffer.baseAddress)
        up.keyboardSetUnicodeString(stringLength: buffer.count, unicodeString: buffer.baseAddress)
    }
    return InputEventPair(down: down, up: up)
}

func keyInputEvents(source: CGEventSource?, key: CGKeyCode, modifiers: CGEventFlags) -> InputEventPair? {
    guard let down = CGEvent(keyboardEventSource: source, virtualKey: key, keyDown: true),
          let up = CGEvent(keyboardEventSource: source, virtualKey: key, keyDown: false) else { return nil }
    down.flags = modifiers
    // Release this synthetic shortcut's modifiers together with its key.
    // Do not leave flags in the private source for the next action to inherit.
    up.flags = []
    return InputEventPair(down: down, up: up)
}

func scrollInputEvent(source: CGEventSource?, point: CGPoint, deltaX: Int, deltaY: Int) -> CGEvent? {
    guard (-4096...4096).contains(deltaX), (-4096...4096).contains(deltaY),
          let event = CGEvent(scrollWheelEvent2Source: source, units: .pixel, wheelCount: 2,
                              wheel1: -Int32(deltaY), wheel2: -Int32(deltaX), wheel3: 0) else { return nil }
    // Posting mouseMoved is asynchronous. Bind the scroll event itself to the
    // observed target instead of sampling the old pointer during construction.
    event.location = point
    event.flags = []
    return event
}

// Preallocate release before posting down. No pointer-move/drag events are made.
func mouseHoldInputEvents(source: CGEventSource?, point: CGPoint, button: CGMouseButton) -> InputEventPair? {
    let downType: CGEventType = button == .right ? .rightMouseDown : (button == .center ? .otherMouseDown : .leftMouseDown)
    let upType: CGEventType = button == .right ? .rightMouseUp : (button == .center ? .otherMouseUp : .leftMouseUp)
    guard let down = CGEvent(mouseEventSource: source, mouseType: downType, mouseCursorPosition: point, mouseButton: button),
          let up = CGEvent(mouseEventSource: source, mouseType: upType, mouseCursorPosition: point, mouseButton: button) else { return nil }
    down.flags = []; up.flags = []
    down.setIntegerValueField(.mouseEventClickState, value: 1)
    up.setIntegerValueField(.mouseEventClickState, value: 1)
    return InputEventPair(down: down, up: up)
}
