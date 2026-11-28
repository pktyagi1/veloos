// container-form.js - the "New container" and "Edit settings" dialog.
//
// One dialog serves both purposes, so creating and editing can never drift
// apart. The settings are
// split into tabs on the left:
//
//   General      name, image and command
//   Networking   network, static IP and published ports
//   Resources    memory, CPU and process limits
//   Environment  environment variables
//   Storage      persistent volumes and host-folder mappings
//   Restart      restart policy
//
// When editing, some changes apply at once to a running container (limits,
// restart policy) and others need a restart (command, environment, network,
// ports). The dialog tells the user which, and offers "Save and restart".

import { element, button, message, field, selectInput, setSelectOptions, showDialog, tabs, listEditor, spinner, toast } from "./components.js";
import { availableVolumeActions, changesNeedingRestart, describeAddressing, describeNetwork, storageReadOnlyByDefault } from "./forms.js";

/**
 * The default command for new containers: prints a line every two seconds so
 * the Logs tab has something to show. "trap ... TERM" makes it exit as soon as
 * it is asked to stop; without it a shell running as process 1 ignores the
 * stop signal and "Shut down" has to wait for the 10 second timeout.
 */
const DEFAULT_COMMAND = ["sh", "-c", "trap 'exit 0' TERM; while true; do echo \"$(date) Hello from VeloOS\"; sleep 2 & wait $!; done"];

/** Restart policies: [API value, short name, explanation]. */
const RESTART_POLICIES = [
  ["no", "Never", "The container stays stopped when its process ends."],
  ["on-failure", "On failure", "Restart when the process exits with an error (non-zero exit code)."],
  ["always", "Always", "Restart whenever the process ends. A manual shut down lasts until velod restarts."],
  ["unless-stopped", "Unless stopped", "Like Always, but a manual shut down is permanent."],
];

/** Human name of a restart policy API value, e.g. "no" -> "Never". */
export function restartPolicyLabel(value) {
  return RESTART_POLICIES.find(([key]) => key === value)?.[1] || value || "Never";
}

/**
 * Opens the dialog.
 *
 * @param {object} ctx  The console context from app.js ({api, tasks, state, refresh, handleError, navigate}).
 * @param {object} [options]
 * @param {object} [options.container]  Details from GET /api/v1/containers/{id};
 *        omit to create a new container.
 * @param {string} [options.tab]  Tab to show first, e.g. "networking".
 */
export function openContainerDialog(ctx, { container, tab = "general" } = {}) {
  const editing = Boolean(container);
  const value = container || {
    id: "", image: "docker.io/library/busybox:1.37", args: DEFAULT_COMMAND, env: {},
    network: "default", static_ip: "", ports: [], mounts: [], restart: "no", memory_mib: 128, cpus: 0, pids_limit: 128,
  };
  const running = editing && (container.status === "running" || container.status === "paused");

  // ---- General -------------------------------------------------------------
  // The pattern attribute mirrors the server's name rule for instant feedback.
  const name = element("input", { required: true, pattern: "[a-z][a-z0-9\\-]{0,62}", maxlength: "63", placeholder: "web-01", value: value.id, disabled: editing });
  const image = element("input", { required: true, value: value.image, disabled: editing });
  const commandMode = selectInput([["default", "Use the image's default command"], ["custom", "Custom command"]],
    value.args?.length ? "custom" : "default");
  const command = element("textarea", { rows: "4", spellcheck: "false", className: "mono" });
  command.value = JSON.stringify(value.args?.length ? value.args : DEFAULT_COMMAND);
  const commandField = field("Command (JSON array of arguments)", command,
    'Each argument is a separate string, e.g. ["nginx", "-g", "daemon off;"]. The first one is the program.');
  const updateCommandMode = () => { commandField.hidden = commandMode.value !== "custom"; };
  commandMode.addEventListener("change", updateCommandMode);
  updateCommandMode();
  const powerOn = element("input", { type: "checkbox", checked: true });
  const general = panel("General",
    field("Name", name, editing ? "The name identifies the container and cannot be changed." : "Lower-case letters, digits and dashes; starts with a letter."),
    field("Image", image, editing ? "The image cannot be changed: create a new container for a different image." : "Pulled from the registry if it is not on this host yet."),
    field("Command", commandMode), commandField,
    editing ? null : element("label", { className: "checkbox" }, powerOn, "Power on after creation"),
  );

  // ---- Networking ------------------------------------------------------------
  const network = selectInput([[value.network, value.network]], value.network);
  const staticIP = element("input", { placeholder: "automatic (from the pool)", value: value.static_ip || "" });
  const networkHint = element("small", { className: "help" });
  const ports = listEditor({
    columns: [
      { label: "Host IP (optional)", create: (text) => element("input", { placeholder: "all addresses", value: text || "" }), read: (input) => input.value.trim() },
      { label: "Host port", width: "7rem", create: (port) => element("input", { type: "number", min: "1", max: "65535", value: port ? String(port) : "" }), read: (input) => input.value.trim() },
      { label: "Container port", width: "7rem", create: (port) => element("input", { type: "number", min: "1", max: "65535", value: port ? String(port) : "" }), read: (input) => input.value.trim() },
      { label: "Protocol", width: "6rem", create: (protocol) => selectInput([["tcp", "TCP"], ["udp", "UDP"]], protocol || "tcp"), read: (input) => input.value },
    ],
    rows: (value.ports || []).map((port) => [port.host_ip, port.host_port, port.container_port, port.protocol]),
    blank: ["", "", "", "tcp"],
    addLabel: "Add port",
    onChange: () => updateRestartNotice(),
  });
  const portsNote = element("small", { className: "help" });
  const networking = panel("Networking",
    field("Network", network, "Containers on different networks cannot reach each other."),
    field("Static IP address", staticIP, networkHint),
    element("h4", { className: "subheading" }, "Published ports"),
    element("p", { className: "muted" }, "Forward a port of this host to the container, e.g. host 8080 to container 80. NAT networks only."),
    ports.element, portsNote,
  );

  /** Re-reads the network list (it may change while the dialog is open). */
  function updateNetworks() {
    const networks = ctx.state.networks || [];
    setSelectOptions(network, [
      ...networks.map((item) => [item.name, describeNetwork(item)]),
      ["none", "none - fully isolated, no network"],
    ], value.network);
    updateNetworkInputs();
  }

  /** Enables only what makes sense for the chosen network. */
  function updateNetworkInputs() {
    const chosen = (ctx.state.networks || []).find((item) => item.name === network.value);
    staticIP.disabled = !chosen;
    networkHint.textContent = chosen ? `${describeAddressing(chosen)} Leave empty for an automatic address.` : "No network interface except loopback.";
    const nat = chosen?.driver === "nat";
    ports.setDisabled(!nat);
    portsNote.textContent = nat ? "" : "Published ports need a NAT network. On a LAN network the container has its own address on the physical network instead.";
    updateRestartNotice();
  }
  network.addEventListener("change", updateNetworkInputs);
  staticIP.addEventListener("input", () => updateRestartNotice());

  // ---- Resources --------------------------------------------------------------
  const memory = element("input", { type: "number", min: "16", max: "1048576", value: String(value.memory_mib) });
  const cpus = element("input", { type: "number", min: "0", max: "1024", step: "0.05", value: String(value.cpus) });
  const pids = element("input", { type: "number", min: "16", max: "65536", value: String(value.pids_limit) });
  const resources = panel("Resources",
    element("p", { className: "muted" }, running
      ? "Changes to the limits are applied to the running container at once, without a restart."
      : "Limits are enforced by the Linux kernel (cgroups)."),
    field("Memory limit (MiB)", memory, "The container is stopped by the kernel if it uses more (out of memory)."),
    field("CPU limit (cores)", cpus, "0 = no limit. 0.5 = half of one core, 2 = two cores."),
    field("Maximum processes", pids, "Protects the host from runaway programs (fork bombs)."),
  );

  // ---- Environment ------------------------------------------------------------
  const environment = listEditor({
    columns: [
      { label: "Name", create: (text) => element("input", { placeholder: "MODE", value: text || "", className: "mono", spellcheck: "false" }), read: (input) => input.value.trim() },
      { label: "Value", width: "2fr", create: (text) => element("input", { placeholder: "production", value: text || "", className: "mono", spellcheck: "false" }), read: (input) => input.value },
    ],
    rows: Object.entries(value.env || {}).sort(([a], [b]) => a.localeCompare(b)),
    blank: ["", ""],
    addLabel: "Add variable",
    onChange: () => updateRestartNotice(),
  });

  // ---- Storage --------------------------------------------------------------
  // A mapping attaches either a managed named volume or a chosen host folder
  // at one absolute path inside the container.
  const storageHelp = element("p", { className: "muted" });
  const mounts = listEditor({
    columns: [
      { label: "Source type", create: (type) => selectInput([["volume", "Managed volume"], ["host_path", "Host folder"]], type || "volume"), read: (input) => input.value },
      { label: "Volume name or absolute host folder", create: (source) => element("input", { placeholder: "database or /srv/app-data", value: source || "" }), read: (input) => input.value.trim() },
      { label: "Container path", create: (target) => element("input", { placeholder: "/var/lib/app", value: target || "" }), read: (input) => input.value.trim() },
      { label: "Read-only", width: "6rem", create: (value) => element("input", { type: "checkbox", checked: value === "true" }), read: (input) => String(input.checked) },
      { label: "SELinux mode", create: (mode) => selectInput([["", "Not selected"], ["private", "Private"], ["shared", "Shared"]], mode || ""), read: (input) => input.value },
    ],
    rows: (value.mounts || []).map((mount) => [mount.type, mount.source, mount.target, mount.read_only ? "true" : "false", mount.selinux || ""]),
    blank: ["volume", "", "", String(storageReadOnlyByDefault("volume")), "private"],
    addLabel: "Add storage mapping",
    onChange: () => updateRestartNotice(),
    onRowCreate: ([sourceType, , , readOnly]) => {
      sourceType.addEventListener("change", () => {
        readOnly.checked = storageReadOnlyByDefault(sourceType.value);
        updateRestartNotice();
      });
    },
  });
  const storagePanel = panel("Storage",
    storageHelp,
    mounts.element,
    message("Host-folder access can expose or modify host data. Managed volumes are size-limited and writable by default. Host folders are read-only by default and have no size limit.", "warning"),
    message("On enforcing SELinux hosts, select Private or Shared for every mapping before starting. Either choice recursively changes labels on the host source and persists after stop or deletion. Use Shared only when containers should access the same data.", "warning"),
  );
  const envPanel = panel("Environment variables",
    element("p", { className: "muted" }, "Added to the variables defined by the image. Values are visible to administrators of this console: do not store passwords here."),
    environment.element,
  );

  // ---- Restart policy -----------------------------------------------------------
  const restart = selectInput(RESTART_POLICIES.map(([key, label]) => [key, label]), value.restart);
  const restartHelp = element("small", { className: "help" });
  const updateRestartHelp = () => { restartHelp.textContent = RESTART_POLICIES.find(([key]) => key === restart.value)?.[2] || ""; };
  restart.addEventListener("change", updateRestartHelp);
  updateRestartHelp();
  const restartPanel = panel("Restart policy",
    field("When the container's process ends", restart, restartHelp),
    element("p", { className: "muted" }, "Takes effect at once, without restarting the container."),
  );

  // ---- Layout ---------------------------------------------------------------------
  const tabStrip = tabs([
    { id: "general", label: "General", panel: general },
    { id: "networking", label: "Networking", panel: networking },
    { id: "resources", label: "Resources", panel: resources },
    { id: "environment", label: "Environment", panel: envPanel },
    { id: "storage", label: "Storage", panel: storagePanel },
    { id: "restart", label: "Restart policy", panel: restartPanel },
  ], { selected: tab, vertical: true });

  const notice = element("div", { "aria-live": "polite" });
  const feedback = element("div", { "aria-live": "polite" });
  const busy = element("span", { className: "footer-status" });
  const save = element("button", { type: "submit", className: "button primary" }, editing ? "Save" : "Create");
  const cancel = button("Cancel", () => dialog.close());
  const form = element("form", { className: "settings-form", novalidate: true },
    tabStrip.element, notice, feedback,
    element("footer", { className: "dialog-footer" }, busy, cancel, save),
  );

  /**
   * Reads every tab into the JSON shape the API expects. Throws an Error
   * naming the tab with the problem, and switches to that tab.
   */
  function read() {
    const fail = (tabId, text) => {
      tabStrip.select(tabId);
      throw new Error(text);
    };
    let args = [];
    if (commandMode.value === "custom") {
      try {
        args = JSON.parse(command.value);
      } catch {
        fail("general", 'The command must be a JSON array, e.g. ["sh", "-c", "echo hello"].');
      }
      if (!Array.isArray(args) || args.length === 0 || !args.every((item) => typeof item === "string")) {
        fail("general", "The command must be a non-empty JSON array of strings.");
      }
    }
    if (!editing && !name.checkValidity()) fail("general", "Name: use 1-63 lower-case letters, digits or dashes, starting with a letter.");
    if (!editing && image.value.trim() === "") fail("general", "Image: enter an image reference such as docker.io/library/nginx:latest.");

    const env = {};
    for (const [key, text] of environment.read()) {
      if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(key)) fail("environment", `"${key}" is not a valid variable name (letters, digits and _; not starting with a digit).`);
      if (key in env) fail("environment", `Variable ${key} is listed twice.`);
      env[key] = text;
    }

    const storageMappings = [];
    for (const [type, source, target, readOnly, selinuxMode] of mounts.read()) {
      if (!source && !target) continue;
      if (!source) fail("storage", "Every storage mapping needs a volume name or host-folder path.");
      if (!target || !target.startsWith("/") || target === "/" || target.split("/").includes("..")) {
        fail("storage", "Container path must be an absolute path other than /, without '..'.");
      }
      if (type === "volume") {
        const volume = (ctx.state.volumes || []).find((item) => item.name === source);
        if (!volume) fail("storage", `Managed volume "${source}" does not exist. Create it from the Volumes page first.`);
        if (!availableVolumeActions(volume).attach) fail("storage", `Managed volume "${source}" is not ready. Resolve its status on the Volumes page first.`);
      }
      if (type === "host_path" && !source.startsWith("/")) {
        fail("storage", "Host-folder source must be an absolute path.");
      }
      storageMappings.push({ type, source, target, read_only: readOnly === "true", selinux: selinuxMode });
    }

    const chosen = (ctx.state.networks || []).find((item) => item.name === network.value);
    const portList = [];
    if (chosen?.driver === "nat") {
      for (const [hostIP, hostPort, containerPort, protocol] of ports.read()) {
        const host = Number(hostPort);
        const inside = Number(containerPort);
        if (!Number.isInteger(host) || host < 1 || host > 65535 || !Number.isInteger(inside) || inside < 1 || inside > 65535) {
          fail("networking", "Each published port needs a host port and a container port between 1 and 65535.");
        }
        portList.push({ host_ip: hostIP, host_port: host, container_port: inside, protocol });
      }
    }

    for (const [input, label] of [[memory, "Memory limit"], [cpus, "CPU limit"], [pids, "Maximum processes"]]) {
      if (!input.checkValidity() || input.value === "") fail("resources", `${label}: enter a number between ${input.min} and ${input.max}.`);
    }

    return {
      args,
      env,
      network: network.value,
      static_ip: staticIP.disabled ? "" : staticIP.value.trim(),
      ports: portList,
      mounts: storageMappings,
      restart: restart.value,
      memory_mib: memory.valueAsNumber,
      cpus: cpus.valueAsNumber,
      pids_limit: pids.valueAsNumber,
    };
  }

  /**
   * Lists the pending changes that need a restart, and updates the Save button.
   * Called on every edit, so it must not switch tabs: read() selects the tab
   * with an error, and we switch back to what the user is looking at.
   */
  function updateRestartNotice() {
    if (!editing) return;
    const visibleTab = tabStrip.current();
    let changes;
    try {
      changes = changesNeedingRestart(container, read());
    } catch {
      return; // the form is mid-edit and not valid yet: keep the last notice
    } finally {
      if (tabStrip.current() !== visibleTab) tabStrip.select(visibleTab);
    }
    if (running && changes.length) {
      notice.replaceChildren(message(`Changing the ${changes.join(", ")} requires a restart. Save will shut the container down and power it on again.`, "warning"));
      save.textContent = "Save and restart";
    } else {
      notice.replaceChildren();
      save.textContent = "Save";
    }
  }

  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    feedback.replaceChildren();
    let body;
    try {
      body = read();
    } catch (error) {
      feedback.replaceChildren(message(error.message));
      return;
    }
    save.disabled = true;
    busy.replaceChildren(spinner(), editing ? " Saving..." : " Pulling image and creating. This can take a few minutes...");
    try {
      if (editing) {
        const restartNeeded = running && changesNeedingRestart(container, body).length > 0;
        const result = await ctx.tasks.run("Reconfigure container", container.id,
          () => ctx.api.request(`/api/v1/containers/${encodeURIComponent(container.id)}`, { method: "PUT", body: { ...body, restart_if_needed: restartNeeded } }),
          describeUpdate);
        dialog.close();
        toast(`${container.id}: ${describeUpdate(result)}`);
      } else {
        const id = name.value;
        await ctx.tasks.run("Create container", id,
          () => ctx.api.request("/api/v1/containers", { method: "POST", body: { id, image: image.value.trim(), ...body } }));
        dialog.close();
        toast(`Container ${id} created.`);
        if (powerOn.checked) {
          void ctx.refresh();
          await ctx.tasks.run("Power on container", id, () => ctx.api.request(`/api/v1/containers/${encodeURIComponent(id)}/start`, { method: "POST" }));
        }
        ctx.navigate(`#/containers/${encodeURIComponent(id)}/summary`);
      }
    } catch (error) {
      if (!ctx.handleError(error, { quiet: true }) && dialog.open) feedback.replaceChildren(message(error.message));
    } finally {
      save.disabled = false;
      busy.replaceChildren();
      void ctx.refresh();
    }
  });

  const dialog = showDialog(editing ? `Edit settings - ${container.id}` : "New container", form, { size: "large" });
  updateNetworks();
  updateStorageHelp();
  updateRestartNotice();
  // Keep resource choices current while the dialog is open.
  const unsubscribe = ctx.subscribe(() => { updateNetworks(); updateStorageHelp(); });
  dialog.addEventListener("close", unsubscribe);
  (editing ? cancel : name).focus();

  function updateStorageHelp() {
    const volumes = ctx.state.volumes || [];
    const available = volumes.filter((volume) => availableVolumeActions(volume).attach)
      .map((volume) => `${volume.name} (${volume.size_mib} MiB)`);
    storageHelp.textContent = available.length
      ? `Available managed volumes: ${available.join(", ")}. Choose “Host folder” for an existing absolute folder on this host.`
      : volumes.length ? "No managed volumes are ready. Resolve their status on the Volumes page, or map an existing absolute host folder."
        : "No managed volumes exist yet. Create one from the Volumes page, or map an existing absolute host folder.";
  }
}

/** A tab panel with a heading. */
function panel(title, ...content) {
  return element("div", { className: "settings-panel" }, element("h3", {}, title), ...content);
}

/**
 * Turns the server's UpdateResult into a sentence.
 * @param {{changed: string[], applied_live: boolean, restarted: boolean}} result
 * @returns {string}
 */
export function describeUpdate(result) {
  if (!result?.changed?.length) return "No changes.";
  let text = `Changed ${result.changed.join(", ")}.`;
  if (result.restarted) text += " Restarted to apply.";
  else if (result.applied_live) text += " Applied to the running container.";
  return text;
}
