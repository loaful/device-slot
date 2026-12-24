// Writes down when a point of another app's window changes colour on the display.
//
//   display_probe PID X Y
//
// X and Y are points inside the largest window of process PID. One JSON line
// per change on stdout: {"t": nanoseconds of this Mac's clock, "rgb": [r,g,b]}.
// The time is the one ScreenCaptureKit gives for the display of the frame, so
// it is the same instrument for a <video>, a canvas and a canvas of a worker,
// and nothing runs inside the page. It needs the Screen Recording right.
import AppKit
import CoreMedia
import Foundation
import ScreenCaptureKit

let args = CommandLine.arguments
guard args.count == 4, let pid = Int32(args[1]), let x = Double(args[2]), let y = Double(args[3]) else {
  FileHandle.standardError.write("usage: display_probe PID X Y\n".data(using: .utf8)!)
  exit(2)
}
_ = NSApplication.shared  // a plain command has no window server connection until this
var base = mach_timebase_info_data_t()
mach_timebase_info(&base)

func wallNow() -> Int64 {
  var ts = timespec()
  clock_gettime(CLOCK_REALTIME, &ts)
  return Int64(ts.tv_sec) * 1_000_000_000 + Int64(ts.tv_nsec)
}

final class Watch: NSObject, SCStreamOutput, SCStreamDelegate {
  var last: [Int] = [-99, -99, -99]
  func stream(_ s: SCStream, didOutputSampleBuffer sb: CMSampleBuffer, of type: SCStreamOutputType) {
    guard type == .screen, let px = sb.imageBuffer,
      let info = (CMSampleBufferGetSampleAttachmentsArray(sb, createIfNecessary: false) as? [[SCStreamFrameInfo: Any]])?.first,
      info[.status] as? Int == SCFrameStatus.complete.rawValue, let shown = info[.displayTime] as? UInt64
    else { return }
    CVPixelBufferLockBaseAddress(px, .readOnly)
    let w = CVPixelBufferGetWidth(px), h = CVPixelBufferGetHeight(px), row = CVPixelBufferGetBytesPerRow(px)
    let p = CVPixelBufferGetBaseAddress(px)!.assumingMemoryBound(to: UInt8.self) + (h / 2) * row + (w / 2) * 4
    let rgb = [Int(p[2]), Int(p[1]), Int(p[0])]
    CVPixelBufferUnlockBaseAddress(px, .readOnly)
    if zip(rgb, last).allSatisfy({ abs($0 - $1) < 12 }) { return }
    last = rgb
    let ago = (Int64(mach_absolute_time()) - Int64(shown)) * Int64(base.numer) / Int64(base.denom)
    print("{\"t\":\(wallNow() - ago),\"rgb\":[\(rgb[0]),\(rgb[1]),\(rgb[2])]}")
    fflush(stdout)
  }
  func stream(_ s: SCStream, didStopWithError e: Error) {
    FileHandle.standardError.write("stopped: \(e)\n".data(using: .utf8)!)
    exit(1)
  }
}

let watch = Watch()
var stream: SCStream?
Task {
  do {
    let all = try await SCShareableContent.excludingDesktopWindows(true, onScreenWindowsOnly: false)
    guard let win = all.windows.filter({ $0.owningApplication?.processID == pid })
      .max(by: { $0.frame.width * $0.frame.height < $1.frame.width * $1.frame.height })
    else { throw NSError(domain: "no window of process \(pid)", code: 1) }
    let c = SCStreamConfiguration()
    c.sourceRect = CGRect(x: x - 8, y: y - 8, width: 16, height: 16)
    c.width = 16
    c.height = 16
    c.minimumFrameInterval = CMTime(value: 1, timescale: 240)
    c.pixelFormat = kCVPixelFormatType_32BGRA
    c.colorSpaceName = CGColorSpace.sRGB
    c.showsCursor = false
    c.queueDepth = 8
    let s = SCStream(filter: SCContentFilter(desktopIndependentWindow: win), configuration: c, delegate: watch)
    try s.addStreamOutput(watch, type: .screen, sampleHandlerQueue: DispatchQueue(label: "probe", qos: .userInteractive))
    try await s.startCapture()
    stream = s
    FileHandle.standardError.write("watching \(Int(win.frame.width))x\(Int(win.frame.height))\n".data(using: .utf8)!)
  } catch {
    FileHandle.standardError.write("cannot watch: \(error)\n".data(using: .utf8)!)
    exit(1)
  }
}
dispatchMain()
