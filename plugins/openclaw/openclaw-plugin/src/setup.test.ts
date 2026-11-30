import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { Ajv } from "ajv";
import { moveSingleAccountChannelSectionToDefaultAccount } from "openclaw/plugin-sdk/setup";
import { resolveMammothMailAccount } from "../src/accounts.js";
import {
  claimMammothMailSetupCode,
  mammothMailSetupAdapter,
  mammothMailSetupContract,
  parseSetupCode,
} from "../src/setup.js";

// The manifest's channel schema is compiled and run against real config
// examples, so the test proves what it accepts and refuses rather than how the
// schema happens to be written.
const validateChannelConfig = (() => {
  const manifest = JSON.parse(
    readFileSync(new URL("../../openclaw.plugin.json", import.meta.url), "utf8"),
  );
  return new Ajv({ allErrors: true, strict: false }).compile(
    manifest.channelConfigs.mammothmail.schema,
  );
})();

const creds = { baseUrl: "https://mail.example.com", gatewayId: "gw_1", secret: "s" };

test("manifest accepts credentials at the root, per named account, or both", () => {
  for (const [name, config] of Object.entries({
    root: { ...creds },
    "root with options": { ...creds, enabled: true, dmPolicy: "open", allowFrom: ["a@b.test"] },
    "named accounts": { accounts: { work: { ...creds }, home: { ...creds, name: "Home" } } },
    "root and accounts": { ...creds, accounts: { work: { ...creds } } },
  })) {
    assert.ok(validateChannelConfig(config), `${name}: ${JSON.stringify(validateChannelConfig.errors)}`);
  }
});

test("manifest rejects missing, partial or unknown configuration", () => {
  for (const [name, config] of Object.entries({
    empty: {},
    "options only": { enabled: true },
    "partial root": { baseUrl: creds.baseUrl, gatewayId: creds.gatewayId },
    "partial root beside accounts": { secret: "s", accounts: { work: { ...creds } } },
    "empty accounts": { accounts: {} },
    "account missing secret": { accounts: { work: { baseUrl: creds.baseUrl, gatewayId: creds.gatewayId } } },
    "unknown root key": { ...creds, bogus: 1 },
    "unknown account key": { accounts: { work: { ...creds, bogus: 1 } } },
    "bad dmPolicy": { ...creds, dmPolicy: "everyone" },
  })) {
    assert.equal(validateChannelConfig(config), false, `${name} was accepted`);
  }
});

test("named-account setup writes credentials under accounts", () => {
  const patched = mammothMailSetupAdapter.applyAccountConfig({
    cfg: {},
    accountId: "uat-pr25",
    input: {
      baseUrl: "http://mail.example.com",
      gatewayId: "gw-test",
      secret: "secret-test",
    },
  });
  assert.deepEqual(patched.channels?.mammothmail, {
    enabled: true,
    accounts: {
      "uat-pr25": {
        enabled: true,
        baseUrl: "http://mail.example.com",
        gatewayId: "gw-test",
        secret: "secret-test",
      },
    },
  });
});

test("promotes the paired default before adding a named connector", () => {
  const cfg = { channels: { mammothmail: {
    enabled: true, baseUrl: "https://first.example.com", gatewayId: "first", secret: "first-secret",
    agentId: "agent", allowFrom: ["alice@example.com"],
  } } };
  const promoted = moveSingleAccountChannelSectionToDefaultAccount({
    cfg: cfg as never, channelKey: "mammothmail", setupSurface: mammothMailSetupContract,
  });
  const updated = mammothMailSetupContract.applyAccountConfig({
    cfg: promoted, accountId: "second", input: {
      baseUrl: "https://second.example.com", gatewayId: "second", secret: "second-secret",
    },
  });
  const first = resolveMammothMailAccount({ cfg: updated, accountId: "default" });
  const second = resolveMammothMailAccount({ cfg: updated, accountId: "second" });
  assert.equal(first.baseUrl, "https://first.example.com");
  assert.equal(first.gatewayId, "first");
  assert.equal(first.secret, "first-secret");
  assert.equal(first.agentId, "agent");
  assert.deepEqual(first.allowFrom, ["alice@example.com"]);
  assert.equal(second.baseUrl, "https://second.example.com");
  assert.equal(second.gatewayId, "second");
  assert.equal(second.secret, "second-secret");
});

test("parseSetupCode reads the base URL from a setup URL fragment", () => {
  const parsed = parseSetupCode({ code: "http://mail.example.com/#abc123" });
  assert.equal(parsed.baseUrl, "http://mail.example.com");
  assert.equal(parsed.code, "abc123");
});

test("parseSetupCode requires a base URL for a bare code", () => {
  assert.throws(() => parseSetupCode({ code: "abc123" }));
  const parsed = parseSetupCode({ code: "abc123", baseUrl: "https://mail.example.com/" });
  assert.equal(parsed.baseUrl, "https://mail.example.com");
  assert.equal(parsed.code, "abc123");
});

test("claimMammothMailSetupCode posts the code and returns credentials", async () => {
  const calls: Array<{ url: string; body: string }> = [];
  const fetchImpl = (async (url: string, init: { body: string }) => {
    calls.push({ url: String(url), body: init.body });
    return new Response(JSON.stringify({ secret: "sec", gatewayId: "gw-x", kind: "openclaw" }), {
      status: 200,
    });
  }) as unknown as typeof fetch;
  const result = await claimMammothMailSetupCode({
    baseUrl: "http://mail.example.com/",
    code: "abc",
    gatewayId: "gw-x",
    fetchImpl,
  });
  assert.equal(calls[0].url, "http://mail.example.com/relay/enroll");
  assert.deepEqual(JSON.parse(calls[0].body), { enrollmentToken: "abc", gatewayId: "gw-x" });
  assert.equal(result.secret, "sec");
});

test("claimMammothMailSetupCode surfaces an expired code", async () => {
  const fetchImpl = (async () => new Response("no", { status: 403 })) as unknown as typeof fetch;
  await assert.rejects(
    () => claimMammothMailSetupCode({ baseUrl: "http://mail.example.com", code: "x", fetchImpl }),
    /invalid, expired or already used/,
  );
});
