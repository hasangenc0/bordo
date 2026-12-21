import Foundation

extension ServerProfile {
    /// True for servers the in-app setup created, because only those have a record of what to clean up.
    var createdBySetup: Bool { FileSetupStateStore().state(profileID: id) != nil }
}
