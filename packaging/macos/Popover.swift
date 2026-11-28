import AppKit

final class ActionButton: NSButton {
    private let handler: (ActionButton) -> Void

    init(_ title: String, symbol: String? = nil, handler: @escaping (ActionButton) -> Void) {
        self.handler = handler
        super.init(frame: .zero)
        self.title = title
        if let symbol, let image = NSImage(systemSymbolName: symbol, accessibilityDescription: title) {
            self.image = image
            imagePosition = title.isEmpty ? .imageOnly : .imageLeading
        }
        bezelStyle = .rounded
        controlSize = .small
        setButtonType(.momentaryPushIn)
        target = self
        action = #selector(invoke)
        setContentHuggingPriority(.required, for: .horizontal)
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) is unavailable") }

    @objc private func invoke() { handler(self) }
}

@MainActor
func label(_ text: String, size: CGFloat = NSFont.smallSystemFontSize, weight: NSFont.Weight = .regular,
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
func separator() -> NSBox {
    let box = NSBox()
    box.boxType = .separator
    box.heightAnchor.constraint(equalToConstant: 1).isActive = true
    return box
}

@MainActor
func filler() -> NSView {
    let view = NSView()
    view.setContentHuggingPriority(.defaultLow, for: .horizontal)
    return view
}

private final class FlippedView: NSView {
    override var isFlipped: Bool { true }
}

final class ScrollColumn: NSScrollView {
    private let document = FlippedView()
    private var rows: NSStackView?

    init(_ views: [NSView] = []) {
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
        replaceRows(views)
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) is unavailable") }

    func replaceRows(_ views: [NSView], preservingScroll: Bool = false) {
        let oldOrigin = contentView.bounds.origin
        rows?.removeFromSuperview()
        let stack = column(views, spacing: 5)
        rows = stack
        stack.translatesAutoresizingMaskIntoConstraints = false
        document.addSubview(stack)
        NSLayoutConstraint.activate([
            stack.leadingAnchor.constraint(equalTo: document.leadingAnchor),
            stack.trailingAnchor.constraint(equalTo: document.trailingAnchor),
            stack.topAnchor.constraint(equalTo: document.topAnchor),
            stack.bottomAnchor.constraint(equalTo: document.bottomAnchor)
        ])
        guard bounds.width > 0 else { return }
        layoutSubtreeIfNeeded()
        let maxOffset = max(0, document.frame.height - contentView.bounds.height)
        contentView.scroll(to: NSPoint(x: 0, y: preservingScroll ? min(oldOrigin.y, maxOffset) : 0))
        reflectScrolledClipView(contentView)
    }
}

final class WorkspaceRow: NSView {
    private let background = NSBox()
    private let actions: [NSButton]
    private var tracking: NSTrackingArea?

    init(_ machine: Machine, actions: [NSButton]) {
        self.actions = actions
        super.init(frame: .zero)
        actions.forEach { $0.alphaValue = 0.84 }

        let dot = NSImageView()
        dot.image = NSImage(systemSymbolName: "circle.fill", accessibilityDescription: nil)
        switch machine.powerState {
        case "running": dot.contentTintColor = .systemGreen
        case "standby": dot.contentTintColor = .systemOrange
        case "hibernated": dot.contentTintColor = .systemBlue
        default: dot.contentTintColor = .tertiaryLabelColor
        }
        dot.setAccessibilityElement(false)
        dot.widthAnchor.constraint(equalToConstant: 9).isActive = true
        dot.heightAnchor.constraint(equalToConstant: 9).isActive = true

        let name = label(machine.name, size: 13, weight: .semibold)
        name.toolTip = machine.name
        let description = [machine.status, machine.resources?.description ?? ""]
            .filter { !$0.isEmpty }.joined(separator: " · ")
        let subtitle = label(description, color: .secondaryLabelColor)
        subtitle.toolTip = description
        let details = column([name, subtitle], spacing: 2)
        details.setContentHuggingPriority(.defaultLow, for: .horizontal)
        details.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)

        let controls = row([dot, details] + actions, spacing: 7)
        controls.translatesAutoresizingMaskIntoConstraints = false
        background.boxType = .custom
        background.borderType = .noBorder
        background.cornerRadius = 8
        background.fillColor = .quaternaryLabelColor.withAlphaComponent(0.07)
        background.translatesAutoresizingMaskIntoConstraints = false
        addSubview(background)
        addSubview(controls)

        NSLayoutConstraint.activate([
            background.leadingAnchor.constraint(equalTo: leadingAnchor),
            background.trailingAnchor.constraint(equalTo: trailingAnchor),
            background.topAnchor.constraint(equalTo: topAnchor),
            background.bottomAnchor.constraint(equalTo: bottomAnchor),
            controls.leadingAnchor.constraint(equalTo: leadingAnchor, constant: 9),
            controls.trailingAnchor.constraint(equalTo: trailingAnchor, constant: -7),
            controls.topAnchor.constraint(equalTo: topAnchor, constant: 7),
            controls.bottomAnchor.constraint(equalTo: bottomAnchor, constant: -7),
            heightAnchor.constraint(greaterThanOrEqualToConstant: 46)
        ])
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) is unavailable") }

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        if let tracking { removeTrackingArea(tracking) }
        let region = NSTrackingArea(rect: bounds, options: [.mouseEnteredAndExited, .activeInKeyWindow, .inVisibleRect],
                                    owner: self, userInfo: nil)
        addTrackingArea(region)
        tracking = region
    }

    override func mouseEntered(with event: NSEvent) {
        background.fillColor = .controlAccentColor.withAlphaComponent(0.14)
        actions.forEach { $0.alphaValue = 1 }
    }

    override func mouseExited(with event: NSEvent) {
        background.fillColor = .quaternaryLabelColor.withAlphaComponent(0.07)
        actions.forEach { $0.alphaValue = 0.84 }
    }
}

final class MenuPopover: NSViewController {
    static let contentSize = NSSize(width: 455, height: 440)

    private let identity = label("", size: 12, weight: .medium)
    private let daemon = label("", color: .secondaryLabelColor)
    private let running = label("", size: 12, weight: .semibold, color: .controlAccentColor)
    private let bodyContainer = NSView()
    private let footerContainer = NSView()
    private let notice = label("", color: .secondaryLabelColor)
    private lazy var noticeDetails = ActionButton("Details…") { [weak self] _ in self?.noticeAction?() }
    private lazy var noticeRow = row([notice, filler(), noticeDetails])
    private var noticeAction: (() -> Void)?
    private let refresh: ActionButton
    private var body: NSView?
    private var footer: NSView?

    init(refresh: @escaping () -> Void) {
        self.refresh = ActionButton("", symbol: "arrow.clockwise") { _ in refresh() }
        super.init(nibName: nil, bundle: nil)
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) is unavailable") }

    override func loadView() {
        refresh.toolTip = "Refresh"
        refresh.setAccessibilityLabel("Refresh")

        let brand = label("Sandbox Platform", size: 18, weight: .semibold)
        let title = row([brand, filler(), running, refresh], spacing: 9)
        let header = column([title, row([identity, filler(), daemon], spacing: 10)], spacing: 4)
        let stack = column([header, separator(), bodyContainer, noticeRow, separator(), footerContainer], spacing: 10)
        stack.translatesAutoresizingMaskIntoConstraints = false
        view = NSView(frame: NSRect(origin: .zero, size: Self.contentSize))
        view.addSubview(stack)
        NSLayoutConstraint.activate([
            stack.leadingAnchor.constraint(equalTo: view.leadingAnchor, constant: 14),
            stack.trailingAnchor.constraint(equalTo: view.trailingAnchor, constant: -14),
            stack.topAnchor.constraint(equalTo: view.topAnchor, constant: 15),
            stack.bottomAnchor.constraint(equalTo: view.bottomAnchor, constant: -12)
        ])
    }

    func updateHeader(profile: String, origin: URL?, daemon: String, count: Int?, busy: Bool) {
        let endpoint = origin.map { url in
            let host = url.host ?? url.absoluteString
            return url.port.map { "\(host):\($0)" } ?? host
        }
        identity.stringValue = [profile, endpoint ?? ""].filter { !$0.isEmpty }.joined(separator: " · ")
        identity.toolTip = identity.stringValue
        self.daemon.stringValue = daemon
        self.daemon.toolTip = daemon
        running.stringValue = count.map { "\($0) running" } ?? ""
        refresh.isEnabled = !busy
    }

    func updateNotice(_ message: String?, isError: Bool) {
        notice.stringValue = message ?? ""
        notice.toolTip = message
        notice.textColor = isError ? .systemRed : .secondaryLabelColor
        noticeRow.isHidden = message == nil
    }

    func setNoticeAction(_ action: (() -> Void)?) {
        noticeAction = action
        noticeDetails.isHidden = action == nil
    }

    func setPage(body: NSView, footer: NSView) {
        _ = view
        self.body?.removeFromSuperview()
        self.footer?.removeFromSuperview()
        self.body = body
        self.footer = footer
        Self.fill(bodyContainer, with: body)
        Self.fill(footerContainer, with: footer)
        view.window?.recalculateKeyViewLoop()
    }

    private static func fill(_ container: NSView, with content: NSView) {
        content.translatesAutoresizingMaskIntoConstraints = false
        container.addSubview(content)
        NSLayoutConstraint.activate([
            content.leadingAnchor.constraint(equalTo: container.leadingAnchor),
            content.trailingAnchor.constraint(equalTo: container.trailingAnchor),
            content.topAnchor.constraint(equalTo: container.topAnchor),
            content.bottomAnchor.constraint(equalTo: container.bottomAnchor)
        ])
    }
}
