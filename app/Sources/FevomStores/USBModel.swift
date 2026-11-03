import FevomAPI
import Foundation
import Observation

@MainActor @Observable
public final class USBModel {
    public internal(set) var devices: [DaemonAPI.USBDevice]?
    public internal(set) var ports: [DaemonAPI.USBPort] = []
    var viewers = 0

    public struct Counters: Sendable, Equatable {
        public var lists = 0
        public var changes = 0
    }
    public internal(set) var counters = Counters()

    public init() {}

    func take(_ l: DaemonAPI.USBList) {
        devices = l.devices
        ports = l.ports
    }

    public func change(_ c: DaemonAPI.USBChanged) {
        guard devices != nil else { return }
        counters.changes += 1
        devices = c.devices
        ports = c.ports
    }

    func connectionEnded() {
        devices = nil
        ports = []
    }

    public static func name(_ d: DaemonAPI.USBDevice) -> String {
        if !d.productName.isEmpty { return d.productName }
        return String(format: "USB device %04x:%04x", d.vendor, d.product)
    }

    public static func stateText(_ d: DaemonAPI.USBDevice) -> String {
        switch d.state {
        case DaemonAPI.Const.usbForwarded: "Forwarded"
        case DaemonAPI.Const.usbAttached: "Passthrough"
        case DaemonAPI.Const.usbAttaching: "Attaching"
        default: "Not shared"
        }
    }

    public static func attached(_ d: DaemonAPI.USBDevice) -> Bool {
        d.state == DaemonAPI.Const.usbAttached || d.state == DaemonAPI.Const.usbAttaching
    }

    public static func forwarded(_ d: DaemonAPI.USBDevice) -> Bool {
        d.fido || !d.serialPorts.isEmpty
    }

    public static func kind(_ d: DaemonAPI.USBDevice) -> String {
        if d.fido { return "Security key" }
        if !d.serialPorts.isEmpty { return "Serial port" }
        let classes = [d.class] + d.interfaces.map(\.class)
        for c in classes {
            switch c {
            case 0x01: return "Audio"
            case 0x02, 0x0a:
                let net = d.interfaces.contains { $0.class == 0x02 && [0x06, 0x0c, 0x0d].contains($0.subclass) }
                return net ? "Network adapter" : "Serial port"
            case 0x03: return "Input device"
            case 0x06: return "Camera (still)"
            case 0x07: return "Printer"
            case 0x08: return "Storage"
            case 0x0b: return "Smart card"
            case 0x0e: return "Camera"
            case 0xe0: return "Wireless"
            default: continue
            }
        }
        return "USB device"
    }

    public static func speedText(_ s: String) -> String {
        switch s {
        case "low": "Low speed (1.5 Mb/s)"
        case "full": "Full speed (12 Mb/s)"
        case "high": "High speed (480 Mb/s)"
        case "super": "SuperSpeed (5 Gb/s)"
        case "super-plus": "SuperSpeed+ (10 Gb/s)"
        case "super-plus-x2": "SuperSpeed+ (20 Gb/s)"
        default: s
        }
    }
}

extension AppModel {
    public func watchUSB() {
        usb.viewers += 1
        guard usb.viewers == 1, let client, link == .connected else { return }
        Task { await fetchUSB(client) }
    }

    public func unwatchUSB() {
        usb.viewers = max(0, usb.viewers - 1)
    }

    func fetchUSB(_ client: DaemonClient) async {
        usb.counters.lists += 1
        do {
            usb.take(try await client.call(DaemonAPI.Methods.usbList))
        } catch {
            lastError = String(describing: error)
        }
    }

    @discardableResult
    public func attachUSB(_ id: String, machine: String = "", remember: Bool = false, confirm: Bool = false) async -> DaemonAPI.USBDevice? {
        lastError = nil
        do {
            let d = try await withClient(starting: true) {
                try await $0.call(DaemonAPI.Methods.usbAttach, .init(id: id, machine: machine, remember: remember, confirm: confirm))
            }
            replaceUSB(d)
            return d
        } catch {
            lastError = String(describing: error)
            return nil
        }
    }

    public func detachUSB(_ id: String, forget: Bool = false) async {
        lastError = nil
        do {
            _ = try await withClient(starting: false) { try await $0.call(DaemonAPI.Methods.usbDetach, .init(id: id, forget: forget)) }
        } catch {
            lastError = String(describing: error)
        }
    }

    private func replaceUSB(_ d: DaemonAPI.USBDevice) {
        guard var list = usb.devices, let i = list.firstIndex(where: { $0.id == d.id }) else { return }
        list[i] = d
        usb.devices = list
    }

    public var usbMachines: [DaemonAPI.Machine] {
        machines.filter { !$0.isolated && $0.state == DaemonAPI.Const.machineRunning }.sorted { $0.name < $1.name }
    }
}

extension DaemonAPI.USBDevice: Identifiable {}
