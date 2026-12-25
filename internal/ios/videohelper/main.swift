// Makes H.264 of JPEGs for the screen of an iPhone. device-slot compiles it in
// `lend setup --ios` and talks to it over its stdin and stdout alone
// (internal/ios/video_helper.go); it ends when stdin does.
//
//   video-helper <bits a second> <pictures a second> <longest side>
//
// stdin, for each picture:  u8 1: make a keyframe | u32 size | JPEG
// stdout, one for each:     u32 size of SPS and PPS | u32 size of the frame |
//                           u16 width | u16 height | SPS and PPS | frame
//
// Numbers are big-endian and H.264 is Annex B. A keyframe, and nothing else, has
// SPS and PPS. A picture that the encoder dropped has a frame of no bytes.

import CoreGraphics
import CoreMedia
import Foundation
import ImageIO
import VideoToolbox

func fail(_ what: String, _ status: OSStatus = 0) -> Never {
  FileHandle.standardError.write(Data((status == 0 ? "\(what)\n" : "\(what): \(status)\n").utf8))
  exit(1)
}

func check(_ status: OSStatus, _ what: String) {
  if status != 0 { fail(what, status) }
}

let args = CommandLine.arguments.dropFirst().compactMap { Int($0) }
guard args.count == 3, args.allSatisfy({ $0 > 0 }) else { fail("usage: video-helper <bit rate> <fps> <max size>") }
let (bitRate, fps, maxSize) = (args[0], args[1], args[2])

// MARK: - pipes

/// The next n bytes of stdin, nil at its end.
func read(_ n: Int) -> Data? {
  var data = Data(count: n)
  var got = 0
  while got < n {
    let r = data.withUnsafeMutableBytes { Darwin.read(0, $0.baseAddress! + got, n - got) }
    if r < 0 && errno == EINTR { continue }
    if r <= 0 { return nil }
    got += r
  }
  return data
}

func write(_ data: Data) {
  data.withUnsafeBytes { raw in
    var put = 0
    while put < raw.count {
      let w = Darwin.write(1, raw.baseAddress! + put, raw.count - put)
      if w < 0 && errno == EINTR { continue }
      if w <= 0 { exit(0) }  // nobody reads any more
      put += w
    }
  }
}

func number(_ data: Data) -> Int { data.reduce(0) { $0 << 8 | Int($1) } }

func bytes(_ n: Int, _ size: Int) -> [UInt8] { (0..<size).map { UInt8(truncatingIfNeeded: n >> (8 * (size - 1 - $0))) } }

// MARK: - the picture

/// Where EXIF orientation 1...8 puts a stored picture, both of side 1 with the
/// origin at the bottom left.
let upright: [CGAffineTransform] = [
  .init(a: 1, b: 0, c: 0, d: 1, tx: 0, ty: 0),
  .init(a: -1, b: 0, c: 0, d: 1, tx: 1, ty: 0),
  .init(a: -1, b: 0, c: 0, d: -1, tx: 1, ty: 1),
  .init(a: 1, b: 0, c: 0, d: -1, tx: 0, ty: 1),
  .init(a: 0, b: -1, c: -1, d: 0, tx: 1, ty: 1),
  .init(a: 0, b: -1, c: 1, d: 0, tx: 0, ty: 1),
  .init(a: 0, b: 1, c: 1, d: 0, tx: 0, ty: 0),
  .init(a: 0, b: 1, c: -1, d: 0, tx: 1, ty: 0),
]

struct Picture {
  let image: CGImage
  let turn: CGAffineTransform
  let width, height: Int  // upright, within maxSize, and even as H.264 has it

  init(jpeg: Data) {
    guard let source = CGImageSourceCreateWithData(jpeg as CFData, nil),
      let image = CGImageSourceCreateImageAtIndex(source, 0, [kCGImageSourceShouldCache: false] as CFDictionary)
    else { fail("not a picture") }
    let props = CGImageSourceCopyPropertiesAtIndex(source, 0, nil) as? [CFString: Any]
    let orientation = props?[kCGImagePropertyOrientation] as? Int ?? 1
    self.image = image
    turn = upright[(1...8).contains(orientation) ? orientation - 1 : 0]
    let (w, h) = orientation > 4 ? (image.height, image.width) : (image.width, image.height)
    let scale = min(1, Double(maxSize) / Double(max(w, h)))
    width = max(2, Int(Double(w) * scale) & ~1)
    height = max(2, Int(Double(h) * scale) & ~1)
  }

  func draw(into buffer: CVPixelBuffer) {
    check(CVPixelBufferLockBaseAddress(buffer, []), "lock the picture")
    defer { CVPixelBufferUnlockBaseAddress(buffer, []) }
    guard
      let c = CGContext(
        data: CVPixelBufferGetBaseAddress(buffer), width: width, height: height, bitsPerComponent: 8,
        bytesPerRow: CVPixelBufferGetBytesPerRow(buffer), space: CGColorSpace(name: CGColorSpace.sRGB)!,
        bitmapInfo: CGImageAlphaInfo.noneSkipFirst.rawValue | CGBitmapInfo.byteOrder32Little.rawValue)
    else { fail("no context for \(width)x\(height)") }
    c.interpolationQuality = .medium
    c.scaleBy(x: CGFloat(width), y: CGFloat(height))
    c.concatenate(turn)
    c.draw(image, in: CGRect(x: 0, y: 0, width: 1, height: 1))
  }
}

// MARK: - the encoder

struct Frame {
  var config = Data()
  var data = Data()
}

/// Encodes pictures of one size, each before the next.
final class Encoder {
  let width, height: Int
  private var session: VTCompressionSession!
  private var pool: CVPixelBufferPool!
  private var first = true

  init(width: Int, height: Int) {
    (self.width, self.height) = (width, height)
    let pixels =
      [
        kCVPixelBufferPixelFormatTypeKey: kCVPixelFormatType_32BGRA, kCVPixelBufferWidthKey: width,
        kCVPixelBufferHeightKey: height, kCVPixelBufferIOSurfacePropertiesKey: [:],
      ] as CFDictionary
    check(CVPixelBufferPoolCreate(nil, nil, pixels, &pool), "pictures of \(width)x\(height)")
    let spec =
      [
        kVTVideoEncoderSpecification_RequireHardwareAcceleratedVideoEncoder: true,
        kVTVideoEncoderSpecification_EnableLowLatencyRateControl: true,
      ] as CFDictionary
    check(
      VTCompressionSessionCreate(
        allocator: nil, width: Int32(width), height: Int32(height), codecType: kCMVideoCodecType_H264,
        encoderSpecification: spec, imageBufferAttributes: pixels, compressedDataAllocator: nil,
        outputCallback: nil, refcon: nil, compressionSessionOut: &session), "hardware encoder for \(width)x\(height)")
    check(
      VTSessionSetProperties(
        session,
        propertyDictionary: [
          kVTCompressionPropertyKey_RealTime: true,
          kVTCompressionPropertyKey_AllowFrameReordering: false,
          kVTCompressionPropertyKey_ProfileLevel: kVTProfileLevel_H264_High_AutoLevel,
          kVTCompressionPropertyKey_AverageBitRate: bitRate,
          // At most half as much again in any second, in bytes.
          kVTCompressionPropertyKey_DataRateLimits: [bitRate * 3 / 16, 1],
          kVTCompressionPropertyKey_ExpectedFrameRate: fps,
          // Keyframes are made when they are asked for.
          kVTCompressionPropertyKey_MaxKeyFrameInterval: Int32.max,
          kVTCompressionPropertyKey_ColorPrimaries: kCVImageBufferColorPrimaries_ITU_R_709_2,
          kVTCompressionPropertyKey_TransferFunction: kCVImageBufferTransferFunction_ITU_R_709_2,
          kVTCompressionPropertyKey_YCbCrMatrix: kCVImageBufferYCbCrMatrix_ITU_R_709_2,
        ] as CFDictionary), "encoder settings")
  }

  deinit { VTCompressionSessionInvalidate(session) }

  func encode(_ picture: Picture, key: Bool) -> Frame {
    var buffer: CVPixelBuffer?
    check(CVPixelBufferPoolCreatePixelBuffer(nil, pool, &buffer), "a picture")
    picture.draw(into: buffer!)
    var frame = Frame()
    let options = key || first ? [kVTEncodeFrameOptionKey_ForceKeyFrame: true] as CFDictionary : nil
    check(
      VTCompressionSessionEncodeFrame(
        session, imageBuffer: buffer!, presentationTimeStamp: CMClockGetTime(CMClockGetHostTimeClock()),
        duration: .invalid, frameProperties: options, infoFlagsOut: nil
      ) { status, _, sample in
        check(status, "encode")
        if let sample { frame = annexB(sample) }
      }, "encode")
    check(VTCompressionSessionCompleteFrames(session, untilPresentationTimeStamp: .invalid), "encode")
    if !frame.data.isEmpty { first = false }
    return frame
  }
}

let startCode = Data([0, 0, 0, 1])

func annexB(_ sample: CMSampleBuffer) -> Frame {
  var frame = Frame()
  guard let block = CMSampleBufferGetDataBuffer(sample) else { return frame }
  let notes = CMSampleBufferGetSampleAttachmentsArray(sample, createIfNecessary: false) as? [[CFString: Any]]
  if !(notes?.first?[kCMSampleAttachmentKey_NotSync] as? Bool ?? false) {
    guard let format = CMSampleBufferGetFormatDescription(sample) else { fail("a keyframe without a format") }
    for i in 0..<2 {
      var set: UnsafePointer<UInt8>?
      var size = 0
      check(
        CMVideoFormatDescriptionGetH264ParameterSetAtIndex(
          format, parameterSetIndex: i, parameterSetPointerOut: &set, parameterSetSizeOut: &size,
          parameterSetCountOut: nil, nalUnitHeaderLengthOut: nil), "SPS and PPS")
      frame.config += startCode
      frame.config.append(set!, count: size)
    }
  }
  frame.data = Data(count: CMBlockBufferGetDataLength(block))
  frame.data.withUnsafeMutableBytes { raw in
    check(CMBlockBufferCopyDataBytes(block, atOffset: 0, dataLength: raw.count, destination: raw.baseAddress!), "the frame")
    // A length of four bytes stands where Annex B has its start code.
    var i = 0
    while i + 4 <= raw.count {
      let size = raw[i..<i + 4].reduce(0) { $0 << 8 | Int($1) }
      UnsafeMutableRawBufferPointer(rebasing: raw[i..<i + 4]).copyBytes(from: startCode)
      i += 4 + size
    }
  }
  return frame
}

var encoder: Encoder?
while let head = read(5), let jpeg = read(number(head.dropFirst())) {
  autoreleasepool {
    let picture = Picture(jpeg: jpeg)
    if encoder?.width != picture.width || encoder?.height != picture.height {
      encoder = Encoder(width: picture.width, height: picture.height)
    }
    let frame = encoder!.encode(picture, key: head[0] != 0)
    write(
      Data(bytes(frame.config.count, 4) + bytes(frame.data.count, 4) + bytes(picture.width, 2) + bytes(picture.height, 2))
        + frame.config + frame.data)
  }
}
