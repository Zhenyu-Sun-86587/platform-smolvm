import SwiftUI

struct InlineCards: View {
    let store: MenuStore

    var body: some View {
        if let error = store.inlineError {
            card(title: error.title, symbol: "exclamationmark.triangle.fill", message: error.message) {
                if let retry = error.openInTerminal { Button("Open in Terminal", action: retry) }
                Button("Dismiss") { store.inlineError = nil }
            }
        }
        if let prompt = store.confirmation {
            card(title: prompt.title, symbol: prompt.symbol, message: prompt.message) {
                Button("Cancel") { store.confirmation = nil }
                Button(role: .destructive) {
                    store.confirmation = nil
                    prompt.perform()
                } label: { Text(prompt.button) }
                .buttonStyle(.borderedProminent).tint(.red)
            }
        }
    }

    private func card<Buttons: View>(title: String, symbol: String, message: String,
                                     @ViewBuilder buttons: () -> Buttons) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Image(systemName: symbol).foregroundStyle(.red)
                Text(title).bold()
            }
            ViewThatFits(in: .vertical) {
                Text(message).textSelection(.enabled).fixedSize(horizontal: false, vertical: true)
                ScrollView { Text(message).textSelection(.enabled).frame(maxWidth: .infinity, alignment: .leading) }
                    .frame(height: 100)
            }
            .frame(maxHeight: 100, alignment: .topLeading)
            .fixedSize(horizontal: false, vertical: true)
            HStack { Spacer(); buttons() }.buttonStyle(.bordered)
        }
        .padding(12)
        .background(Color.red.opacity(0.10), in: RoundedRectangle(cornerRadius: 10))
        .overlay(RoundedRectangle(cornerRadius: 10).strokeBorder(Color.red.opacity(0.28)))
        .padding(8)
    }
}

struct FeedbackStrip: View {
    let store: MenuStore

    var body: some View {
        if let message = store.busy ?? store.feedback {
            HStack(spacing: 7) {
                if store.busy != nil { ProgressView().controlSize(.small) }
                Text(message).font(.callout).lineLimit(2)
                Spacer()
            }
            .padding(.horizontal, 12).padding(.vertical, 6)
        }
    }
}
