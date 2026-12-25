import assert from "node:assert/strict";
import test from "node:test";
import authorization from "./authorization.js";

const entity = "82fe23dc-907f-4c09-9858-f64ce65f9036";

function field(text) {
  const bytes = Buffer.from(text);
  return Buffer.concat([Buffer.from([0, bytes.length]), bytes]);
}

function connect(username) {
  const payload = Buffer.concat([
    field("MQTT"), Buffer.from([4, 198, 0, 30]), field("worker"),
    field("will"), field("offline"), field(username), field("x".repeat(102)),
  ]);
  return Buffer.concat([Buffer.from([16, 128 + payload.length % 128, 1]), payload]);
}

function decision(input, verified = "SUCCESS") {
  let result;
  let receive;
  authorization.authenticate({
    variables: { ssl_client_s_dn: "CN=" + entity + ",O=Test", ssl_client_verify: verified },
    on: (_, callback) => { receive = callback; },
    off: () => { receive = undefined; },
    allow: () => { result = true; },
    deny: () => { result = false; },
  });
  for (let i = 0; i <= input.length; ++i) receive?.(input.subarray(0, i));
  return result;
}

test("verified CN matches the MQTT username across fragmented CONNECT", () => {
  assert.equal(decision(connect(entity)), true);
  assert.equal(decision(connect(entity), "FAILED"), false);
  assert.equal(decision(connect("another")), false);
  assert.equal(decision(connect(entity).subarray(0, 100)), undefined);
  assert.equal(decision(Buffer.from([0x30])), false);
});
