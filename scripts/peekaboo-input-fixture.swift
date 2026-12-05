// Owned GUI fixture: records events delivered to this window only, never global input.
import AppKit
import Foundation

let output = URL(fileURLWithPath: CommandLine.arguments[1], isDirectory: true)
try FileManager.default.createDirectory(at: output, withIntermediateDirectories: true)
let eventsURL = output.appendingPathComponent("events.jsonl")
FileManager.default.createFile(atPath: eventsURL.path, contents: Data())
let eventsFile = try FileHandle(forWritingTo: eventsURL)
func record(_ value: [String: Any]) {
    guard let data = try? JSONSerialization.data(withJSONObject: value, options: [.sortedKeys]) else { return }
    eventsFile.write(data); eventsFile.write(Data([10])); eventsFile.synchronizeFile()
}
let previous = NSWorkspace.shared.frontmostApplication
let app = NSApplication.shared
app.setActivationPolicy(.regular)
let window = NSWindow(contentRect: NSRect(x: 140, y: 180, width: 560, height: 360), styleMask: [.titled, .closable], backing: .buffered, defer: false)
window.title = "Webcode Input Acceptance"
window.isReleasedWhenClosed = false
let content = NSView(frame: NSRect(x: 0, y: 0, width: 560, height: 360))
content.wantsLayer = true
content.layer?.backgroundColor = NSColor.windowBackgroundColor.cgColor
let title = NSTextField(labelWithString: "Isolated mouse test — no user files or pages")
title.frame = NSRect(x: 24, y: 302, width: 510, height: 24)
content.addSubview(title)
let label = NSTextField(labelWithString: "Middle / triple / long-press target is the blank center")
label.frame = NSRect(x: 24, y: 260, width: 510, height: 24)
content.addSubview(label)
class ActionTarget: NSObject {
    @objc func activate(_ sender: Any?) { record(["kind": "button_action", "time": ProcessInfo.processInfo.systemUptime]) }
}
let target = ActionTarget()
let button = NSButton(title: "Action check", target: target, action: #selector(ActionTarget.activate(_:)))
button.frame = NSRect(x: 180, y: 40, width: 200, height: 40)
button.setAccessibilityIdentifier("webcode-fixture-action")
content.addSubview(button)
window.contentView = content
window.makeKeyAndOrderFront(nil)
app.activate(ignoringOtherApps: true)
let types: NSEvent.EventTypeMask = [.leftMouseDown, .leftMouseUp, .rightMouseDown, .rightMouseUp, .otherMouseDown, .otherMouseUp, .leftMouseDragged, .rightMouseDragged, .otherMouseDragged]
let monitor = NSEvent.addLocalMonitorForEvents(matching: types) { event in
    if event.windowNumber == window.windowNumber {
        record(["kind": "mouse", "event": event.type.rawValue, "button": event.buttonNumber, "clicks": event.clickCount, "time": event.timestamp, "x": event.locationInWindow.x, "y": event.locationInWindow.y])
    }
    return event
}
DispatchQueue.main.asyncAfter(deadline: .now() + 0.5) {
    let receipt: [String: Any] = ["pid": ProcessInfo.processInfo.processIdentifier, "window_id": window.windowNumber, "title": window.title]
    if let data = try? JSONSerialization.data(withJSONObject: receipt, options: [.sortedKeys]) {
        try? data.write(to: output.appendingPathComponent("ready.json"), options: .atomic)
    }
}
signal(SIGTERM, SIG_IGN)
let stop = DispatchSource.makeSignalSource(signal: SIGTERM, queue: .main)
stop.setEventHandler {
    if NSWorkspace.shared.frontmostApplication?.processIdentifier == ProcessInfo.processInfo.processIdentifier {
        previous?.activate(options: [.activateIgnoringOtherApps])
    }
    if let token = monitor { NSEvent.removeMonitor(token) }
    eventsFile.closeFile()
    app.terminate(nil)
}
stop.resume()
app.run()
