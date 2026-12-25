// Copyright (c) Abstract Machines
// SPDX-License-Identifier: Apache-2.0

// MQTT 3.1.1 over the optional X.509 listener. Bind the verified client
// certificate to the Atom entity UUID. FluxMQ verifies the password with Atom.
function authenticate(s) {
  const dn = s.variables.ssl_client_s_dn || "";
  const cn = /(?:^|,)CN=([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:,|$)/.exec(dn);
  if (s.variables.ssl_client_verify !== "SUCCESS" || !cn) {
    s.deny();
    return;
  }
  // nginx preread supplies the complete buffered prefix on each callback.
  s.on("upstream", (packet) => {
    const user = connectUsername(packet);
    if (user === null) return; // Await the rest of the CONNECT packet.
    s.off("upstream");
    if (user === cn[1]) s.allow();
    else s.deny();
  });
}

// Return null on a partial packet and "" on malformed or unsupported input.
// All offsets count bytes, including non-ASCII client IDs and binary wills.
function connectUsername(packet) {
  if (packet.length === 0) return null;
  if (packet[0] !== 0x10) return "";
  let pos = 1;
  let remaining = 0;
  for (let shift = 0; ; shift += 7) {
    if (shift > 21) return "";
    if (pos === packet.length) return null;
    const byte = packet[pos++];
    remaining += (byte & 127) << shift;
    if (!(byte & 128)) break;
  }
  const end = pos + remaining;
  if (remaining < 10 || end > 16384) return "";
  if (packet.length < end) return null;
  if (packet.readUInt16BE(pos) !== 4 ||
      packet.toString("utf8", pos + 2, pos + 6) !== "MQTT" ||
      packet[pos + 6] !== 4) return "";
  const flags = packet[pos + 7];
  if ((flags & 0xc1) !== 0xc0) return "";
  pos += 10;
  const usernameIndex = flags & 4 ? 3 : 1;
  let user = "";
  for (let i = 0; i <= usernameIndex + 1; i++) {
    if (pos + 2 > end) return "";
    const length = packet.readUInt16BE(pos);
    pos += 2;
    if (pos + length > end) return "";
    if (i === usernameIndex) user = packet.toString("utf8", pos, pos + length);
    if (i === usernameIndex + 1 && !length) return "";
    pos += length;
  }
  return pos === end ? user : "";
}

export default { authenticate };
