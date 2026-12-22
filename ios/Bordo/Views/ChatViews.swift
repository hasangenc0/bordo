import PhotosUI
import SwiftUI

struct ChatTab: View {
    let client: AgentClient
    @EnvironmentObject var router: Router
    @StateObject private var chats: Loader<[ChatSession]>
    @StateObject private var vm: ChatViewModel
    @State private var path: [String] = []
    @State private var renaming: ChatSession?
    @State private var newTitle = ""
    @State private var query = ""
    @State private var forkDraft: (id: String, text: String)?
    @State private var deleting: ChatSession?

    init(client: AgentClient) {
        self.client = client
        _chats = StateObject(wrappedValue: Loader { try await client.listChats() })
        _vm = StateObject(wrappedValue: ChatViewModel(client: client))
    }

    private var sections: [ChatGrouping.Section] {
        ChatGrouping.sections(ChatGrouping.filter(chats.value ?? [], query: query))
    }

    var body: some View {
        NavigationStack(path: $path) {
            List {
                if let e = chats.error { ErrorBanner(message: e) { Task { await chats.reload() } }.plainRow() }
                ForEach(sections) { section in
                    Section {
                        ForEach(section.chats) { c in row(c) }
                    } header: {
                        SectionLabel(section.title)
                    }
                }
            }
            .listStyle(.plain).screenBackground()
            .searchable(text: $query, placement: .navigationBarDrawer(displayMode: .automatic), prompt: "Search chats")
            .overlay {
                if !chats.hasLoaded && chats.error == nil { LoadingView(label: "Loading chats…") }
                else if sections.isEmpty && chats.error == nil {
                    if query.trimmed.isEmpty {
                        EmptyStateView(icon: "bubble.left.and.bubble.right", title: "No chats yet",
                                       hint: "Ask the agent to create apps, deploy them or check on them.",
                                       actionTitle: "Start a chat") { path = [""] }
                    } else {
                        ContentUnavailableView.search(text: query)
                    }
                }
            }
            .navigationTitle("Chat")
            .toolbar {
                ToolbarItem(placement: .primaryAction) {
                    Button { path = [""] } label: { Image(systemName: "square.and.pencil") }
                        .accessibilityLabel("New chat")
                }
            }
            .navigationDestination(for: String.self) { id in
                ChatView(vm: vm, chatID: id.isEmpty ? nil : id,
                         title: chats.value?.first { $0.id == id }?.displayTitle ?? "New chat",
                         initialDraft: forkDraft?.id == id ? forkDraft?.text : nil,
                         onFork: openFork)
            }
            .refreshable { await chats.reload() }
            .task { await chats.poll(every: 15) }
            .alert("Rename chat", isPresented: Binding(get: { renaming != nil }, set: { if !$0 { renaming = nil } })) {
                TextField("Title", text: $newTitle)
                Button("Save") {
                    if let c = renaming, !newTitle.trimmed.isEmpty { Task { try? await client.renameChat(c.id, title: newTitle.trimmed); await chats.reload() } }
                    renaming = nil
                }
                Button("Cancel", role: .cancel) { renaming = nil }
            }
            .confirmationDialog("Delete this chat?", isPresented: Binding(get: { deleting != nil }, set: { if !$0 { deleting = nil } }),
                                titleVisibility: .visible, presenting: deleting) { c in
                Button("Delete chat", role: .destructive) { delete(c) }
            } message: { c in Text("“\(c.displayTitle)” and its messages will be removed. This can't be undone.") }
        }
        .onAppear { vm.onTurnDone = { Task { await chats.reload() } } }
        .onChange(of: router.pendingPrompt) { _, prompt in
            guard let prompt else { return }
            router.pendingPrompt = nil
            path = [""]
            Task { try? await Task.sleep(for: .milliseconds(400)); await vm.send(prompt) }
        }
    }

    private func row(_ c: ChatSession) -> some View {
        NavigationLink(value: c.id) {
            HStack(spacing: 12) {
                Image(systemName: "bubble.left.fill").foregroundStyle(Theme.gradient).font(.title3)
                VStack(alignment: .leading, spacing: 3) {
                    Text(c.displayTitle).font(.body.weight(.medium)).lineLimit(1)
                    Text(Dates.relative(c.updatedAt)).font(.caption).foregroundStyle(.secondary)
                }
                Spacer(minLength: 0)
            }
        }
        .buttonStyle(.plain)
        .cardRow()
        .swipeActions {
            Button(role: .destructive) { deleting = c } label: { Label("Delete", systemImage: "trash") }
            Button { rename(c) } label: { Label("Rename", systemImage: "pencil") }.tint(Theme.info)
        }
        .contextMenu {
            Button { rename(c) } label: { Label("Rename", systemImage: "pencil") }
            Button(role: .destructive) { deleting = c } label: { Label("Delete", systemImage: "trash") }
        }
    }

    /// Leave this chat and open the fork with the message ready to edit. The pop comes first so the
    /// old screen's teardown can't close the socket the fork is about to open.
    private func openFork(_ id: String, _ text: String) {
        forkDraft = (id, text)
        Task {
            await chats.reload()
            path = []
            try? await Task.sleep(for: .milliseconds(350))
            path = [id]
        }
    }

    private func rename(_ c: ChatSession) { renaming = c; newTitle = c.title }

    private func delete(_ c: ChatSession) {
        UIImpactFeedbackGenerator(style: .medium).impactOccurred()
        Task { try? await client.deleteChat(c.id); await chats.reload() }
    }
}

struct ChatView: View {
    @ObservedObject var vm: ChatViewModel
    let chatID: String?
    let title: String
    var initialDraft: String? = nil
    var onFork: ((String, String) -> Void)? = nil
    @Environment(\.scenePhase) private var scenePhase

    /// True while the newest content is on screen. New content only pulls the view down when it
    /// is; once the reader scrolls up to look at something, it stays put and a button offers the way back.
    @State private var follow = true
    /// Set briefly when content is added, so the bottom marker being pushed off-screen by that
    /// growth isn't mistaken for the reader scrolling away.
    @State private var grew = false
    @State private var scrollRequest = 0
    @State private var prefill: String?
    /// The message being rewritten; sending replaces it and what followed.
    @State private var editing: String?

    private static let bottom = "bottom"

    private let suggestions: [(String, String)] = [
        ("shippingbox", "What apps do I have running?"),
        ("plus.app", "Create a java web service called hello-api"),
        ("chart.xyaxis.line", "Show me CPU and memory for my apps"),
        ("arrow.triangle.pull", "Add a /health endpoint to my app and open a PR"),
    ]

    private var pending: [ActionEvent] { vm.actions.filter { $0.status == .pending } }

    var body: some View {
        VStack(spacing: 0) {
            ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 12) {
                        if vm.messages.isEmpty { welcome }
                        ForEach(ToolGrouping.items(vm.messages)) { item in
                            switch item {
                            case .tools(_, let group):
                                ToolGroupCard(messages: group).id(item.id)
                                    .transition(.asymmetric(insertion: .opacity.combined(with: .offset(y: 10)), removal: .opacity))
                            case .message(let m):
                                MessageRow(message: m, showActions: m.id == vm.lastReplyID && !vm.busy,
                                           canAct: !vm.busy && vm.chatID != nil, actions: userActions)
                                    .equatable().id(m.id)
                                    .transition(.asymmetric(insertion: .opacity.combined(with: .offset(y: 10)), removal: .opacity))
                            }
                        }
                        ForEach(pending) { a in ApprovalCard(action: a, vm: vm) }
                        if vm.busy {
                            ThinkingIndicator(status: vm.statusLine, started: vm.turnStart, usage: vm.liveUsage).id("busy").transition(.opacity)
                        }
                        Color.clear.frame(height: 1).id(Self.bottom)
                            .onAppear { follow = true }
                            .onDisappear { if !grew { follow = false } }
                    }
                    .padding(.horizontal, 16).padding(.vertical, 12)
                    .environment(\.genUISend) { text in Task { await vm.send(text) } }
                    .environment(\.chatImageLoader) { name in await vm.imageData(name) }
                    .animation(.snappy(duration: 0.25), value: vm.messages.count)
                    .animation(.snappy(duration: 0.2), value: vm.busy)
                }
                .defaultScrollAnchor(vm.messages.isEmpty ? .top : .bottom)
                .scrollDismissesKeyboard(.interactively)
                .overlay(alignment: .bottom) {
                    if !follow {
                        Button { follow = true; scroll(proxy) } label: {
                            Image(systemName: "arrow.down")
                                .font(.footnote.weight(.bold)).foregroundStyle(.primary)
                                .frame(width: 44, height: 44)
                                .background(.regularMaterial, in: Circle())
                                .overlay(Circle().stroke(Color(.separator).opacity(0.5), lineWidth: 0.5))
                                .shadow(color: .black.opacity(0.12), radius: 6, y: 2)
                        }
                        .accessibilityLabel("Scroll to latest")
                        .padding(.bottom, 10)
                        .transition(.scale(scale: 0.8).combined(with: .opacity))
                    }
                }
                .animation(.snappy(duration: 0.2), value: follow)
                .onChange(of: vm.messages.count) { _, _ in contentGrew(proxy) }
                .onChange(of: vm.busy) { _, _ in contentGrew(proxy) }
                .onChange(of: pending.count) { _, _ in contentGrew(proxy) }
                .onChange(of: scrollRequest) { _, _ in follow = true; scroll(proxy) }
            }
            if editing != nil {
                HStack(spacing: 8) {
                    Image(systemName: "pencil")
                    Text("Editing message").font(.footnote.weight(.medium))
                    Spacer()
                    Button { editing = nil; prefill = "" } label: { Image(systemName: "xmark.circle.fill").foregroundStyle(.secondary) }
                        .accessibilityLabel("Cancel edit")
                }
                .foregroundStyle(Theme.accent)
                .padding(.horizontal, 20).padding(.vertical, 8)
                .transition(.move(edge: .bottom).combined(with: .opacity))
            }
            Composer(busy: vm.busy, commands: vm.commands, canAttach: editing == nil, prefill: $prefill, onStop: { vm.stop() }) { text, images in
                scrollRequest += 1
                if let id = editing {
                    editing = nil
                    Task { await vm.resend(from: id, text: text) }
                } else {
                    Task { await vm.send(text, images: images) }
                }
            }
        }
        .navigationTitle(title)
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .principal) {
                VStack(spacing: 0) {
                    Text(title).font(.headline).lineLimit(1)
                    if chatID != nil {
                        HStack(spacing: 4) {
                            Circle().fill(vm.connected ? Theme.success : Theme.warning).frame(width: 6, height: 6)
                            Text(vm.connected ? "Connected" : "Connecting…").font(.caption).foregroundStyle(.secondary)
                        }
                        .accessibilityElement(children: .combine)
                    }
                }
            }
            ToolbarItem(placement: .topBarTrailing) {
                if !vm.messages.isEmpty { ConversationMenu(title: title, messages: vm.messages) }
            }
        }
        .sensoryFeedback(.success, trigger: vm.busy) { old, new in old && !new }
        .sensoryFeedback(.warning, trigger: pending.count) { old, new in new > old }
        .animation(.snappy(duration: 0.2), value: editing)
        .onAppear {
            vm.open(chatID)
            if let d = initialDraft { prefill = d }
        }
        .task { await vm.loadCommands() }
        .onDisappear { vm.close() }
        .onChange(of: scenePhase) { _, p in
            // A locked phone keeps the socket open for a while, and the agent sends no push while a
            // client is attached. Letting go in the background lets it notify; the run carries on.
            if p == .active { vm.resume() } else if p == .background { vm.close() }
        }
    }

    private var userActions: MessageActions {
        MessageActions(
            edit: { m in editing = m.id; prefill = m.content },
            retry: { m in
                UIImpactFeedbackGenerator(style: .medium).impactOccurred()
                scrollRequest += 1
                Task { await vm.resend(from: m.id, text: m.content) }
            },
            fork: { m in
                Task {
                    guard let s = await vm.fork(from: m.id) else { return }
                    UINotificationFeedbackGenerator().notificationOccurred(.success)
                    onFork?(s.id, m.content)
                }
            },
            retryDelivery: { m in vm.retryUndelivered(m.id) })
    }

    private func contentGrew(_ proxy: ScrollViewProxy) {
        grew = true
        if follow { scroll(proxy) }
        Task { try? await Task.sleep(for: .milliseconds(400)); grew = false }
    }

    private func scroll(_ proxy: ScrollViewProxy) {
        withAnimation(.easeOut(duration: 0.25)) { proxy.scrollTo(Self.bottom, anchor: .bottom) }
    }

    private var welcome: some View {
        VStack(spacing: 14) {
            Image(systemName: "sparkles")
                .font(.system(size: 30, weight: .semibold)).foregroundStyle(.white)
                .frame(width: 68, height: 68)
                .background(Theme.gradient, in: RoundedRectangle(cornerRadius: 20, style: .continuous))
                .shadow(color: Theme.fillBottom.opacity(0.35), radius: 16, y: 8)
            Text(Greeting.text(hour: Calendar.current.component(.hour, from: Date())))
                .font(.subheadline.weight(.medium)).foregroundStyle(.secondary)
            Text("What do you want to build?").font(.title2.bold()).multilineTextAlignment(.center)
            Text("Create apps, ship them to your regions, check metrics, or change code.")
                .font(.subheadline).foregroundStyle(.secondary).multilineTextAlignment(.center)
                .padding(.bottom, 6)
            ForEach(suggestions, id: \.1) { icon, text in
                Button {
                    UIImpactFeedbackGenerator(style: .light).impactOccurred()
                    scrollRequest += 1
                    Task { await vm.send(text) }
                } label: {
                    HStack(spacing: 12) {
                        Image(systemName: icon).foregroundStyle(Theme.accent).frame(width: 28, height: 28)
                            .background(Theme.accent.opacity(0.12), in: RoundedRectangle(cornerRadius: 8, style: .continuous)).accessibilityHidden(true)
                        Text(text).font(.subheadline).foregroundStyle(.primary).multilineTextAlignment(.leading)
                        Spacer(minLength: 0)
                    }
                    .card(padding: 14)
                }.buttonStyle(.plain)
            }
        }
        .padding(.top, 32)
    }
}

/// Share or copy the whole conversation as Markdown.
struct ConversationMenu: View {
    let title: String
    let messages: [ChatMessage]

    var body: some View {
        let text = Transcript.markdown(title: title, messages: messages)
        Menu {
            ShareLink(item: text, subject: Text(title)) { Label("Share conversation", systemImage: "square.and.arrow.up") }
            Button {
                UIPasteboard.general.string = text
                UINotificationFeedbackGenerator().notificationOccurred(.success)
            } label: { Label("Copy conversation", systemImage: "doc.on.doc") }
        } label: {
            Image(systemName: "ellipsis.circle")
        }
        .accessibilityLabel("Conversation actions")
    }
}

/// Three pulsing dots plus what the agent is doing, instead of a bare spinner.
struct ThinkingIndicator: View {
    let status: String?
    var started: Date? = nil
    var usage: TurnUsage? = nil
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        HStack(spacing: 8) {
            TimelineView(.animation(minimumInterval: 1.0 / 30, paused: reduceMotion)) { ctx in
                let t = ctx.date.timeIntervalSinceReferenceDate
                HStack(spacing: 4) {
                    ForEach(0..<3, id: \.self) { i in
                        let p = reduceMotion ? 1 : (sin(t * 4 - Double(i) * 0.8) + 1) / 2
                        Circle().fill(Theme.accent).frame(width: 6, height: 6)
                            .opacity(0.3 + 0.7 * p).scaleEffect(0.75 + 0.35 * p)
                    }
                }
            }
            TimelineView(.periodic(from: .now, by: 1)) { ctx in
                Text(Self.line(status: status, started: started, usage: usage, now: ctx.date))
                    .font(.footnote).foregroundStyle(.secondary).lineLimit(1)
                    .contentTransition(.opacity).animation(.default, value: status)
            }
        }
        .padding(.leading, 2).padding(.vertical, 4)
        .accessibilityElement(children: .combine)
        .accessibilityLabel(status ?? "Thinking")
    }
}

extension ThinkingIndicator {
    /// "Reading Dockerfile · 5m 22s · ↓ 33.1k tokens": what it is doing, how long, how much it has written.
    static func line(status: String?, started: Date?, usage: TurnUsage?, now: Date) -> String {
        var parts = [status ?? "Thinking…"]
        if let started, now.timeIntervalSince(started) >= 3 { parts.append(elapsed(now.timeIntervalSince(started))) }
        if let usage, usage.outputTokens > 0 { parts.append("↓ \(TurnUsage.compact(usage.outputTokens)) tokens") }
        return parts.joined(separator: " · ")
    }

    static func elapsed(_ s: TimeInterval) -> String {
        let n = Int(s)
        return n >= 60 ? "\(n / 60)m \(n % 60)s" : "\(n)s"
    }
}

/// Owns the draft text. Typing only re-renders this view; the message list above never sees it.
struct Composer: View {
    let busy: Bool
    var commands: [SlashCommand] = []
    /// False while editing an earlier message: pictures cannot be added to one that was already sent.
    var canAttach = true
    @Binding var prefill: String?
    var onStop: (() -> Void)? = nil
    let onSend: (String, [ImageUpload]) -> Void
    @State private var draft = ""
    @State private var focusTick = 0
    @State private var attachments: [ImageUpload] = []
    @State private var picked: [PhotosPickerItem] = []
    @State private var preparing = 0
    @State private var attachError: String?

    private func applyPrefill() {
        guard let text = prefill else { return }
        draft = text
        if !text.isEmpty { focusTick += 1 }
        prefill = nil
    }

    private var canSend: Bool { (!draft.trimmed.isEmpty || !attachments.isEmpty) && !busy && preparing == 0 }

    /// Read, shrink and add the pictures the person chose. One that cannot be read is skipped with a message.
    private func addPicked(_ items: [PhotosPickerItem]) async {
        picked = []
        var failed = false
        for item in items {
            guard attachments.count + preparing < ImageAttachments.maxCount else { attachError = "You can attach up to \(ImageAttachments.maxCount) pictures."; break }
            preparing += 1
            let raw = try? await item.loadTransferable(type: Data.self)
            let up = await Task.detached(priority: .userInitiated) { raw.flatMap(ImageAttachments.prepare) }.value
            preparing -= 1
            if let up { attachments.append(up) } else { failed = true }
        }
        if failed { attachError = "One of the pictures could not be read or is too large." }
    }
    private var suggestions: [SlashCommand] { SlashCommands.matching(draft, in: commands) }

    var body: some View {
        VStack(spacing: 0) {
            if !suggestions.isEmpty {
                SlashMenu(commands: suggestions) { c in
                    draft = c.insertion
                    focusTick += 1
                }
            }
            if !attachments.isEmpty || preparing > 0 || attachError != nil { attachmentStrip }
            bar
        }
        .animation(.snappy(duration: 0.18), value: suggestions.isEmpty)
        .animation(.snappy(duration: 0.18), value: attachments.count)
        .onChange(of: picked) { _, items in if !items.isEmpty { Task { await addPicked(items) } } }
    }

    /// The pictures waiting to be sent, each with a remove button, above the text field.
    private var attachmentStrip: some View {
        VStack(alignment: .leading, spacing: 6) {
            ScrollView(.horizontal, showsIndicators: false) {
                HStack(spacing: 10) {
                    ForEach(attachments) { a in
                        ZStack(alignment: .topTrailing) {
                            ThumbnailView(data: a.data)
                                .frame(width: 64, height: 64)
                                .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
                                .accessibilityLabel("Attached picture")
                            Button { attachments.removeAll { $0.id == a.id } } label: {
                                Image(systemName: "xmark.circle.fill").font(.system(size: 20))
                                    .foregroundStyle(.white, Color.black.opacity(0.65))
                            }
                            .offset(x: 6, y: -6)
                            .accessibilityLabel("Remove picture")
                        }
                        .padding(.top, 6).padding(.trailing, 6)
                    }
                    if preparing > 0 {
                        ProgressView().frame(width: 64, height: 64)
                            .background(Color(.tertiarySystemFill), in: RoundedRectangle(cornerRadius: 12, style: .continuous))
                            .accessibilityLabel("Preparing picture")
                    }
                }
                .padding(.horizontal, 16)
            }
            if let attachError {
                Text(attachError).font(.caption).foregroundStyle(Theme.danger).padding(.horizontal, 16)
                    .onTapGesture { self.attachError = nil }
            }
        }
        .padding(.top, 6)
        .background(Color(.systemBackground))
    }

    private var bar: some View {
        HStack(alignment: .bottom, spacing: 4) {
            if canAttach {
                PhotosPicker(selection: $picked, maxSelectionCount: max(1, ImageAttachments.maxCount - attachments.count), matching: .images) {
                    Image(systemName: "plus")
                        .font(.system(size: 17, weight: .semibold)).foregroundStyle(Theme.accent)
                        .frame(width: Theme.minTap, height: Theme.minTap).contentShape(Rectangle())
                }
                .disabled(attachments.count >= ImageAttachments.maxCount)
                .accessibilityLabel("Attach pictures")
                .padding(.leading, 2)
            }
            GrowingTextView(text: $draft, placeholder: "Ask Bordo…", focusTick: focusTick)
                .padding(.leading, canAttach ? 0 : 16)
            if busy, let onStop {
                Button {
                    UIImpactFeedbackGenerator(style: .medium).impactOccurred()
                    onStop()
                } label: {
                    Image(systemName: "stop.fill")
                        .font(.system(size: 14, weight: .bold)).foregroundStyle(.white)
                        .frame(width: 36, height: 36)
                        .background(AnyShapeStyle(Theme.gradient), in: Circle())
                        .frame(width: Theme.minTap, height: Theme.minTap).contentShape(Rectangle())
                }
                .accessibilityLabel("Stop the agent")
                .padding(.trailing, 2).padding(.bottom, 0)
            } else {
                Button {
                    let t = draft, a = attachments
                    draft = ""
                    attachments = []
                    attachError = nil
                    UIImpactFeedbackGenerator(style: .light).impactOccurred()
                    onSend(t, a)
                } label: {
                    Image(systemName: busy ? "ellipsis" : "arrow.up")
                        .font(.system(size: 15, weight: .bold)).foregroundStyle(canSend ? Color.white : Color.secondary)
                        .frame(width: 36, height: 36)
                        .background(canSend ? AnyShapeStyle(Theme.gradient) : AnyShapeStyle(Color(.tertiarySystemFill)), in: Circle())
                        .scaleEffect(canSend ? 1 : 0.92)
                        .frame(width: Theme.minTap, height: Theme.minTap).contentShape(Rectangle())
                }
                .disabled(!canSend)
                .accessibilityLabel("Send")
                .animation(.snappy(duration: 0.18), value: canSend)
                .padding(.trailing, 2)
            }
        }
        .background(Color(.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 24, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: 24, style: .continuous).stroke(Color(.separator).opacity(0.5), lineWidth: 0.5))
        .padding(.horizontal, 12).padding(.vertical, 8)
        .background(Color(.systemBackground))
        .onChange(of: prefill) { _, _ in applyPrefill() }
        .onAppear { applyPrefill() }
    }
}

/// What a long-press on one of your messages can do.
struct MessageActions {
    var edit: (ChatMessage) -> Void
    var retry: (ChatMessage) -> Void
    var fork: (ChatMessage) -> Void
    /// Send a message again that the agent never acknowledged.
    var retryDelivery: (ChatMessage) -> Void = { _ in }
}

struct MessageRow: View, Equatable {
    let message: ChatMessage
    var showActions = false
    /// False while the agent is working (or the chat isn't saved yet): editing then would race it.
    var canAct = false
    var actions: MessageActions? = nil

    static func == (a: MessageRow, b: MessageRow) -> Bool {
        a.message == b.message && a.showActions == b.showActions && a.canAct == b.canAct
    }

    var body: some View {
        if let tool = message.tool {
            ToolCard(tool: tool)
        } else if message.role == .user {
            VStack(alignment: .trailing, spacing: 3) {
            HStack {
                Spacer(minLength: 48)
                VStack(alignment: .trailing, spacing: 6) {
                    if !message.images.isEmpty {
                        MessagePictures(images: message.images)
                    }
                    if !message.content.isEmpty {
                        Text(message.content)
                            .padding(.horizontal, 14).padding(.vertical, 9)
                            .background(Theme.gradient, in: RoundedRectangle(cornerRadius: 20, style: .continuous))
                            .foregroundStyle(.white)
                    }
                }
                    .contextMenu {
                        Button { copy(message.content) } label: { Label("Copy", systemImage: "doc.on.doc") }
                        if let actions, canAct {
                            Divider()
                            Button { actions.retry(message) } label: { Label("Retry", systemImage: "arrow.clockwise") }
                            Button { actions.edit(message) } label: { Label("Edit", systemImage: "pencil") }
                            Button { actions.fork(message) } label: { Label("Fork into new chat", systemImage: "arrow.triangle.branch") }
                        }
                    }
            }
            switch message.delivery {
            case .delivered: EmptyView()
            case .sending:
                Text("Sending…").font(.caption).foregroundStyle(.secondary)
            case .failed:
                Button { actions?.retryDelivery(message) } label: {
                    Label("Not delivered. Tap to retry", systemImage: "exclamationmark.circle").font(.caption.weight(.medium))
                }
                .foregroundStyle(Theme.danger)
            }
            }
        } else if message.isError {
            ErrorBanner(message: message.content)
        } else {
            VStack(alignment: .leading, spacing: 6) {
                MarkdownText(text: message.content)
                if let usage = message.usage {
                    Text(usage.summary).font(.caption).foregroundStyle(.secondary)
                        .contextMenu { Text(usage.detail) }
                }
                if showActions { ReplyActions(text: message.content) }
            }
            .transition(.opacity)
        }
    }

    private func copy(_ s: String) {
        UIPasteboard.general.string = s
        UINotificationFeedbackGenerator().notificationOccurred(.success)
    }
}

/// Copy and share under the latest reply, like Claude's app.
struct ReplyActions: View {
    let text: String
    @State private var copied = false

    var body: some View {
        HStack(spacing: 0) {
            Button {
                UIPasteboard.general.string = text
                UINotificationFeedbackGenerator().notificationOccurred(.success)
                withAnimation { copied = true }
                Task { try? await Task.sleep(for: .seconds(1.5)); withAnimation { copied = false } }
            } label: {
                Image(systemName: copied ? "checkmark" : "doc.on.doc").contentTransition(.symbolEffect(.replace))
                    .frame(width: Theme.minTap, height: 36).contentShape(Rectangle())
            }
            .accessibilityLabel(copied ? "Copied" : "Copy reply")
            ShareLink(item: text) { Image(systemName: "square.and.arrow.up").frame(width: Theme.minTap, height: 36).contentShape(Rectangle()) }
                .accessibilityLabel("Share reply")
        }
        .font(.body).foregroundStyle(.secondary).buttonStyle(.plain)
        .labelStyle(.iconOnly)
    }
}

struct ApprovalCard: View {
    let action: ActionEvent
    @ObservedObject var vm: ChatViewModel

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Label("Approval needed", systemImage: "hand.raised.fill").font(.subheadline.bold()).foregroundStyle(Theme.warning)
            Text("\(action.kind.capitalized) \(action.target)").font(.body)
            HStack(spacing: 10) {
                Button("Approve") { Haptics.tap(); Task { await vm.decide(action, approve: true) } }.buttonStyle(.primary)
                Button("Reject") { Task { await vm.decide(action, approve: false) } }.buttonStyle(SoftButtonStyle(tone: .danger))
            }
        }
        .padding(12)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Tone.warning.tint, in: RoundedRectangle(cornerRadius: Theme.radius, style: .continuous))
        .overlay(RoundedRectangle(cornerRadius: Theme.radius, style: .continuous).strokeBorder(Theme.warning.opacity(0.4), lineWidth: 0.5))
    }
}
