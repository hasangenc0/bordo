import SwiftUI
import UIKit

/// Confirms and runs removal of a server that setup created.
struct ServerRemovalView<M: ServerRemovalModel>: View {
    @ObservedObject var model: M
    let serverName: String
    /// Called when the screen should go away. `removed` is true after a successful removal.
    let close: (_ removed: Bool) -> Void

    @State private var busy = false
    @State private var confirmForget = false

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 20) { content }
                    .padding(20).frame(maxWidth: 560, alignment: .leading).frame(maxWidth: .infinity)
            }
            .screenBackground()
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                if canClose { ToolbarItem(placement: .cancellationAction) { Button("Close") { close(false) } } }
            }
        }
        .interactiveDismissDisabled(!canClose)
        .onChange(of: model.step) { _, new in
            if new == .done { UINotificationFeedbackGenerator().notificationOccurred(.success) }
            if case .failed = new { UINotificationFeedbackGenerator().notificationOccurred(.error) }
        }
    }

    private var canClose: Bool {
        if case .removing = model.step { return false }
        return model.step != .done
    }

    @ViewBuilder private var content: some View {
        switch model.step {
        case .confirm:
            Image(systemName: "trash").font(.largeTitle).foregroundStyle(Theme.danger).accessibilityHidden(true)
            Text("Remove \(serverName)?").font(.title.bold()).accessibilityAddTraits(.isHeader)
            Text("This permanently deletes:").foregroundStyle(.secondary)
            VStack(alignment: .leading, spacing: 10) {
                item("The server and everything stored on it")
                item("Any machines Bordo added for your apps, and their firewalls")
                item("Its firewall")
                item("The private connection to it")
                item("Its web address")
            }
            .card()
            Text("This cannot be undone. Your apps and their data will be gone.").font(.subheadline.weight(.semibold))
            Button(role: .destructive) {
                busy = true
                Task { await model.remove(); busy = false }
            } label: { Text("Remove everything").fontWeight(.semibold).frame(maxWidth: .infinity, minHeight: 28) }
                .buttonStyle(.destructivePrimary).disabled(busy)
                .accessibilityHint("Permanently deletes the server and its data")
        case .removing(let p):
            Text("Removing your server").font(.title.bold()).accessibilityAddTraits(.isHeader)
            VStack(alignment: .leading, spacing: 12) {
                ProgressView(value: min(max(p.fraction, 0), 1)).tint(Theme.danger).scaleEffect(y: 2)
                Text(p.label).font(.headline)
            }
            .card()
            .accessibilityElement(children: .ignore)
            .accessibilityLabel("\(p.label), \(SetupLogic.percentText(p.fraction)) done")
            Text("This usually takes a minute or two.").font(.subheadline).foregroundStyle(.secondary)
        case .done:
            Image(systemName: "checkmark.circle.fill").font(.system(size: 56)).foregroundStyle(Theme.success).accessibilityHidden(true)
            Text("Server removed").font(.title.bold()).accessibilityAddTraits(.isHeader)
            Text("Everything was deleted and you won't be billed for it any more.").foregroundStyle(.secondary)
            Button { close(true) } label: { Text("Done").fontWeight(.semibold).frame(maxWidth: .infinity, minHeight: 28) }
                .buttonStyle(.primary)
        case .failed(let f):
            Image(systemName: "exclamationmark.triangle").font(.largeTitle).foregroundStyle(Theme.warning).accessibilityHidden(true)
            Text(f.title).font(.title.bold()).accessibilityAddTraits(.isHeader)
            Text(f.message).foregroundStyle(.secondary)
            if f.canRetry {
                Button { busy = true; Task { await model.remove(); busy = false } } label: {
                    Text("Try again").fontWeight(.semibold).frame(maxWidth: .infinity, minHeight: 28)
                }
                .buttonStyle(.primary).disabled(busy)
            }
            Button("Close") { close(false) }.buttonStyle(.soft)
            // A way out for a server that is beyond saving from here (already deleted in Hetzner, a
            // Cloudflare account that is gone). The server is not deleted: the user is told so.
            VStack(alignment: .leading, spacing: 8) {
                Button("Remove from this phone only", role: .destructive) { confirmForget = true }
                    .font(.subheadline)
                Text("Only forgets the server here. Anything still in Hetzner or Cloudflare keeps running and keeps costing money until you delete it there.")
                    .font(.caption).foregroundStyle(.secondary)
            }
            .alert("Remove from this phone only?", isPresented: $confirmForget) {
                Button("Remove from this phone", role: .destructive) { model.forgetOnThisPhone(); close(true) }
                Button("Cancel", role: .cancel) {}
            } message: {
                Text("The server, firewall, tunnel and web address are not deleted. Check Hetzner and Cloudflare afterwards.")
            }
        }
    }

    private func item(_ text: String) -> some View {
        HStack(alignment: .top, spacing: 12) {
            Image(systemName: "xmark.circle").foregroundStyle(Theme.danger).accessibilityHidden(true)
            Text(text).fixedSize(horizontal: false, vertical: true)
        }
        .accessibilityElement(children: .combine)
    }
}

#Preview("Confirm") { ServerRemovalView(model: FakeServerRemovalModel(step: .confirm), serverName: "agent.example.com", close: { _ in }) }
#Preview("Removing") {
    ServerRemovalView(model: FakeServerRemovalModel(step: .removing(SetupProgress(label: "Deleting the server", fraction: 0.5))), serverName: "agent.example.com", close: { _ in })
}
#Preview("Done") { ServerRemovalView(model: FakeServerRemovalModel(step: .done), serverName: "agent.example.com", close: { _ in }) }
#Preview("Failed") {
    ServerRemovalView(model: FakeServerRemovalModel(step: .failed(SetupFailure(title: "Couldn't finish", message: "Hetzner didn't answer. Nothing else was touched.", canRetry: true))), serverName: "agent.example.com", close: { _ in })
}
