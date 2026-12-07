// Child of `device-slot exec`: speaks the ADB smart-socket protocol to the
// caller-side adapter named by ADB_SERVER_SOCKET (host:transport:<serial>
// then shell:echo <text>) and prints what comes back. Every byte of the
// exchange crosses the encrypted relay tunnel spliced by the broker.
import { connect } from "node:net";

const text = process.argv[2];
const sock = (process.env.ADB_SERVER_SOCKET ?? "").replace(/^localfilesystem:/, "");
const serial = process.env.ANDROID_SERIAL ?? "";
if (!sock || !serial || !text) {
  console.error("missing ADB_SERVER_SOCKET, ANDROID_SERIAL, or text");
  process.exit(2);
}
const frame = (s) => Buffer.from(s.length.toString(16).padStart(4, "0") + s, "utf8");

const c = connect(sock);
let buf = Buffer.alloc(0);
let stage = 0;
c.on("connect", () => c.write(frame(`host:transport:${serial}`)));
c.on("data", (d) => {
  buf = Buffer.concat([buf, d]);
  if (stage === 0 && buf.length >= 4) {
    if (buf.subarray(0, 4).toString() !== "OKAY") {
      console.error("transport refused: " + buf.toString());
      process.exit(3);
    }
    buf = buf.subarray(4);
    stage = 1;
    c.write(frame(`shell:echo ${text}`));
  }
});
c.on("end", () => {
  const out = buf.toString();
  if (!out.startsWith("OKAY")) {
    console.error("shell refused: " + out);
    process.exit(4);
  }
  process.stdout.write(out.slice(4));
  process.exit(0);
});
c.on("error", (e) => {
  console.error(String(e));
  process.exit(5);
});
