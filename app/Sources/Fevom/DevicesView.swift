import AppKit
import FevomAPI
import FevomStores
import SwiftUI

struct DevicesView: View {
    @Environment(AppModel.self) private var model
    @State private var selection: Set<String> = []
    @State private var filter = ""

    var devices: [DaemonAPI.USBDevice] { model.usb.devices ?? [] }

    var rows: [DaemonAPI.USBDevice] {
        let f = filter.trimmingCharacters(in: .whitespaces)
        guard !f.isEmpty else { return devices }
        return devices.filter {
            USBModel.name($0).localizedCaseInsensitiveContains(f) || $0.vendorName.localizedCaseInsensitiveContains(f) || $0.id.contains(f)
                || String(format: "%04x:%04x", $0.vendor, $0.product).contains(f.lowercased())
        }
    }

    var detailDevice: DaemonAPI.USBDevice? {
        guard selection.count == 1, let id = selection.first else { return nil }
        return devices.first { $0.id == id }
    }

    var body: some View {
        let rows = rows
        ListDetail(idealDetail: 360, shown: detailDevice != nil, widthKey: "detailWidth.devices") {
            Table(rows, selection: $selection) {
                TableColumn("Name") { d in
                    HStack(spacing: 10) {
                        EntityIcon(symbol: Self.symbol(d), color: .indigo, size: 26)
                        VStack(alignment: .leading, spacing: 1) {
                            Text(USBModel.name(d)).fontWeight(.medium).lineLimit(1)
                            if !d.vendorName.isEmpty { Text(d.vendorName).font(.caption).foregroundStyle(.secondary).lineLimit(1) }
                        }
                    }
                    .padding(.vertical, 5)
                }
                .width(min: 140, ideal: 260)
                TableColumn("State") { d in DeviceStatePill(device: d) }.width(min: 80, ideal: 110)
                TableColumn("Machine") { d in
                    Text(USBModel.attached(d) ? (d.machine.isEmpty ? "All" : d.machine) : "").foregroundStyle(.secondary)
                }
                .width(min: 50, ideal: 90)
                TableColumn("ID") { d in Text(d.id).font(.callout.monospacedDigit()).foregroundStyle(.secondary) }.width(min: 40, ideal: 70)
            }
            .alternatingRowBackgrounds(.disabled)
            .contextMenu(forSelectionType: String.self) { ids in
                if let id = ids.first, let d = devices.first(where: { $0.id == id }) {
                    Button("Copy ID") { copyToPasteboard(d.id) }
                    Button("Copy Command") { copyToPasteboard(USBModel.attached(d) ? "fev usb detach \(d.id)" : "fev usb attach \(d.id)") }
                }
            }
        } detail: {
            if let d = detailDevice {
                DeviceDetailView(device: d).id(d.id)
            }
        }
        .searchable(text: $filter, prompt: "Filter devices")
        .findFocus()
        .overlay {
            if model.usb.devices != nil && devices.isEmpty {
                WorkspaceEmptyState(symbol: "cable.connector", title: "No USB devices")
            } else if !devices.isEmpty && rows.isEmpty {
                WorkspaceEmptyState(symbol: "magnifyingglass", title: "No matching devices")
            }
        }
        .workspacePage(summary: "\(devices.count) devices, \(devices.filter(USBModel.attached).count) passed through")
        .navigationTitle("Devices")
        .onAppear { model.watchUSB() }
        .onDisappear { model.unwatchUSB() }
        .onChange(of: devices.count) {
            if selection.isEmpty, DevHooks.value("FEV_APP_SELECT_FIRST") != nil, let f = devices.first { selection = [f.id] }
        }
    }

    static func symbol(_ d: DaemonAPI.USBDevice) -> String {
        switch USBModel.kind(d) {
        case "Security key": "key"
        case "Serial port": "cable.connector"
        case "Storage": "externaldrive"
        case "Network adapter", "Wireless": "network"
        case "Audio": "hifispeaker"
        case "Camera", "Camera (still)": "camera"
        case "Input device": "keyboard"
        case "Printer": "printer"
        default: "cable.connector.horizontal"
        }
    }
}

struct DeviceStatePill: View {
    let device: DaemonAPI.USBDevice

    var body: some View {
        let state: String = switch device.state {
        case DaemonAPI.Const.usbAttached: "running"
        case DaemonAPI.Const.usbAttaching: "starting"
        case DaemonAPI.Const.usbForwarded: "ready"
        default: device.error.isEmpty ? "stopped" : "failed"
        }
        StatusPill(state: state, title: USBModel.stateText(device))
    }
}

struct DeviceDetailView: View {
    @Environment(AppModel.self) private var model
    let device: DaemonAPI.USBDevice
    @State private var machine = ""
    @State private var remember = false
    @State private var confirming = false
    @State private var working = false

    var body: some View {
        let d = device
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                HStack(spacing: 12) {
                    EntityIcon(symbol: DevicesView.symbol(d), color: .indigo, size: 40)
                    VStack(alignment: .leading, spacing: 3) {
                        Text(USBModel.name(d)).font(.headline).textSelection(.enabled)
                        Text(USBModel.kind(d)).font(.caption).foregroundStyle(.secondary)
                    }
                    Spacer()
                    DeviceStatePill(device: d)
                }
                .padding(.vertical, 4)
                if !d.error.isEmpty {
                    Label(d.error, systemImage: "exclamationmark.circle.fill")
                        .font(.callout).foregroundStyle(Color(nsColor: StatusAppearance.color("failed"))).textSelection(.enabled)
                }
                actions(d)
                InspectorSection(title: "Overview") {
                    value("Vendor", d.vendorName.isEmpty ? String(format: "%04x", d.vendor) : "\(d.vendorName) (\(String(format: "%04x", d.vendor)))")
                    value("Product", String(format: "%04x", d.product))
                    if !d.serial.isEmpty { value("Serial number", d.serial) }
                    value("Speed", USBModel.speedText(d.speed))
                    value("Port", d.id)
                    if !d.serialPorts.isEmpty { value("Mac serial ports", d.serialPorts.joined(separator: ", ")) }
                }
                if USBModel.attached(d) {
                    InspectorSection(title: "Linux") {
                        value("Machine", d.machine.isEmpty ? "All machines and containers" : d.machine)
                        if d.port > 0 { value("Linux port", "\(d.port)") }
                        if !d.busID.isEmpty { value("Bus ID", d.busID) }
                        if !d.drivers.filter({ !$0.isEmpty }).isEmpty { value("Drivers", d.drivers.filter { !$0.isEmpty }.joined(separator: ", ")) }
                        if !d.nodes.isEmpty { value("Devices", d.nodes.map { "/dev/\($0)" }.joined(separator: "\n")) }
                        if !d.netdevs.isEmpty { value("Network interfaces", d.netdevs.joined(separator: ", ")) }
                    }
                }
                if !d.interfaces.isEmpty {
                    InspectorSection(title: "Interfaces") {
                        ForEach(Array(d.interfaces.enumerated()), id: \.offset) { i, f in
                            value("\(i)", String(format: "class %02x, subclass %02x, protocol %02x", f.class, f.subclass, f.protocol))
                        }
                    }
                }
            }
            .padding(18)
        }
        .background(WorkspaceStyle.canvas)
        .onAppear { remember = d.remembered }
        .confirmationDialog("Give \(USBModel.name(d)) to Linux?", isPresented: $confirming) {
            Button("Attach") { attach(confirm: true) }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("Linux uses it now while macOS keeps it. Attached, it is Linux's alone until it is detached.")
        }
    }

    @ViewBuilder
    private func actions(_ d: DaemonAPI.USBDevice) -> some View {
        if d.builtIn {
            Text("Built into the Mac.").font(.callout).foregroundStyle(.secondary)
        } else if USBModel.attached(d) {
            HStack {
                Button(working ? "Detaching…" : "Detach") { detach(forget: false) }.disabled(working)
                if d.remembered { Button("Detach and Forget") { detach(forget: true) }.disabled(working) }
                Spacer()
            }
        } else {
            VStack(alignment: .leading, spacing: 8) {
                Picker("Machine", selection: $machine) {
                    Text("All machines and containers").tag("")
                    ForEach(model.usbMachines, id: \.name) { m in Text(m.name).tag(m.name) }
                }
                Toggle("Attach whenever it is plugged in", isOn: $remember)
                HStack {
                    Button(working ? "Attaching…" : "Attach") {
                        if USBModel.forwarded(d) { confirming = true } else { attach(confirm: false) }
                    }
                    .buttonStyle(.borderedProminent).disabled(working)
                    Spacer()
                }
            }
        }
    }

    private func attach(confirm: Bool) {
        working = true
        let (id, m, r) = (device.id, machine, remember)
        Task {
            await model.attachUSB(id, machine: m, remember: r, confirm: confirm)
            working = false
        }
    }

    private func detach(forget: Bool) {
        working = true
        let id = device.id
        Task {
            await model.detachUSB(id, forget: forget)
            working = false
        }
    }

    private func value(_ label: String, _ v: String) -> some View {
        HStack(alignment: .firstTextBaseline) {
            Text(label).foregroundStyle(.secondary).lineLimit(1)
            Spacer(minLength: 12)
            Text(v).font(.callout.monospacedDigit()).multilineTextAlignment(.trailing).textSelection(.enabled)
        }
        .font(.callout)
    }
}
