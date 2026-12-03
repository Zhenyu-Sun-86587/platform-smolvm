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

final class PrimaryButton: ActionButton {
    override var intrinsicContentSize: NSSize {
        NSSize(width: super.intrinsicContentSize.width + 24, height: 26)
    }

    override func draw(_ dirtyRect: NSRect) {
        let color: NSColor = hasDestructiveAction ? .systemRed : .labelColor
        let fill = isEnabled ? color.withAlphaComponent(isHighlighted ? 0.76 : 1) : NSColor.disabledControlTextColor
        fill.setFill()
        NSBezierPath(roundedRect: bounds, xRadius: 6, yRadius: 6).fill()
        let text = NSAttributedString(string: title, attributes: [
            .font: NSFont.systemFont(ofSize: 12.5, weight: .semibold),
            .foregroundColor: hasDestructiveAction ? NSColor.white : NSColor.windowBackgroundColor
        ])
        let size = text.size()
        text.draw(at: NSPoint(x: (bounds.width - size.width) / 2, y: (bounds.height - size.height) / 2))
    }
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
func tagView(_ text: String) -> NSView {
    let badge = box(radius: 3, border: 1)
    let title = label(text, size: 9.5, weight: .medium, color: .secondaryLabelColor)
    title.setContentCompressionResistancePriority(.required, for: .horizontal)
    pin(title, in: badge, x: 4, y: 1)
    return badge
}

private final class Hairline: NSView {
    override func draw(_ dirtyRect: NSRect) {
        NSColor.labelColor.withAlphaComponent(0.14).setFill()
        dirtyRect.fill()
    }
}

@MainActor
func separator() -> NSView {
    let view = Hairline()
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

final class MachineRow: NSView {
    private static let runningTextColor = NSColor(name: nil) { _ in
        NSColor.systemGreen.blended(withFraction: 0.45, of: .labelColor) ?? .labelColor
    }
    private let pill: NSView
    private let controls: NSStackView
    private let presentActions: (NSButton) -> Void
    private var tracking: NSTrackingArea?
    private var menuOpen = false
    private var hovered = false

    private lazy var rowButton = ActionButton("", plain: true) { [weak self] _ in self?.openMenu() }
    private lazy var more = iconButton("ellipsis", "Machine actions") { [weak self] _ in self?.openMenu() }

    init(_ machine: Machine, shortcuts: [NSButton], presentActions: @escaping (NSButton) -> Void) {
        self.presentActions = presentActions
        controls = row(shortcuts, spacing: 8)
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
        let name = label(machine.name, size: 13, weight: .medium)
        name.toolTip = machine.name
        let details = column([row([name, tagView(machine.badge), filler()]), label(machine.resources?.description ?? "",
                             size: 11.5, color: .secondaryLabelColor)], spacing: 2)

        let isNeutral = machine.operationInProgress || !["running", "standby", "hibernated"].contains(machine.powerState)
        let running = machine.powerState == "running"
        let fill = color.withAlphaComponent(running ? 0.08 : 0.13)
        let textColor = running ? Self.runningTextColor : color
        pill = box(fill: isNeutral ? .quaternaryLabelColor : fill, radius: 6)
        super.init(frame: .zero)
        let status = label(machine.status, size: 11.5, weight: .medium, color: isNeutral ? .secondaryLabelColor : textColor)
        status.alignment = .center
        status.setContentCompressionResistancePriority(.required, for: .horizontal)
        pin(status, in: pill, x: 7, y: 3)
        pill.heightAnchor.constraint(equalToConstant: 22).isActive = true
        more.setAccessibilityLabel("More actions for \(machine.name)")
        more.contentTintColor = .labelColor
        controls.addArrangedSubview(more)
        controls.setContentCompressionResistancePriority(.required, for: .horizontal)
        controls.isHidden = true
        rowButton.setAccessibilityLabel("\(machine.name), \(machine.status). Machine actions")
        pin(rowButton, in: self)
        pin(row([dot, details, pill, controls], spacing: 9), in: self, x: 14)
        heightAnchor.constraint(equalToConstant: 54).isActive = true
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) is unavailable") }

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        if tracking == nil {
            let area = NSTrackingArea(rect: .zero, options: [.activeAlways, .mouseEnteredAndExited, .inVisibleRect],
                                      owner: self, userInfo: nil)
            addTrackingArea(area)
            tracking = area
        }
        updatePointer()
    }

    private func updatePointer() {
        hovered = window.map { $0.isVisible && visibleRect.contains(convert($0.mouseLocationOutsideOfEventStream, from: nil)) } ?? false
        updateControls()
    }

    override func mouseEntered(with event: NSEvent) { hovered = true; updateControls() }
    override func mouseExited(with event: NSEvent) { hovered = false; updateControls() }

    private func updateControls() {
        let active = hovered || menuOpen
        guard pill.isHidden != active else { return }
        pill.isHidden = active
        controls.isHidden = !active
        needsDisplay = true
    }

    override func draw(_ dirtyRect: NSRect) {
        guard hovered || menuOpen else { return }
        NSColor.labelColor.withAlphaComponent(0.06).setFill()
        NSBezierPath(roundedRect: bounds.insetBy(dx: 6, dy: 3), xRadius: 8, yRadius: 8).fill()
    }

    override func hitTest(_ point: NSPoint) -> NSView? {
        guard let hit = super.hitTest(point) else { return nil }
        return controls.arrangedSubviews.first { hit === $0 || hit.isDescendant(of: $0) } ?? rowButton
    }

    override func rightMouseDown(with event: NSEvent) { openMenu() }

    private func openMenu() {
        menuOpen = true
        updateControls()
        layoutSubtreeIfNeeded()
        presentActions(more)
        menuOpen = false
        updatePointer()
    }
}

final class SizePicker: NSView {
    private(set) var selection = MachineSize.standard
    private var cards: [(MachineSize, NSButton, NSBox)] = []

    init() {
        super.init(frame: .zero)
        for size in MachineSize.presets {
            let card = SurfaceButton("", plain: true) { [weak self] _ in self?.select(size) }
            let border = box(radius: 8, border: 1)
            pin(border, in: card)
            let title = label(size.title, size: 12.5, weight: .medium)
            title.alignment = .center
            pin(row([title]), in: card, x: 6)
            card.setAccessibilityLabel(size.title)
            card.heightAnchor.constraint(equalToConstant: 44).isActive = true
            cards.append((size, card, border))
        }
        let buttons = cards.map { $0.1 }
        let rows = stride(from: 0, to: buttons.count, by: 2).map { start in
            let pair = row(Array(buttons[start...].prefix(2)), spacing: 6)
            pair.distribution = .fillEqually
            return pair
        }
        pin(column(rows, spacing: 6), in: self)
        select(.standard)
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

final class MenuPanel: NSPanel {
    static let width: CGFloat = 348
    var dismissInlineCard: (() -> Bool)?
    private weak var anchor: NSStatusBarButton?
    private var globalMonitor: Any?
    private var localMonitor: Any?
    private var trackingMenus = Set<ObjectIdentifier>()

    init() {
        super.init(contentRect: NSRect(x: 0, y: 0, width: Self.width, height: 140),
                   styleMask: [.borderless], backing: .buffered, defer: false)
        isReleasedWhenClosed = false
        isOpaque = false
        backgroundColor = .clear
        hasShadow = true
        level = .floating
        hidesOnDeactivate = false
        collectionBehavior = [.moveToActiveSpace, .fullScreenAuxiliary]
    }

    override var canBecomeKey: Bool { true }

    func present(at button: NSStatusBarButton?) {
        anchor = button
        position(size: frame.size)
        if isVisible {
            makeKeyAndOrderFront(nil)
            return
        }
        let center = NotificationCenter.default
        center.addObserver(self, selector: #selector(menuBegan(_:)), name: NSMenu.didBeginTrackingNotification, object: nil)
        center.addObserver(self, selector: #selector(menuEnded(_:)), name: NSMenu.didEndTrackingNotification, object: nil)
        globalMonitor = NSEvent.addGlobalMonitorForEvents(matching: [.leftMouseDown, .rightMouseDown]) { [weak self] _ in
            guard let self, self.trackingMenus.isEmpty else { return }
            self.dismiss()
        }
        localMonitor = NSEvent.addLocalMonitorForEvents(matching: [.leftMouseDown, .rightMouseDown, .keyDown]) { [weak self] event in
            guard let self, self.trackingMenus.isEmpty else { return event }
            if event.type == .keyDown {
                if event.keyCode == 53 && event.window === self {
                    if self.dismissInlineCard?() != true { self.dismiss() }
                    return nil
                }
            } else if let window = event.window, window !== self.anchor?.window, !self.contains(window) {
                self.dismiss()
            }
            return event
        }
        makeKeyAndOrderFront(nil)
    }

    private func contains(_ window: NSWindow) -> Bool {
        var current: NSWindow? = window
        while let child = current {
            if child === self { return true }
            current = child.parent
        }
        return false
    }

    func position(size: NSSize) {
        let buttonRect = anchor.flatMap { $0.window?.convertToScreen($0.convert($0.bounds, to: nil)) }
        guard let screen = anchor?.window?.screen ?? NSScreen.main else { return }
        let visible = screen.visibleFrame
        let centerX = buttonRect?.midX ?? visible.midX
        let x = min(max(centerX - size.width / 2, visible.minX), visible.maxX - size.width)
        let top = min(buttonRect?.minY ?? visible.maxY, visible.maxY) - 6
        let rect = NSRect(x: x.rounded(), y: top - size.height, width: size.width, height: size.height)
        if frame != rect { setFrame(rect, display: isVisible) }
    }

    @objc private func menuBegan(_ note: Notification) {
        if let menu = note.object as? NSMenu { trackingMenus.insert(ObjectIdentifier(menu)) }
    }

    @objc private func menuEnded(_ note: Notification) {
        if let menu = note.object as? NSMenu { trackingMenus.remove(ObjectIdentifier(menu)) }
    }

    override func resignKey() {
        super.resignKey()
        // Let AppKit establish the new key window and enter any menu tracking loop.
        DispatchQueue.main.async { [weak self] in
            guard let self, self.isVisible, !self.isKeyWindow, self.trackingMenus.isEmpty else { return }
            if let key = NSApp.keyWindow, self.contains(key) { return }
            self.dismiss()
        }
    }

    func dismiss() {
        if let globalMonitor { NSEvent.removeMonitor(globalMonitor) }
        if let localMonitor { NSEvent.removeMonitor(localMonitor) }
        globalMonitor = nil
        localMonitor = nil
        NotificationCenter.default.removeObserver(self, name: NSMenu.didBeginTrackingNotification, object: nil)
        NotificationCenter.default.removeObserver(self, name: NSMenu.didEndTrackingNotification, object: nil)
        trackingMenus.removeAll()
        orderOut(nil)
        _ = dismissInlineCard?()
    }
}

final class MenuDashboard: NSViewController {
    private var stack: NSStackView?
    private(set) var inlineCard: NSView?
    private let notice = label("", size: 11.5, color: .secondaryLabelColor)
    private lazy var noticeBar = bar([notice, details], height: 28)
    private lazy var details = ActionButton("Details…", plain: true) { [weak self] _ in self?.noticeAction?() }
    private var noticeAction: (() -> Void)?

    override func loadView() {
        let radius: CGFloat = 16
        let glass = NSVisualEffectView(frame: NSRect(x: 0, y: 0, width: MenuPanel.width, height: 140))
        glass.material = .popover
        glass.blendingMode = .behindWindow
        glass.state = .active
        glass.wantsLayer = true
        glass.layer?.cornerRadius = radius
        glass.layer?.masksToBounds = true
        // Shape the behind-window material and the panel's shadow as the content resizes.
        let side = 2 * radius + 1
        let mask = NSImage(size: NSSize(width: side, height: side), flipped: false) { rect in
            NSColor.black.setFill()
            NSBezierPath(roundedRect: rect, xRadius: radius, yRadius: radius).fill()
            return true
        }
        mask.capInsets = NSEdgeInsets(top: radius, left: radius, bottom: radius, right: radius)
        mask.resizingMode = .stretch
        glass.maskImage = mask
        let outline = box(fill: NSColor.windowBackgroundColor.withAlphaComponent(0.38), radius: radius, border: 0.75)
        outline.borderColor = NSColor.labelColor.withAlphaComponent(0.18)
        pin(outline, in: glass)
        view = glass
    }

    func setPage(header: NSView, body: NSView, footer: NSView?) {
        stack?.removeFromSuperview()
        noticeBar.removeFromSuperview()
        var views = [header, separator()]
        if let inlineCard { views.append(inlineCard) }
        views.append(body)
        if let footer { views += [separator(), footer] }
        let stack = column(views, spacing: 0)
        self.stack = stack
        stack.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(stack)
        NSLayoutConstraint.activate([
            stack.widthAnchor.constraint(equalToConstant: MenuPanel.width),
            stack.topAnchor.constraint(equalTo: view.topAnchor),
            stack.leadingAnchor.constraint(equalTo: view.leadingAnchor)
        ])
        view.window?.recalculateKeyViewLoop()
    }

    func setInlineCard(_ card: NSView?) {
        inlineCard?.removeFromSuperview()
        inlineCard = card
        guard let card, let stack else { return }
        card.translatesAutoresizingMaskIntoConstraints = false
        stack.insertArrangedSubview(card, at: 2)
        card.widthAnchor.constraint(equalTo: stack.widthAnchor).isActive = true
        view.window?.recalculateKeyViewLoop()
    }

    func showCard(title: String, message: String, symbol: String, buttons: [NSButton]) {
        let card = box(fill: NSColor.systemRed.withAlphaComponent(0.09), radius: 10, border: 1)
        card.borderColor = NSColor.systemRed.withAlphaComponent(0.35)
        let icon = NSImageView()
        icon.image = NSImage(systemSymbolName: symbol, accessibilityDescription: nil)
        icon.symbolConfiguration = .init(pointSize: 13, weight: .semibold)
        icon.contentTintColor = .systemRed
        icon.setContentHuggingPriority(.required, for: .horizontal)
        let heading = label(title, size: 13, weight: .bold, wrapping: true)
        let body = label(message, size: 12, color: .labelColor.withAlphaComponent(0.85), wrapping: true)
        heading.maximumNumberOfLines = 2
        heading.toolTip = title
        body.maximumNumberOfLines = 8
        body.toolTip = message
        // Supply the wrap width before the panel measures its new fitting height.
        body.preferredMaxLayoutWidth = MenuPanel.width - 40
        heading.preferredMaxLayoutWidth = body.preferredMaxLayoutWidth - 24
        let controls = row([filler()] + buttons, spacing: 8)
        pin(column([row([icon, heading]), body, controls], spacing: 8), in: card, x: 10, y: 10)
        setInlineCard(padded(card, x: 10, y: 8))
    }

    func updateNotice(_ message: String?, isError: Bool, details action: (() -> Void)?, panel: MenuPanel) {
        noticeAction = action
        notice.stringValue = message ?? ""
        notice.toolTip = message
        notice.textColor = isError ? .systemRed : .secondaryLabelColor
        details.isHidden = action == nil
        guard let stack else { return }
        if message != nil && noticeBar.superview == nil {
            stack.insertArrangedSubview(noticeBar, at: inlineCard == nil ? 3 : 4)
            noticeBar.translatesAutoresizingMaskIntoConstraints = false
            noticeBar.widthAnchor.constraint(equalTo: stack.widthAnchor).isActive = true
        } else if message == nil {
            noticeBar.removeFromSuperview()
        }
        panel.position(size: NSSize(width: MenuPanel.width, height: ceil(stack.fittingSize.height)))
    }
}

final class ActionMenuItem: NSMenuItem {
    private let handler: @MainActor () -> Void

    init(_ title: String, enabled: Bool = true, action: @escaping @MainActor () -> Void) {
        handler = action
        super.init(title: title, action: nil, keyEquivalent: "")
        target = self
        self.action = #selector(invoke)
        isEnabled = enabled
    }

    required init(coder: NSCoder) { fatalError("init(coder:) is unavailable") }
    @MainActor @objc private func invoke() { handler() }
}
