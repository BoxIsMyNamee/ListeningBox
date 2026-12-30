import AVFoundation
import Foundation

/// Maintains an invisible, silent `.mixWithOthers` audio session so iOS does not suspend
/// ListeningBox in the background while Apple Music / Marvis Pro is playing.
/// Intentionally never touches MPNowPlayingInfoCenter or MPRemoteCommandCenter so it
/// never appears on the Lock Screen or hijacks media controls.
@MainActor
final class SilentAudioKeepAlive {
    private var player: AVAudioPlayer?
    private var isRunning = false
    private var observers: [NSObjectProtocol] = []

    var active: Bool { isRunning }

    init() {
        registerAudioNotifications()
    }

    deinit {
        for observer in observers {
            NotificationCenter.default.removeObserver(observer)
        }
    }

    func start() throws {
        let session = AVAudioSession.sharedInstance()
        try session.setCategory(.playback, mode: .default, options: [.mixWithOthers])
        try session.setActive(true)

        if player == nil {
            let wavData = Self.makeSilentWAV(durationSeconds: 1, sampleRate: 8000)
            let audioPlayer = try AVAudioPlayer(data: wavData)
            audioPlayer.numberOfLoops = -1
            audioPlayer.volume = 0.0
            audioPlayer.prepareToPlay()
            player = audioPlayer
        }

        player?.play()
        isRunning = true
    }

    func stop() {
        isRunning = false
        player?.stop()
        player = nil
        try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
    }

    func restart() throws {
        stop()
        try start()
    }

    private func registerAudioNotifications() {
        let center = NotificationCenter.default

        let interruptionObserver = center.addObserver(
            forName: AVAudioSession.interruptionNotification,
            object: AVAudioSession.sharedInstance(),
            queue: .main
        ) { [weak self] notification in
            guard let userInfo = notification.userInfo,
                  let typeValue = userInfo[AVAudioSessionInterruptionTypeKey] as? UInt,
                  let type = AVAudioSession.InterruptionType(rawValue: typeValue) else {
                return
            }

            Task { @MainActor [weak self] in
                guard let self, self.isRunning else { return }
                if type == .ended {
                    try? self.start()
                }
            }
        }

        let routeObserver = center.addObserver(
            forName: AVAudioSession.routeChangeNotification,
            object: AVAudioSession.sharedInstance(),
            queue: .main
        ) { [weak self] _ in
            Task { @MainActor [weak self] in
                guard let self, self.isRunning else { return }
                if self.player?.isPlaying == false {
                    try? self.start()
                }
            }
        }

        let resetObserver = center.addObserver(
            forName: AVAudioSession.mediaServicesWereResetNotification,
            object: AVAudioSession.sharedInstance(),
            queue: .main
        ) { [weak self] _ in
            Task { @MainActor [weak self] in
                guard let self, self.isRunning else { return }
                try? self.restart()
            }
        }

        observers = [interruptionObserver, routeObserver, resetObserver]
    }

    /// Generates a tiny 16-bit mono PCM silent WAV buffer entirely in memory.
    private static func makeSilentWAV(durationSeconds: Int, sampleRate: UInt32) -> Data {
        let numChannels: UInt16 = 1
        let bitsPerSample: UInt16 = 16
        let bytesPerSample = UInt32(bitsPerSample / 8)
        let dataSize = sampleRate * UInt32(durationSeconds) * UInt32(numChannels) * bytesPerSample
        let byteRate = sampleRate * UInt32(numChannels) * bytesPerSample
        let blockAlign = numChannels * (bitsPerSample / 8)
        let chunkSize = 36 + dataSize

        var data = Data()
        data.append(contentsOf: [0x52, 0x49, 0x46, 0x46]) // "RIFF"
        data.appendLittleEndian(chunkSize)
        data.append(contentsOf: [0x57, 0x41, 0x56, 0x45]) // "WAVE"
        data.append(contentsOf: [0x66, 0x6D, 0x74, 0x20]) // "fmt "
        data.appendLittleEndian(UInt32(16))               // Subchunk1Size (PCM)
        data.appendLittleEndian(UInt16(1))                // AudioFormat (PCM = 1)
        data.appendLittleEndian(numChannels)
        data.appendLittleEndian(sampleRate)
        data.appendLittleEndian(byteRate)
        data.appendLittleEndian(blockAlign)
        data.appendLittleEndian(bitsPerSample)
        data.append(contentsOf: [0x64, 0x61, 0x74, 0x61]) // "data"
        data.appendLittleEndian(dataSize)
        data.append(Data(count: Int(dataSize)))           // All-zero PCM silence
        return data
    }
}

private extension Data {
    mutating func appendLittleEndian<T: FixedWidthInteger>(_ value: T) {
        var le = value.littleEndian
        Swift.withUnsafeBytes(of: &le) { bytes in
            append(contentsOf: bytes)
        }
    }
}
