// Ed25519, SHA-256, and encoding helpers on WebCrypto, mirroring the Go
// broker's use of crypto/ed25519 and encoding/base64.StdEncoding.

const enc = new TextEncoder();

/**
 * Decode standard padded base64 the way Go's base64.StdEncoding.DecodeString
 * does after strings.TrimSpace: padding is required and only the standard
 * alphabet is accepted. Returns null on any error.
 */
export function decodeStdBase64(s: string): Uint8Array | null {
  const v = s.trim().replace(/[\r\n]/g, "");
  if (v.length % 4 !== 0 || !/^[A-Za-z0-9+/]*={0,2}$/.test(v)) return null;
  try {
    const bin = atob(v);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  } catch {
    return null;
  }
}

export function encodeStdBase64(b: Uint8Array): string {
  let bin = "";
  for (const x of b) bin += String.fromCharCode(x);
  return btoa(bin);
}

export function hex(b: Uint8Array): string {
  let out = "";
  for (const x of b) out += x.toString(16).padStart(2, "0");
  return out;
}

export function randomHex(nBytes: number): string {
  return hex(crypto.getRandomValues(new Uint8Array(nBytes)));
}

export async function sha256Hex(s: string): Promise<string> {
  return hex(new Uint8Array(await crypto.subtle.digest("SHA-256", enc.encode(s))));
}

export async function ed25519Verify(pub: Uint8Array, sig: Uint8Array, data: Uint8Array): Promise<boolean> {
  if (pub.length !== 32 || sig.length !== 64) return false;
  try {
    const key = await crypto.subtle.importKey("raw", pub, { name: "Ed25519" }, false, ["verify"]);
    return await crypto.subtle.verify({ name: "Ed25519" }, key, sig, data);
  } catch {
    return false;
  }
}

/** relayproto.HelloSigningPayload */
export function helloSigningPayload(brokerID: string, nonce: string, role: string, id: string): Uint8Array {
  return enc.encode(`device-slot-broker-hello-v1\x00${brokerID}\x00${nonce}\x00${role}\x00${id}`);
}

/** relayproto.LoginSigningPayload (the timestamp is rendered as a JSON int). */
export function loginSigningPayload(principal: string, ts: bigint, nonce: string): Uint8Array {
  return enc.encode(`device-slot-broker-login-v1\x00${principal}\x00${nonce}\x00${ts.toString()}`);
}

/** relayproto.VerifyHello: returns the decoded public key on success. */
export async function verifyHello(
  pubB64: string,
  sigB64: string,
  brokerID: string,
  nonce: string,
  role: string,
  id: string,
): Promise<Uint8Array | null> {
  const pub = decodeStdBase64(pubB64);
  const sig = decodeStdBase64(sigB64);
  if (!pub || pub.length !== 32 || !sig || sig.length !== 64) return null;
  return (await ed25519Verify(pub, sig, helloSigningPayload(brokerID, nonce, role, id))) ? pub : null;
}
