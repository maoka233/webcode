// Build only with InputEvents.swift. This program never posts any OS input.
import CoreGraphics
import Foundation

@main
struct InputEventsTests {
    static func main() {
        var checks = 0
        func check(_ condition: Bool, _ name: String) {
            guard condition else { fputs("FAIL: \(name)\n", stderr); exit(1) }
            checks += 1; print("PASS: \(name)")
        }
        let source = CGEventSource(stateID: .privateState)
        guard let shortcut = keyInputEvents(source: source, key: 0, modifiers: [.maskCommand, .maskShift]) else { fatalError("Allocation failed") }
        check(shortcut.down.type == .keyDown && shortcut.up.type == .keyUp, "key pair types")
        check(shortcut.down.flags == [.maskCommand, .maskShift], "shortcut has exactly requested modifiers")
        check(shortcut.up.flags.isEmpty, "key release clears synthetic modifiers")
        guard let plain = keyInputEvents(source: source, key: 51, modifiers: []) else { fatalError("Allocation failed") }
        check(plain.down.flags.isEmpty && plain.up.flags.isEmpty, "plain key has no inherited modifiers")
        for value in ["A", "验", "🧪"] {
            guard let pair = unicodeInputEvents(source: source, units: Array(value.utf16)) else { fatalError("Allocation failed") }
            check(pair.down.flags.isEmpty && pair.up.flags.isEmpty, "Unicode \(value) ignores shortcut modifiers")
            var units = [UniChar](repeating: 0, count: 16)
            var count = 0
            pair.down.keyboardGetUnicodeString(maxStringLength: units.count, actualStringLength: &count, unicodeString: &units)
            check(String(decoding: units.prefix(count), as: UTF16.self) == value, "Unicode \(value) survives UTF-16 event construction")
        }
        check(unicodeInputEvents(source: source, units: []) == nil, "empty text rejected")
        let target = CGPoint(x: 681.5, y: 563.25)
        guard let wheel = scrollInputEvent(source: source, point: target, deltaX: -18, deltaY: 400) else { fatalError("Allocation failed") }
        check(wheel.type == .scrollWheel && wheel.location == target, "scroll is bound to requested target, not current mouse position")
        check(wheel.flags.isEmpty, "scroll does not inherit keyboard modifiers")
        check(wheel.getIntegerValueField(.scrollWheelEventPointDeltaAxis1) == -400 && wheel.getIntegerValueField(.scrollWheelEventPointDeltaAxis2) == 18, "scroll pixel direction preserved")
        check(scrollInputEvent(source: source, point: target, deltaX: Int.max, deltaY: 1) == nil, "scroll bounds checked before Int32 conversion")
        print("\(checks) native event assertions passed; no input posted")
    }
}
