// Unit tests for the pure form helpers in forms.js. Run with: npm test
import test from "node:test";
import assert from "node:assert/strict";
import {
  availableActions, availableVolumeActions, changesNeedingRestart, describeAddressing, describeNetwork, describeState, describeVolumeStatus,
  formatCommand, formatEnv, formatPorts, ipToNumber, numberToIp, parseCidr, parseEnv, parsePorts,
  parseRoute, storageReadOnlyByDefault, suggestLanSettings,
} from "./forms.js";

test("storage defaults make host folders read-only and managed volumes writable", () => {
  assert.equal(storageReadOnlyByDefault("host_path"), true);
  assert.equal(storageReadOnlyByDefault("volume"), false);
});

test("volume actions reflect recovery, deletion and attachment states", () => {
  assert.deepEqual(availableVolumeActions(undefined), { attach: false, grow: false, delete: false });
  assert.deepEqual(availableVolumeActions({ status: "ready", attached_to: [] }), { attach: true, grow: true, delete: true });
  assert.deepEqual(availableVolumeActions({ status: "ready", attached_to: ["web"] }), { attach: true, grow: false, delete: false });
  assert.deepEqual(availableVolumeActions({ status: "recovery-required" }), { attach: false, grow: true, delete: true });
  assert.deepEqual(availableVolumeActions({ status: "deletion-pending" }), { attach: false, grow: false, delete: true });
  assert.deepEqual(availableVolumeActions({ status: "unknown" }), { attach: false, grow: false, delete: false });
  assert.equal(describeVolumeStatus({ status: "deletion-pending" }), "Deletion pending");
  assert.equal(describeVolumeStatus({ status: "unknown" }), "Unknown (unknown)");
  assert.equal(describeVolumeStatus({ status: "constructor" }), "Unknown (constructor)");
  assert.equal(describeVolumeStatus({}), "Ready");
});

test("environment lines become an object, and mistakes name the line", () => {
  assert.deepEqual(parseEnv(""), {});
  assert.deepEqual(parseEnv("# comment\nMODE=debug\n\nURL=http://x/?a=b\nEMPTY="), {
    MODE: "debug", URL: "http://x/?a=b", EMPTY: "",
  });
  assert.throws(() => parseEnv("MODE"), /line 1/);
  assert.throws(() => parseEnv("OK=1\n1BAD=2"), /line 2/);
  assert.throws(() => parseEnv("A=1\nA=2"), /set twice/);
});

test("port entries accept the Docker short form", () => {
  assert.deepEqual(parsePorts(""), []);
  assert.deepEqual(parsePorts("8080:80, 127.0.0.1:9000:9000\n5353:53/udp"), [
    { host_port: 8080, container_port: 80, protocol: "tcp" },
    { host_port: 9000, container_port: 9000, protocol: "tcp", host_ip: "127.0.0.1" },
    { host_port: 5353, container_port: 53, protocol: "udp" },
  ]);
  for (const bad of ["80", "0:80", "70000:80", "a:80", "80:80/sctp", "1:2:3:4", "8080:80/tcp/x"]) {
    assert.throws(() => parsePorts(bad), Error, bad);
  }
});

test("formatPorts is the reverse of parsePorts", () => {
  const text = "8080:80, 127.0.0.1:5353:53/udp";
  assert.equal(formatPorts(parsePorts(text)), text);
  assert.equal(formatPorts([]), "-");
  assert.equal(formatPorts(undefined), "-");
});

test("state combines containerd's status with the desired state", () => {
  assert.deepEqual(describeState({ status: "running", desired: "running" }), { label: "running", style: "running" });
  assert.deepEqual(describeState({ status: "stopped", desired: "running", exit_code: 1 }), { label: "restarting", style: "restarting" });
  assert.deepEqual(describeState({ status: "stopped", desired: "stopped", exit_code: 0 }), { label: "stopped (exit 0)", style: "stopped" });
  assert.deepEqual(describeState({ status: "created", desired: "stopped" }), { label: "stopped", style: "stopped" });
});

test("IPv4 text and numbers convert both ways", () => {
  assert.equal(ipToNumber("10.42.0.1"), 170524673);
  assert.equal(numberToIp(170524673), "10.42.0.1");
  assert.equal(numberToIp(ipToNumber("255.255.255.255")), "255.255.255.255");
  for (const bad of ["10.42.0", "10.42.0.256", "a.b.c.d", "", "1.2.3.4.5"]) {
    assert.equal(ipToNumber(bad), null, bad);
  }
});

test("CIDR parsing finds the canonical subnet and usable range", () => {
  const cidr = parseCidr("192.168.1.20/24");
  assert.equal(cidr.subnet, "192.168.1.0/24");
  assert.equal(numberToIp(cidr.first), "192.168.1.1");
  assert.equal(numberToIp(cidr.last), "192.168.1.254");
  for (const bad of ["192.168.1.0", "192.168.1.0/33", "192.168.1.0/x", "fd00::/64"]) {
    assert.equal(parseCidr(bad), null, bad);
  }
});

test("addressing hint shows the pool and where static IPs may go", () => {
  assert.equal(
    describeAddressing({ subnet: "10.42.0.0/24", gateway: "10.42.0.1", range_start: "10.42.0.2", range_end: "10.42.0.127" }),
    "Automatic: 10.42.0.2-10.42.0.127. Static IPs: 10.42.0.128-10.42.0.254.",
  );
  // A LAN pool in the middle: the router (gateway) is left out of the static blocks.
  assert.equal(
    describeAddressing({ subnet: "192.168.1.0/24", gateway: "192.168.1.1", range_start: "192.168.1.200", range_end: "192.168.1.220" }),
    "Automatic: 192.168.1.200-192.168.1.220. Static IPs: 192.168.1.2-192.168.1.199, 192.168.1.221-192.168.1.254.",
  );
  assert.equal(describeAddressing({ subnet: "bad" }), "");
});

test("LAN settings are suggested from the parent interface address", () => {
  assert.deepEqual(suggestLanSettings("192.168.1.20/24"), {
    subnet: "192.168.1.0/24", gateway: "192.168.1.1", range_start: "192.168.1.200", range_end: "192.168.1.220",
  });
  assert.equal(suggestLanSettings("10.0.0.5/30"), null);
});

test("networks are described in one line", () => {
  assert.equal(describeNetwork({ name: "default", driver: "nat", subnet: "10.42.0.0/24" }), "default - NAT 10.42.0.0/24");
  assert.equal(
    describeNetwork({ name: "office", driver: "ipvlan", subnet: "192.168.1.0/24", parent: "eth0", vlan: 20 }),
    "office - LAN ipvlan on eth0 VLAN 20, 192.168.1.0/24",
  );
});

test("an operation in progress is shown before the container state", () => {
  assert.deepEqual(describeState({ status: "running", operation: "stopping" }), { label: "Shutting down…", style: "busy" });
  assert.deepEqual(describeState({ status: "running", operation: "unknown-op" }), { label: "unknown-op…", style: "busy" });
});

test("toolbar actions match the container state", () => {
  const all = (value) => ({ start: value, stop: value, kill: value, restart: value, edit: value, delete: value, logs: value });
  assert.deepEqual(availableActions(undefined), all(false));
  assert.deepEqual(availableActions({ status: "running", desired: "running" }),
    { start: false, stop: true, kill: true, restart: true, edit: true, delete: false, logs: true });
  assert.deepEqual(availableActions({ status: "stopped", desired: "stopped" }),
    { start: true, stop: false, kill: false, restart: true, edit: true, delete: true, logs: true });
  // Waiting for an automatic restart: it can be shut down, not started or deleted.
  assert.deepEqual(availableActions({ status: "stopped", desired: "running" }),
    { start: false, stop: true, kill: false, restart: true, edit: true, delete: false, logs: true });
  // A slow graceful shutdown: only Power off (to speed it up) and Logs.
  assert.deepEqual(availableActions({ status: "running", operation: "stopping" }),
    { start: false, stop: false, kill: true, restart: false, edit: false, delete: false, logs: true });
  assert.deepEqual(availableActions({ status: "running", operation: "killing" }),
    { start: false, stop: false, kill: false, restart: false, edit: false, delete: false, logs: true });
});

test("command, environment, network and storage mapping changes need a restart", () => {
  const before = { args: ["sh"], env: { A: "1", B: "2" }, network: "default", static_ip: "", ports: [], memory_mib: 128, restart: "no" };
  assert.deepEqual(changesNeedingRestart(before, { ...before, memory_mib: 512, restart: "always" }), []);
  assert.deepEqual(changesNeedingRestart(before, { ...before, env: { B: "2", A: "1" } }), [], "env order does not matter");
  assert.deepEqual(changesNeedingRestart({ ...before, args: null, env: null, static_ip: undefined }, { ...before, args: [], env: {}, static_ip: "" }), [], "missing equals empty");
  assert.deepEqual(changesNeedingRestart(before, {
    ...before, args: ["sh", "-c", "x"], env: { A: "1" }, network: "lan", static_ip: "10.0.0.9",
    ports: [{ host_port: 8080, container_port: 80, protocol: "tcp" }],
    mounts: [{ type: "volume", source: "database", target: "/var/lib/app", read_only: false }],
  }), ["command", "environment", "network", "static IP", "published ports", "storage mappings"]);
  const mount = { type: "volume", source: "database", target: "/var/lib/app", read_only: false, selinux: "private" };
  assert.deepEqual(changesNeedingRestart({ ...before, mounts: [mount] }, {
    ...before, mounts: [{ ...mount, selinux: "shared" }],
  }), ["storage mappings"]);
});

test("commands and environments are formatted for display", () => {
  assert.equal(formatCommand(undefined), "");
  assert.equal(formatCommand(["sh", "-c", "echo hi", ""]), 'sh -c "echo hi" ""');
  assert.equal(formatEnv({ B: "2", A: "x=y" }), "A=x=y\nB=2");
  assert.equal(formatEnv(null), "");
});

test("addresses after # select a page", () => {
  assert.deepEqual(parseRoute(""), { section: "overview", page: "summary" });
  assert.deepEqual(parseRoute("#/nonsense"), { section: "overview", page: "summary" });
  assert.deepEqual(parseRoute("#/containers"), { section: "containers", page: "list" });
  assert.deepEqual(parseRoute("#/volumes"), { section: "volumes", page: "list" });
  assert.deepEqual(parseRoute("#/sessions"), { section: "sessions", page: "list" });
  assert.deepEqual(parseRoute("#/containers/web-1"), { section: "containers", page: "detail", id: "web-1", tab: "summary" });
  assert.deepEqual(parseRoute("#/networks/lan%2Dx/containers"), { section: "networks", page: "detail", id: "lan-x", tab: "containers" });
  assert.deepEqual(parseRoute("#/containers/%E0"), { section: "containers", page: "list" }, "malformed escapes do not throw");
});
