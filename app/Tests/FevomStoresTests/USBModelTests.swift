import Foundation
import Testing

@testable import FevomAPI
@testable import FevomStores

@MainActor
@Suite struct USBModelTests {
    func model() -> AppModel {
        AppModel(place: DaemonPlace(home: "/nonexistent-fev-home", build: "test", fevd: nil))
    }

    static let drive = DaemonAPI.USBDevice(id: "1-2", vendor: 0x0951, product: 0x1666, productName: "DataTraveler 3.0", speed: "super",
                                           interfaces: [.init(class: 8, subclass: 6, protocol: 0x50)], state: DaemonAPI.Const.usbNotShared)
    static let key = DaemonAPI.USBDevice(id: "1-3", vendor: 0x1050, product: 0x0407, speed: "full",
                                         interfaces: [.init(class: 3)], state: DaemonAPI.Const.usbForwarded, fido: true)

    @Test func aChangeIsKeptOnceTheListIsThere() throws {
        let m = model()
        m.apply(try note(DaemonAPI.Methods.usbChanged, .init(devices: [Self.drive], ports: [])))
        #expect(m.usb.devices == nil, "a change before the view asked is not kept")
        #expect(m.usb.counters.changes == 0)
        m.usb.take(.init(devices: [], ports: []))
        var attached = Self.drive
        attached.state = DaemonAPI.Const.usbAttached
        attached.port = 16
        attached.nodes = ["bus/usb/004/002", "sda"]
        m.apply(try note(DaemonAPI.Methods.usbChanged, .init(devices: [attached, Self.key], ports: [.init(port: 16, id: "1-2", state: DaemonAPI.Const.usbAttached)])))
        #expect(m.usb.devices?.map(\.id) == ["1-2", "1-3"])
        #expect(m.usb.ports.first?.port == 16)
        #expect(m.usb.counters.changes == 1)
        m.usb.connectionEnded()
        #expect(m.usb.devices == nil)
    }

    @Test func whatTheViewSaysOfADevice() {
        #expect(USBModel.name(Self.drive) == "DataTraveler 3.0")
        #expect(USBModel.name(Self.key) == "USB device 1050:0407")
        #expect(USBModel.stateText(Self.drive) == "Not shared")
        #expect(USBModel.stateText(Self.key) == "Forwarded")
        var d = Self.drive
        d.state = DaemonAPI.Const.usbAttached
        #expect(USBModel.stateText(d) == "Passthrough" && USBModel.attached(d))
        #expect(USBModel.kind(Self.drive) == "Storage")
        #expect(USBModel.kind(Self.key) == "Security key")
        let ether = DaemonAPI.USBDevice(id: "1-4", interfaces: [.init(class: 2, subclass: 6), .init(class: 10)])
        #expect(USBModel.kind(ether) == "Network adapter")
        let acm = DaemonAPI.USBDevice(id: "1-5", interfaces: [.init(class: 2, subclass: 2, protocol: 1), .init(class: 10)])
        #expect(USBModel.kind(acm) == "Serial port")
        #expect(USBModel.forwarded(Self.key) && !USBModel.forwarded(Self.drive))
        #expect(USBModel.speedText("super") == "SuperSpeed (5 Gb/s)")
    }

    @Test func nothingIsAskedWithNoViewOrNoConnection() {
        let m = model()
        m.watchUSB()
        #expect(m.usb.counters.lists == 0, "no connection: nothing asked")
        m.unwatchUSB()
        #expect(m.usb.viewers == 0)
    }
}
