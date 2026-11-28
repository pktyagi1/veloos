// forms.js - pure helpers that turn what the user typed into API values (and
// API values back into short text for the table).
//
// "Pure" means: no DOM, no network, the same input always gives the same
// output. That makes them easy to reuse in other forms (a future Compose
// editor, for example) and easy to unit test with Node (see forms.test.js).
//
// These checks only give quick, friendly feedback. The server validates every
// value again (internal/runtime/request.go), so they are not a security boundary.

// Same rule as envKeyPattern on the server: letters, digits and "_", not
// starting with a digit.
const ENV_KEY = /^[A-Za-z_][A-Za-z0-9_]*$/;

/** Managed volumes are writable by default; host folders are read-only. */
export function storageReadOnlyByDefault(type) {
  return type === "host_path";
}

/** Volume state is shared by the inventory and the container storage form. */
export function describeVolumeStatus(volume) {
  const status = volume?.status || "ready"; // older servers did not send status
  const labels = { ready: "Ready", "recovery-required": "Recovery required", "deletion-pending": "Deletion pending" };
  return Object.hasOwn(labels, status) ? labels[status] : `Unknown (${status})`;
}

// Ready volumes can be shared, but growth and deletion require no references
// from any container, including a stopped one.
export function availableVolumeActions(volume) {
  if (!volume) return { attach: false, grow: false, delete: false };
  const status = volume.status || "ready";
  const attached = Boolean(volume.attached_to?.length);
  return {
    attach: status === "ready",
    grow: !attached && (status === "ready" || status === "recovery-required"),
    delete: !attached && ["ready", "recovery-required", "deletion-pending"].includes(status),
  };
}

/**
 * Parses environment variables written one per line as KEY=value.
 * Blank lines and lines starting with "#" are ignored. Everything after the
 * first "=" is the value, so values may contain "=" themselves.
 *
 * @param {string} text
 * @returns {Object<string, string>}  e.g. { MODE: "debug" }
 * @throws {Error} with the line number when a line is not valid.
 *
 * @example
 *   parseEnv("MODE=debug\nURL=http://x/?a=b")  // { MODE: "debug", URL: "http://x/?a=b" }
 */
export function parseEnv(text) {
  const result = {};
  text.split("\n").forEach((rawLine, index) => {
    const line = rawLine.trim();
    if (line === "" || line.startsWith("#")) return;
    const separator = line.indexOf("=");
    const key = separator === -1 ? line : line.slice(0, separator);
    if (separator === -1 || !ENV_KEY.test(key)) {
      throw new Error(`Environment line ${index + 1}: use KEY=value (letters, digits and _ in the key).`);
    }
    if (Object.hasOwn(result, key)) {
      throw new Error(`Environment line ${index + 1}: ${key} is set twice.`);
    }
    result[key] = line.slice(separator + 1);
  });
  return result;
}

/**
 * Parses published ports, separated by commas, spaces or new lines. Each entry
 * uses the same short form as Docker:
 *
 *   8080:80                 host port 8080 -> container port 80 (TCP, all addresses)
 *   127.0.0.1:9000:9000     only reachable from this machine
 *   5353:53/udp             UDP instead of TCP
 *
 * @param {string} text
 * @returns {Array<{host_port: number, container_port: number, protocol: string, host_ip?: string}>}
 * @throws {Error} naming the entry that is not valid.
 */
export function parsePorts(text) {
  const entries = text.split(/[\s,]+/).filter((entry) => entry !== "");
  return entries.map((entry) => {
    // Split off an optional "/tcp" or "/udp" first.
    const [address, protocol = "tcp", extra] = entry.split("/");
    const parts = address.split(":");
    if (extra !== undefined || !["tcp", "udp"].includes(protocol) || parts.length < 2 || parts.length > 3) {
      throw new Error(`Port "${entry}": use HOST:CONTAINER, IP:HOST:CONTAINER, optionally with /udp.`);
    }
    // With three parts the first one is the host IP address.
    const hostIP = parts.length === 3 ? parts.shift() : "";
    const [hostPort, containerPort] = parts.map((part) => toPort(part, entry));
    const mapping = { host_port: hostPort, container_port: containerPort, protocol };
    if (hostIP !== "") mapping.host_ip = hostIP;
    return mapping;
  });
}

// toPort converts one port number written as text and checks its range.
function toPort(text, entry) {
  const value = Number(text);
  if (!/^\d+$/.test(text) || value < 1 || value > 65535) {
    throw new Error(`Port "${entry}": port numbers must be between 1 and 65535.`);
  }
  return value;
}

/**
 * Formats published ports for display: the reverse of parsePorts.
 *
 * @param {Array<{host_port: number, container_port: number, protocol: string, host_ip?: string}>} [ports]
 * @returns {string}  e.g. "8080:80, 127.0.0.1:5353:53/udp", or "-" when there are none.
 */
export function formatPorts(ports) {
  if (!ports || ports.length === 0) return "-";
  return ports.map((port) => {
    const host = port.host_ip ? `${port.host_ip}:${port.host_port}` : String(port.host_port);
    const protocol = port.protocol === "udp" ? "/udp" : "";
    return `${host}:${port.container_port}${protocol}`;
  }).join(", ");
}

/** Words shown while the server works on a container (see operations.go). */
const OPERATION_LABELS = {
  starting: "Starting…",
  stopping: "Shutting down…",
  killing: "Powering off…",
  restarting: "Restarting…",
  deleting: "Deleting…",
  reconfiguring: "Reconfiguring…",
};

/**
 * Describes a container's state in a few words, combining what containerd
 * reports (status) with what the user asked for (desired) and any operation
 * in progress (operation).
 *
 * @param {{status: string, desired?: string, exit_code?: number, operation?: string}} container
 * @returns {{label: string, style: string}}  style is a CSS badge class.
 *
 * @example
 *   describeState({ status: "running", operation: "stopping" }) // { label: "Shutting down…", style: "busy" }
 *   describeState({ status: "stopped", desired: "running" })  // { label: "restarting", style: "restarting" }
 *   describeState({ status: "stopped", exit_code: 3 })        // { label: "stopped (exit 3)", style: "stopped" }
 */
export function describeState(container) {
  // An operation in progress is the most useful thing to show.
  if (container.operation) {
    return { label: OPERATION_LABELS[container.operation] || `${container.operation}…`, style: "busy" };
  }
  const stoppedOrNew = container.status === "stopped" || container.status === "created";
  // The user wants it running but it is not: the supervisor will restart it.
  if (stoppedOrNew && container.desired === "running") {
    return { label: "restarting", style: "restarting" };
  }
  if (container.status === "stopped" && container.exit_code !== undefined) {
    return { label: `stopped (exit ${container.exit_code})`, style: "stopped" };
  }
  // "created" is containerd's word for "defined but no process": in VeloOS
  // that is simply a powered-off container, so show it the same way.
  if (container.status === "created") return { label: "stopped", style: "stopped" };
  return { label: container.status, style: container.status };
}

/**
 * Decides which toolbar actions make sense for a container right now. Every
 * screen (list toolbar, detail page) uses this one function, so the buttons
 * always agree with each other.
 *
 * @param {{status: string, desired?: string, operation?: string}|undefined} container
 *        undefined when nothing is selected.
 * @returns {{start: boolean, stop: boolean, kill: boolean, restart: boolean, edit: boolean, delete: boolean, logs: boolean}}
 */
export function availableActions(container) {
  const none = { start: false, stop: false, kill: false, restart: false, edit: false, delete: false, logs: false };
  if (!container) return none;
  const busy = Boolean(container.operation);
  const alive = container.status === "running" || container.status === "paused";
  const restarting = !alive && container.desired === "running";
  return {
    start: !busy && !alive && !restarting,
    stop: !busy && (alive || restarting),
    // "Power off" also works during a slow graceful shutdown: it speeds it up.
    kill: alive && (!busy || container.operation === "stopping"),
    restart: !busy,
    edit: !busy,
    delete: !busy && !alive && !restarting,
    logs: true,
  };
}

/**
 * Lists which edited settings can only take effect after a restart. The
 * server applies the others (restart policy, limits) to a running container
 * at once. Mirrors describeChanges in internal/runtime/container_ops.go.
 *
 * @param {object} before  Current values: {args, env, network, static_ip, ports, ...}.
 * @param {object} after   Values from the form, same shape.
 * @returns {string[]}  e.g. ["command", "network"]; empty if no restart is needed.
 */
export function changesNeedingRestart(before, after) {
  const same = (a, b) => JSON.stringify(a ?? null) === JSON.stringify(b ?? null);
  const sortedEnv = (env) => Object.entries(env || {}).sort(([a], [b]) => a.localeCompare(b));
  const changes = [];
  if (!same(before.args || [], after.args || [])) changes.push("command");
  if (!same(sortedEnv(before.env), sortedEnv(after.env))) changes.push("environment");
  if (before.network !== after.network) changes.push("network");
  if ((before.static_ip || "") !== (after.static_ip || "")) changes.push("static IP");
  if (formatPorts(before.ports) !== formatPorts(after.ports)) changes.push("published ports");
  if (!same(before.mounts || [], after.mounts || [])) changes.push("storage mappings");
  return changes;
}

/**
 * Formats a command line for display, quoting arguments that contain spaces.
 * @param {string[]} [args]
 * @returns {string}  e.g. 'sh -c "echo hi"'
 */
export function formatCommand(args) {
  if (!args || args.length === 0) return "";
  return args.map((arg) => (/[\s"]/.test(arg) || arg === "" ? JSON.stringify(arg) : arg)).join(" ");
}

/**
 * Formats environment variables for the KEY=value text box: the reverse of parseEnv.
 * @param {Object<string, string>} [env]
 * @returns {string}
 */
export function formatEnv(env) {
  return Object.entries(env || {})
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([key, value]) => `${key}=${value}`)
    .join("\n");
}

// ---- Networks ---------------------------------------------------------------
// IPv4 addresses are four numbers (0-255). For range arithmetic it is easier to
// treat them as one 32-bit number, e.g. 10.42.0.1 -> 170524673.

/**
 * Converts "10.42.0.1" to a number, or returns null if the text is not IPv4.
 * @param {string} text
 * @returns {number|null}
 */
export function ipToNumber(text) {
  const parts = String(text).trim().split(".");
  if (parts.length !== 4 || !parts.every((part) => /^\d{1,3}$/.test(part) && Number(part) <= 255)) return null;
  // ">>> 0" keeps the result an unsigned (non-negative) 32-bit number.
  return parts.reduce((value, part) => ((value << 8) | Number(part)) >>> 0, 0);
}

/**
 * Converts a number back to "a.b.c.d" text.
 * @param {number} value
 * @returns {string}
 */
export function numberToIp(value) {
  return [24, 16, 8, 0].map((shift) => (value >>> shift) & 255).join(".");
}

/**
 * Reads a CIDR such as "10.42.0.7/24" and returns its usable address range.
 * The first (network) and last (broadcast) addresses are not usable.
 *
 * @param {string} text
 * @returns {{subnet: string, prefix: number, first: number, last: number}|null}
 *          subnet is the canonical form ("10.42.0.0/24"); null if invalid.
 */
export function parseCidr(text) {
  const [address, prefixText, extra] = String(text).trim().split("/");
  const ip = ipToNumber(address);
  const prefix = Number(prefixText);
  if (ip === null || extra !== undefined || !/^\d{1,2}$/.test(prefixText ?? "") || prefix < 1 || prefix > 30) return null;
  const mask = (0xffffffff << (32 - prefix)) >>> 0;
  const network = (ip & mask) >>> 0;
  const broadcast = (network | (~mask >>> 0)) >>> 0;
  return { subnet: `${numberToIp(network)}/${prefix}`, prefix, first: network + 1, last: broadcast - 1 };
}

/**
 * Explains which addresses of a network are handed out automatically and which
 * are free for static IPs. Static IPs must be outside the pool (the server
 * enforces this), so they can never clash with an automatic address.
 *
 * @param {{subnet: string, gateway: string, range_start: string, range_end: string}} network
 * @returns {string}  e.g. "Automatic: 10.42.0.2-10.42.0.127. Static IPs: 10.42.0.128-10.42.0.254."
 */
export function describeAddressing(network) {
  const cidr = parseCidr(network.subnet);
  const start = ipToNumber(network.range_start);
  const end = ipToNumber(network.range_end);
  const gateway = ipToNumber(network.gateway);
  if (!cidr || start === null || end === null) return "";
  // Free blocks are the parts of the subnet before and after the pool,
  // without the gateway address.
  const blocks = [];
  const addBlock = (from, to) => {
    if (gateway !== null && gateway >= from && gateway <= to) {
      addBlock(from, gateway - 1);
      addBlock(gateway + 1, to);
      return;
    }
    if (from > to) return;
    blocks.push(from === to ? numberToIp(from) : `${numberToIp(from)}-${numberToIp(to)}`);
  };
  addBlock(cidr.first, start - 1);
  addBlock(end + 1, cidr.last);
  const statics = blocks.length ? blocks.join(", ") : "none (the pool covers the whole subnet)";
  return `Automatic: ${numberToIp(start)}-${numberToIp(end)}. Static IPs: ${statics}.`;
}

/**
 * Suggests LAN network settings from one of the host's own addresses, e.g.
 * "192.168.1.20/24" -> subnet 192.168.1.0/24, gateway 192.168.1.1 and a small
 * pool near the top (.200-.220), which home routers rarely hand out by DHCP.
 * The user must still confirm these match the real router.
 *
 * @param {string} hostAddress  CIDR of the parent interface.
 * @returns {{subnet: string, gateway: string, range_start: string, range_end: string}|null}
 */
export function suggestLanSettings(hostAddress) {
  const cidr = parseCidr(hostAddress);
  if (!cidr || cidr.last - cidr.first < 8) return null;
  // 200/256 of the way into the subnet: .200 in a /24, .51.0 in a /16.
  const total = cidr.last - cidr.first + 3; // including network and broadcast
  const start = cidr.first - 1 + Math.floor(total * (200 / 256));
  const end = Math.min(start + 20, cidr.last - 1);
  return {
    subnet: cidr.subnet,
    gateway: numberToIp(cidr.first),
    range_start: numberToIp(start),
    range_end: numberToIp(end),
  };
}

/**
 * Short description of a network for drop-down lists and tables.
 *
 * @param {{name: string, driver: string, subnet: string, parent?: string, vlan?: number}} network
 * @returns {string}  e.g. "backend - NAT 10.88.1.0/24" or "office - LAN ipvlan on eth0 VLAN 20, 192.168.1.0/24"
 */
export function describeNetwork(network) {
  if (network.driver === "nat") return `${network.name} - NAT ${network.subnet}`;
  const vlan = network.vlan ? ` VLAN ${network.vlan}` : "";
  return `${network.name} - LAN ${network.driver} on ${network.parent}${vlan}, ${network.subnet}`;
}

// ---- Navigation ----------------------------------------------------------------

/**
 * Turns the address after "#" into a page description.
 *
 * @param {string} hash  e.g. "#/containers/web/logs"
 * @returns {{section: string, page: string, id?: string, tab?: string}}
 *
 * @example
 *   parseRoute("#/containers")          // { section: "containers", page: "list" }
 *   parseRoute("#/containers/web/logs") // { section: "containers", page: "detail", id: "web", tab: "logs" }
 */
export function parseRoute(hash) {
  // A malformed address such as "#/containers/%E0" must not crash the console.
  const decode = (part) => { try { return decodeURIComponent(part || ""); } catch { return ""; } };
  const [section, id, tab] = String(hash).replace(/^#\/?/, "").split("/").map(decode);
  if ((section === "containers" || section === "networks") && id) return { section, page: "detail", id, tab: tab || "summary" };
  if (section === "containers" || section === "networks" || section === "volumes" || section === "sessions") return { section, page: "list" };
  return { section: "overview", page: "summary" };
}
