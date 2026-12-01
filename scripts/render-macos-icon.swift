import AppKit

let source = CommandLine.arguments[1]
let output = URL(fileURLWithPath: CommandLine.arguments[2])
guard let bird = NSImage(contentsOfFile: source) else {
    fatalError("Cannot decode the Magterm bird SVG")
}

func png(_ size: Int, tray: Bool) -> Data {
    let rep = NSBitmapImageRep(
        bitmapDataPlanes: nil,
        pixelsWide: size,
        pixelsHigh: size,
        bitsPerSample: 8,
        samplesPerPixel: 4,
        hasAlpha: true,
        isPlanar: false,
        colorSpaceName: .deviceRGB,
        bytesPerRow: size * 4,
        bitsPerPixel: 32
    )!
    NSGraphicsContext.saveGraphicsState()
    NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep: rep)
    let s = CGFloat(size)
    if !tray {
        NSColor(deviceRed: 0, green: 0, blue: 0, alpha: 1).setFill()
        NSBezierPath(roundedRect: NSRect(x: s * 0.06, y: s * 0.06, width: s * 0.88, height: s * 0.88),
                     xRadius: s * 0.21, yRadius: s * 0.21).fill()
    }
    let pad = tray ? s * 0.035 : s * 0.16
    let mark = NSRect(x: pad, y: pad, width: s - 2 * pad, height: s - 2 * pad)
    if tray {
        bird.draw(in: mark)
    } else {
        let tinted = NSImage(size: mark.size)
        tinted.lockFocus()
        bird.draw(in: NSRect(origin: .zero, size: mark.size))
        NSColor(deviceRed: 1, green: 1, blue: 1, alpha: 1).setFill()
        NSRect(origin: .zero, size: mark.size).fill(using: .sourceIn)
        tinted.unlockFocus()
        tinted.draw(in: mark)
    }
    NSGraphicsContext.restoreGraphicsState()
    return rep.representation(using: .png, properties: [.interlaced: false])!
}
for size in [16, 32, 128, 256] {
    try png(size, tray: false).write(to: output.appendingPathComponent("AppIcon.iconset/icon_\(size)x\(size).png"))
    try png(size * 2, tray: false).write(to: output.appendingPathComponent("AppIcon.iconset/icon_\(size)x\(size)@2x.png"))
}
try png(512, tray: false).write(to: output.appendingPathComponent("AppIcon.iconset/icon_512x512.png"))
try png(512, tray: false).write(to: output.appendingPathComponent("AppIcon.iconset/icon_512x512@2x.png"))
try png(64, tray: true).write(to: output.appendingPathComponent("TrayBird.png"))
