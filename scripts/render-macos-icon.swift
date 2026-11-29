import AppKit

let source = CommandLine.arguments[1]
let output = URL(fileURLWithPath: CommandLine.arguments[2])
guard let bird = NSImage(contentsOfFile: source) else {
    fatalError("Cannot decode the Magterm bird SVG")
}

func png(_ size: Int, tray: Bool) -> Data {
    let image = NSImage(size: NSSize(width: size, height: size))
    image.lockFocus()
    let s = CGFloat(size)
    if !tray {
        NSColor.black.setFill()
        NSBezierPath(roundedRect: NSRect(x:s*0.06,y:s*0.06,width:s*0.88,height:s*0.88),
                     xRadius:s*0.21,yRadius:s*0.21).fill()
    }
    let pad = tray ? s*0.06 : s*0.19
    let mark = NSRect(x:pad,y:pad,width:s-2*pad,height:s-2*pad)
    if tray {
        bird.draw(in: mark)
    } else {
        // Tint only the alpha silhouette; render separately before compositing.
        let tinted = NSImage(size: mark.size)
        tinted.lockFocus()
        bird.draw(in: NSRect(origin:.zero,size:mark.size))
        NSColor.white.setFill()
        NSRect(origin:.zero,size:mark.size).fill(using:.sourceIn)
        tinted.unlockFocus()
        tinted.draw(in:mark)
    }
    image.unlockFocus()
    return NSBitmapImageRep(data:image.tiffRepresentation!)!.representation(using:.png,properties:[:])!
}
for size in [16,32,128,256,512] {
    try png(size,tray:false).write(to:output.appendingPathComponent("AppIcon.iconset/icon_\(size)x\(size).png"))
    try png(size*2,tray:false).write(to:output.appendingPathComponent("AppIcon.iconset/icon_\(size)x\(size)@2x.png"))
}
try png(64,tray:true).write(to:output.appendingPathComponent("TrayBird.png"))
