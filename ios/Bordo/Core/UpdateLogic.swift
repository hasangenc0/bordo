import Foundation

/// What the Updates screen needs from the agent. `ConnectAPI` includes it; tests script it.
protocol UpdateAPI: Sendable {
    func updateStatus() async throws -> UpdateStatus
    /// Starts an update to `version` (what the phone is showing, so a release published since is not applied unseen).
    func updateApply(version: String?) async throws
    func updateRollback() async throws
}

/// How the last update or rollback ended, in words for the screen.
enum UpdateOutcome: Equatable {
    case succeeded(String)
    case rolledBack(String)
    case failed(String)
    /// Gave up watching; the update may still be running on the server.
    case stillRunning
}

/// Drives the Updates section: reads the status, starts an update or rollback, and watches it to the
/// end. The agent restarts itself part-way through an update, so failed polls are expected, not errors.
@MainActor
final class UpdatesModel: ObservableObject {
    @Published private(set) var status: UpdateStatus?
    @Published private(set) var loading = false
    /// An update or rollback is being watched.
    @Published private(set) var working = false
    /// The last polls failed: the agent is probably restarting.
    @Published private(set) var reconnecting = false
    @Published private(set) var outcome: UpdateOutcome?
    @Published var error: String?

    private let api: any UpdateAPI
    private let sleep: Sleeper
    private let afterAgentRestart: () async -> Void
    private let pollSeconds: Int
    private let maxWaitSeconds: Int

    init(api: any UpdateAPI, sleep: @escaping Sleeper = realSleep, pollSeconds: Int = 3, maxWaitSeconds: Int = 20 * 60,
         afterAgentRestart: @escaping () async -> Void = {}) {
        self.api = api; self.sleep = sleep; self.pollSeconds = pollSeconds
        self.maxWaitSeconds = maxWaitSeconds; self.afterAgentRestart = afterAgentRestart
    }

    func load() async {
        loading = true
        defer { loading = false }
        do {
            let s = try await api.updateStatus()
            status = s
            error = nil
            // Opened mid-update (or the app was closed during one): keep watching it.
            if s.progress.phase.isRunning, !working { await watch(kind: s.progress.kind) }
        } catch {
            // An older agent has no such route: say so plainly.
            if let e = error as? AgentError, e.status == 404 {
                status = UpdateStatus(json: ["supervisor": .bool(false)])
            } else if status == nil {
                self.error = "Could not check for updates."
            }
        }
    }

    func apply() async {
        guard let s = status, s.canApply, !working else { return }
        error = nil; outcome = nil
        do {
            try await api.updateApply(version: s.latestVersion.isEmpty ? nil : s.latestVersion)
        } catch {
            // Already running (started from another phone, or a retry): just watch it.
            if let e = error as? AgentError, e.status == 409, e.message.contains("already running") {
                await watch(kind: "update"); return
            }
            self.error = error.localizedDescription
            return
        }
        await watch(kind: "update")
    }

    func rollback() async {
        guard let s = status, s.supervisor, s.canRollback, !working else { return }
        error = nil; outcome = nil
        do { try await api.updateRollback() } catch {
            if let e = error as? AgentError, e.status == 409, e.message.contains("already running") {
                await watch(kind: "rollback"); return
            }
            self.error = error.localizedDescription
            return
        }
        await watch(kind: "rollback")
    }

    /// Polls until the update ends. The first seconds can still show the previous run's end state, so an
    /// ended phase only counts once this run was seen running, the connection dropped, or a few polls passed.
    private func watch(kind: String) async {
        working = true
        defer { working = false; reconnecting = false }
        var waited = 0, polls = 0
        var sawRunning = status?.progress.phase.isRunning ?? false
        var lostConnection = false
        while waited < maxWaitSeconds {
            await sleep(.seconds(pollSeconds)); waited += pollSeconds; polls += 1
            guard let s = try? await api.updateStatus() else {
                lostConnection = true; reconnecting = true
                continue
            }
            if reconnecting {
                reconnecting = false
                await afterAgentRestart() // the agent came back: let the app re-check its connection
            }
            status = s
            let phase = s.progress.phase
            if phase.isRunning { sawRunning = true }
            if phase.isFinished, sawRunning || lostConnection || polls >= 3 {
                outcome = Self.outcome(for: s.progress, kind: kind)
                return
            }
            if phase == .idle, polls >= 3, !sawRunning, !lostConnection {
                return // nothing started after all
            }
        }
        outcome = .stillRunning
    }

    static func outcome(for p: UpdateProgress, kind: String) -> UpdateOutcome {
        switch p.phase {
        case .succeeded:
            let v = p.targetVersion.isEmpty ? "" : " to \(p.targetVersion)"
            return .succeeded(p.kind == "rollback" || kind == "rollback" ? "Went back to the previous version." : "Bordo is updated\(v).")
        case .rolledBack:
            return .rolledBack("The update did not work, so Bordo went back to the version it had before. Nothing is lost.")
        default:
            let why = p.steps.compactMap(\.error).first ?? p.message
            return .failed(why.isEmpty ? "The update did not finish." : why)
        }
    }
}
