import AppKit

class ActionButton: NSButton {
    private let handler: (ActionButton) -> Void

    init(_ title: String, symbol: String? = nil, plain: Bool = false,
         handler: @escaping (ActionButton) -> Void) {
        self.handler = handler
        super.init(frame: .zero)
        self.title = title
        bezelStyle = .rounded
        controlSize = .small
        setButtonType(.momentaryPushIn)
        isBordered = !plain
        font = .systemFont(ofSize: 12.5)
        if let symbol {
            image = NSImage(systemSymbolName: symbol, accessibilityDescription: nil)
            imagePosition = title.isEmpty ? .imageOnly : .imageLeading
        }
        target = self
        action = #selector(invoke)
        setContentHuggingPriority(.defaultHigh, for: .horizontal)
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) is unavailable") }

    @objc private func invoke() { handler(self) }
}

// Composite buttons draw their title with AppKit subviews. Keep the whole surface clickable.
private class SurfaceButton: ActionButton {
    private var tracking: NSTrackingArea?
    private var hovered = false

    override func hitTest(_ point: NSPoint) -> NSView? {
        super.hitTest(point) == nil ? nil : self
    }

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        if let tracking { removeTrackingArea(tracking) }
        let area = NSTrackingArea(rect: .zero, options: [.activeAlways, .mouseEnteredAndExited, .inVisibleRect],
                                  owner: self, userInfo: nil)
        tracking = area
        addTrackingArea(area)
    }

    override func mouseEntered(with event: NSEvent) { hovered = true; needsDisplay = true }
    override func mouseExited(with event: NSEvent) { hovered = false; needsDisplay = true }

    override func draw(_ dirtyRect: NSRect) {
        if hovered && isEnabled {
            NSColor.labelColor.withAlphaComponent(0.05).setFill()
            bounds.fill()
        }
        super.draw(dirtyRect)
    }
}

@MainActor
func label(_ text: String, size: CGFloat = 12.5, weight: NSFont.Weight = .regular,
           color: NSColor = .labelColor, wrapping: Bool = false) -> NSTextField {
    let field = wrapping ? NSTextField(wrappingLabelWithString: text) : NSTextField(labelWithString: text)
    field.font = .systemFont(ofSize: size, weight: weight)
    field.textColor = color
    field.lineBreakMode = wrapping ? .byWordWrapping : .byTruncatingTail
    field.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
    return field
}

@MainActor
func column(_ views: [NSView], spacing: CGFloat = 6) -> NSStackView {
    let stack = NSStackView()
    stack.orientation = .vertical
    stack.alignment = .leading
    stack.distribution = .fill
    stack.spacing = spacing
    for view in views {
        view.translatesAutoresizingMaskIntoConstraints = false
        stack.addArrangedSubview(view)
        view.widthAnchor.constraint(equalTo: stack.widthAnchor).isActive = true
    }
    return stack
}

@MainActor
func row(_ views: [NSView], spacing: CGFloat = 6) -> NSStackView {
    let stack = NSStackView(views: views)
    stack.orientation = .horizontal
    stack.alignment = .centerY
    stack.distribution = .fill
    stack.spacing = spacing
    return stack
}

@MainActor
func pin(_ content: NSView, in container: NSView, x: CGFloat = 0, y: CGFloat = 0) {
    content.translatesAutoresizingMaskIntoConstraints = false
    container.addSubview(content)
    NSLayoutConstraint.activate([
        content.leadingAnchor.constraint(equalTo: container.leadingAnchor, constant: x),
        content.trailingAnchor.constraint(equalTo: container.trailingAnchor, constant: -x),
        content.topAnchor.constraint(equalTo: container.topAnchor, constant: y),
        content.bottomAnchor.constraint(equalTo: container.bottomAnchor, constant: -y)
    ])
}

@MainActor
func padded(_ content: NSView, x: CGFloat = 12, y: CGFloat = 0) -> NSView {
    let container = NSView()
    pin(content, in: container, x: x, y: y)
    return container
}

@MainActor
func bar(_ items: [NSView], height: CGFloat, spacing: CGFloat = 8) -> NSView {
    let view = padded(row(items, spacing: spacing))
    view.heightAnchor.constraint(equalToConstant: height).isActive = true
    return view
}

@MainActor
func box(fill: NSColor = .clear, radius: CGFloat = 0, border: CGFloat = 0) -> NSBox {
    let box = NSBox()
    box.boxType = .custom
    box.titlePosition = .noTitle
    box.contentViewMargins = .zero
    box.borderWidth = border
    box.borderColor = .separatorColor
    box.cornerRadius = radius
    box.fillColor = fill
    return box
}

@MainActor
func tag(_ text: String) -> NSView {
    let badge = box(radius: 3, border: 1)
    let title = label(text, size: 9.5, weight: .medium, color: .secondaryLabelColor)
    title.setContentCompressionResistancePriority(.required, for: .horizontal)
    pin(title, in: badge, x: 4, y: 1)
    return badge
}

@MainActor
func separator() -> NSView {
    let view = box(fill: NSColor.separatorColor.withAlphaComponent(0.5))
    view.heightAnchor.constraint(equalToConstant: 1).isActive = true
    return view
}

@MainActor
func filler() -> NSView {
    let view = NSView()
    view.setContentHuggingPriority(.defaultLow, for: .horizontal)
    return view
}

@MainActor
func iconButton(_ symbol: String, _ title: String, size: CGFloat = 14,
                action: @escaping (ActionButton) -> Void) -> ActionButton {
    let button = ActionButton("", symbol: symbol, plain: true, handler: action)
    button.image = button.image?.withSymbolConfiguration(.init(pointSize: size, weight: .regular))
    button.toolTip = title
    button.setAccessibilityLabel(title)
    button.widthAnchor.constraint(equalToConstant: 20).isActive = true
    button.heightAnchor.constraint(equalToConstant: 20).isActive = true
    return button
}

private final class FlippedView: NSView {
    override var isFlipped: Bool { true }
}

final class ScrollColumn: NSScrollView {
    private let document = FlippedView()
    private var rows: NSStackView?

    init() {
        super.init(frame: .zero)
        drawsBackground = false
        hasVerticalScroller = true
        autohidesScrollers = true
        scrollerStyle = .overlay
        document.translatesAutoresizingMaskIntoConstraints = false
        documentView = document
        NSLayoutConstraint.activate([
            document.topAnchor.constraint(equalTo: contentView.topAnchor),
            document.leadingAnchor.constraint(equalTo: contentView.leadingAnchor),
            document.widthAnchor.constraint(equalTo: contentView.widthAnchor)
        ])
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) is unavailable") }

    func setRows(_ stack: NSStackView, preservingScroll: Bool = false) {
        let oldOrigin = contentView.bounds.origin
        rows?.removeFromSuperview()
        rows = stack
        pin(stack, in: document)
        layoutSubtreeIfNeeded()
        let maxOffset = max(0, document.frame.height - contentView.bounds.height)
        contentView.scroll(to: NSPoint(x: 0, y: preservingScroll ? min(oldOrigin.y, maxOffset) : 0))
        reflectScrolledClipView(contentView)
    }
}

@MainActor
func machineRow(_ machine: Machine, menu: NSMenu, connect: @escaping () -> Void) -> NSView {
    let button = SurfaceButton("", plain: true) { sender in
        menu.popUp(positioning: nil, at: NSPoint(x: 12, y: 0), in: sender)
    }
    button.menu = menu
    button.setAccessibilityLabel("\(machine.name), \(machine.status). Machine actions")
    let color: NSColor
    switch machine.powerState {
    case "running": color = .systemGreen
    case "standby": color = .systemOrange
    case "hibernated": color = .systemBlue
    default: color = .tertiaryLabelColor
    }
    let dot = box(fill: color, radius: 4)
    dot.widthAnchor.constraint(equalToConstant: 8).isActive = true
    dot.heightAnchor.constraint(equalToConstant: 8).isActive = true
    let name = label(machine.name, size: 13, weight: .bold)
    name.toolTip = machine.name
    let details = column([row([name, tag(machine.badge), filler()]), label(machine.resources?.description ?? "",
                         size: 11.5, color: .secondaryLabelColor)], spacing: 2)

    let isNeutral = machine.operationInProgress || !["running", "standby", "hibernated"].contains(machine.powerState)
    let pill = box(fill: isNeutral ? .quaternaryLabelColor : color.withAlphaComponent(0.13), radius: 6)
    let status = label(machine.status, size: 11.5, weight: .medium, color: isNeutral ? .secondaryLabelColor : color)
    status.alignment = .center
    status.setContentCompressionResistancePriority(.required, for: .horizontal)
    pin(status, in: pill, x: 7, y: 3)
    pill.heightAnchor.constraint(equalToConstant: 22).isActive = true
    let contents = row([dot, details, pill], spacing: 9)
    pin(contents, in: button, x: 12)
    button.heightAnchor.constraint(equalToConstant: 54).isActive = true

    // A separate sibling overlays the pill so the row and the primary action are both keyboard accessible.
    let container = NSView()
    pin(button, in: container)
    if machine.powerState == "running", machine.canConnect {
        let primary = ActionButton("", plain: true) { _ in connect() }
        primary.menu = menu
        primary.toolTip = "Open Terminal"
        primary.setAccessibilityLabel("Open Terminal for \(machine.name)")
        primary.translatesAutoresizingMaskIntoConstraints = false
        container.addSubview(primary)
        NSLayoutConstraint.activate([
            primary.leadingAnchor.constraint(equalTo: pill.leadingAnchor),
            primary.trailingAnchor.constraint(equalTo: pill.trailingAnchor),
            primary.topAnchor.constraint(equalTo: pill.topAnchor),
            primary.bottomAnchor.constraint(equalTo: pill.bottomAnchor)
        ])
    }
    return container
}

final class SizePicker: NSView {
    private(set) var selection = MachineSize.template
    private var cards: [(MachineSize, NSButton, NSBox)] = []

    init() {
        super.init(frame: .zero)
        for size in MachineSize.allCases {
            let card = SurfaceButton("", plain: true) { [weak self] _ in self?.select(size) }
            let border = box(radius: 8, border: 1)
            pin(border, in: card)
            let lines = column([label(size.title, size: 13, weight: .semibold), label(size.detail, size: 12)], spacing: 2)
            pin(lines, in: card, x: 10, y: 8)
            card.setAccessibilityLabel("\(size.title), \(size.detail)")
            card.heightAnchor.constraint(equalToConstant: 54).isActive = true
            cards.append((size, card, border))
        }
        let buttons = cards.map { $0.1 }
        let top = row(Array(buttons.prefix(2)), spacing: 8)
        let bottom = row(Array(buttons.suffix(2)), spacing: 8)
        top.distribution = .fillEqually
        bottom.distribution = .fillEqually
        pin(column([top, bottom], spacing: 8), in: self)
        select(.template)
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) is unavailable") }

    private func select(_ size: MachineSize) {
        selection = size
        for (option, button, border) in cards {
            button.state = option == size ? .on : .off
            border.borderWidth = option == size ? 1.5 : 1
            border.borderColor = option == size ? .labelColor : .separatorColor
            button.setAccessibilityValue(option == size ? "Selected" : "Unselected")
        }
    }
}

@MainActor
func accountAction(_ title: String, action: @escaping () -> Void) -> NSButton {
    let button = SurfaceButton(title, plain: true) { _ in action() }
    button.alignment = .left
    button.font = .systemFont(ofSize: 13.5)
    button.heightAnchor.constraint(equalToConstant: 24).isActive = true
    return button
}

final class MenuPopover: NSViewController {
    private var stack: NSStackView?
    private let notice = label("", size: 11.5, color: .secondaryLabelColor)
    private lazy var noticeBar = bar([notice, details], height: 28)
    private lazy var details = ActionButton("Details…", plain: true) { [weak self] _ in self?.noticeAction?() }
    private var noticeAction: (() -> Void)?

    override func loadView() { view = NSView(frame: NSRect(x: 0, y: 0, width: 348, height: 140)) }

    func setPage(header: NSView, body: NSView, footer: NSView?) {
        stack?.removeFromSuperview()
        noticeBar.removeFromSuperview()
        var views = [header, separator(), body]
        if let footer { views += [separator(), footer] }
        let stack = column(views, spacing: 0)
        self.stack = stack
        stack.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(stack)
        NSLayoutConstraint.activate([
            stack.widthAnchor.constraint(equalToConstant: 348),
            stack.topAnchor.constraint(equalTo: view.topAnchor),
            stack.leadingAnchor.constraint(equalTo: view.leadingAnchor)
        ])
        view.window?.recalculateKeyViewLoop()
    }

    func updateNotice(_ message: String?, isError: Bool, details action: (() -> Void)?, popover: NSPopover) {
        noticeAction = action
        notice.stringValue = message ?? ""
        notice.toolTip = message
        notice.textColor = isError ? .systemRed : .secondaryLabelColor
        details.isHidden = action == nil
        guard let stack else { return }
        if message != nil && noticeBar.superview == nil {
            stack.insertArrangedSubview(noticeBar, at: 3)
            noticeBar.translatesAutoresizingMaskIntoConstraints = false
            noticeBar.widthAnchor.constraint(equalTo: stack.widthAnchor).isActive = true
        } else if message == nil {
            noticeBar.removeFromSuperview()
        }
        let size = NSSize(width: 348, height: ceil(stack.fittingSize.height))
        if popover.contentSize != size { popover.contentSize = size }
    }
}

final class ActionMenuItem: NSMenuItem {
    private let handler: () -> Void

    init(_ title: String, enabled: Bool = true, action: @escaping () -> Void) {
        handler = action
        super.init(title: title, action: nil, keyEquivalent: "")
        target = self
        self.action = #selector(invoke)
        isEnabled = enabled
    }

    required init(coder: NSCoder) { fatalError("init(coder:) is unavailable") }
    @objc private func invoke() { handler() }
}
