import Foundation

struct TrackInfo: Equatable, Codable, Sendable {
    let title: String
    let artist: String
    let album: String?
    let duration: TimeInterval
    let trackNumber: Int?
    let persistentID: UInt64

    /// Stable key for identifying the same song (without modifying/stripping any metadata).
    var identityKey: String {
        "\(persistentID)|\(artist)|\(title)|\(album ?? "")"
    }

    var lookupCacheKey: String {
        "\(artist.lowercased())|\(title.lowercased())|\((album ?? "").lowercased())"
    }

    var durationMs: Int? {
        guard duration > 0 else { return nil }
        return Int((duration * 1000.0).rounded())
    }
}

struct MBIDMatch: Equatable, Codable, Sendable {
    let recordingMBID: String?
    let releaseMBID: String?
    let artistMBIDs: [String]

    var hasAnyMBID: Bool {
        recordingMBID != nil || releaseMBID != nil || !artistMBIDs.isEmpty
    }
}

struct PendingListen: Identifiable, Codable, Sendable {
    let id: UUID
    let track: TrackInfo
    let listenedAt: Int
    let mbids: MBIDMatch?

    init(id: UUID = UUID(), track: TrackInfo, listenedAt: Int, mbids: MBIDMatch?) {
        self.id = id
        self.track = track
        self.listenedAt = listenedAt
        self.mbids = mbids
    }
}

struct ActivityLogEntry: Identifiable, Sendable {
    enum Kind: String, Sendable {
        case playingNow = "Now Playing"
        case scrobble = "Scrobbled"
        case queued = "Queued"
        case info = "Info"
        case error = "Error"
    }

    let id = UUID()
    let timestamp = Date()
    let kind: Kind
    let message: String
}
