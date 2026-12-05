// A single stationary gesture. Tests inject an event sink/clock: no input posted.
import Foundation

struct StationaryHoldResult {
    let elapsedMS: Double
    let error: Error?
}

func stationaryHold(milliseconds: Int, now: () -> Double,
                    press: () -> Void, release: () -> Void,
                    wait: (Int) throws -> Void) -> StationaryHoldResult {
    // All permission/target checks and event allocation happen before this call.
    let start = now()
    press()
    // Release is noncancellable and executes on all normal/error unwinds. No drag
    // or movement is synthesized between this one down and one up.
    defer { release() }
    do {
        try wait(milliseconds)
        return StationaryHoldResult(elapsedMS: max(0, (now() - start) * 1000), error: nil)
    } catch {
        return StationaryHoldResult(elapsedMS: max(0, (now() - start) * 1000), error: error)
    }
}
