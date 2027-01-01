import SwiftUI

/// "Updates": the Bordo version on this server, what is new, and a button that moves the whole stack
/// to the latest release. The server's update helper does the work and goes back by itself if the new
/// version does not start; the agent can never start an update on its own.
struct UpdatesSection: View {
    @StateObject private var model: UpdatesModel
    @State private var confirmUpdate = false
    @State private var confirmRollback = false

    init(api: any UpdateAPI, afterAgentRestart: @escaping () async -> Void = {}) {
        _model = StateObject(wrappedValue: UpdatesModel(api: api, afterAgentRestart: afterAgentRestart))
    }

    var body: some View {
        Section {
            if let e = model.error { ErrorBanner(message: e).listRowInsets(.init()) }
            if let s = model.status {
                content(s)
            } else if model.loading {
                HStack { ProgressView().controlSize(.small); Text("Checking for updates…").foregroundStyle(.secondary) }
            }
            if let o = model.outcome { outcomeRow(o) }
        } header: {
            Text("Updates")
        } footer: {
            Text("Updating downloads the new version and restarts Bordo's parts one by one. Chat drops for a few seconds. If the new version does not start, Bordo goes back to the old one by itself. Your apps and data are not touched.")
        }
        .task { await model.load() }
        .alert("Update Bordo?", isPresented: $confirmUpdate) {
            Button("Update now") { Task { await model.apply() } }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("The agent restarts, so the chat disconnects for a few seconds and any running task is interrupted.")
        }
        .alert("Go back to the previous version?", isPresented: $confirmRollback) {
            Button("Go back", role: .destructive) { Task { await model.rollback() } }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("Bordo returns to the version it ran before the last update. The chat disconnects for a few seconds.")
        }
    }

    @ViewBuilder private func content(_ s: UpdateStatus) -> some View {
        if !s.supervisor {
            VStack(alignment: .leading, spacing: 4) {
                Label("Updates from the app are not switched on", systemImage: "arrow.down.circle").font(.footnote.weight(.medium))
                Text("This server was set up before in-app updates existed, so it has to be updated once by hand. After that, updates happen here with one tap. Servers you create from the app from now on have it switched on from the start.")
                    .font(.caption).foregroundStyle(.secondary)
            }
        } else {
            versionRow(s)
            if let m = s.manifestError {
                Label("Could not look for a new version right now.", systemImage: "wifi.exclamationmark").font(.footnote).foregroundStyle(Theme.warning)
                Text(m).font(.caption2).foregroundStyle(.secondary)
            }
            if !s.helperNewEnough {
                VStack(alignment: .leading, spacing: 4) {
                    Label("This release needs the update helper updated first", systemImage: "exclamationmark.triangle").font(.footnote).foregroundStyle(Theme.warning)
                    if let m = s.helperMessage { Text(m).font(.caption2).foregroundStyle(.secondary) }
                }
            }
            if model.working || s.progress.phase.isRunning { progressRows(s.progress) }
            else { serviceRows(s) }
            actions(s)
        }
    }

    private func versionRow(_ s: UpdateStatus) -> some View {
        HStack {
            VStack(alignment: .leading, spacing: 2) {
                Text(s.currentVersion.isEmpty ? "Bordo" : "Bordo \(s.currentVersion)")
                if s.updateAvailable && !s.latestVersion.isEmpty {
                    Text("New version \(s.latestVersion) is ready").font(.caption).foregroundStyle(.secondary)
                }
            }
            Spacer()
            if s.updateAvailable {
                Label("Update available", systemImage: "arrow.down.circle.fill").labelStyle(.titleAndIcon).font(.caption).foregroundStyle(.blue)
            } else if s.manifestError == nil {
                Label("Up to date", systemImage: "checkmark.circle.fill").font(.caption).foregroundStyle(Theme.success)
            }
        }
    }

    @ViewBuilder private func serviceRows(_ s: UpdateStatus) -> some View {
        if s.updateAvailable {
            ForEach(s.services) { svc in
                HStack {
                    Text(svc.friendlyName)
                    Spacer()
                    Text(svc.upToDate ? "Up to date" : "Will be updated").font(.caption).foregroundStyle(.secondary)
                }
            }
        }
    }

    @ViewBuilder private func progressRows(_ p: UpdateProgress) -> some View {
        HStack(spacing: 8) {
            ProgressView().controlSize(.small)
            Text(model.reconnecting ? "The agent is restarting. This takes a moment…" : headline(p)).font(.footnote.weight(.medium))
        }
        ForEach(p.steps) { step in
            HStack {
                Text(ServiceVersion(json: ["name": .string(step.service)]).friendlyName)
                Spacer()
                Text(step.label).font(.caption).foregroundStyle(step.status == "failed" ? Theme.danger : .secondary)
            }
        }
        Text("You can leave this screen. The update keeps going on the server.").font(.caption).foregroundStyle(.secondary)
    }

    private func headline(_ p: UpdateProgress) -> String {
        switch p.phase {
        case .pulling: return "Downloading the new version…"
        case .updating: return "Restarting parts of Bordo…"
        case .verifying: return "Checking that everything works…"
        case .rollingBack: return "Putting the old version back…"
        default: return "Working…"
        }
    }

    @ViewBuilder private func actions(_ s: UpdateStatus) -> some View {
        if !model.working {
            if s.canApply {
                Button { confirmUpdate = true } label: { Label("Update now", systemImage: "arrow.down.circle") }
            }
            if s.canRollback {
                Button(role: .destructive) { confirmRollback = true } label: { Label("Go back to the previous version", systemImage: "arrow.uturn.backward") }
            }
        }
    }

    @ViewBuilder private func outcomeRow(_ o: UpdateOutcome) -> some View {
        switch o {
        case .succeeded(let m): Label(m, systemImage: "checkmark.circle.fill").font(.footnote).foregroundStyle(Theme.success)
        case .rolledBack(let m): Label(m, systemImage: "arrow.uturn.backward.circle").font(.footnote).foregroundStyle(Theme.warning)
        case .failed(let m): Label("The update failed: \(m)", systemImage: "xmark.octagon").font(.footnote).foregroundStyle(Theme.danger)
        case .stillRunning: Label("This is taking longer than usual. Check back in a few minutes.", systemImage: "clock").font(.footnote).foregroundStyle(.secondary)
        }
    }
}
