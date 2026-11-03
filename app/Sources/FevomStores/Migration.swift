import FevomAPI
import Foundation
import Observation

@MainActor @Observable
public final class MigrationModel {
    public private(set) var sources: [DaemonAPI.MigrateSource] = []
    public private(set) var looked = false
    public private(set) var looking = false
    public var chosen: String?
    public var copyContainers = true
    public var copyImages = true
    public var copyVolumes = true
    public private(set) var operation: DaemonAPI.Operation?
    public private(set) var items: [DaemonAPI.MigrateItem] = []
    public private(set) var result: DaemonAPI.MigrateResult?
    public private(set) var error: String?

    unowned let model: AppModel

    init(model: AppModel) { self.model = model }

    public static func worthCopying(_ s: DaemonAPI.MigrateSource) -> Bool {
        (s.state == DaemonAPI.Const.sourceRunning && s.containers + s.images + s.volumes > 0)
            || (s.state == DaemonAPI.Const.sourceStopped && s.canStart)
    }

    public var offer: DaemonAPI.MigrateSource? { sources.first(where: Self.worthCopying) }

    public var source: DaemonAPI.MigrateSource? { sources.first { $0.socket == chosen } }

    public static func name(_ s: DaemonAPI.MigrateSource) -> String {
        if !s.operatingSystem.isEmpty { return s.operatingSystem }
        switch s.kind {
        case DaemonAPI.Const.sourceDockerDesktop: return "Docker Desktop"
        case DaemonAPI.Const.sourceColima: return "Colima"
        case DaemonAPI.Const.sourceRancher: return "Rancher Desktop"
        case DaemonAPI.Const.sourcePodman: return "Podman"
        default: return s.socket.replacingOccurrences(of: "unix://", with: "")
        }
    }

    public var running: Bool {
        guard let op = operation else { return false }
        return op.state == DaemonAPI.Const.operationRunning
    }

    public func look() async {
        guard !looking else { return }
        looking = true
        defer { looking = false }
        error = nil
        do {
            sources = try await model.withClient(starting: true) { try await $0.call(DaemonAPI.Methods.migrateSources, .init()).sources }
            looked = true
            if source == nil { chosen = offer?.socket ?? sources.first?.socket }
        } catch {
            self.error = String(describing: error)
        }
    }

    public func startSource() async {
        guard let s = source else { return }
        begin(await model.startOperation { try await $0.call(DaemonAPI.Methods.migrateStartSource, .init(source: s.socket)) })
    }

    public func copy() async {
        guard let s = source else { return }
        var kinds: [String] = []
        if !(copyContainers && copyImages && copyVolumes) {
            if copyContainers { kinds += ["containers", "networks"] }
            if copyImages { kinds.append("images") }
            if copyVolumes { kinds.append("volumes") }
        }
        items = []
        result = nil
        begin(await model.startOperation { try await $0.call(DaemonAPI.Methods.dockerMigrate, .init(source: s.socket, kinds: kinds)) })
    }

    public func startRunning() async {
        guard let s = source, let r = result, !r.running.isEmpty else { return }
        let names = r.running
        items = []
        begin(await model.startOperation { try await $0.call(DaemonAPI.Methods.dockerMigrate, .init(source: s.socket, only: names, start: true)) })
    }

    public func stopSource() async {
        guard let s = source, result?.sourceStarted == true else { return }
        begin(await model.startOperation { try await $0.call(DaemonAPI.Methods.migrateStopSource, .init(source: s.socket)) })
    }

    public func cancel() async {
        guard let op = operation, running else { return }
        await model.cancelOperation(op.id)
    }

    private func begin(_ op: DaemonAPI.Operation?) {
        guard let op else {
            error = model.lastError
            return
        }
        error = nil
        operation = op
    }

    func progress(_ op: DaemonAPI.Operation) {
        guard op.method == DaemonAPI.Const.methodDockerMigrate || op.method == DaemonAPI.Const.methodMigrateStartSource
            || op.method == DaemonAPI.Const.methodMigrateStopSource else { return }
        guard operation == nil || operation?.id == op.id || !running else { return }
        if operation?.id != op.id {
            items = []
            result = nil
        }
        operation = op
        if let it: DaemonAPI.MigrateItem = Self.decode(op.item) { items.append(it) }
        guard AppModel.ended(op) else { return }
        if op.state == DaemonAPI.Const.operationDone {
            if op.method == DaemonAPI.Const.methodDockerMigrate {
                result = Self.decode(op.result)
            } else if let now: DaemonAPI.MigrateSource = Self.decode(op.result),
                      let i = sources.firstIndex(where: { $0.socket == now.socket }) {
                sources[i] = now
                if op.method == DaemonAPI.Const.methodMigrateStopSource { result?.sourceStarted = false }
            }
        } else if !op.error.isEmpty {
            error = op.error
        }
    }

    static func decode<T: Decodable>(_ v: JSONValue) -> T? {
        if case .null = v { return nil }
        guard let data = try? JSONEncoder().encode(v) else { return nil }
        return try? JSONDecoder().decode(T.self, from: data)
    }
}
