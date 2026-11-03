import Foundation
import Testing

@testable import FevomAPI
@testable import FevomStores

@MainActor
@Suite struct MigrationModelTests {
    static func source(_ name: String, state: String, containers: Int = 0, canStart: Bool = false) -> DaemonAPI.MigrateSource {
        .init(socket: "unix:///Users/ada/.\(name)/docker.sock", state: state, kind: DaemonAPI.Const.sourceOther,
              canStart: canStart, operatingSystem: name, containers: containers)
    }

    @Test func theFirstSourceWithAnythingIsOffered() {
        #expect(!MigrationModel.worthCopying(Self.source("Empty", state: DaemonAPI.Const.sourceRunning)))
        #expect(MigrationModel.worthCopying(Self.source("Busy", state: DaemonAPI.Const.sourceRunning, containers: 3)))
        #expect(MigrationModel.worthCopying(Self.source("Stopped", state: DaemonAPI.Const.sourceStopped, canStart: true)))
        #expect(!MigrationModel.worthCopying(Self.source("Gone", state: DaemonAPI.Const.sourceMissing)))
        var s = Self.source("x", state: DaemonAPI.Const.sourceStopped)
        s.operatingSystem = ""
        s.kind = DaemonAPI.Const.sourceColima
        #expect(MigrationModel.name(s) == "Colima")
    }

    @Test func eachObjectsEndIsAnItemAndTheEndIsTheResult() throws {
        let m = AppModel(place: DaemonPlace(home: "/nonexistent-fev-home", build: "test", fevd: nil))
        let op = DaemonAPI.Operation(id: "op-1", method: DaemonAPI.Const.methodDockerMigrate, target: "unix:///s", state: DaemonAPI.Const.operationRunning, phase: "images")
        m.began(op)
        func item(_ name: String, _ action: String) throws -> JSONValue {
            try JSONDecoder().decode(JSONValue.self, from: JSONEncoder().encode(DaemonAPI.MigrateItem(kind: "image", name: name, action: action)))
        }
        var a = op
        a.item = try item("nginx:alpine", DaemonAPI.Const.migrateCopy)
        m.applyOperation(a)
        var b = op
        b.phase = "volumes"
        m.applyOperation(b)
        var c = op
        c.item = try item("postgres:17", DaemonAPI.Const.migratePresent)
        m.applyOperation(c)
        #expect(m.migration.items.map(\.name) == ["nginx:alpine", "postgres:17"])
        #expect(m.migration.running)
        var end = op
        end.state = DaemonAPI.Const.operationDone
        end.result = try JSONDecoder().decode(JSONValue.self, from: JSONEncoder().encode(DaemonAPI.MigrateResult(copied: 1, present: 1, running: ["web"])))
        m.applyOperation(end)
        #expect(m.migration.result?.copied == 1)
        #expect(m.migration.result?.running == ["web"])
        #expect(!m.migration.running)
        let cli = DaemonAPI.Operation(id: "op-9", method: DaemonAPI.Const.methodDockerMigrate, target: "unix:///s", state: DaemonAPI.Const.operationRunning, phase: "plan")
        m.migration.progress(cli)
        #expect(m.migration.operation?.id == "op-9" && m.migration.items.isEmpty && m.migration.result == nil)
        m.began(DaemonAPI.Operation(id: "op-2", method: DaemonAPI.Const.methodVolumesExport, target: "v", state: DaemonAPI.Const.operationRunning))
        #expect(m.migration.operation?.id == "op-9")
    }
}
