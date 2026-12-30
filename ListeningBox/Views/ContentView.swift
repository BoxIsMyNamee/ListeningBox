import MediaPlayer
import SwiftUI

struct ContentView: View {
    @EnvironmentObject private var manager: ScrobbleManager
    @State private var showingSettings = false

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(spacing: 16) {
                    statusBanner
                    if !manager.hasToken {
                        tokenPromptCard
                    }
                    if manager.mediaAuthStatus != .authorized {
                        permissionCard
                    }
                    nowPlayingCard
                    controlsCard
                    if !manager.pendingQueue.isEmpty {
                        queueCard
                    }
                    activityLogCard
                }
                .padding()
            }
            .background(Color(.systemGroupedBackground))
            .navigationTitle("ListeningBox")
            .toolbar {
                ToolbarItem(placement: .topBarTrailing) {
                    Button {
                        showingSettings = true
                    } label: {
                        Image(systemName: "gearshape.fill")
                    }
                    .accessibilityLabel("Settings")
                }
            }
            .sheet(isPresented: $showingSettings) {
                SettingsView()
                    .environmentObject(manager)
            }
        }
    }

    // MARK: - Cards

    private var statusBanner: some View {
        HStack(spacing: 10) {
            Circle()
                .fill(statusColor)
                .frame(width: 10, height: 10)

            VStack(alignment: .leading, spacing: 2) {
                Text(statusTitle)
                    .font(.subheadline.weight(.semibold))
                Text(statusSubtitle)
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }

            Spacer()

            VStack(alignment: .trailing, spacing: 4) {
                if !manager.connectedUsername.isEmpty,
                   let profileURL = URL(string: "https://listenbrainz.org/user/\(manager.connectedUsername.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? manager.connectedUsername)") {
                    Link(destination: profileURL) {
                        HStack(spacing: 4) {
                            Text(manager.connectedUsername)
                            Image(systemName: "arrow.up.right")
                                .font(.caption2)
                        }
                        .font(.caption.weight(.medium))
                        .padding(.horizontal, 8)
                        .padding(.vertical, 4)
                        .background(Color.accentColor.opacity(0.15), in: Capsule())
                    }
                }

                if manager.scrobblesToday > 0 {
                    Text("\(manager.scrobblesToday) today")
                        .font(.caption2)
                        .foregroundStyle(.secondary)
                }
            }
        }
        .padding()
        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 16))
    }

    private var tokenPromptCard: some View {
        VStack(alignment: .leading, spacing: 8) {
            Label("Connect ListenBrainz", systemImage: "key.fill")
                .font(.headline)
            Text("Paste your ListenBrainz User Token in Settings so ListeningBox can push live Playing Now status and scrobbles.")
                .font(.subheadline)
                .foregroundStyle(.secondary)
            Button("Open Settings") {
                showingSettings = true
            }
            .buttonStyle(.borderedProminent)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding()
        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 16))
    }

    private var permissionCard: some View {
        VStack(alignment: .leading, spacing: 8) {
            Label("Apple Music Permission Needed", systemImage: "music.note.list")
                .font(.headline)
            Text("ListeningBox needs Media & Apple Music access to read what Marvis Pro / Apple Music is playing.")
                .font(.subheadline)
                .foregroundStyle(.secondary)
            Button("Grant Access") {
                Task { await manager.requestMediaLibraryAccess() }
            }
            .buttonStyle(.borderedProminent)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding()
        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 16))
    }

    private var nowPlayingCard: some View {
        VStack(alignment: .leading, spacing: 14) {
            HStack(spacing: 14) {
                artworkView
                    .frame(width: 72, height: 72)
                    .clipShape(RoundedRectangle(cornerRadius: 12))

                VStack(alignment: .leading, spacing: 4) {
                    if let track = manager.currentTrack {
                        Text(track.title)
                            .font(.headline)
                            .lineLimit(2)
                        Text(track.artist)
                            .font(.subheadline)
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                        if let album = track.album {
                            Text(album)
                                .font(.caption)
                                .foregroundStyle(.tertiary)
                                .lineLimit(1)
                        }
                    } else {
                        Text("Nothing Playing")
                            .font(.headline)
                            .foregroundStyle(.secondary)
                        Text("Start playing in Marvis Pro or Apple Music")
                            .font(.caption)
                            .foregroundStyle(.tertiary)
                    }
                }
                Spacer(minLength: 0)
            }

            if let track = manager.currentTrack {
                VStack(alignment: .leading, spacing: 6) {
                    let threshold = max(manager.scrobbleThreshold, 1)
                    let progress = min(1.0, manager.accumulatedPlayTime / threshold)

                    ProgressView(value: manager.hasScrobbledCurrent ? 1.0 : progress)
                        .tint(manager.hasScrobbledCurrent ? .green : .accentColor)

                    HStack {
                        if manager.hasScrobbledCurrent {
                            Label("Scrobbled", systemImage: "checkmark.circle.fill")
                                .font(.caption.weight(.medium))
                                .foregroundStyle(.green)
                        } else if manager.scrobbleThreshold == 0 {
                            Text("Track too short (< 30s)")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                        } else {
                            Text("\(Int(manager.accumulatedPlayTime))s / \(Int(manager.scrobbleThreshold))s to scrobble")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                        }

                        Spacer()

                        if manager.hasSentPlayingNow {
                            Label("Live", systemImage: "dot.radiowaves.left.and.right")
                                .font(.caption.weight(.medium))
                                .foregroundStyle(.orange)
                        }

                        if manager.currentMBIDs?.releaseMBID != nil {
                            Label("Art Linked", systemImage: "photo.fill")
                                .font(.caption.weight(.medium))
                                .foregroundStyle(.blue)
                        } else if track.album != nil {
                            Text("No MBID")
                                .font(.caption2)
                                .foregroundStyle(.secondary)
                        }
                    }
                }
            }
        }
        .padding()
        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 16))
    }

    @ViewBuilder
    private var artworkView: some View {
        if let image = manager.currentArtwork {
            Image(uiImage: image)
                .resizable()
                .scaledToFill()
        } else {
            ZStack {
                Color(.tertiarySystemFill)
                Image(systemName: "music.note")
                    .font(.title2)
                    .foregroundStyle(.secondary)
            }
        }
    }

    private var controlsCard: some View {
        HStack(spacing: 10) {
            Button {
                if manager.isKeepAliveActive {
                    manager.stopKeepAlive()
                } else {
                    manager.startMonitoring(withKeepAlive: true)
                }
            } label: {
                Label(
                    manager.isKeepAliveActive ? "Sleep" : "Wake",
                    systemImage: manager.isKeepAliveActive ? "moon.zzz.fill" : "waveform"
                )
                .frame(maxWidth: .infinity)
            }
            .buttonStyle(.borderedProminent)
            .tint(manager.isKeepAliveActive ? .orange : .accentColor)

            Button {
                manager.wakeAndRestart()
            } label: {
                Label("Restart", systemImage: "arrow.clockwise")
                    .frame(maxWidth: .infinity)
            }
            .buttonStyle(.bordered)

            if manager.currentTrack != nil {
                Button {
                    manager.sendPlayingNowManually()
                } label: {
                    Image(systemName: "dot.radiowaves.left.and.right")
                }
                .buttonStyle(.bordered)
                .accessibilityLabel("Send Playing Now")

                if !manager.hasScrobbledCurrent {
                    Button {
                        manager.scrobbleNowManually()
                    } label: {
                        Image(systemName: "paperplane.fill")
                    }
                    .buttonStyle(.bordered)
                    .accessibilityLabel("Scrobble Now")
                }
            }
        }
        .padding()
        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 16))
    }

    private var queueCard: some View {
        HStack {
            VStack(alignment: .leading, spacing: 2) {
                Text("\(manager.pendingQueue.count) Queued Listen(s)")
                    .font(.subheadline.weight(.semibold))
                Text("Waiting to sync to ListenBrainz")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            Spacer()
            Button("Sync Now") {
                Task { await manager.flushPendingQueue() }
            }
            .buttonStyle(.bordered)
        }
        .padding()
        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 16))
    }

    private var activityLogCard: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack {
                Text("Recent Activity")
                    .font(.headline)
                Spacer()
                if !manager.activityLog.isEmpty {
                    Button("Clear") {
                        manager.clearActivityLog()
                    }
                    .font(.caption)
                    .foregroundStyle(.secondary)
                }
            }

            if manager.activityLog.isEmpty {
                Text("No activity yet.")
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
                    .frame(maxWidth: .infinity, alignment: .leading)
            } else {
                ForEach(manager.activityLog.prefix(25)) { entry in
                    HStack(alignment: .top, spacing: 8) {
                        Text(entry.kind.rawValue)
                            .font(.caption2.weight(.semibold))
                            .padding(.horizontal, 6)
                            .padding(.vertical, 2)
                            .background(badgeColor(for: entry.kind).opacity(0.18), in: Capsule())
                            .foregroundStyle(badgeColor(for: entry.kind))

                        VStack(alignment: .leading, spacing: 2) {
                            Text(entry.message)
                                .font(.caption)
                            Text(entry.timestamp, style: .time)
                                .font(.caption2)
                                .foregroundStyle(.tertiary)
                        }
                        Spacer(minLength: 0)
                    }
                    Divider()
                }
            }
        }
        .padding()
        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 16))
    }

    // MARK: - Helpers

    private var statusColor: Color {
        if manager.isKeepAliveActive {
            return manager.isPlaying ? .green : .orange
        }
        return .gray
    }

    private var statusTitle: String {
        if manager.isKeepAliveActive {
            return manager.isPlaying ? "Live & Keep-Alive Active" : "Keep-Alive Active (Paused)"
        }
        return "Sleeping"
    }

    private var statusSubtitle: String {
        if let remaining = manager.idleSecondsRemaining, manager.isKeepAliveActive, !manager.isPlaying {
            let mins = remaining / 60
            let secs = remaining % 60
            return String(format: "Auto-sleeping in %d:%02d", mins, secs)
        }
        return manager.isKeepAliveActive
            ? "Silent .mixWithOthers session running"
            : "Tap Wake or open Marvis Pro (with Shortcuts) to resume"
    }

    private func badgeColor(for kind: ActivityLogEntry.Kind) -> Color {
        switch kind {
        case .playingNow: return .orange
        case .scrobble: return .green
        case .queued: return .yellow
        case .info: return .blue
        case .error: return .red
        }
    }
}
