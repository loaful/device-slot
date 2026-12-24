// A screen.sock without a phone: it answers every press at once with the next
// picture of a prepared H.264 stream, so that the page alone can be compared.
//
//   fake_screen.mjs SOCKET STREAM.h264
//
// make_stream.sh writes a STREAM: one picture per colour, each its own access
// unit, a keyframe first.
import fs from "node:fs";
import net from "node:net";

const [, , path, file] = process.argv;
const raw = fs.readFileSync(file);
// Splits the stream at its access unit delimiters (NAL type 9), which a phone does not send.
const starts = [];
for (let i = 0; i + 4 < raw.length; i++) {
  if (raw[i] === 0 && raw[i + 1] === 0 && raw[i + 2] === 0 && raw[i + 3] === 1 && (raw[i + 4] & 31) === 9) starts.push(i);
}
const units = starts.map((s, i) => raw.subarray(s + 6, starts[i + 1] ?? raw.length));
const { width, height } = JSON.parse(fs.readFileSync(file + ".json", "utf8"));

const record = (type, body) => {
  const b = Buffer.isBuffer(body) ? body : Buffer.from(JSON.stringify(body));
  const h = Buffer.alloc(5);
  h.writeUInt32BE(b.length + 1);
  h[4] = type;
  return Buffer.concat([h, b]);
};
net.createServer((c) => {
  let buf = Buffer.alloc(0), seq = 0, at = -1;
  const video = () => {
    at++;
    if (at >= units.length) return; // out of pictures: the driver counts a miss
    const h = Buffer.alloc(25);
    h.writeUInt32BE(1);
    h.writeBigUInt64BE(BigInt(++seq), 4);
    h.writeBigUInt64BE(BigInt(Date.now()) * 1000n, 12);
    h[20] = at === 0 ? 2 : 0;
    c.write(record(2, Buffer.concat([h, units[at]])));
  };
  c.setNoDelay?.(true);
  c.write(record(1, {
    protocol: "device-slot-screen/2", rights: "interact", codec: "h264", platform: "android", device_kind: "physical",
    input: ["touch", "scroll", "key", "text", "back_or_screen_on"], epoch: 1, width, height, stream_gen: "1", initial_credits: 16,
  }));
  c.on("data", (d) => {
    buf = Buffer.concat([buf, d]);
    while (buf.length >= 4 && buf.length >= 4 + buf.readUInt32BE()) {
      const n = buf.readUInt32BE(), type = buf[4];
      const m = JSON.parse(buf.subarray(5, 4 + n).toString());
      buf = buf.subarray(4 + n);
      const ack = (o) => c.write(record(4, o));
      if (type === 5 && m.op === "stream" && at < 0) video();
      else if (type === 5 && m.op === "echo") ack({ ok: true, echo_nonce: m.nonce, stream_gen: "1" });
      else if (type === 3) {
        if (m.op === "touch" && (m.action === "down" || m.action === "move")) video();
        ack({ id: m.id, ok: true, stream_gen: "1" });
      }
    }
  });
  c.on("error", () => {});
}).listen(path, () => console.log("ready"));
