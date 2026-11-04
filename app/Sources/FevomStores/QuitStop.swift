import Foundation
import os

public enum QuitStop {
    public static let quitBound: Double = 90

    public static func race(seconds: Double, _ stop: @escaping @Sendable () async -> Void) async -> Bool {
        await withCheckedContinuation { (k: CheckedContinuation<Bool, Never>) in
            let first = OSAllocatedUnfairLock(initialState: false)
            let resume: @Sendable (Bool) -> Void = { ended in
                if first.withLock({ taken in
                    defer { taken = true }
                    return !taken
                }) {
                    k.resume(returning: ended)
                }
            }
            Task {
                await stop()
                resume(true)
            }
            Task {
                try? await Task.sleep(for: .seconds(seconds))
                resume(false)
            }
        }
    }
}
