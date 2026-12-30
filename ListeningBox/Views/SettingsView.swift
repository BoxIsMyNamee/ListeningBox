import SwiftUI

struct SettingsView: View {
    @EnvironmentObject private var manager: ScrobbleManager
    @Environment(\.dismiss) private var dismiss

    @State private var tokenInput: String = ""
    @State private var isValidating = false
    @State private var validationMessage: String?
    @State private var validationSucceeded = false
    @State private var copiedDebugLog = false

    private let sleepOptions = [0, 5, 10, 15, 30, 60]

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    SecureField("ListenBrainz User Token", text: $tokenInput)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()

                    Button {
                        Task { await validateAndSave() }
                    } label: {
                        HStack {
                            Text("Verify & Save Token")
                            Spacer()
                            if isValidating {
                                ProgressView()
                            }
                        }
                    }
                    .disabled(tokenInput.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || isValidating)

                    if let validationMessage {
                        Text(validationMessage)
                            .font(.caption)
                            .foregroundStyle(validationSucceeded ? .green : .red)
                    }

                    if !manager.connectedUsername.isEmpty {
                        HStack {
                            Text("Connected Account")
                            Spacer()
                            Text(manager.connectedUsername)
                                .foregroundStyle(.secondary)
                        }

                        Button("Disconnect", role: .destructive) {
                            manager.clearToken()
                            tokenInput = ""
                            validationMessage = nil
                        }
                    }
                } header: {
                    Text("ListenBrainz")
                } footer: {
                    Text("Find your User Token at listenbrainz.org → Settings → User Token.")
                }

                Section {
                    VStack(alignment: .leading, spacing: 6) {
                        HStack {
                            Text("Playing Now Delay")
                            Spacer()
                            Text("\(Int(manager.playingNowDelaySeconds))s")
                                .foregroundStyle(.secondary)
                        }
                        Slider(value: $manager.playingNowDelaySeconds, in: 0...15, step: 1)
                    }

                    Picker("Auto-Sleep When Paused", selection: $manager.autoSleepMinutes) {
                        ForEach(sleepOptions, id: \.self) { mins in
                            Text(mins == 0 ? "Never" : "\(mins) minutes").tag(mins)
                        }
                    }

                    Toggle("Link Cover Art via MusicBrainz", isOn: $manager.enableMBIDLookup)
                } header: {
                    Text("Scrobbling & Keep-Alive")
                } footer: {
                    Text("Cover art lookup attaches MusicBrainz release/recording IDs so ListenBrainz shows album art from Cover Art Archive. Track, artist, and album names are never stripped or modified.")
                }

                Section {
                    VStack(alignment: .leading, spacing: 8) {
                        Text("Auto-Restart When Opening Marvis Pro")
                            .font(.subheadline.weight(.semibold))
                        Text("""
                        1. Open the Apple Shortcuts app → Automation → +
                        2. Choose App → select Marvis → "Is Opened" → Run Immediately (turn Notify When Run OFF)
                        3. Tap Next → New Blank Automation → Add Action → search "Wake / Restart ListeningBox"
                        """)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    }
                    .padding(.vertical, 4)
                } header: {
                    Text("Marvis Pro Integration")
                }

                Section {
                    Button {
                        UIPasteboard.general.string = manager.formattedDebugLog()
                        copiedDebugLog = true
                    } label: {
                        Label(
                            copiedDebugLog ? "Debug Log Copied" : "Copy Debug Log",
                            systemImage: copiedDebugLog ? "checkmark" : "doc.on.doc"
                        )
                    }

                    HStack {
                        Text("Version")
                        Spacer()
                        Text(Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? "1.0")
                            .foregroundStyle(.secondary)
                    }
                } header: {
                    Text("Diagnostics")
                }
            }
            .navigationTitle("Settings")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) {
                    Button("Done") { dismiss() }
                }
            }
            .onAppear {
                tokenInput = manager.userToken
            }
        }
    }

    private func validateAndSave() async {
        isValidating = true
        validationMessage = nil
        defer { isValidating = false }

        do {
            let username = try await manager.saveAndValidateToken(tokenInput)
            validationSucceeded = true
            validationMessage = "Connected as \(username)"
        } catch {
            validationSucceeded = false
            validationMessage = error.localizedDescription
        }
    }
}
