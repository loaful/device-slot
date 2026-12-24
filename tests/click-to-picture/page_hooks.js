// Runs before the page's own scripts, and in its workers: notes when things
// pass the page's edges. It changes nothing the page does and reads no pixels.
// Times are milliseconds of the page's clock (timeOrigin + now).
(() => {
  const now = () => performance.timeOrigin + performance.now();
  const log = (globalThis.__c2p = { ws: [], feed: [], out: [], down: [], chunks: [] });
  // A picture is known again by its first bytes, which hold its number, and by
  // its length. A keyframe can come with parameter sets in front, which do not
  // go to the decoder, so its last bytes name it. No picture is copied for it.
  const name = (data, key) => {
    let h = 2166136261;
    for (const b of key ? data.subarray(-48) : data.subarray(0, 48)) h = Math.imul(h ^ b, 16777619);
    return (h >>> 0) + (key ? "k" : ":" + data.byteLength);
  };
  if (globalThis.WebSocket) {
    globalThis.WebSocket = class extends globalThis.WebSocket {
      constructor(...a) {
        super(...a);
        this.addEventListener("message", (ev) => {
          const t = now();
          if (!(ev.data instanceof ArrayBuffer) || ev.data.byteLength < 30) return;
          const v = new DataView(ev.data);
          if (v.getUint8(4) !== 2) return; // video records only
          const flags = v.getUint8(25);
          if (flags & 1) return; // parameter sets
          const key = (flags & 2) !== 0;
          log.ws.push({ t, pts: Number(v.getBigUint64(17)), n: ev.data.byteLength - 30, id: name(new Uint8Array(ev.data, 30), key) });
        });
      }
    };
  }
  if (globalThis.EncodedVideoChunk) {
    globalThis.EncodedVideoChunk = class extends globalThis.EncodedVideoChunk {
      constructor(init) {
        super(init);
        this.id = name(init.data, init.type === "key");
        // The page's own bytes, for a look at the colours after the last press.
        log.chunks?.push({ ts: init.timestamp, type: init.type, data: init.data });
      }
    };
  }
  if (globalThis.VideoDecoder) {
    globalThis.VideoDecoder = class extends globalThis.VideoDecoder {
      constructor(init) {
        super({
          error: init.error,
          output: (frame) => {
            log.out.push({ t: now(), ts: frame.timestamp });
            init.output(frame);
          },
        });
      }
      configure(c) {
        log.config = c;
        super.configure(c);
      }
      decode(chunk) {
        log.feed.push({ t: now(), ts: chunk.timestamp, id: chunk.id });
        super.decode(chunk);
      }
    };
  }
  if (globalThis.document) {
    addEventListener("pointerdown", (ev) => log.down.push(performance.timeOrigin + ev.timeStamp), true);
  }
})();
