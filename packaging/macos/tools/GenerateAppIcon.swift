import AppKit
import QuartzCore

// Run on the build Mac so the bundle uses the same SF Symbol as the status item.
@MainActor
func renderIcon(points: Int, scale: Int) throws -> Data {
    let pixels = points * scale
    let config = NSImage.SymbolConfiguration(pointSize: CGFloat(pixels) * 0.55, weight: .regular)
        .applying(.init(paletteColors: [.white]))
    guard let bitmap = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: pixels, pixelsHigh: pixels,
                                        bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false,
                                        colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0),
          let context = NSGraphicsContext(bitmapImageRep: bitmap),
          let symbol = NSImage(systemSymbolName: "shippingbox.fill", accessibilityDescription: nil)?
            .withSymbolConfiguration(config) else {
        throw CocoaError(.coderInvalidValue)
    }
    NSGraphicsContext.saveGraphicsState()
    defer { NSGraphicsContext.restoreGraphicsState() }
    NSGraphicsContext.current = context
    let side = CGFloat(pixels)
    let canvas = CGRect(x: 0, y: 0, width: side, height: side)
    let cg = context.cgContext
    cg.clear(canvas)
    let tile = CALayer()
    tile.bounds = CGRect(origin: .zero, size: canvas.insetBy(dx: side * 0.08, dy: side * 0.08).size)
    tile.cornerRadius = tile.bounds.width * 0.22
    tile.cornerCurve = .continuous
    tile.backgroundColor = CGColor(gray: 0.10, alpha: 1)
    cg.saveGState()
    cg.translateBy(x: side * 0.08, y: side * 0.08)
    tile.render(in: cg)
    cg.restoreGState()

    let factor = side * 0.55 / max(symbol.size.width, symbol.size.height)
    let size = NSSize(width: symbol.size.width * factor, height: symbol.size.height * factor)
    let rect = NSRect(x: (side - size.width) / 2, y: (side - size.height) / 2, width: size.width, height: size.height)
    symbol.draw(in: rect, from: .zero, operation: .sourceOver, fraction: 1)
    guard let png = bitmap.representation(using: .png, properties: [:]) else { throw CocoaError(.fileWriteUnknown) }
    return png
}

let directory = URL(fileURLWithPath: CommandLine.arguments[1], isDirectory: true)
for points in [16, 32, 128, 256, 512] {
    for scale in [1, 2] {
        let suffix = scale == 2 ? "@2x" : ""
        let file = directory.appendingPathComponent("icon_\(points)x\(points)\(suffix).png")
        try renderIcon(points: points, scale: scale).write(to: file)
    }
}
