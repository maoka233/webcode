import Foundation
import CoreGraphics

@main struct StationaryHoldTests {
    static func main() {
        var checks = 0
        func check(_ value: Bool, _ message: String) { precondition(value, message); checks += 1 }
        for requested in [1, 1200, 3750, 10000, 60000] {
            var events: [String] = []; var time = 10.0
            let r = stationaryHold(milliseconds: requested, now: { time }, press: { events.append("down") }, release: { events.append("up") }, wait: { ms in
                check(ms == requested, "duration truncated"); time += Double(ms) / 1000
            })
            check(events == ["down", "up"], "hold must not emit move/drag or repeated clicks")
            check(abs(r.elapsedMS - Double(requested)) < 0.01 && r.error == nil, "incorrect measured duration")
        }
        enum Stop: Error { case cancelled, parentGone, paused, desktopChanged }
        for error in [Stop.cancelled, .parentGone, .paused, .desktopChanged] {
            var events: [String] = []; var time = 10.0
            let r = stationaryHold(milliseconds: 10000, now: { time }, press: { events.append("down") }, release: { events.append("up") }, wait: { _ in time += 0.25; throw error })
            check(events == ["down", "up"], "interruption failed to release")
            check(r.error != nil && abs(r.elapsedMS-250) < 0.01, "interruption receipt incorrect")
        }
        for (button, down, up) in [(CGMouseButton.left, CGEventType.leftMouseDown, CGEventType.leftMouseUp), (.right, .rightMouseDown, .rightMouseUp), (.center, .otherMouseDown, .otherMouseUp)] {
            let pair = mouseHoldInputEvents(source: nil, point: CGPoint(x: 90, y: 120), button: button)!
            check(pair.down.type == down && pair.up.type == up, "wrong button events")
            check(pair.down.location == pair.up.location, "stationary hold changed coordinates")
            check(pair.down.getIntegerValueField(.mouseEventButtonNumber) == Int64(button.rawValue), "wrong physical button")
            check(pair.down.flags.isEmpty && pair.up.flags.isEmpty, "inherited shortcut flags")
        }
        print("PASS \(checks) stationary-hold checks; event construction only, no GUI input posted")
    }
}
