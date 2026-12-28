import SwiftUI
import UIKit

/// The guided "set up a new server" flow: one screen per step of the model.
struct ServerSetupView<M: ServerSetupModel>: View {
    @ObservedObject var model: M
    /// Called when the flow should go away: after Done, or after Cancel has cleaned up.
    let close: () -> Void

    @State private var confirmingCancel = false
    @State private var working = false

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 20) {
                    if let label = SetupLogic.stepLabel(model.step) {
                        Text(label)
                            .font(.footnote.weight(.semibold)).foregroundStyle(.secondary)
                            .accessibilityLabel(label)
                            .accessibilityAddTraits(.isHeader)
                    }
                    if let notice = model.notice {
                        Label(notice, systemImage: "info.circle")
                            .font(.subheadline).foregroundStyle(.secondary).card()
                    }
                    content
                    if let error = model.inputError {
                        Label(error, systemImage: "exclamationmark.circle")
                            .font(.subheadline).foregroundStyle(Theme.danger)
                            .accessibilityLabel("Error: \(error)")
                    }
                }
                .padding(20)
                .frame(maxWidth: 560, alignment: .leading)
                .frame(maxWidth: .infinity)
            }
            .scrollDismissesKeyboard(.interactively)
            .screenBackground()
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                if !isTerminal {
                    ToolbarItem(placement: .cancellationAction) {
                        Button("Cancel") { confirmingCancel = true }
                            .accessibilityHint("Stops setup and removes anything created so far")
                    }
                }
            }
            .confirmationDialog("Cancel setup?", isPresented: $confirmingCancel, titleVisibility: .visible) {
                Button("Cancel setup and clean up", role: .destructive) { cancelAndClose() }
                Button("Keep going", role: .cancel) {}
            } message: {
                Text("This removes anything created so far.")
            }
        }
        .interactiveDismissDisabled(!isTerminal)
        .onAppear { model.start() }
        .onChange(of: model.step) { _, new in
            if case .done = new { UINotificationFeedbackGenerator().notificationOccurred(.success) }
            if case .failed = new { UINotificationFeedbackGenerator().notificationOccurred(.error) }
        }
    }

    private var isTerminal: Bool { if case .done = model.step { return true }; return false }

    private func cancelAndClose() {
        Task { await model.cancel(); close() }
    }

    @ViewBuilder private var content: some View {
        switch model.step {
        case .welcome:
            WelcomeStep { model.start() }
        case .cloudflareSignIn:
            CloudflareStep { await model.signInWithCloudflare() }
        case .chooseDomain(let zones):
            DomainStep(zones: zones, preview: model.hostnamePreview) { zone, sub in model.chooseDomain(zone, subdomain: sub) }
        case .hetznerToken:
            HetznerStep(allowMachines: model.allowMachines, setAllowMachines: { model.setAllowMachines($0) }) {
                await model.submitHetznerToken($0)
            }
        case .provisioning(let p):
            ProvisioningStep(progress: p, hostname: model.hostnamePreview)
        case .done(let name):
            DoneStep(serverName: name, login: model.modelLogin(), close: close)
        case .failed(let f):
            FailedStep(failure: f, retry: { await model.retry() }, cancel: { cancelAndClose() })
        }
    }
}

// MARK: - Shared pieces

private struct StepHeader: View {
    let icon: String
    let title: String
    var subtitle: String?
    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Image(systemName: icon).font(.largeTitle).foregroundStyle(Theme.accent).accessibilityHidden(true)
            Text(title).font(.title.bold()).accessibilityAddTraits(.isHeader)
            if let subtitle { Text(subtitle).font(.body).foregroundStyle(.secondary) }
        }
    }
}

private struct PrimaryButton: View {
    let title: String
    var enabled = true
    var busy = false
    let action: () -> Void
    var body: some View {
        Button(action: action) {
            HStack { if busy { ProgressView().tint(.white) }; Text(title).fontWeight(.semibold) }
                .frame(maxWidth: .infinity, minHeight: 28)
        }
        .buttonStyle(.primary)
        .disabled(!enabled || busy)
        .accessibilityLabel(title)
        .accessibilityValue(busy ? "Working" : "")
    }
}

/// A secret field with a paste button. The value is never shown in a Text.
private struct SecretField: View {
    let label: String
    @Binding var text: String
    var body: some View {
        HStack(spacing: 8) {
            SecureField(label, text: $text)
                .textContentType(.password).textInputAutocapitalization(.never).autocorrectionDisabled()
                .accessibilityLabel(label)
            Button {
                if let s = UIPasteboard.general.string { text = SetupLogic.sanitizeToken(s) }
            } label: { Label("Paste", systemImage: "doc.on.clipboard") }
                .buttonStyle(.softCompact)
                .accessibilityLabel("Paste \(label) from clipboard")
        }
        .padding(12).background(Theme.card, in: RoundedRectangle(cornerRadius: 12, style: .continuous))
        .onChange(of: text) { _, new in
            let clean = SetupLogic.sanitizeToken(new)
            if clean != new { text = clean }
        }
    }
}

private struct Bullet: View {
    let icon: String
    let text: String
    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            Image(systemName: icon).foregroundStyle(Theme.accent).frame(width: 24).accessibilityHidden(true)
            Text(text).fixedSize(horizontal: false, vertical: true)
        }
        .accessibilityElement(children: .combine)
    }
}

// MARK: - Steps

private struct WelcomeStep: View {
    let begin: () -> Void
    var body: some View {
        StepHeader(icon: "server.rack", title: "Your own private server",
                   subtitle: "Bordo sets up a server that only you can reach, then you build apps by chatting from your phone.")
        VStack(alignment: .leading, spacing: 14) {
            Bullet(icon: "clock", text: "About 5 minutes. No terminal needed.")
            Bullet(icon: "eurosign.circle", text: "A small server from Hetzner, a few euros a month. Hetzner bills you directly, and you can delete it any time.")
            Bullet(icon: "lock.shield", text: "Bordo never sees your keys. They go from this phone to your own server.")
        }
        .card()
        PrimaryButton(title: "Get started", action: begin)
    }
}

private struct CloudflareStep: View {
    let signIn: () async -> Void
    @State private var busy = false
    var body: some View {
        StepHeader(icon: "globe", title: "Connect your domain",
                   subtitle: "Your phone reaches your server through a web address on a domain you own. That keeps it private and safe, with no open doors on the server. Cloudflare handles that for free.")
        Text("You'll sign in on Cloudflare's own page. We ask for one optional extra permission to make the setup smoother. If you decline it, that's fine: setup carries on and may ask for a little more later.")
            .font(.footnote).foregroundStyle(.secondary)
        PrimaryButton(title: "Continue with Cloudflare", busy: busy) {
            busy = true
            Task { await signIn(); busy = false }
        }
    }
}

private struct DomainStep: View {
    let zones: [SetupZone]
    let preview: String?
    let choose: (SetupZone, String) -> Void

    @State private var selected: SetupZone?
    @State private var subdomain = SetupLogic.defaultSubdomain

    private var issue: SetupLogic.SubdomainIssue? { SetupLogic.subdomainIssue(subdomain) }
    private var address: String? { selected.flatMap { SetupLogic.hostname(subdomain: subdomain, zone: $0.name) } }

    var body: some View {
        if zones.isEmpty {
            StepHeader(icon: "globe.badge.chevron.backward", title: "No domain found",
                       subtitle: "Your Cloudflare account doesn't have a domain yet. You need one so your phone can find your server. You can add one on Cloudflare, then come back and sign in again.")
            Link(destination: URL(string: "https://dash.cloudflare.com/")!) {
                Label("Add a domain on Cloudflare", systemImage: "arrow.up.right.square").frame(maxWidth: .infinity, minHeight: 28)
            }
            .buttonStyle(.primary)
        } else {
            StepHeader(icon: "network", title: "Pick your address", subtitle: "Choose the domain and a name for your server's web address.")
            VStack(spacing: 0) {
                ForEach(zones) { z in
                    Button { selected = z } label: {
                        HStack {
                            Text(z.name).foregroundStyle(.primary)
                            Spacer()
                            if selected == z { Image(systemName: "checkmark.circle.fill").foregroundStyle(Theme.accent) }
                        }
                        .padding(12).contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(z.name)
                    .accessibilityAddTraits(selected == z ? [.isButton, .isSelected] : .isButton)
                    if z != zones.last { Divider() }
                }
            }
            .background(Theme.card, in: RoundedRectangle(cornerRadius: 12, style: .continuous))

            VStack(alignment: .leading, spacing: 6) {
                Text("Name").font(.subheadline.weight(.medium))
                TextField("agent", text: $subdomain)
                    .textInputAutocapitalization(.never).autocorrectionDisabled().keyboardType(.asciiCapable)
                    .padding(12).background(Theme.card, in: RoundedRectangle(cornerRadius: 12, style: .continuous))
                    .accessibilityLabel("Server name for the address")
                if let issue, selected != nil || subdomain.isEmpty {
                    Text(issue.message).font(.footnote).foregroundStyle(Theme.danger)
                } else if let address {
                    Label(address, systemImage: "link").font(.callout.weight(.medium)).foregroundStyle(Theme.accent)
                        .accessibilityLabel("Your address will be \(address)")
                } else {
                    Text("Choose a domain above to see your address.").font(.footnote).foregroundStyle(.secondary)
                }
            }
            PrimaryButton(title: "Continue", enabled: selected != nil && issue == nil) {
                if let z = selected { choose(z, SetupLogic.normalizeSubdomain(subdomain)) }
            }
            .onAppear { if selected == nil, zones.count == 1 { selected = zones[0] } }
        }
    }
}

private struct HetznerStep: View {
    let allowMachines: Bool
    let setAllowMachines: (Bool) -> Void
    let submit: (String) async -> Void
    @State private var token = ""
    @State private var busy = false
    @State private var showHelp = false
    var body: some View {
        StepHeader(icon: "key", title: "Connect Hetzner",
                   subtitle: "Hetzner provides the server. Paste a project token so Bordo can create it for you. It's stored only on your devices.")
        DisclosureGroup("How do I get a token?", isExpanded: $showHelp) {
            VStack(alignment: .leading, spacing: 10) {
                Text("1. Open the Hetzner console and pick or create a project.")
                Text("2. Go to Security, then API tokens, and choose Generate API token.")
                Text("3. Give it Read & Write permission, then copy it and paste it below.")
                Link(destination: URL(string: "https://console.hetzner.cloud/")!) {
                    Label("Open Hetzner console", systemImage: "arrow.up.right.square")
                }
            }
            .font(.subheadline).padding(.top, 8).frame(maxWidth: .infinity, alignment: .leading)
        }
        .card()
        SecretField(label: "Hetzner API token", text: $token)
        VStack(alignment: .leading, spacing: 8) {
            Toggle("Let Bordo add machines for your apps", isOn: Binding(get: { allowMachines }, set: setAllowMachines))
                .font(.headline)
            Text("Your Hetzner token is kept encrypted on your server, and Bordo asks you to approve each machine it creates. Machines cost money on your Hetzner account. If you turn this off, Bordo gives you a command to join a machine yourself instead.")
                .font(.footnote).foregroundStyle(.secondary)
        }
        .card()
        PrimaryButton(title: "Continue", enabled: SetupLogic.canSubmitSecret(token), busy: busy) {
            busy = true
            Task { await submit(SetupLogic.sanitizeToken(token)); busy = false }
        }
    }
}

private struct ProvisioningStep: View {
    let progress: SetupProgress
    let hostname: String?
    var body: some View {
        StepHeader(icon: "hammer", title: "Building your server")
        VStack(alignment: .leading, spacing: 12) {
            ProgressView(value: min(max(progress.fraction, 0), 1)).tint(Theme.accent).scaleEffect(y: 2)
            HStack {
                Text(progress.label).font(.headline)
                Spacer()
                Text(SetupLogic.percentText(progress.fraction)).font(.subheadline.monospacedDigit()).foregroundStyle(.secondary)
            }
        }
        .card()
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("\(progress.label), \(SetupLogic.percentText(progress.fraction)) done")
        Text("This takes about 5 minutes. You can leave the app open or come back later. Setup picks up where it left off.")
            .font(.subheadline).foregroundStyle(.secondary)
    }
}

private struct DoneStep: View {
    let serverName: String
    let login: ModelLoginModel?
    let close: () -> Void
    var body: some View {
        VStack(alignment: .leading, spacing: 20) {
            Image(systemName: "checkmark.seal.fill").font(.system(size: 56)).foregroundStyle(Theme.success).accessibilityHidden(true)
            Text("Your server is ready").font(.title.bold()).accessibilityAddTraits(.isHeader)
            Text("\(serverName) is up and only you can reach it.").foregroundStyle(.secondary)
            if let login { ModelStep(login: login, close: close) } else { PrimaryButton(title: "Open my server", action: close) }
        }
    }
}

/// The last step: connect a model. One button; the key is made on the user's OpenRouter account and
/// stays on the server.
private struct ModelStep: View {
    @ObservedObject var login: ModelLoginModel
    let close: () -> Void
    var body: some View {
        switch login.phase {
        case .ready(let s) where s.provider != "none":
            Label("Model connected", systemImage: "checkmark.circle.fill").foregroundStyle(Theme.success)
            PrimaryButton(title: "Open my server", action: close)
        case .waiting:
            HStack(spacing: 8) {
                ProgressView().controlSize(.small)
                Text("Finish signing in to OpenRouter in the browser. This updates by itself.").font(.subheadline).foregroundStyle(.secondary)
            }
            Button("Cancel") { login.cancel() }.font(.subheadline)
        default:
            Text("Last step: connect a model so your agent can answer. One sign-in to OpenRouter, billed to your own account.")
                .foregroundStyle(.secondary)
            if case .failed(let m) = login.phase { Text(m).font(.footnote).foregroundStyle(Theme.warning) }
            PrimaryButton(title: "Continue with OpenRouter") { Task { await login.signIn() } }
            Button(action: close) { Text("Not now").frame(maxWidth: .infinity, minHeight: 28) }
                .buttonStyle(.soft)
                .accessibilityHint("You can connect a model later from the Connect screen")
        }
    }
}

private struct FailedStep: View {
    let failure: SetupFailure
    let retry: () async -> Void
    let cancel: () -> Void
    @State private var busy = false
    var body: some View {
        StepHeader(icon: "exclamationmark.triangle", title: failure.title, subtitle: failure.message)
        if failure.canRetry {
            PrimaryButton(title: "Try again", busy: busy) { busy = true; Task { await retry(); busy = false } }
        }
        Button(role: .destructive, action: cancel) {
            Text("Cancel and clean up").frame(maxWidth: .infinity, minHeight: 28)
        }
        .buttonStyle(.soft)
        .accessibilityHint("Removes anything created so far")
    }
}

// MARK: - Previews

#Preview("Welcome") { ServerSetupView(model: FakeServerSetupModel(step: .welcome), close: {}) }
#Preview("Cloudflare") { ServerSetupView(model: FakeServerSetupModel(step: .cloudflareSignIn), close: {}) }
#Preview("Domain") {
    ServerSetupView(model: FakeServerSetupModel(step: .chooseDomain(zones: [SetupZone(id: "1", name: "example.com", accountID: "a"), SetupZone(id: "2", name: "mysite.dev", accountID: "a")])), close: {})
}
#Preview("Domain empty") { ServerSetupView(model: FakeServerSetupModel(step: .chooseDomain(zones: [])), close: {}) }
#Preview("Hetzner") { ServerSetupView(model: FakeServerSetupModel(step: .hetznerToken), close: {}) }
#Preview("Provisioning") { ServerSetupView(model: FakeServerSetupModel(step: .provisioning(SetupProgress(label: "Creating your server", fraction: 0.4))), close: {}) }
#Preview("Done") { ServerSetupView(model: FakeServerSetupModel(step: .done(serverName: "agent.example.com")), close: {}) }
#Preview("Failed") {
    ServerSetupView(model: FakeServerSetupModel(step: .failed(SetupFailure(title: "Hetzner said no", message: "That token can't create servers. Make sure it has Read & Write permission.", canRetry: true))), close: {})
}
#Preview("Dark, large text") {
    ServerSetupView(model: FakeServerSetupModel(step: .hetznerToken), close: {})
        .preferredColorScheme(.dark).dynamicTypeSize(.accessibility2)
}
