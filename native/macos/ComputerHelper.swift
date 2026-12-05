// Independently implemented native helper. No Grok Bot code or private service.
// One bounded JSON request on stdin, one JSON response on stdout. No network.
// Build on macOS 14+; Linux can parse syntax but cannot type-check Apple APIs.
import Foundation
#if os(macOS)
import AppKit
import CoreGraphics
import ScreenCaptureKit
import ApplicationServices
import Darwin
#endif

struct HelperFault: Error, Codable {
    let code: String
    let message: String
    var retryable: Bool = false
}
struct DisplayInfo: Codable, Equatable {
    let id: UInt32
    let x: Double
    let y: Double
    let width: Double
    let height: Double
    let pixel_width: Int
    let pixel_height: Int
}
struct DesktopInfo: Codable, Equatable {
    let session_id: String
    let front_pid: Int
    let front_app: String
    let locked: Bool
    let screen_allowed: Bool
    let input_allowed: Bool
    let display: DisplayInfo
}
struct InputAction: Codable {
    let type: String
    let x: Double?
    let y: Double?
    let to_x: Double?
    let to_y: Double?
    let button: String?
    let click_count: Int?
    let text: String?
    let key: String?
    let modifiers: [String]?
    let delta_x: Int?
    let delta_y: Int?
    let wait_ms: Int?
    let duration_ms: Int?
    let hold_ms: Int?
}
struct Request: Decodable {
    let `protocol`: Int
    let op: String
    let display_id: UInt32?
    let expected: DesktopInfo?
    let actions: [InputAction]?
    let pause_path: String?
    let parent_pid: Int
    let lock_fd: Int32?
}
struct MouseHoldReceipt: Encodable {
    let requested_ms: Int
    let elapsed_ms: Double
    let button: String
    let released: Bool
    let interrupted: Bool
}
struct Response: Encodable {
    var `protocol`: Int = 1
    var desktop: DesktopInfo?
    var width: Int?
    var height: Int?
    var mime_type: String?
    var image: Data?
    var completed: Int = 0
    var mouse_hold: MouseHoldReceipt?
    var error: HelperFault?
}
func problem(_ code: String, _ message: String) -> HelperFault {
    HelperFault(code: code, message: message)
}

#if os(macOS)
// Dispatch signal handlers run on a separate queue; do not do Cocoa work from a
// POSIX signal handler. Graceful cancellation releases pressed mouse/key state.
final class Cancellation: @unchecked Sendable {
    private let mutex = NSLock()
    private var cancelled = false
    private var sources: [DispatchSourceSignal] = []
    init() {
        for sig in [SIGTERM, SIGINT] {
            signal(sig, SIG_IGN)
            let src = DispatchSource.makeSignalSource(signal: sig, queue: .global())
            src.setEventHandler { [weak self] in
                guard let self else { return }
                self.mutex.lock(); self.cancelled = true; self.mutex.unlock()
            }
            src.resume(); sources.append(src)
        }
    }
    func check(_ request: Request) throws {
        mutex.lock(); let stopped = cancelled; mutex.unlock()
        if stopped { throw problem("cancelled", "Native input was cancelled.") }
        if Int(getppid()) != request.parent_pid || getppid() <= 1 {
            throw problem("parent_disconnected", "The dispatch owner exited; no further input will be sent.")
        }
        if let path = request.pause_path, FileManager.default.fileExists(atPath: path) {
            throw problem("desktop_paused", "The local operator paused computer use.")
        }
    }
    func wait(milliseconds: Int, request: Request) throws {
        let end = ProcessInfo.processInfo.systemUptime + Double(milliseconds) / 1000.0
        repeat {
            try check(request)
            let left = end - ProcessInfo.processInfo.systemUptime
            if left <= 0 { return }
            Thread.sleep(forTimeInterval: min(0.025, left))
        } while true
    }
}

@MainActor
func inspect(displayID: UInt32?) throws -> DesktopInfo {
    guard let session = CGSessionCopyCurrentDictionary() as? [String: Any],
          let front = NSWorkspace.shared.frontmostApplication else {
        throw problem("desktop_unavailable", "An interactive logged-in macOS desktop is required.")
    }
    let console = session[kCGSessionOnConsoleKey] as? Bool ?? false
    let loggedIn = session[kCGSessionLoginDoneKey] as? Bool ?? false
    // The extra lock flag is advisory; console/login/front-app checks still apply
    // when a macOS version does not include it. Lock-state behavior needs native tests.
    let lockFlag = session["CGSSessionScreenIsLocked"] as? Bool ?? false
    let locked = !console || !loggedIn || lockFlag || front.bundleIdentifier == "com.apple.loginwindow"
    let id = (displayID ?? 0) == 0 ? CGMainDisplayID() : displayID!
    guard CGDisplayIsActive(id) != 0 else { throw problem("display_unavailable", "The selected display is not active.") }
    let bounds = CGDisplayBounds(id)
    let uid = (session[kCGSessionUserIDKey] as? NSNumber)?.stringValue ?? "unknown"
    let consoleSet = (session[kCGSessionConsoleSetKey] as? NSNumber)?.stringValue ?? "unknown"
    var boot = timeval()
    var bootSize = MemoryLayout<timeval>.size
    guard sysctlbyname("kern.boottime", &boot, &bootSize, nil, 0) == 0 else {
        throw problem("desktop_unavailable", "Cannot establish stable boot identity.")
    }
    return DesktopInfo(
        session_id: "\(uid):\(consoleSet):\(boot.tv_sec)",
        front_pid: Int(front.processIdentifier), front_app: front.bundleIdentifier ?? front.localizedName ?? "unknown",
        locked: locked, screen_allowed: CGPreflightScreenCaptureAccess(),
        input_allowed: AXIsProcessTrusted() && CGPreflightPostEventAccess(),
        display: DisplayInfo(id: id, x: bounds.origin.x, y: bounds.origin.y,
            width: bounds.width, height: bounds.height,
            pixel_width: CGDisplayPixelsWide(id), pixel_height: CGDisplayPixelsHigh(id)))
}

@MainActor
@available(macOS 14.0, *)
func capture(displayID: UInt32?) async throws -> Response {
    let before = try inspect(displayID: displayID)
    guard !before.locked else { throw problem("desktop_unavailable", "The desktop is locked.") }
    guard before.screen_allowed else { throw problem("screen_permission_required", "Grant Screen Recording permission to this helper in System Settings.") }
    let content = try await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: true)
    guard let display = content.displays.first(where: { $0.displayID == before.display.id }) else {
        throw problem("display_unavailable", "The display disappeared before capture.")
    }
    let cfg = SCStreamConfiguration()
    let scale = min(1.0, min(1280.0 / Double(before.display.pixel_width), 3200.0 / Double(before.display.pixel_height)))
    cfg.width = max(1, Int(Double(before.display.pixel_width) * scale))
    cfg.height = max(1, Int(Double(before.display.pixel_height) * scale))
    cfg.showsCursor = true
    cfg.capturesAudio = false
    let filter = SCContentFilter(display: display, excludingWindows: [])
    let image = try await SCScreenshotManager.captureImage(contentFilter: filter, configuration: cfg)
    let after = try inspect(displayID: before.display.id)
    guard before == after else { throw problem("desktop_changed", "Desktop changed during screenshot capture; observe again.") }
    let bitmap = NSBitmapImageRep(cgImage: image)
    var data: Data?
    for quality in [0.85, 0.70, 0.50] {
        if let encoded = bitmap.representation(using: .jpeg, properties: [.compressionFactor: quality]), encoded.count <= 2 * 1024 * 1024 {
            data = encoded; break
        }
    }
    guard let data else { throw problem("image_too_large", "Screenshot exceeds the 2 MiB limit.") }
    var out = Response(); out.desktop = after; out.width = image.width; out.height = image.height
    out.mime_type = "image/jpeg"; out.image = data; return out
}

let keyCodes: [String: CGKeyCode] = [
    "a":0,"s":1,"d":2,"f":3,"h":4,"g":5,"z":6,"x":7,"c":8,"v":9,"b":11,
    "q":12,"w":13,"e":14,"r":15,"y":16,"t":17,"1":18,"2":19,"3":20,"4":21,
    "6":22,"5":23,"=":24,"9":25,"7":26,"-":27,"8":28,"0":29,
    "]":30,"o":31,"u":32,"[":33,"i":34,"p":35,"enter":36,"return":36,"l":37,
    "j":38,"'":39,"k":40,";":41,"\\":42,",":43,"/":44,"n":45,"m":46,".":47,
    "tab":48,"space":49,"`":50,"backspace":51,"escape":53,"delete":117,
    "home":115,"end":119,"pageup":116,"pagedown":121,"left":123,"right":124,"down":125,"up":126,
    "f1":122,"f2":120,"f3":99,"f4":118,"f5":96,"f6":97,"f7":98,"f8":100,"f9":101,"f10":109,"f11":103,"f12":111
]
func flags(_ names: [String]) throws -> CGEventFlags {
    var result: CGEventFlags = []
    for name in names {
        switch name {
        case "command": result.insert(.maskCommand)
        case "control": result.insert(.maskControl)
        case "shift": result.insert(.maskShift)
        case "option": result.insert(.maskAlternate)
        default: throw problem("invalid_modifier", "Unsupported keyboard modifier.")
        }
    }
    return result
}
func pointer(_ x: Double?, _ y: Double?, display: DisplayInfo) throws -> CGPoint {
    guard let x, let y, x.isFinite, y.isFinite,
          x >= display.x, x < display.x + display.width,
          y >= display.y, y < display.y + display.height else {
        throw problem("coordinate_out_of_bounds", "Native point lies outside the observed display.")
    }
    return CGPoint(x: x, y: y)
}
func postMouse(_ kind: CGEventType, _ point: CGPoint, _ button: CGMouseButton,
               _ source: CGEventSource?, flags: CGEventFlags = [], count: Int = 1) throws {
    guard let event = CGEvent(mouseEventSource: source, mouseType: kind, mouseCursorPosition: point, mouseButton: button) else {
        throw problem("input_event_failed", "Could not allocate mouse input event.")
    }
    event.flags = flags; event.setIntegerValueField(.mouseEventClickState, value: Int64(count))
    event.post(tap: .cghidEventTap)
}

@MainActor
func dispatch(_ request: Request, cancellation: Cancellation) -> Response {
    var out = Response()
    do {
        guard let expected = request.expected, let actions = request.actions, !actions.isEmpty, actions.count <= 10,
              let pausePath = request.pause_path, pausePath.hasPrefix("/"), request.lock_fd == 3,
              fcntl(3, F_GETFD) != -1, flock(3, LOCK_EX | LOCK_NB) == 0 else {
            throw problem("invalid_native_request", "Expected desktop, inherited lock, pause path and 1-10 actions are required.")
        }
        let source = CGEventSource(stateID: .privateState)
        // Never suppress a real user's local hardware input.
        source?.localEventsSuppressionInterval = 0
        var totalText = 0
        var totalWait = 0
        // Validate the whole batch before the first event.
        for a in actions {
            switch a.type {
            case "click", "long_press", "move", "drag", "scroll":
                _ = try pointer(a.x, a.y, display: expected.display)
            case "key": guard keyCodes[a.key ?? ""] != nil else { throw problem("invalid_key", "Unsupported key.") }
            case "type":
                guard let text = a.text, !text.isEmpty, !text.contains("\0") else { throw problem("invalid_text", "Nonempty Unicode text is required.") }
                totalText += text.utf8.count
            case "wait":
                guard (1...2000).contains(a.wait_ms ?? 0) else { throw problem("invalid_wait", "Wait must be 1-2000 ms.") }
                totalWait += a.wait_ms ?? 0
            default: throw problem("invalid_action", "Unsupported native action.")
            }
            if a.hold_ms != nil && a.type != "long_press" { throw problem("invalid_hold", "hold_ms is only valid for long_press.") }
            if a.type == "long_press" {
                guard actions.count == 1, (1...60000).contains(a.hold_ms ?? 1200),
                      ["left", "right", "middle"].contains(a.button == nil || a.button == "" ? "left" : a.button!),
                      a.click_count == nil || a.click_count == 0,
                      a.modifiers == nil || a.modifiers!.isEmpty,
                      a.to_x == nil, a.to_y == nil, a.duration_ms == nil || a.duration_ms == 0,
                      a.text == nil || a.text == "", a.key == nil || a.key == "",
                      a.delta_x == nil || a.delta_x == 0, a.delta_y == nil || a.delta_y == 0,
                      a.wait_ms == nil || a.wait_ms == 0 else {
                    throw problem("invalid_hold", "One standalone long_press requires hold_ms 1-60000 and a left/right/middle button.")
                }
            }
            if a.type == "drag" {
                _ = try pointer(a.to_x, a.to_y, display: expected.display)
                guard (0...1000).contains(a.duration_ms ?? 0) else { throw problem("invalid_drag", "Drag duration exceeds 1000 ms.") }
                totalWait += 1000
            }
            if a.type == "click" {
                guard (1...2).contains(a.click_count == nil || a.click_count == 0 ? 1 : a.click_count!),
                      ["left", "right"].contains(a.button == nil || a.button == "" ? "left" : a.button!) else {
                    throw problem("invalid_click", "Invalid button or click count.")
                }
            }
            if a.type == "scroll" {
                guard (-4096...4096).contains(a.delta_x ?? 0), (-4096...4096).contains(a.delta_y ?? 0),
                      (a.delta_x ?? 0) != 0 || (a.delta_y ?? 0) != 0 else { throw problem("invalid_scroll", "Invalid scroll delta.") }
            }
            _ = try flags(a.modifiers ?? [])
        }
        guard totalText <= 8192, totalWait <= 5000 else { throw problem("batch_too_large", "Batch text or timing exceeds limits.") }
        for a in actions {
            try cancellation.check(request)
            let current = try inspect(displayID: expected.display.id)
            guard current == expected, !current.locked, current.input_allowed, current.screen_allowed else {
                throw problem("desktop_changed", "Session, focus, display, or permissions changed; no further input was sent.")
            }
            switch a.type {
            case "click":
                let point = try pointer(a.x, a.y, display: expected.display)
                let right = a.button == "right"
                let count = a.click_count == nil || a.click_count == 0 ? 1 : a.click_count!
                let mods = try flags(a.modifiers ?? [])
                for i in 1...count {
                    try cancellation.check(request)
                    try postMouse(right ? .rightMouseDown : .leftMouseDown, point, right ? .right : .left, source, flags: mods, count: i)
                    // Mouse up is always sent immediately; no cancellable wait in between.
                    try postMouse(right ? .rightMouseUp : .leftMouseUp, point, right ? .right : .left, source, flags: mods, count: i)
                }
            case "long_press":
                let point = try pointer(a.x, a.y, display: expected.display)
                let buttonName = a.button == nil || a.button == "" ? "left" : a.button!
                let button: CGMouseButton = buttonName == "right" ? .right : (buttonName == "middle" ? .center : .left)
                let holdMS = a.hold_ms ?? 1200
                guard !CGEventSource.buttonState(.combinedSessionState, button: button) else {
                    throw problem("mouse_already_pressed", "The selected mouse button is already pressed; no event was sent.")
                }
                guard let pair = mouseHoldInputEvents(source: source, point: point, button: button) else {
                    throw problem("input_event_failed", "Could not preallocate a mouse-down and mouse-up pair.")
                }
                try cancellation.check(request)
                let result = stationaryHold(milliseconds: holdMS,
                    now: { ProcessInfo.processInfo.systemUptime },
                    press: { pair.down.post(tap: .cghidEventTap) },
                    release: {
                        // Do not warp a user's newer cursor movement back on release.
                        if let live = CGEvent(source: nil)?.location { pair.up.location = live }
                        pair.up.post(tap: .cghidEventTap)
                    },
                    wait: { ms in
                        let end = ProcessInfo.processInfo.systemUptime + Double(ms) / 1000
                        while true {
                            try cancellation.check(request)
                            let current = try inspect(displayID: expected.display.id)
                            guard current == expected, !current.locked else {
                                throw problem("desktop_changed", "Desktop changed during mouse hold; button released.")
                            }
                            let remaining = end - ProcessInfo.processInfo.systemUptime
                            if remaining <= 0 { return }
                            Thread.sleep(forTimeInterval: min(0.025, remaining))
                        }
                    })
                out.mouse_hold = MouseHoldReceipt(requested_ms: holdMS, elapsed_ms: result.elapsedMS,
                    button: buttonName, released: true, interrupted: result.error != nil)
                if let error = result.error { throw error }
            case "move": try postMouse(.mouseMoved, try pointer(a.x, a.y, display: expected.display), .left, source)
            case "drag":
                let start = try pointer(a.x, a.y, display: expected.display)
                let end = try pointer(a.to_x, a.to_y, display: expected.display)
                var last = start
                try postMouse(.leftMouseDown, start, .left, source)
                defer { try? postMouse(.leftMouseUp, last, .left, source) }
                let duration = (a.duration_ms ?? 0) == 0 ? 300 : a.duration_ms!
                for step in 1...20 {
                    try cancellation.wait(milliseconds: max(1, duration / 20), request: request)
                    let part = Double(step) / 20.0
                    last = CGPoint(x: start.x + (end.x-start.x)*part, y: start.y + (end.y-start.y)*part)
                    try postMouse(.leftMouseDragged, last, .left, source)
                }
            case "type":
                // Scalar-sized events keep surrogate pairs intact. Applications
                // may still reject Unicode injection; verify with a screenshot.
                for scalar in a.text!.unicodeScalars {
                    try cancellation.check(request)
                    let units = Array(String(scalar).utf16)
                    guard let pair = unicodeInputEvents(source: source, units: units) else {
                        throw problem("input_event_failed", "Could not allocate Unicode input.")
                    }
                    pair.down.post(tap: .cghidEventTap); pair.up.post(tap: .cghidEventTap)
                }
            case "key":
                let key = keyCodes[a.key!]!
                guard let pair = keyInputEvents(source: source, key: key, modifiers: try flags(a.modifiers ?? [])) else {
                    throw problem("input_event_failed", "Could not allocate keyboard input.")
                }
                pair.down.post(tap: .cghidEventTap); pair.up.post(tap: .cghidEventTap)
            case "scroll":
                let point = try pointer(a.x, a.y, display: expected.display)
                try postMouse(.mouseMoved, point, .left, source)
                guard let event = scrollInputEvent(source: source, point: point,
                    deltaX: a.delta_x ?? 0, deltaY: a.delta_y ?? 0) else {
                    throw problem("input_event_failed", "Could not allocate scroll input.")
                }
                event.post(tap: .cghidEventTap)
            case "wait": try cancellation.wait(milliseconds: a.wait_ms!, request: request)
            default: throw problem("invalid_action", "Unsupported action.")
            }
            out.completed += 1
            try cancellation.wait(milliseconds: 35, request: request)
        }
    } catch let error as HelperFault { out.error = error }
      catch { out.error = problem("native_input_failed", "Native input failed; verify the current desktop.") }
    return out
}
#endif

@main
struct ComputerHelper {
    @MainActor static func main() async {
        var response = Response()
        do {
            // Bounded input, including when invoked outside the Go wrapper.
            var data = Data()
            while data.count <= 65536 {
                let part = try FileHandle.standardInput.read(upToCount: min(4096, 65537 - data.count)) ?? Data()
                if part.isEmpty { break }
                data.append(part)
            }
            guard data.count <= 65536, String(data: data, encoding: .utf8) != nil else { throw problem("invalid_request", "Request exceeds limits or is not UTF-8.") }
            let request = try JSONDecoder().decode(Request.self, from: data)
            guard request.protocol == 1 else { throw problem("native_protocol_mismatch", "Expected protocol 1.") }
            #if os(macOS)
            let cancellation = Cancellation()
            if #available(macOS 14.0, *) {
                switch request.op {
                case "inspect": response.desktop = try inspect(displayID: request.display_id)
                case "capture": response = try await capture(displayID: request.display_id)
                case "act": response = dispatch(request, cancellation: cancellation)
                default: throw problem("invalid_operation", "Expected inspect, capture, or act.")
                }
            } else { throw problem("computer_unsupported", "macOS 14 or later is required.") }
            #else
            throw problem("computer_unsupported", "Native computer use is only available on macOS.")
            #endif
        } catch let error as HelperFault { response.error = error }
          catch { response.error = problem("invalid_request", "Request could not be processed; no private request data is included in this error.") }
        do {
            let encoded = try JSONEncoder().encode(response)
            try FileHandle.standardOutput.write(contentsOf: encoded)
        } catch { /* No private request data is written to stderr. */ }
    }
}
