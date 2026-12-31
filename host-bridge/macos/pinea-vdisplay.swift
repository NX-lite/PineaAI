import Foundation
import CoreGraphics
import Dispatch
import ObjectiveC

private struct Config {
    var width: UInt32 = 1280
    var height: UInt32 = 720
    var refresh: Double = 60.0
    var name: String = "PineaCAM Virtual Display"
    var hiDPI: Bool = false
}

private func emitJSON(_ payload: [String: Any], toStderr: Bool = false) {
    guard
        let data = try? JSONSerialization.data(withJSONObject: payload, options: []),
        var text = String(data: data, encoding: .utf8)
    else {
        return
    }
    text += "\n"
    let handle = toStderr ? FileHandle.standardError : FileHandle.standardOutput
    handle.write(Data(text.utf8))
}

private func fail(_ message: String, code: Int32 = 1) -> Never {
    emitJSON(["ok": false, "error": message], toStderr: true)
    exit(code)
}

private func printHelp() {
    let usage = """
    Usage: pinea-vdisplay [OPTIONS]

    Create a macOS virtual display backed by CoreGraphics CGVirtualDisplay.

    Options:
      --width <px>       Logical display width in pixels (default: 1280)
      --height <px>      Logical display height in pixels (default: 720)
      --refresh <hz>     Refresh rate in Hz (default: 60)
      --name <title>     Display product name (default: "PineaCAM Virtual Display")
      --hi-dpi           Enable HiDPI (2x backing pixels) mode
      -h, --help         Show this help message and exit
    """
    FileHandle.standardOutput.write(Data((usage + "\n").utf8))
}

private func parseArgs(_ args: [String]) -> Config {
    var cfg = Config()
    var i = 1
    while i < args.count {
        let arg = args[i]
        switch arg {
        case "-h", "--help":
            printHelp()
            exit(0)
        case "--hi-dpi":
            cfg.hiDPI = true
            i += 1
        case "--width":
            guard i + 1 < args.count, let val = UInt32(args[i + 1]), val > 0, val <= 16384 else {
                fail("Invalid value for --width")
            }
            cfg.width = val
            i += 2
        case "--height":
            guard i + 1 < args.count, let val = UInt32(args[i + 1]), val > 0, val <= 16384 else {
                fail("Invalid value for --height")
            }
            cfg.height = val
            i += 2
        case "--refresh":
            guard i + 1 < args.count, let val = Double(args[i + 1]), val > 0, val <= 480 else {
                fail("Invalid value for --refresh")
            }
            cfg.refresh = val
            i += 2
        case "--name":
            guard i + 1 < args.count, !args[i + 1].isEmpty else {
                fail("Invalid value for --name")
            }
            cfg.name = args[i + 1]
            i += 2
        default:
            fail("Unknown option: \(arg)")
        }
    }
    return cfg
}

private func allocInstance(_ cls: AnyClass) -> UnsafeMutableRawPointer? {
    let sel = NSSelectorFromString("alloc")
    guard let method = class_getClassMethod(cls, sel) else { return nil }
    typealias Fn = @convention(c) (AnyClass, Selector) -> UnsafeMutableRawPointer?
    let imp = unsafeBitCast(method_getImplementation(method), to: Fn.self)
    return imp(cls, sel)
}

private func initNoArgs(_ cls: AnyClass) -> AnyObject? {
    guard let raw = allocInstance(cls) else { return nil }
    let sel = NSSelectorFromString("init")
    guard let method = class_getInstanceMethod(cls, sel) else { return nil }
    typealias Fn = @convention(c) (UnsafeMutableRawPointer, Selector) -> Unmanaged<AnyObject>?
    let imp = unsafeBitCast(method_getImplementation(method), to: Fn.self)
    return imp(raw, sel)?.takeRetainedValue()
}

private func initWithObject(_ cls: AnyClass, selector: String, arg: AnyObject) -> AnyObject? {
    guard let raw = allocInstance(cls) else { return nil }
    let sel = NSSelectorFromString(selector)
    guard let method = class_getInstanceMethod(cls, sel) else { return nil }
    typealias Fn = @convention(c) (UnsafeMutableRawPointer, Selector, AnyObject) -> Unmanaged<AnyObject>?
    let imp = unsafeBitCast(method_getImplementation(method), to: Fn.self)
    return imp(raw, sel, arg)?.takeRetainedValue()
}

private func initMode(_ cls: AnyClass, width: UInt32, height: UInt32, refresh: Double) -> AnyObject? {
    guard let raw = allocInstance(cls) else { return nil }
    let sel = NSSelectorFromString("initWithWidth:height:refreshRate:")
    guard let method = class_getInstanceMethod(cls, sel) else { return nil }
    typealias Fn = @convention(c) (UnsafeMutableRawPointer, Selector, UInt32, UInt32, Double) -> Unmanaged<AnyObject>?
    let imp = unsafeBitCast(method_getImplementation(method), to: Fn.self)
    return imp(raw, sel, width, height, refresh)?.takeRetainedValue()
}

private func callVoidObject(_ obj: AnyObject, _ selector: String, _ value: AnyObject) {
    let cls: AnyClass = object_getClass(obj)!
    let sel = NSSelectorFromString(selector)
    guard let method = class_getInstanceMethod(cls, sel) else { return }
    typealias Fn = @convention(c) (AnyObject, Selector, AnyObject) -> Void
    let imp = unsafeBitCast(method_getImplementation(method), to: Fn.self)
    imp(obj, sel, value)
}

private func callVoidUInt32(_ obj: AnyObject, _ selector: String, _ value: UInt32) {
    let cls: AnyClass = object_getClass(obj)!
    let sel = NSSelectorFromString(selector)
    guard let method = class_getInstanceMethod(cls, sel) else { return }
    typealias Fn = @convention(c) (AnyObject, Selector, UInt32) -> Void
    let imp = unsafeBitCast(method_getImplementation(method), to: Fn.self)
    imp(obj, sel, value)
}

private func callVoidCGSize(_ obj: AnyObject, _ selector: String, _ value: CGSize) {
    let cls: AnyClass = object_getClass(obj)!
    let sel = NSSelectorFromString(selector)
    guard let method = class_getInstanceMethod(cls, sel) else { return }
    typealias Fn = @convention(c) (AnyObject, Selector, CGSize) -> Void
    let imp = unsafeBitCast(method_getImplementation(method), to: Fn.self)
    imp(obj, sel, value)
}

private func callVoidCGPoint(_ obj: AnyObject, _ selector: String, _ value: CGPoint) {
    let cls: AnyClass = object_getClass(obj)!
    let sel = NSSelectorFromString(selector)
    guard let method = class_getInstanceMethod(cls, sel) else { return }
    typealias Fn = @convention(c) (AnyObject, Selector, CGPoint) -> Void
    let imp = unsafeBitCast(method_getImplementation(method), to: Fn.self)
    imp(obj, sel, value)
}

private func callBoolObject(_ obj: AnyObject, _ selector: String, _ value: AnyObject) -> Bool {
    let cls: AnyClass = object_getClass(obj)!
    let sel = NSSelectorFromString(selector)
    guard let method = class_getInstanceMethod(cls, sel) else { return false }
    typealias Fn = @convention(c) (AnyObject, Selector, AnyObject) -> UInt8
    let imp = unsafeBitCast(method_getImplementation(method), to: Fn.self)
    return imp(obj, sel, value) != 0
}

private func callGetUInt32(_ obj: AnyObject, _ selector: String) -> UInt32 {
    let cls: AnyClass = object_getClass(obj)!
    let sel = NSSelectorFromString(selector)
    guard let method = class_getInstanceMethod(cls, sel) else { return 0 }
    typealias Fn = @convention(c) (AnyObject, Selector) -> UInt32
    let imp = unsafeBitCast(method_getImplementation(method), to: Fn.self)
    return imp(obj, sel)
}

private var retainedDisplay: AnyObject?
private var signalSources: [DispatchSourceSignal] = []

private func main() {
    let cfg = parseArgs(CommandLine.arguments)

    guard
        let descCls = NSClassFromString("CGVirtualDisplayDescriptor"),
        let settingsCls = NSClassFromString("CGVirtualDisplaySettings"),
        let modeCls = NSClassFromString("CGVirtualDisplayMode"),
        let displayCls = NSClassFromString("CGVirtualDisplay")
    else {
        fail("CGVirtualDisplay runtime classes are unavailable on this host")
    }

    guard let descriptor = initNoArgs(descCls) else {
        fail("Failed to initialize CGVirtualDisplayDescriptor")
    }

    let maxW = cfg.hiDPI ? cfg.width * 2 : cfg.width
    let maxH = cfg.hiDPI ? cfg.height * 2 : cfg.height
    let sizeMM = CGSize(
        width: Double(cfg.width) * 25.4 / 96.0,
        height: Double(cfg.height) * 25.4 / 96.0
    )
    let eventQueue = DispatchQueue(label: "com.pineacam.vdisplay")

    callVoidObject(descriptor, "setName:", cfg.name as NSString)
    callVoidUInt32(descriptor, "setVendorID:", 0x504E)
    callVoidUInt32(descriptor, "setProductID:", 0x4341)
    callVoidUInt32(descriptor, "setSerialNum:", 1)
    callVoidUInt32(descriptor, "setSerialNumber:", 1)
    callVoidUInt32(descriptor, "setMaxPixelsWide:", maxW)
    callVoidUInt32(descriptor, "setMaxPixelsHigh:", maxH)
    callVoidCGSize(descriptor, "setSizeInMillimeters:", sizeMM)
    callVoidCGPoint(descriptor, "setRedPrimary:", CGPoint(x: 0.64, y: 0.33))
    callVoidCGPoint(descriptor, "setGreenPrimary:", CGPoint(x: 0.30, y: 0.60))
    callVoidCGPoint(descriptor, "setBluePrimary:", CGPoint(x: 0.15, y: 0.06))
    callVoidCGPoint(descriptor, "setWhitePoint:", CGPoint(x: 0.3127, y: 0.3290))
    callVoidObject(descriptor, "setQueue:", eventQueue)

    var modes: [AnyObject] = []
    if cfg.hiDPI, let hiMode = initMode(modeCls, width: cfg.width * 2, height: cfg.height * 2, refresh: cfg.refresh) {
        modes.append(hiMode)
    }
    guard let baseMode = initMode(modeCls, width: cfg.width, height: cfg.height, refresh: cfg.refresh) else {
        fail("Failed to initialize CGVirtualDisplayMode")
    }
    modes.append(baseMode)

    guard let settings = initNoArgs(settingsCls) else {
        fail("Failed to initialize CGVirtualDisplaySettings")
    }
    callVoidUInt32(settings, "setHiDPI:", cfg.hiDPI ? 1 : 0)
    callVoidObject(settings, "setModes:", modes as NSArray)

    guard let display = initWithObject(displayCls, selector: "initWithDescriptor:", arg: descriptor) else {
        fail("CGVirtualDisplay creation failed")
    }
    guard callBoolObject(display, "applySettings:", settings) else {
        fail("Failed to apply virtual display settings")
    }

    let displayID = callGetUInt32(display, "displayID")
    if displayID == 0 {
        fail("CGVirtualDisplay returned invalid displayID 0")
    }

    retainedDisplay = display

    for sig in [SIGINT, SIGTERM] {
        signal(sig, SIG_IGN)
        let src = DispatchSource.makeSignalSource(signal: sig, queue: .main)
        src.setEventHandler {
            retainedDisplay = nil
            exit(0)
        }
        src.resume()
        signalSources.append(src)
    }

    emitJSON([
        "ok": true,
        "display_id": displayID,
        "width": Int(cfg.width),
        "height": Int(cfg.height),
    ])

    dispatchMain()
}

main()
