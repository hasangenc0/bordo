import AuthenticationServices
import UIKit

/// Runs the browser step of an OAuth sign-in in the system's sign-in sheet. The page's redirect to
/// `bordo://oauth/callback?...` comes back here, so no public callback address is needed.
@MainActor
final class OAuthWebSession: NSObject, ASWebAuthenticationPresentationContextProviding {
    private var session: ASWebAuthenticationSession?

    func authenticate(url: URL, callbackScheme: String) async throws -> URL {
        try await withCheckedThrowingContinuation { (cont: CheckedContinuation<URL, Error>) in
            let s = ASWebAuthenticationSession(url: url, callbackURLScheme: callbackScheme) { [weak self] callback, error in
                self?.session = nil
                if let error {
                    if (error as? ASWebAuthenticationSessionError)?.code == .canceledLogin {
                        cont.resume(throwing: OAuthCancelled())
                    } else {
                        cont.resume(throwing: error)
                    }
                } else if let callback {
                    cont.resume(returning: callback)
                } else {
                    cont.resume(throwing: OAuthCancelled())
                }
            }
            s.presentationContextProvider = self
            s.prefersEphemeralWebBrowserSession = false // reuse an existing Google/other login
            session = s
            if !s.start() {
                session = nil
                cont.resume(throwing: AgentError(status: 0, message: "The sign-in sheet could not be opened."))
            }
        }
    }

    func presentationAnchor(for session: ASWebAuthenticationSession) -> ASPresentationAnchor {
        let scenes = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }
        return scenes.flatMap(\.windows).first(where: \.isKeyWindow) ?? scenes.first?.windows.first ?? ASPresentationAnchor()
    }
}
