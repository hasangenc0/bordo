import SwiftUI

/// The MCP catalog: tap a server to connect it. No names, addresses or headers to type.
struct CatalogView: View {
    @StateObject private var model: CatalogModel

    init(api: any ConnectAPI, mcp: MCPListModel) {
        _model = StateObject(wrappedValue: CatalogModel(api: api, mcp: mcp))
    }

    var body: some View {
        List {
            if let e = model.error { ErrorBanner(message: e).listRowInsets(.init()).listRowBackground(Color.clear) }
            if !model.loaded && model.error == nil {
                HStack { ProgressView(); Text("Loading the catalog…").foregroundStyle(.secondary) }
            }
            ForEach(model.groups) { group in
                Section(group.category) {
                    ForEach(group.entries) { entry in
                        CatalogRow(entry: entry, status: model.status(of: entry)) { Task { await model.tap(entry) } }
                    }
                }
            }
            if model.loaded && model.error == nil && model.groups.isEmpty {
                Text(model.search.isEmpty ? "The catalog is empty." : "Nothing matches “\(model.search)”.")
                    .foregroundStyle(.secondary)
            }
            Section {
            } footer: {
                Text("Servers that change something outside Bordo ask for your approval each time. Sign-in happens on the service's own page; Bordo never sees your password.")
            }
        }
        .navigationTitle("Add from catalog")
        .navigationBarTitleDisplayMode(.inline)
        .searchable(text: $model.search, prompt: "Search servers")
        .refreshable { await model.load() }
        .task { await model.load() }
        .sheet(item: $model.tokenEntry, onDismiss: { model.cancelTokenSheet() }) { entry in
            CatalogTokenSheet(model: model, entry: entry)
        }
    }
}

// MARK: Row

private struct CatalogRow: View {
    let entry: CatalogEntry
    let status: CatalogRowStatus
    let tap: () -> Void

    var body: some View {
        if tappable {
            Button(action: tap) { content }.buttonStyle(.plain)
        } else {
            content
        }
    }

    /// Connected, added, busy and unsupported rows are read-only: a tap never changes a working server.
    private var tappable: Bool {
        switch status {
        case .available, .needsSignIn, .failed: return true
        case .working, .connected, .added, .unsupported: return false
        }
    }

    private var content: some View {
        HStack(alignment: .center, spacing: 12) {
            CatalogAvatar(entry: entry)
            VStack(alignment: .leading, spacing: 3) {
                Text(entry.name).font(.headline)
                if !entry.description.isEmpty {
                    Text(entry.description).font(.subheadline).foregroundStyle(.secondary).lineLimit(2)
                }
                if case .failed(let message) = status {
                    Text(message).font(.caption).foregroundStyle(.red).lineLimit(3)
                }
                if case .unsupported = status {
                    Text("Needs a newer version of the app.").font(.caption).foregroundStyle(.secondary)
                }
            }
            Spacer(minLength: 8)
            trailing
        }
        .contentShape(Rectangle())
        .opacity(status == .unsupported ? 0.5 : 1)
        .accessibilityElement(children: .combine)
    }

    @ViewBuilder private var trailing: some View {
        switch status {
        case .available:
            Image(systemName: "plus.circle.fill").font(.title3).foregroundStyle(.tint)
                .accessibilityLabel("Connect")
        case .working:
            ProgressView()
        case .connected(let tools):
            VStack(alignment: .trailing, spacing: 2) {
                HStack(spacing: 4) {
                    Image(systemName: "checkmark.circle.fill")
                    Text("Connected")
                }
                .font(.caption.weight(.medium)).foregroundStyle(.green)
                if let tools { Text("\(tools) tool\(tools == 1 ? "" : "s")").font(.caption2).foregroundStyle(.secondary) }
            }
        case .needsSignIn:
            pill("Sign in", color: .orange)
        case .failed:
            pill("Retry", color: .red)
        case .added(let label):
            Text(label).font(.caption).foregroundStyle(.secondary)
        case .unsupported:
            EmptyView()
        }
    }

    private func pill(_ text: String, color: Color) -> some View {
        Text(text).font(.caption.weight(.semibold)).foregroundStyle(color)
            .padding(.horizontal, 10).padding(.vertical, 5)
            .background(color.opacity(0.14), in: Capsule())
    }
}

/// A letter on a tinted circle. The colour comes from the entry's id, so it never changes.
private struct CatalogAvatar: View {
    let entry: CatalogEntry
    var body: some View {
        let tint = Color(hue: entry.hue, saturation: 0.65, brightness: 0.8)
        Text(entry.monogram)
            .font(.system(.title3, design: .rounded).weight(.semibold))
            .foregroundStyle(tint)
            .frame(width: 40, height: 40)
            .background(tint.opacity(0.16), in: Circle())
            .accessibilityHidden(true)
    }
}

// MARK: Token sheet

/// For servers that sign in with a token you create yourself (GitHub). The token goes to the server
/// once and is emptied from this field before the request leaves.
private struct CatalogTokenSheet: View {
    @ObservedObject var model: CatalogModel
    let entry: CatalogEntry
    @Environment(\.dismiss) private var dismiss

    private var spec: CatalogToken { entry.token ?? .fallback }

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    if let link = spec.createLink {
                        Link(destination: link) { Label("Open \(entry.name) to create a token", systemImage: "arrow.up.right.square") }
                    }
                    if !spec.help.isEmpty { Text(spec.help).font(.footnote).foregroundStyle(.secondary) }
                }
                Section(spec.label) {
                    SecureField(spec.placeholder, text: $model.token)
                        .textContentType(.password)
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                    Text("Sent to your server, stored encrypted there, and never shown again.")
                        .font(.caption).foregroundStyle(.secondary)
                }
                if let e = model.tokenError { Section { ErrorBanner(message: e).listRowInsets(.init()) } }
            }
            .navigationTitle("Add \(entry.name)")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("Cancel") { model.cancelTokenSheet(); dismiss() } }
                ToolbarItem(placement: .confirmationAction) {
                    if model.submittingToken {
                        ProgressView()
                    } else {
                        Button("Add") { Task { if await model.submitToken() { dismiss() } } }
                            .disabled(model.token.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                    }
                }
            }
        }
    }
}
