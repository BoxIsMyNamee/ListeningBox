import AppIntents
import Foundation

/// Runs silently in the background when triggered by an iOS Shortcuts Personal Automation
/// (e.g. "When Marvis is opened -> Run Wake / Restart ListeningBox").
struct WakeListeningBoxIntent: AppIntent {
    static var title: LocalizedStringResource = "Wake / Restart ListeningBox"
    static var description = IntentDescription(
        "Wakes or restarts ListeningBox's silent keep-alive engine and ListenBrainz scrobbler in the background without leaving your current app."
    )
    static var openAppWhenRun: Bool = false

    @MainActor
    func perform() async throws -> some IntentResult {
        ScrobbleManager.shared.wakeAndRestart()
        return .result()
    }
}

struct SleepListeningBoxIntent: AppIntent {
    static var title: LocalizedStringResource = "Sleep ListeningBox"
    static var description = IntentDescription(
        "Stops ListeningBox's silent audio keep-alive session to save battery."
    )
    static var openAppWhenRun: Bool = false

    @MainActor
    func perform() async throws -> some IntentResult {
        ScrobbleManager.shared.stopKeepAlive(reason: "Put to sleep via Shortcuts")
        return .result()
    }
}

struct ListeningBoxShortcuts: AppShortcutsProvider {
    static var appShortcuts: [AppShortcut] {
        AppShortcut(
            intent: WakeListeningBoxIntent(),
            phrases: [
                "Wake \(.applicationName)",
                "Restart \(.applicationName)"
            ],
            shortTitle: "Wake ListeningBox",
            systemImageName: "waveform.circle.fill"
        )
        AppShortcut(
            intent: SleepListeningBoxIntent(),
            phrases: [
                "Sleep \(.applicationName)",
                "Stop \(.applicationName)"
            ],
            shortTitle: "Sleep ListeningBox",
            systemImageName: "moon.zzz.fill"
        )
    }
}
