import AppKit
import Foundation
let out = URL(fileURLWithPath: CommandLine.arguments[1])
let log = out.appendingPathComponent("events.jsonl")
FileManager.default.createFile(atPath: log.path, contents: Data())
let file = try FileHandle(forWritingTo: log)
let previous = NSWorkspace.shared.frontmostApplication
let app = NSApplication.shared
app.setActivationPolicy(.regular)
let window = NSWindow(contentRect: NSRect(x: 140,y: 180,width: 560,height: 360),styleMask: [.titled,.closable],backing: .buffered,defer: false)
window.title = "Webcode timed mouse hold test"
window.isReleasedWhenClosed = false
window.contentView = NSView(frame: NSRect(x:0,y:0,width:560,height:360))
window.contentView?.wantsLayer = true
window.contentView?.layer?.backgroundColor = NSColor.windowBackgroundColor.cgColor
let label = NSTextField(labelWithString: "Owned test window — stationary hold, no user application")
label.frame = NSRect(x:20,y:300,width:530,height:30)
window.contentView?.addSubview(label)
window.makeKeyAndOrderFront(nil); app.activate(ignoringOtherApps: true)
let types: NSEvent.EventTypeMask = [.leftMouseDown,.leftMouseUp,.rightMouseDown,.rightMouseUp,.otherMouseDown,.otherMouseUp,.leftMouseDragged,.rightMouseDragged,.otherMouseDragged]
let monitor = NSEvent.addLocalMonitorForEvents(matching:types) { event in
 if event.windowNumber == window.windowNumber,
    let data = try? JSONSerialization.data(withJSONObject:["event":event.type.rawValue,"button":event.buttonNumber,"time":event.timestamp,"x":event.locationInWindow.x,"y":event.locationInWindow.y]) {
  file.write(data);file.write(Data([10]));file.synchronizeFile()
 }
 return event
}
DispatchQueue.main.asyncAfter(deadline:.now()+0.6) {
 let p = window.convertPoint(toScreen:NSPoint(x:280,y:180))
 let data = try! JSONSerialization.data(withJSONObject:["pid":ProcessInfo.processInfo.processIdentifier,"window_id":window.windowNumber,"screen_x":p.x,"screen_y":CGDisplayBounds(CGMainDisplayID()).height-p.y])
 try! data.write(to:out.appendingPathComponent("ready.json"),options:.atomic)
}
signal(SIGTERM,SIG_IGN)
let stop = DispatchSource.makeSignalSource(signal:SIGTERM,queue:.main)
stop.setEventHandler {
 if NSWorkspace.shared.frontmostApplication?.processIdentifier == ProcessInfo.processInfo.processIdentifier {previous?.activate(options:[.activateIgnoringOtherApps])}
 if let monitor {NSEvent.removeMonitor(monitor)};file.closeFile();app.terminate(nil)
}
stop.resume();app.run()
