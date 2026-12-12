import UIKit
import UserNotifications

/// Pure pieces of notification registration, kept apart from UIKit so they can be tested.
enum PushLogic {
    /// APNs wants the device token as lowercase hex.
    static func hex(_ token: Data) -> String { token.map { String(format: "%02x", $0) }.joined() }

    /// Development builds get tokens that only work on Apple's sandbox host; the agent needs to know.
    static var isSandbox: Bool {
        #if DEBUG
        true
        #else
        false
        #endif
    }

    static func registrationBody(token: String, sandbox: Bool = isSandbox) -> JSON {
        ["token": .string(token), "sandbox": .bool(sandbox)]
    }
}

final class AppDelegate: NSObject, UIApplicationDelegate {
    func application(_ application: UIApplication, didRegisterForRemoteNotificationsWithDeviceToken deviceToken: Data) {
        let hex = PushLogic.hex(deviceToken)
        Task { @MainActor in PushRegistrar.shared.didReceiveToken(hex) }
    }

    func application(_ application: UIApplication, didFailToRegisterForRemoteNotificationsWithError error: Error) {
        // No push in the simulator or without the entitlement; the app works the same without it.
    }
}

/// Asks for notification permission once the app is connected to a server, and tells that server
/// the device token, so it can say "finished" when a long run ends while the app is closed.
@MainActor
final class PushRegistrar {
    static let shared = PushRegistrar()
    private var token: String?
    private var client: AgentClient?
    private var uploaded: (token: String, client: ObjectIdentifier)?

    func activate(client: AgentClient) async {
        self.client = client
        let center = UNUserNotificationCenter.current()
        var settings = await center.notificationSettings()
        if settings.authorizationStatus == .notDetermined {
            _ = try? await center.requestAuthorization(options: [.alert, .sound])
            settings = await center.notificationSettings()
        }
        guard settings.authorizationStatus == .authorized || settings.authorizationStatus == .provisional else { return }
        UIApplication.shared.registerForRemoteNotifications()
        await upload()
    }

    func didReceiveToken(_ hex: String) {
        token = hex
        Task { await upload() }
    }

    private func upload() async {
        guard let token, let client else { return }
        let id = ObjectIdentifier(client)
        if let u = uploaded, u.token == token, u.client == id { return }
        do {
            try await client.send("/push/register", method: "POST", body: PushLogic.registrationBody(token: token))
            uploaded = (token, id)
        } catch {
            // Try again the next time the app connects.
        }
    }
}
