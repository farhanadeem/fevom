import AppKit
import FevomAPI
import FevomStores
import SwiftUI

@MainActor
final class MigrationWindowController: NSObject, NSWindowDelegate {
    let model: AppModel
    private(set) var window: NSWindow?
    private var viewing = false

    init(model: AppModel) { self.model = model }

    func present() {
        if window == nil {
            let root = MigrationView().environment(model).environment(model.migration)
            let w = NSWindow(contentViewController: NSHostingController(rootView: root))
            w.title = "Copy Docker Data"
            w.styleMask = [.titled, .closable, .resizable]
            w.isReleasedWhenClosed = false
            w.isRestorable = false
            w.delegate = self
            w.center()
            window = w
        }
        DevHooks.show(window)
        if !viewing {
            viewing = true
            model.show()
        }
        Task { await model.migration.look() }
    }

    func windowWillClose(_ notification: Notification) {
        if viewing {
            viewing = false
            model.hide()
        }
    }
}

struct MigrationView: View {
    @Environment(MigrationModel.self) private var mig

    var body: some View {
        @Bindable var m = mig
        VStack(alignment: .leading, spacing: 12) {
            if mig.looking && mig.sources.isEmpty {
                ProgressView("Looking for Docker engines…").frame(maxWidth: .infinity, alignment: .center)
            } else if mig.looked && mig.sources.isEmpty {
                Text("No other Docker engine was found on this Mac.").foregroundStyle(.secondary)
            } else {
                Picker("From", selection: $m.chosen) {
                    ForEach(mig.sources, id: \.socket) { s in
                        Text(MigrationView.line(s)).tag(Optional(s.socket))
                    }
                }
                .disabled(mig.running)
                if let s = mig.source {
                    source(s)
                }
            }
            if mig.operation != nil || !mig.items.isEmpty { progress }
            if let r = mig.result { result(r) }
            if let e = mig.error { Text(e).font(.caption).foregroundStyle(.red).textSelection(.enabled) }
            Spacer(minLength: 0)
            footer
        }
        .padding(20)
        .frame(minWidth: 560, minHeight: 420)
        .background(WorkspaceStyle.canvas)
    }

    static func line(_ s: DaemonAPI.MigrateSource) -> String {
        let name = MigrationModel.name(s)
        switch s.state {
        case DaemonAPI.Const.sourceRunning:
            return "\(name): \(s.containers) containers, \(s.images) images, \(s.volumes) volumes"
        case DaemonAPI.Const.sourceStopped:
            return "\(name): not running"
        default:
            return "\(name): \(s.state)"
        }
    }

    @ViewBuilder func source(_ s: DaemonAPI.MigrateSource) -> some View {
        @Bindable var m = mig
        Text(s.socket.replacingOccurrences(of: "unix://", with: "")).font(.caption.monospaced()).foregroundStyle(.secondary).textSelection(.enabled)
        if s.state == DaemonAPI.Const.sourceStopped {
            if s.canStart {
                Button("Start \(MigrationModel.name(s))") { Task { await mig.startSource() } }.disabled(mig.running)
            }
        } else if s.state == DaemonAPI.Const.sourceRunning {
            HStack(spacing: 16) {
                Toggle("Containers", isOn: $m.copyContainers)
                Toggle("Images", isOn: $m.copyImages)
                Toggle("Volumes", isOn: $m.copyVolumes)
            }
            .disabled(mig.running)
        }
    }

    @ViewBuilder var progress: some View {
        if let op = mig.operation, mig.running {
            VStack(alignment: .leading, spacing: 4) {
                Text(MigrationView.phase(op.phase) + (op.note.isEmpty ? "" : ": \(op.note)")).font(.callout)
                if op.totalBytes > 0 {
                    ProgressView(value: Double(op.doneBytes), total: Double(op.totalBytes))
                } else {
                    ProgressView().progressViewStyle(.linear)
                }
                if op.doneBytes > 0 {
                    Text(ByteCountFormatter.string(fromByteCount: op.doneBytes, countStyle: .binary)).font(.caption).foregroundStyle(.secondary)
                }
            }
        }
        List(Array(mig.items.enumerated()), id: \.offset) { _, it in
            HStack(alignment: .firstTextBaseline) {
                Image(systemName: MigrationView.symbol(it.action)).foregroundStyle(it.action == DaemonAPI.Const.migrateFailed ? .red : .secondary)
                Text(it.name).lineLimit(1)
                Text(it.kind).font(.caption).foregroundStyle(.secondary)
                Spacer()
                Text(it.reason.isEmpty ? it.action : "\(it.action): \(it.reason)").font(.caption).foregroundStyle(.secondary).lineLimit(2)
            }
            .accessibilityElement(children: .combine)
        }
        .frame(minHeight: 160)
    }

    static func phase(_ p: String) -> String {
        switch p {
        case DaemonAPI.Const.migratePhaseSource: "Connecting"
        case DaemonAPI.Const.migratePhasePlan: "Looking at the source"
        case DaemonAPI.Const.migratePhaseNetworks: "Networks"
        case DaemonAPI.Const.migratePhaseImages: "Images"
        case DaemonAPI.Const.migratePhaseVolumes: "Volumes"
        case DaemonAPI.Const.migratePhaseContainers: "Containers"
        case DaemonAPI.Const.migratePhaseStart: "Starting containers"
        default: p
        }
    }

    static func symbol(_ action: String) -> String {
        switch action {
        case DaemonAPI.Const.migrateCopy: "checkmark.circle"
        case DaemonAPI.Const.migratePresent: "equal.circle"
        case DaemonAPI.Const.migrateFailed: "exclamationmark.triangle"
        default: "minus.circle"
        }
    }

    @ViewBuilder func result(_ r: DaemonAPI.MigrateResult) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            Text("Copied \(r.copied), already there \(r.present), skipped \(r.skipped), failed \(r.failed)").font(.callout.weight(.medium))
            ForEach(r.warnings, id: \.self) { Text($0).font(.caption).foregroundStyle(.orange) }
            if !r.started.isEmpty { Text("Started: \(r.started.joined(separator: ", "))").font(.caption) }
            ForEach(r.notStarted, id: \.name) { Text("Not started: \($0.name): \($0.reason)").font(.caption).foregroundStyle(.orange) }
        }
    }

    @ViewBuilder var footer: some View {
        HStack {
            if let s = mig.source, s.state == DaemonAPI.Const.sourceRunning {
                CommandLine(text: "fev docker migrate --from \(s.socket.replacingOccurrences(of: "unix://", with: ""))").frame(maxWidth: 340)
            }
            Spacer()
            if mig.running {
                Button("Stop") { Task { await mig.cancel() } }
            } else if let r = mig.result {
                if !r.running.isEmpty, r.started.isEmpty {
                    Button("Start \(r.running.count) Containers That Were Running") { Task { await mig.startRunning() } }
                }
                if r.sourceStarted, let s = mig.source {
                    Button("Stop \(MigrationModel.name(s))") { Task { await mig.stopSource() } }
                }
            }
            Button("Copy") { Task { await mig.copy() } }
                .keyboardShortcut(.defaultAction)
                .disabled(mig.running || mig.source?.state != DaemonAPI.Const.sourceRunning || !(mig.copyContainers || mig.copyImages || mig.copyVolumes))
        }
    }
}

struct MigrationOffer: View {
    @Environment(MigrationModel.self) private var mig
    let open: () -> Void

    var body: some View {
        Group {
            if let s = mig.offer {
                VStack(alignment: .leading, spacing: 6) {
                    Text("Docker data in \(MigrationModel.name(s))").font(.callout.weight(.medium))
                    if s.state == DaemonAPI.Const.sourceRunning {
                        Text("\(s.containers) containers, \(s.images) images, \(s.volumes) volumes").font(.caption).foregroundStyle(.secondary)
                    }
                    Button("Copy…", action: open)
                }
                .padding(.top, 12)
            }
        }
        .task { if !mig.looked { await mig.look() } }
    }
}
