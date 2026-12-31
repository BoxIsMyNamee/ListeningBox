import Foundation

enum ListenBrainzError: LocalizedError {
    case missingToken
    case invalidToken
    case httpError(Int, String)
    case invalidResponse

    var errorDescription: String? {
        switch self {
        case .missingToken:
            return "ListenBrainz user token is not configured."
        case .invalidToken:
            return "ListenBrainz rejected the user token."
        case let .httpError(code, body):
            return "HTTP \(code): \(body)"
        case .invalidResponse:
            return "Unexpected response from ListenBrainz."
        }
    }
}

actor ListenBrainzClient {
    private let session: URLSession
    private let lbBaseURL = URL(string: "https://api.listenbrainz.org")!
    private let mbBaseURL = URL(string: "https://musicbrainz.org")!
    private let userAgent = "ListeningBox/1.0.0 (https://github.com/BoxIsMyNamee/ListeningBox)"

    private var mbidCache: [String: MBIDMatch] = [:]
    private var negativeCache: Set<String> = []
    private let maxCacheEntries = 500

    init() {
        let config = URLSessionConfiguration.default
        config.timeoutIntervalForRequest = 15
        config.timeoutIntervalForResource = 30
        self.session = URLSession(configuration: config)
        self.mbidCache = Self.loadDiskCache()
    }

    // MARK: - Token Validation

    func validateToken(_ token: String) async throws -> String {
        let trimmed = token.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { throw ListenBrainzError.missingToken }

        var request = URLRequest(url: lbBaseURL.appendingPathComponent("1/validate-token"))
        request.httpMethod = "GET"
        request.setValue("Token \(trimmed)", forHTTPHeaderField: "Authorization")
        request.setValue(userAgent, forHTTPHeaderField: "User-Agent")

        let (data, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse else {
            throw ListenBrainzError.invalidResponse
        }
        guard (200..<300).contains(http.statusCode) else {
            let text = String(data: data, encoding: .utf8) ?? ""
            throw ListenBrainzError.httpError(http.statusCode, text)
        }

        struct ValidateResponse: Decodable {
            let valid: Bool
            let user_name: String?
        }

        let decoded = try JSONDecoder().decode(ValidateResponse.self, from: data)
        guard decoded.valid, let username = decoded.user_name, !username.isEmpty else {
            throw ListenBrainzError.invalidToken
        }
        return username
    }

    // MARK: - MBID Lookup (for Cover Art Archive album art on ListenBrainz)

    private enum LookupOutcome {
        case found(MBIDMatch)
        case notFound
        case transientError
    }

    /// Resolves MusicBrainz IDs (`recording_mbid`, `release_mbid`, `artist_mbids`) so
    /// ListenBrainz can link the listen to Cover Art Archive and display album artwork
    /// instead of a blank placeholder. Does NOT alter or strip the submitted track metadata.
    func lookupMBIDs(for track: TrackInfo, token: String) async -> MBIDMatch? {
        let cacheKey = track.lookupCacheKey
        if let cached = mbidCache[cacheKey] {
            return cached
        }
        if negativeCache.contains(cacheKey) {
            return nil
        }

        var hitTransientError = false
        var bestPartialMatch: MBIDMatch?

        // 1a. Authenticated ListenBrainz metadata lookup with release_name first
        switch await lookupViaListenBrainz(artist: track.artist, title: track.title, release: track.album, token: token) {
        case .found(let match):
            if match.releaseMBID != nil {
                let enriched = await enrichWithCAARelease(match, token: token)
                storeInCache(key: cacheKey, match: enriched)
                return enriched
            }
            bestPartialMatch = match
        case .notFound:
            break
        case .transientError:
            hitTransientError = true
        }

        // 1b. Retry ListenBrainz without release_name when album is non-empty
        // (Apple Music's " - Single" / " - EP" suffixes often break release matching)
        let hasAlbum = track.album.map { !$0.isEmpty } ?? false
        if hasAlbum {
            switch await lookupViaListenBrainz(artist: track.artist, title: track.title, release: nil, token: token) {
            case .found(let match):
                if match.releaseMBID != nil {
                    let enriched = await enrichWithCAARelease(match, token: token)
                    storeInCache(key: cacheKey, match: enriched)
                    return enriched
                }
                if bestPartialMatch == nil {
                    bestPartialMatch = match
                }
            case .notFound:
                break
            case .transientError:
                hitTransientError = true
            }
        }

        // 1c. Retry ListenBrainz with bracketed/parenthesized suffixes stripped from title (search query only)
        // Catches tracks like "no stillson 6 cirk [Houston, TX 12.17.16]" or "(feat. ...)" / "(Remastered)".
        let cleanedTitle = cleanedTitleForSearch(track.title)
        if !cleanedTitle.isEmpty && cleanedTitle.lowercased() != track.title.lowercased() {
            switch await lookupViaListenBrainz(artist: track.artist, title: cleanedTitle, release: nil, token: token) {
            case .found(let match):
                if match.releaseMBID != nil {
                    let enriched = await enrichWithCAARelease(match, token: token)
                    storeInCache(key: cacheKey, match: enriched)
                    return enriched
                }
                if bestPartialMatch == nil {
                    bestPartialMatch = match
                }
            case .notFound:
                break
            case .transientError:
                hitTransientError = true
            }
        }

        // 2. Single gentle fallback to MusicBrainz recording search (using cleaned title & normalized release query)
        switch await lookupViaMusicBrainz(track: track, searchTitle: cleanedTitle.isEmpty ? track.title : cleanedTitle) {
        case .found(let match) where match.hasAnyMBID:
            let enriched = await enrichWithCAARelease(match, token: token)
            storeInCache(key: cacheKey, match: enriched)
            return enriched
        case .found, .notFound:
            break
        case .transientError:
            hitTransientError = true
        }

        // Preserve partial ListenBrainz match (e.g. recording_mbid/artist_mbids) if MusicBrainz failed or found nothing
        if let partial = bestPartialMatch, partial.hasAnyMBID {
            let enriched = await enrichWithCAARelease(partial, token: token)
            storeInCache(key: cacheKey, match: enriched)
            return enriched
        }

        // Only negative-cache when no lookup encountered a transient error (503/429/network failure)
        if !hitTransientError {
            negativeCache.insert(cacheKey)
        }
        return nil
    }

    /// Queries ListenBrainz `/1/metadata/recording/?inc=release` to prefer `caa_release_mbid`
    /// (the release pressing that actually has Cover Art Archive artwork uploaded) over a sibling
    /// pressing whose CAA endpoint returns 404.
    private func enrichWithCAARelease(_ match: MBIDMatch, token: String) async -> MBIDMatch {
        guard let recordingMBID = match.recordingMBID, !recordingMBID.isEmpty else {
            return match
        }
        if let caaReleaseMBID = await resolveCAAReleaseMBID(for: recordingMBID, token: token) {
            return MBIDMatch(
                recordingMBID: match.recordingMBID,
                releaseMBID: caaReleaseMBID,
                artistMBIDs: match.artistMBIDs
            )
        }
        return match
    }

    private func resolveCAAReleaseMBID(for recordingMBID: String, token: String) async -> String? {
        let trimmed = token.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }

        var components = URLComponents(url: lbBaseURL.appendingPathComponent("1/metadata/recording/"), resolvingAgainstBaseURL: false)
        components?.queryItems = [
            URLQueryItem(name: "recording_mbids", value: recordingMBID),
            URLQueryItem(name: "inc", value: "release")
        ]
        guard let url = components?.url else { return nil }

        var request = URLRequest(url: url)
        request.httpMethod = "GET"
        request.setValue("Token \(trimmed)", forHTTPHeaderField: "Authorization")
        request.setValue(userAgent, forHTTPHeaderField: "User-Agent")

        do {
            let (data, response) = try await session.data(for: request)
            guard let http = response as? HTTPURLResponse, (200..<300).contains(http.statusCode) else {
                return nil
            }

            struct RecordingMetadataEntry: Decodable {
                struct ReleaseInfo: Decodable {
                    let caa_release_mbid: String?
                }
                let release: ReleaseInfo?
            }

            let decoded = try JSONDecoder().decode([String: RecordingMetadataEntry].self, from: data)
            if let caa = decoded[recordingMBID]?.release?.caa_release_mbid, !caa.isEmpty {
                return caa
            }
            return nil
        } catch {
            return nil
        }
    }

    private func storeInCache(key: String, match: MBIDMatch) {
        if mbidCache.count >= maxCacheEntries, let firstKey = mbidCache.keys.first {
            mbidCache.removeValue(forKey: firstKey)
        }
        mbidCache[key] = match
        Self.saveDiskCache(mbidCache)
    }

    private static var cacheFileURL: URL {
        let dir = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first!
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        return dir.appendingPathComponent("mbid_cache_v2.json")
    }

    private static func loadDiskCache() -> [String: MBIDMatch] {
        guard let data = try? Data(contentsOf: cacheFileURL),
              let decoded = try? JSONDecoder().decode([String: MBIDMatch].self, from: data) else {
            return [:]
        }
        return decoded
    }

    private static func saveDiskCache(_ cache: [String: MBIDMatch]) {
        guard let data = try? JSONEncoder().encode(cache) else { return }
        try? data.write(to: cacheFileURL, options: .atomic)
    }

    /// Strips `[...]` and `(...)` segments ONLY for fallback MBID search queries.
    /// Submitted track/artist/album metadata is never altered.
    private func cleanedTitleForSearch(_ title: String) -> String {
        let withoutBrackets = title
            .replacingOccurrences(of: #"\s*\[[^\]]*\]"#, with: "", options: .regularExpression)
            .replacingOccurrences(of: #"\s*\([^\)]*\)"#, with: "", options: .regularExpression)
            .replacingOccurrences(of: #"\s+"#, with: " ", options: .regularExpression)
            .trimmingCharacters(in: .whitespacesAndNewlines)
        return withoutBrackets
    }

    private func lookupViaListenBrainz(artist: String, title: String, release: String?, token: String) async -> LookupOutcome {
        let trimmed = token.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return .transientError }

        var components = URLComponents(url: lbBaseURL.appendingPathComponent("1/metadata/lookup/"), resolvingAgainstBaseURL: false)
        var items = [
            URLQueryItem(name: "artist_name", value: artist),
            URLQueryItem(name: "recording_name", value: title)
        ]
        if let album = release, !album.isEmpty {
            items.append(URLQueryItem(name: "release_name", value: album))
        }
        components?.queryItems = items

        guard let url = components?.url else { return .notFound }
        var request = URLRequest(url: url)
        request.httpMethod = "GET"
        request.setValue("Token \(trimmed)", forHTTPHeaderField: "Authorization")
        request.setValue(userAgent, forHTTPHeaderField: "User-Agent")

        do {
            let (data, response) = try await session.data(for: request)
            guard let http = response as? HTTPURLResponse, (200..<300).contains(http.statusCode) else {
                return .transientError
            }

            struct LookupResponse: Decodable {
                let recording_mbid: String?
                let release_mbid: String?
                let artist_mbids: [String]?
            }

            let decoded = try JSONDecoder().decode(LookupResponse.self, from: data)
            let match = MBIDMatch(
                recordingMBID: decoded.recording_mbid,
                releaseMBID: decoded.release_mbid,
                artistMBIDs: decoded.artist_mbids ?? []
            )
            return match.hasAnyMBID ? .found(match) : .notFound
        } catch {
            return .transientError
        }
    }

    private func lookupViaMusicBrainz(track: TrackInfo, searchTitle: String) async -> LookupOutcome {
        let escapedTrack = escapeLucene(searchTitle)
        let escapedArtist = escapeLucene(track.artist)
        var query = "recording:\"\(escapedTrack)\" AND artist:\"\(escapedArtist)\""
        let normalizedAlbum = track.album.map(normalizedReleaseForSearch)
        if let album = normalizedAlbum, !album.isEmpty {
            query += " AND release:\"\(escapeLucene(album))\""
        }
        return await queryMusicBrainzRecordings(query: query, preferredAlbum: normalizedAlbum)
    }

    /// Strips Apple Music's trailing " - Single" / " - EP" suffixes for MusicBrainz search queries only.
    /// Never applied to the submitted track metadata in `buildTrackMetadata`.
    private func normalizedReleaseForSearch(_ album: String) -> String {
        let trimmed = album.trimmingCharacters(in: .whitespacesAndNewlines)
        for suffix in [" - Single", " - EP"] {
            if trimmed.count > suffix.count,
               trimmed.range(of: suffix, options: [.anchored, .backwards, .caseInsensitive]) != nil {
                return String(trimmed.dropLast(suffix.count)).trimmingCharacters(in: .whitespacesAndNewlines)
            }
        }
        return trimmed
    }

    private func queryMusicBrainzRecordings(query: String, preferredAlbum: String?) async -> LookupOutcome {
        var components = URLComponents(url: mbBaseURL.appendingPathComponent("ws/2/recording/"), resolvingAgainstBaseURL: false)
        components?.queryItems = [
            URLQueryItem(name: "query", value: query),
            URLQueryItem(name: "fmt", value: "json"),
            URLQueryItem(name: "limit", value: "5")
        ]
        guard let url = components?.url else { return .notFound }

        var request = URLRequest(url: url)
        request.httpMethod = "GET"
        request.setValue(userAgent, forHTTPHeaderField: "User-Agent")
        request.setValue("application/json", forHTTPHeaderField: "Accept")

        do {
            let (data, response) = try await session.data(for: request)
            guard let http = response as? HTTPURLResponse, (200..<300).contains(http.statusCode) else {
                return .transientError
            }

            struct MBSearchResponse: Decodable {
                struct Recording: Decodable {
                    struct ArtistCredit: Decodable {
                        struct Artist: Decodable { let id: String }
                        let artist: Artist?
                    }
                    struct Release: Decodable {
                        let id: String
                        let title: String?
                        let status: String?
                    }
                    let id: String
                    let score: Int?
                    let artistCredit: [ArtistCredit]?
                    let releases: [Release]?

                    enum CodingKeys: String, CodingKey {
                        case id, score, releases
                        case artistCredit = "artist-credit"
                    }
                }
                let recordings: [Recording]?
            }

            let decoded = try JSONDecoder().decode(MBSearchResponse.self, from: data)
            guard let recordings = decoded.recordings, !recordings.isEmpty else { return .notFound }

            // Require a reasonably confident match (>= 80)
            let goodRecordings = recordings.filter { ($0.score ?? 0) >= 80 }
            guard let best = goodRecordings.first else { return .notFound }

            let artistMBIDs = (best.artistCredit ?? []).compactMap { $0.artist?.id }
            let releases = best.releases ?? []

            let preferredLower = preferredAlbum?.lowercased()
            let chosenRelease: MBSearchResponse.Recording.Release? =
                releases.first(where: { rel in
                    guard let preferredLower, let title = rel.title?.lowercased() else { return false }
                    return title == preferredLower
                })
                ?? releases.first(where: { ($0.status ?? "").lowercased() == "official" })
                ?? releases.first

            return .found(MBIDMatch(
                recordingMBID: best.id,
                releaseMBID: chosenRelease?.id,
                artistMBIDs: artistMBIDs
            ))
        } catch {
            return .transientError
        }
    }

    private func escapeLucene(_ input: String) -> String {
        input
            .replacingOccurrences(of: "\\", with: "\\\\")
            .replacingOccurrences(of: "\"", with: "\\\"")
    }

    // MARK: - Listen Submissions

    func submitPlayingNow(track: TrackInfo, mbids: MBIDMatch?, token: String) async throws {
        let entry: [String: Any] = [
            "track_metadata": buildTrackMetadata(track: track, mbids: mbids)
        ]
        try await postSubmitListens(listenType: "playing_now", payload: [entry], token: token)
    }

    /// Clears ListeningBox's live `playing_now` entry on ListenBrainz ONLY if ListenBrainz
    /// is still showing the track this device sent (preventing iPhone pauses from wiping
    /// Mac ListeningBox or other scrobblers that already took over).
    @discardableResult
    func clearPlayingNow(
        token: String,
        username: String? = nil,
        expectedArtist: String? = nil,
        expectedTitle: String? = nil
    ) async -> Bool {
        let trimmed = token.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return false }

        if let user = username?.trimmingCharacters(in: .whitespacesAndNewlines),
           !user.isEmpty,
           let encodedUser = user.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) {
            let checkURL = lbBaseURL.appendingPathComponent("1/user/\(encodedUser)/playing-now")
            var checkReq = URLRequest(url: checkURL)
            checkReq.httpMethod = "GET"
            checkReq.setValue("Token \(trimmed)", forHTTPHeaderField: "Authorization")
            checkReq.setValue(userAgent, forHTTPHeaderField: "User-Agent")

            if let (data, response) = try? await session.data(for: checkReq),
               let http = response as? HTTPURLResponse,
               (200..<300).contains(http.statusCode),
               let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
               let payload = json["payload"] as? [String: Any],
               let listens = payload["listens"] as? [[String: Any]] {
                guard let first = listens.first,
                      let tm = first["track_metadata"] as? [String: Any] else {
                    return false
                }
                let addInfo = tm["additional_info"] as? [String: Any]
                let owner = (addInfo?["submission_client"] as? String ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
                if !owner.isEmpty && owner.lowercased() != "listeningbox" {
                    return false
                }
                if let expArtist = expectedArtist, let expTitle = expectedTitle {
                    let activeArtist = (tm["artist_name"] as? String ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
                    let activeTitle = (tm["track_name"] as? String ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
                    if activeArtist.lowercased() != expArtist.lowercased() ||
                       activeTitle.lowercased() != expTitle.lowercased() {
                        return false
                    }
                }
            }
        }

        var request = URLRequest(url: lbBaseURL.appendingPathComponent("1/playing-now/delete"))
        request.httpMethod = "POST"
        request.setValue("Token \(trimmed)", forHTTPHeaderField: "Authorization")
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.setValue(userAgent, forHTTPHeaderField: "User-Agent")
        request.httpBody = try? JSONSerialization.data(withJSONObject: ["submission_client": "ListeningBox"])

        _ = try? await session.data(for: request)
        return true
    }

    func submitListen(track: TrackInfo, listenedAt: Int, mbids: MBIDMatch?, token: String) async throws {
        let entry: [String: Any] = [
            "listened_at": listenedAt,
            "track_metadata": buildTrackMetadata(track: track, mbids: mbids)
        ]
        try await postSubmitListens(listenType: "single", payload: [entry], token: token)
    }

    func submitBatch(_ listens: [PendingListen], token: String) async throws {
        guard !listens.isEmpty else { return }
        let payload: [[String: Any]] = listens.map { item in
            [
                "listened_at": item.listenedAt,
                "track_metadata": buildTrackMetadata(track: item.track, mbids: item.mbids)
            ]
        }
        try await postSubmitListens(listenType: "import", payload: payload, token: token)
    }

    private func buildTrackMetadata(track: TrackInfo, mbids: MBIDMatch?) -> [String: Any] {
        var additionalInfo: [String: Any] = [
            "media_player": "Apple Music",
            "submission_client": "ListeningBox",
            "submission_client_version": "1.0.0",
            "music_service": "music.apple.com"
        ]

        if let durationMs = track.durationMs {
            additionalInfo["duration_ms"] = durationMs
        }
        if let trackNumber = track.trackNumber, trackNumber > 0 {
            additionalInfo["tracknumber"] = trackNumber
        }
        if let recordingMBID = mbids?.recordingMBID {
            additionalInfo["recording_mbid"] = recordingMBID
        }
        if let releaseMBID = mbids?.releaseMBID {
            additionalInfo["release_mbid"] = releaseMBID
        }
        if let artistMBIDs = mbids?.artistMBIDs, !artistMBIDs.isEmpty {
            additionalInfo["artist_mbids"] = artistMBIDs
        }

        var metadata: [String: Any] = [
            "artist_name": track.artist,
            "track_name": track.title,
            "additional_info": additionalInfo
        ]

        if let album = track.album, !album.isEmpty {
            metadata["release_name"] = album
        }

        return metadata
    }

    private func postSubmitListens(listenType: String, payload: [[String: Any]], token: String) async throws {
        let trimmed = token.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { throw ListenBrainzError.missingToken }

        let bodyObj: [String: Any] = [
            "listen_type": listenType,
            "payload": payload
        ]

        var request = URLRequest(url: lbBaseURL.appendingPathComponent("1/submit-listens"))
        request.httpMethod = "POST"
        request.setValue("Token \(trimmed)", forHTTPHeaderField: "Authorization")
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.setValue(userAgent, forHTTPHeaderField: "User-Agent")
        request.httpBody = try JSONSerialization.data(withJSONObject: bodyObj)

        let (data, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse else {
            throw ListenBrainzError.invalidResponse
        }
        guard (200..<300).contains(http.statusCode) else {
            let text = String(data: data, encoding: .utf8) ?? ""
            throw ListenBrainzError.httpError(http.statusCode, text)
        }
    }
}
