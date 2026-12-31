import Combine
import Foundation
import MediaPlayer
import UIKit

@MainActor
final class ScrobbleManager: ObservableObject {
    static let shared = ScrobbleManager()

    // MARK: - Published UI State
    @Published var isKeepAliveActive: Bool = false
    @Published var isMonitoring: Bool = false
    @Published var mediaAuthStatus: MPMediaLibraryAuthorizationStatus = MPMediaLibrary.authorizationStatus()

    @Published var currentTrack: TrackInfo?
    @Published var currentArtwork: UIImage?
    @Published var currentMBIDs: MBIDMatch?
    @Published var isPlaying: Bool = false
    @Published var accumulatedPlayTime: TimeInterval = 0
    @Published var scrobbleThreshold: TimeInterval = 0
    @Published var hasScrobbledCurrent: Bool = false
    @Published var hasSentPlayingNow: Bool = false

    @Published var idleSecondsRemaining: Int?
    @Published var pendingQueue: [PendingListen] = []
    @Published var activityLog: [ActivityLogEntry] = []
    @Published var scrobblesToday: Int = 0

    // MARK: - Settings (persisted)
    @Published var connectedUsername: String {
        didSet { UserDefaults.standard.set(connectedUsername, forKey: Keys.username) }
    }

    @Published var playingNowDelaySeconds: Double {
        didSet { UserDefaults.standard.set(playingNowDelaySeconds, forKey: Keys.playingNowDelay) }
    }

    @Published var autoSleepMinutes: Int {
        didSet { UserDefaults.standard.set(autoSleepMinutes, forKey: Keys.autoSleepMinutes) }
    }

    @Published var enableMBIDLookup: Bool {
        didSet { UserDefaults.standard.set(enableMBIDLookup, forKey: Keys.enableMBIDLookup) }
    }

    // MARK: - Internal Services
    private let keepAlive = SilentAudioKeepAlive()
    private let client = ListenBrainzClient()
    private let player = MPMusicPlayerController.systemMusicPlayer

    private var heartbeatTimer: Timer?
    private var playingNowTask: Task<Void, Never>?
    private var clearPlayingNowTask: Task<Void, Never>?
    private var mbidLookupTask: Task<Void, Never>?
    private var playerObservers: [NSObjectProtocol] = []

    private var trackStartedAt: Date = Date()
    private var lastTickDate: Date?
    private var lastObservedPlaybackTime: TimeInterval = 0
    private var pausedSince: Date?
    private var isFlushingQueue = false

    private enum Keys {
        static let username = "lb_connected_username"
        static let playingNowDelay = "lb_playing_now_delay"
        static let autoSleepMinutes = "lb_auto_sleep_minutes"
        static let enableMBIDLookup = "lb_enable_mbid_lookup"
        static let scrobblesTodayCount = "lb_scrobbles_today_count"
        static let scrobblesTodayDay = "lb_scrobbles_today_day"
    }

    private init() {
        let defaults = UserDefaults.standard
        self.connectedUsername = defaults.string(forKey: Keys.username) ?? ""
        self.playingNowDelaySeconds = defaults.object(forKey: Keys.playingNowDelay) as? Double ?? 5.0
        self.autoSleepMinutes = defaults.object(forKey: Keys.autoSleepMinutes) as? Int ?? 10
        self.enableMBIDLookup = defaults.object(forKey: Keys.enableMBIDLookup) as? Bool ?? true

        loadTodayCount()
        loadQueue()
    }

    // MARK: - Token Management

    var userToken: String {
        KeychainHelper.loadToken()
    }

    var hasToken: Bool {
        !userToken.isEmpty
    }

    func saveAndValidateToken(_ token: String) async throws -> String {
        let trimmed = token.trimmingCharacters(in: .whitespacesAndNewlines)
        let username = try await client.validateToken(trimmed)
        KeychainHelper.saveToken(trimmed)
        connectedUsername = username
        log(.info, "Connected to ListenBrainz as \(username)")
        await flushPendingQueue()
        return username
    }

    func clearToken() {
        KeychainHelper.saveToken("")
        connectedUsername = ""
        log(.info, "Disconnected ListenBrainz token")
    }

    // MARK: - Permissions

    func requestMediaLibraryAccess() async {
        let status = await withCheckedContinuation { continuation in
            MPMediaLibrary.requestAuthorization { newStatus in
                continuation.resume(returning: newStatus)
            }
        }
        mediaAuthStatus = status
        if status == .authorized {
            log(.info, "Apple Music library access granted")
            refreshNowPlaying()
        } else {
            log(.error, "Apple Music library permission not granted (\(status.rawValue))")
        }
    }

    // MARK: - Lifecycle Controls

    func startMonitoring(withKeepAlive: Bool = true) {
        if !isMonitoring {
            registerPlayerObservers()
            startHeartbeat()
            isMonitoring = true
        }

        if withKeepAlive {
            do {
                try keepAlive.start()
                isKeepAliveActive = true
                pausedSince = nil
                idleSecondsRemaining = nil
                log(.info, "Keep-alive started (silent .mixWithOthers)")
            } catch {
                isKeepAliveActive = false
                log(.error, "Failed to start silent audio: \(error.localizedDescription)")
            }
        }

        refreshNowPlaying()
        Task { await flushPendingQueue() }
    }

    func stopKeepAlive(reason: String = "Keep-alive stopped") {
        keepAlive.stop()
        isKeepAliveActive = false
        idleSecondsRemaining = nil
        pausedSince = nil
        playingNowTask?.cancel()
        playingNowTask = nil
        clearPlayingNowTask?.cancel()
        clearPlayingNowTask = nil
        if hasSentPlayingNow {
            hasSentPlayingNow = false
            let token = userToken
            let user = connectedUsername
            let track = currentTrack
            Task { [weak self] in
                await self?.client.clearPlayingNow(
                    token: token,
                    username: user,
                    expectedArtist: track?.artist,
                    expectedTitle: track?.title
                )
            }
        }
        log(.info, reason)
    }

    /// Cleanly resets the silent audio session and system music player observer.
    /// Ideal for the "When Marvis Pro is Opened" Shortcuts automation (handles force-close & reopen).
    func wakeAndRestart() {
        teardownPlayerObservers()
        stopHeartbeat()
        isMonitoring = false

        do {
            try keepAlive.restart()
            isKeepAliveActive = true
            pausedSince = nil
            idleSecondsRemaining = nil
        } catch {
            isKeepAliveActive = false
            log(.error, "Restart audio failed: \(error.localizedDescription)")
        }

        registerPlayerObservers()
        startHeartbeat()
        isMonitoring = true

        log(.info, "Engine restarted & listening")
        refreshNowPlaying()
        Task { await flushPendingQueue() }
    }

    // MARK: - Player Observation

    private func registerPlayerObservers() {
        teardownPlayerObservers()
        player.beginGeneratingPlaybackNotifications()

        let center = NotificationCenter.default
        let itemObs = center.addObserver(
            forName: .MPMusicPlayerControllerNowPlayingItemDidChange,
            object: player,
            queue: .main
        ) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.refreshNowPlaying()
            }
        }

        let stateObs = center.addObserver(
            forName: .MPMusicPlayerControllerPlaybackStateDidChange,
            object: player,
            queue: .main
        ) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.handlePlaybackStateChange()
            }
        }

        playerObservers = [itemObs, stateObs]
    }

    private func teardownPlayerObservers() {
        for observer in playerObservers {
            NotificationCenter.default.removeObserver(observer)
        }
        playerObservers.removeAll()
        player.endGeneratingPlaybackNotifications()
    }

    func handleSceneBecameActive() {
        mediaAuthStatus = MPMediaLibrary.authorizationStatus()
        loadTodayCount()
        refreshNowPlaying()
        Task { await flushPendingQueue() }
    }

    private func startHeartbeat() {
        stopHeartbeat()
        let timer = Timer(timeInterval: 1.0, repeats: true) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.onHeartbeat()
            }
        }
        RunLoop.main.add(timer, forMode: .common)
        heartbeatTimer = timer
    }

    private func stopHeartbeat() {
        heartbeatTimer?.invalidate()
        heartbeatTimer = nil
    }

    // MARK: - Track & Playback Handling

    func refreshNowPlaying() {
        let state = player.playbackState
        isPlaying = (state == .playing)

        guard let item = player.nowPlayingItem,
              let title = item.title, !title.isEmpty,
              let artist = item.artist, !artist.isEmpty else {
            if currentTrack != nil {
                finalizeOutgoingTrackIfEligible()
                currentTrack = nil
                currentArtwork = nil
                currentMBIDs = nil
                accumulatedPlayTime = 0
                scrobbleThreshold = 0
                hasScrobbledCurrent = false
                playingNowTask?.cancel()
                playingNowTask = nil
                mbidLookupTask?.cancel()
                if hasSentPlayingNow {
                    scheduleClearPlayingNow(delaySeconds: 10.0)
                }
            }
            updateIdleState()
            return
        }

        let album = item.albumTitle
        let duration = item.playbackDuration
        let trackNum = item.albumTrackNumber > 0 ? item.albumTrackNumber : nil
        let info = TrackInfo(
            title: title,
            artist: artist,
            album: (album?.isEmpty == false) ? album : nil,
            duration: duration,
            trackNumber: trackNum,
            persistentID: item.persistentID
        )

        if info.identityKey != currentTrack?.identityKey {
            finalizeOutgoingTrackIfEligible()
            beginNewTrackSession(info: info, mediaItem: item)
        } else if isPlaying {
            clearPlayingNowTask?.cancel()
            clearPlayingNowTask = nil
            pausedSince = nil
            idleSecondsRemaining = nil
            if !hasSentPlayingNow && playingNowTask == nil {
                schedulePlayingNow(for: info)
            }
        }

        updateIdleState()
    }

    private func finalizeOutgoingTrackIfEligible() {
        guard let outgoing = currentTrack, !hasScrobbledCurrent, scrobbleThreshold > 0 else { return }
        if let lastTick = lastTickDate {
            let delta = min(max(0, Date().timeIntervalSince(lastTick)), 30.0)
            accumulatedPlayTime += delta
        }
        if accumulatedPlayTime >= scrobbleThreshold {
            hasScrobbledCurrent = true
            let listenedAt = Int(trackStartedAt.timeIntervalSince1970)
            let mbids = currentMBIDs
            Task { [weak self] in
                await self?.scrobbleTrack(outgoing, listenedAt: listenedAt, mbids: mbids)
            }
        }
    }

    private func handlePlaybackStateChange() {
        let playingNow = (player.playbackState == .playing)
        let wasPausedForLong = pausedSince.map { Date().timeIntervalSince($0) >= 30 } ?? false
        isPlaying = playingNow

        if playingNow {
            clearPlayingNowTask?.cancel()
            clearPlayingNowTask = nil
            pausedSince = nil
            idleSecondsRemaining = nil
            lastTickDate = Date()
            if !isKeepAliveActive {
                try? keepAlive.start()
                isKeepAliveActive = keepAlive.active
            }
            if wasPausedForLong || !hasSentPlayingNow, let track = currentTrack {
                // ListenBrainz clears playing_now after inactivity or our pause-clear; re-send on resume
                hasSentPlayingNow = false
                schedulePlayingNow(for: track)
            }
            refreshNowPlaying()
        } else {
            lastTickDate = nil
            if hasSentPlayingNow {
                scheduleClearPlayingNow(delaySeconds: 15.0)
            }
            updateIdleState()
        }
    }

    private func scheduleClearPlayingNow(delaySeconds: Double) {
        clearPlayingNowTask?.cancel()
        clearPlayingNowTask = Task { [weak self] in
            guard let self else { return }
            if delaySeconds > 0 {
                try? await Task.sleep(nanoseconds: UInt64(delaySeconds * 1_000_000_000))
            }
            guard !Task.isCancelled, !self.isPlaying, self.hasSentPlayingNow else { return }
            let token = self.userToken
            let user = self.connectedUsername
            let track = self.currentTrack
            self.hasSentPlayingNow = false
            let cleared = await self.client.clearPlayingNow(
                token: token,
                username: user,
                expectedArtist: track?.artist,
                expectedTitle: track?.title
            )
            if cleared {
                self.log(.info, "Cleared Playing Now (paused)")
            } else {
                self.log(.info, "Skipped clearing Playing Now (another device took over)")
            }
        }
    }

    private func beginNewTrackSession(info: TrackInfo, mediaItem: MPMediaItem) {
        playingNowTask?.cancel()
        playingNowTask = nil
        clearPlayingNowTask?.cancel()
        clearPlayingNowTask = nil
        mbidLookupTask?.cancel()
        mbidLookupTask = nil

        currentTrack = info
        currentArtwork = mediaItem.artwork?.image(at: CGSize(width: 512, height: 512))
        currentMBIDs = nil
        trackStartedAt = Date()
        accumulatedPlayTime = 0
        scrobbleThreshold = computeThreshold(for: info.duration)
        hasScrobbledCurrent = false
        hasSentPlayingNow = false
        lastObservedPlaybackTime = max(0, player.currentPlaybackTime)
        lastTickDate = isPlaying ? Date() : nil

        // Start MBID resolution immediately so cover art is ready for both playing_now and scrobble
        if enableMBIDLookup {
            let token = userToken
            mbidLookupTask = Task { [weak self] in
                guard let self else { return }
                let resolved = await self.client.lookupMBIDs(for: info, token: token)
                guard !Task.isCancelled, self.currentTrack?.identityKey == info.identityKey else { return }
                self.currentMBIDs = resolved
            }
        }

        if isPlaying {
            schedulePlayingNow(for: info)
        }
    }

    private func schedulePlayingNow(for track: TrackInfo) {
        playingNowTask?.cancel()
        let delay = max(0, playingNowDelaySeconds)

        playingNowTask = Task { [weak self] in
            guard let self else { return }
            if delay > 0 {
                try? await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
            }
            guard !Task.isCancelled else { return }
            guard self.isPlaying, self.currentTrack?.identityKey == track.identityKey else { return }

            // Wait briefly for in-flight MBID lookup so playing_now includes release_mbid for album art
            if self.enableMBIDLookup && self.currentMBIDs == nil, let lookupTask = self.mbidLookupTask {
                await lookupTask.value
            }

            guard !Task.isCancelled, self.isPlaying, self.currentTrack?.identityKey == track.identityKey else { return }
            await self.sendPlayingNow(for: track, mbids: self.currentMBIDs)
        }
    }

    private func onHeartbeat() {
        let state = player.playbackState
        let playingNow = (state == .playing)
        isPlaying = playingNow

        // Poll current item in case an iOS notification was missed
        if let item = player.nowPlayingItem,
           let title = item.title, !title.isEmpty,
           let artist = item.artist, !artist.isEmpty {
            let candidateKey = "\(item.persistentID)|\(artist)|\(title)|\(item.albumTitle ?? "")"
            if candidateKey != currentTrack?.identityKey {
                refreshNowPlaying()
                return
            }
        }

        guard playingNow, let track = currentTrack else {
            lastTickDate = nil
            updateIdleState()
            return
        }

        pausedSince = nil
        idleSecondsRemaining = nil

        let now = Date()
        let currentPos = player.currentPlaybackTime
        if currentPos.isFinite && currentPos >= 0 {
            // Detect repeat / loop of the exact same track
            if hasScrobbledCurrent && lastObservedPlaybackTime > 20 && currentPos < 10 {
                trackStartedAt = now
                accumulatedPlayTime = 0
                hasScrobbledCurrent = false
                hasSentPlayingNow = false
                lastObservedPlaybackTime = currentPos
                lastTickDate = now
                schedulePlayingNow(for: track)
                return
            }
            lastObservedPlaybackTime = currentPos
        }

        if let lastTick = lastTickDate {
            let delta = min(max(0, now.timeIntervalSince(lastTick)), 30.0)
            accumulatedPlayTime += delta
        }
        lastTickDate = now

        if !hasScrobbledCurrent && scrobbleThreshold > 0 && accumulatedPlayTime >= scrobbleThreshold {
            hasScrobbledCurrent = true
            let listenedAt = Int(trackStartedAt.timeIntervalSince1970)
            let mbids = currentMBIDs
            Task { [weak self] in
                await self?.scrobbleTrack(track, listenedAt: listenedAt, mbids: mbids)
            }
        }
    }

    private func updateIdleState() {
        guard isKeepAliveActive, autoSleepMinutes > 0 else {
            idleSecondsRemaining = nil
            return
        }

        if isPlaying {
            pausedSince = nil
            idleSecondsRemaining = nil
            return
        }

        if pausedSince == nil {
            pausedSince = Date()
        }

        let elapsed = Int(Date().timeIntervalSince(pausedSince!))
        let total = autoSleepMinutes * 60
        let remaining = max(0, total - elapsed)
        idleSecondsRemaining = remaining

        if remaining == 0 {
            stopKeepAlive(reason: "Auto-slept after \(autoSleepMinutes) min idle")
        }
    }

    /// Standard ListenBrainz rule: 50% of track duration or 4 minutes (240s), whichever is lower.
    /// Tracks shorter than 30 seconds are not scrobbled unless duration is unknown.
    private func computeThreshold(for duration: TimeInterval) -> TimeInterval {
        guard duration.isFinite && duration > 0 else { return 30 }
        if duration < 30 { return 0 }
        return min(duration * 0.5, 240.0)
    }

    // MARK: - ListenBrainz Submissions & Offline Queue

    private func sendPlayingNow(for track: TrackInfo, mbids: MBIDMatch?) async {
        let token = userToken
        guard !token.isEmpty else {
            log(.error, "No ListenBrainz token — skipped Playing Now")
            return
        }

        do {
            try await client.submitPlayingNow(track: track, mbids: mbids, token: token)
            hasSentPlayingNow = true
            let artTag = mbids?.releaseMBID != nil ? " [art linked]" : ""
            log(.playingNow, "\(track.artist) – \(track.title)\(artTag)")
        } catch {
            log(.error, "Playing Now failed: \(error.localizedDescription)")
        }
    }

    func sendPlayingNowManually() {
        guard let track = currentTrack else { return }
        let mbids = currentMBIDs
        Task {
            await sendPlayingNow(for: track, mbids: mbids)
        }
    }

    private func scrobbleTrack(_ track: TrackInfo, listenedAt: Int, mbids: MBIDMatch?) async {
        let token = userToken
        var resolvedMBIDs = mbids
        if enableMBIDLookup && resolvedMBIDs == nil && !token.isEmpty {
            resolvedMBIDs = await client.lookupMBIDs(for: track, token: token)
        }

        guard !token.isEmpty else {
            enqueue(PendingListen(track: track, listenedAt: listenedAt, mbids: resolvedMBIDs))
            log(.queued, "No token — queued \(track.artist) – \(track.title)")
            return
        }

        do {
            try await client.submitListen(track: track, listenedAt: listenedAt, mbids: resolvedMBIDs, token: token)
            incrementTodayCount(by: 1)
            let artTag = resolvedMBIDs?.releaseMBID != nil ? " [art linked]" : ""
            log(.scrobble, "\(track.artist) – \(track.title)\(artTag)")
            await flushPendingQueue()
        } catch {
            enqueue(PendingListen(track: track, listenedAt: listenedAt, mbids: resolvedMBIDs))
            log(.queued, "Offline/error — queued \(track.artist) – \(track.title) (\(error.localizedDescription))")
        }
    }

    func scrobbleNowManually() {
        guard let track = currentTrack else { return }
        hasScrobbledCurrent = true
        let listenedAt = Int(trackStartedAt.timeIntervalSince1970)
        let mbids = currentMBIDs
        Task {
            await scrobbleTrack(track, listenedAt: listenedAt, mbids: mbids)
        }
    }

    func flushPendingQueue() async {
        guard !isFlushingQueue, !pendingQueue.isEmpty else { return }
        let token = userToken
        guard !token.isEmpty else { return }

        isFlushingQueue = true
        defer { isFlushingQueue = false }

        var remaining: [PendingListen] = []
        var syncedCount = 0
        let chunkSize = 50
        let snapshot = pendingQueue

        var index = 0
        while index < snapshot.count {
            let end = min(index + chunkSize, snapshot.count)
            let chunk = Array(snapshot[index..<end])
            do {
                try await client.submitBatch(chunk, token: token)
                syncedCount += chunk.count
            } catch let ListenBrainzError.httpError(code, _) where code == 400 {
                // One malformed listen shouldn't permanently jam the whole queue; retry individually.
                for item in chunk {
                    do {
                        try await client.submitListen(
                            track: item.track,
                            listenedAt: item.listenedAt,
                            mbids: item.mbids,
                            token: token
                        )
                        syncedCount += 1
                    } catch let ListenBrainzError.httpError(itemCode, body) where itemCode == 400 {
                        log(.error, "Dropped invalid queued listen \(item.track.artist) – \(item.track.title): \(body)")
                    } catch {
                        remaining.append(item)
                    }
                }
            } catch {
                remaining.append(contentsOf: snapshot[index...])
                log(.error, "Queue sync paused: \(error.localizedDescription)")
                break
            }
            index = end
        }

        pendingQueue = remaining
        saveQueue()

        if syncedCount > 0 {
            incrementTodayCount(by: syncedCount)
            log(.scrobble, "Synced \(syncedCount) queued listen(s) to ListenBrainz")
        }
    }

    // MARK: - Daily Stats & Debug Log

    private func todayDayKey() -> String {
        let formatter = DateFormatter()
        formatter.calendar = Calendar.current
        formatter.dateFormat = "yyyy-MM-dd"
        return formatter.string(from: Date())
    }

    private func loadTodayCount() {
        let defaults = UserDefaults.standard
        let today = todayDayKey()
        if defaults.string(forKey: Keys.scrobblesTodayDay) == today {
            scrobblesToday = defaults.integer(forKey: Keys.scrobblesTodayCount)
        } else {
            scrobblesToday = 0
            defaults.set(today, forKey: Keys.scrobblesTodayDay)
            defaults.set(0, forKey: Keys.scrobblesTodayCount)
        }
    }

    private func incrementTodayCount(by amount: Int) {
        loadTodayCount()
        scrobblesToday += amount
        UserDefaults.standard.set(scrobblesToday, forKey: Keys.scrobblesTodayCount)
    }

    func clearActivityLog() {
        activityLog.removeAll()
    }

    func formattedDebugLog() -> String {
        let header = """
        ListeningBox Debug Log
        Version: \(Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? "?")
        Keep-Alive Active: \(isKeepAliveActive)
        Playing: \(isPlaying)
        Connected User: \(connectedUsername.isEmpty ? "(none)" : connectedUsername)
        Pending Queue: \(pendingQueue.count)
        Scrobbles Today: \(scrobblesToday)
        ---
        """
        let formatter = DateFormatter()
        formatter.dateFormat = "HH:mm:ss"
        let lines = activityLog.map { "[\(formatter.string(from: $0.timestamp))] [\($0.kind.rawValue)] \($0.message)" }
        return header + "\n" + lines.joined(separator: "\n")
    }

    // MARK: - Persistence & Logging

    private var queueFileURL: URL {
        let dir = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first!
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        return dir.appendingPathComponent("pending_listens.json")
    }

    private func enqueue(_ listen: PendingListen) {
        pendingQueue.append(listen)
        saveQueue()
    }

    private func saveQueue() {
        guard let data = try? JSONEncoder().encode(pendingQueue) else { return }
        try? data.write(to: queueFileURL, options: .atomic)
    }

    private func loadQueue() {
        guard let data = try? Data(contentsOf: queueFileURL),
              let items = try? JSONDecoder().decode([PendingListen].self, from: data) else {
            return
        }
        pendingQueue = items
    }

    private func log(_ kind: ActivityLogEntry.Kind, _ message: String) {
        activityLog.insert(ActivityLogEntry(kind: kind, message: message), at: 0)
        if activityLog.count > 100 {
            activityLog.removeLast(activityLog.count - 100)
        }
    }
}
