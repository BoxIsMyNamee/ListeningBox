import SwiftUI

@main
struct ListeningBoxApp: App {
    @StateObject private var manager = ScrobbleManager.shared
    @Environment(\.scenePhase) private var scenePhase

    var body: some Scene {
        WindowGroup {
            ContentView()
                .environmentObject(manager)
                .task {
                    if manager.mediaAuthStatus == .notDetermined {
                        await manager.requestMediaLibraryAccess()
                    }
                    if !manager.isMonitoring {
                        manager.startMonitoring(withKeepAlive: true)
                    }
                }
                .onChange(of: scenePhase) { _, newPhase in
                    if newPhase == .active {
                        manager.handleSceneBecameActive()
                    }
                }
        }
    }
}
