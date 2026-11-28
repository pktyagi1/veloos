// containers.js - the Containers pages of the console.
//
//   createContainerList(ctx)       #/containers            inventory table + toolbar
//   createContainerDetail(ctx, id) #/containers/{id}/{tab} one container, with tabs
//
// Both pages use the same createContainerActions() helper, so "Power on",
// "Shut down", "Edit settings", ... behave identically wherever they are
// clicked, and the buttons are enabled by the same rule (availableActions).
//
// Every page created here follows the "view" contract used by app.js:
//   { element, update(state), dispose?() }
// update() is called with fresh data every few seconds. It only changes the
// parts of the page that show data, so selections, open tabs and scroll
// positions survive the refresh.

import { element, button, icon, message, statusBadge, toolbar, dataTable, tabs, propertyList, pageHeader, confirmDialog, toast, formatDate } from "./components.js";
import { availableActions, describeState, formatCommand, formatPorts, describeAddressing } from "./forms.js";
import { openContainerDialog, restartPolicyLabel } from "./container-form.js";
import { createTerminalPanel } from "./terminal.js";

/**
 * The container actions. The key matches availableActions() in forms.js.
 * operation is shown while the request runs; confirm (optional) builds the
 * question asked first; method + path form the API request.
 */
const ACTIONS = {
  start: { label: "Power on", icon: "play", task: "Power on container", operation: "starting", method: "POST", path: "/start" },
  stop: { label: "Shut down", icon: "stop", task: "Shut down container", operation: "stopping", method: "POST", path: "/stop",
    title: "Asks the main process to exit (SIGTERM), then forces it after 10 seconds." },
  kill: { label: "Power off", icon: "power", task: "Power off container", operation: "killing", method: "POST", path: "/kill",
    title: "Ends the container immediately (SIGKILL), like pulling the power cord.",
    confirm: (id) => ({ title: "Power off container", text: `Power off ${id} immediately? Its processes are killed without a chance to save data.`, confirm: "Power off", danger: true }) },
  restart: { label: "Restart", icon: "restart", task: "Restart container", operation: "restarting", method: "POST", path: "/restart" },
  delete: { label: "Delete", icon: "trash", task: "Delete container", operation: "deleting", method: "DELETE", path: "",
    confirm: (id) => ({ title: "Delete container", text: `Delete ${id}? Its writable filesystem and logs are removed. This cannot be undone.`, confirm: "Delete", danger: true }) },
};

/**
 * Shared container actions for every page.
 *
 * @param {object} ctx  Console context from app.js.
 * @param {{afterDelete?: () => void}} [options]
 * @returns {{perform: (container: object, action: string) => Promise<void>, edit: (id: string, tab?: string) => Promise<void>, buttons: (current: () => object|undefined) => {items: Array, sync: () => void}}}
 */
export function createContainerActions(ctx, { afterDelete = () => {} } = {}) {
  /**
   * Runs one action as a tracked task. While the request runs, the
   * container is marked busy at once (ctx.markBusy), so the buttons are
   * disabled before the server's next answer arrives: no double clicks.
   */
  async function perform(container, action) {
    const definition = ACTIONS[action];
    if (definition.confirm && !(await confirmDialog(definition.confirm(container.id)))) return;
    const done = ctx.markBusy(container.id, definition.operation);
    const url = `/api/v1/containers/${encodeURIComponent(container.id)}${definition.path}`;
    const request = ctx.tasks.run(definition.task, container.id, () => ctx.api.request(url, { method: definition.method }));
    // Ask the server for the new state shortly after starting, so every page
    // shows the server-side progress ("Shutting down...") while we wait.
    setTimeout(() => void ctx.refresh(), 300);
    try {
      await request;
      if (action === "delete") {
        toast(`Container ${container.id} deleted.`);
        afterDelete();
      }
    } catch (error) {
      ctx.handleError(error);
    } finally {
      done();
      void ctx.refresh();
    }
  }

  /** Loads the full configuration, then opens the Edit settings dialog. */
  async function edit(id, tab = "general") {
    try {
      const details = await ctx.api.request(`/api/v1/containers/${encodeURIComponent(id)}`);
      openContainerDialog(ctx, { container: details, tab });
    } catch (error) {
      ctx.handleError(error);
    }
  }

  /**
   * Builds the action buttons for a toolbar.
   * @param {() => object|undefined} current  Returns the container the buttons act on.
   * @returns {{items: Array<HTMLElement|"|">, sync: () => void}}  Call sync() after data changes.
   */
  function buttons(current) {
    const make = (key) => button(ACTIONS[key].label, () => { const c = current(); if (c) void perform(c, key); },
      { icon: ACTIONS[key].icon, kind: "ghost", title: ACTIONS[key].title });
    const controls = {
      start: make("start"), stop: make("stop"), kill: make("kill"), restart: make("restart"),
      edit: button("Edit settings", () => { const c = current(); if (c) void edit(c.id); }, { icon: "edit", kind: "ghost" }),
      delete: make("delete"),
    };
    function sync() {
      const allowed = availableActions(current());
      for (const [key, control] of Object.entries(controls)) control.disabled = !allowed[key];
    }
    sync();
    return {
      items: [controls.start, controls.stop, controls.kill, controls.restart, "|", controls.edit, "|", controls.delete],
      sync,
    };
  }

  return { perform, edit, buttons };
}

/** The state badge for a container (with a spinner while busy). */
export function containerBadge(container) {
  const state = describeState(container);
  return statusBadge(state.style, state.label);
}

/** A container name that opens its detail page. */
function containerLink(id) {
  return element("a", { href: `#/containers/${encodeURIComponent(id)}/summary`, className: "link strong" }, icon("box"), id);
}

/** "128 MiB", "0.5 cores", "no limit". */
function formatCpus(cpus) {
  return cpus ? `${cpus} core${cpus === 1 ? "" : "s"}` : "No limit";
}

/** Renders persistent-volume and host-folder mappings without treating paths as HTML. */
function storageDescription(mounts = []) {
  if (!mounts || !mounts.length) return element("p", { className: "muted" }, "No storage mappings.");
  return element("table", { className: "data-table" },
    element("thead", {}, element("tr", {},
      ["Type", "Source", "Container path", "Access", "SELinux"].map((label) => element("th", {}, label)))),
    element("tbody", {}, mounts.map((mount) => element("tr", {},
      element("td", {}, mount.type === "volume" ? "Managed volume" : "Host folder"),
      element("td", { className: "mono" }, mount.source),
      element("td", { className: "mono" }, mount.target),
      element("td", {}, mount.read_only ? "Read-only" : "Read/write"),
      element("td", {}, mount.selinux || "Not selected"),
    ))),
  );
}

// ---- List page --------------------------------------------------------------------

/**
 * The container inventory: toolbar, filter and a selectable table.
 * @param {object} ctx
 */
export function createContainerList(ctx) {
  const actions = createContainerActions(ctx);
  let filterText = "";

  const table = dataTable({
    key: (row) => row.id,
    empty: "No containers yet. Click \"New container\" to create one.",
    filter: (row) => !filterText || [row.id, row.image, row.ip, row.network, row.status].some((text) => String(text || "").toLowerCase().includes(filterText)),
    onSelect: () => controls.sync(),
    onOpen: (row) => ctx.navigate(`#/containers/${encodeURIComponent(row.id)}/summary`),
    columns: [
      { label: "Name", render: (row) => containerLink(row.id), sort: (row) => row.id },
      { label: "State", render: containerBadge, sort: (row) => describeState(row).label },
      { label: "IP address", render: (row) => row.ip || "-", sort: (row) => row.ip || "", className: "mono" },
      { label: "Network", render: (row) => row.network, sort: (row) => row.network },
      { label: "Image", render: (row) => row.image, sort: (row) => row.image, className: "muted" },
      { label: "Memory", render: (row) => `${row.memory_mib} MiB`, sort: (row) => row.memory_mib },
      { label: "CPU", render: (row) => formatCpus(row.cpus), sort: (row) => row.cpus },
      { label: "Restart policy", render: (row) => restartPolicyLabel(row.restart), sort: (row) => row.restart },
      { label: "Restarts", render: (row) => String(row.restarts), sort: (row) => row.restarts },
    ],
  });
  const controls = actions.buttons(() => table.selected());

  const filter = element("input", { type: "search", placeholder: "Filter", className: "filter", "aria-label": "Filter containers" });
  filter.addEventListener("input", () => {
    filterText = filter.value.trim().toLowerCase();
    table.refilter();
  });

  const problem = element("div");
  const view = element("div", { className: "page" },
    pageHeader("Containers", "Every container managed by VeloOS on this host. Double-click a row to open it."),
    toolbar([
      button("New container", () => openContainerDialog(ctx), { kind: "primary", icon: "plus" }), "|",
      ...controls.items,
    ], filter),
    problem,
    table.element,
  );

  return {
    element: view,
    update(state) {
      problem.replaceChildren(state.errors.containers ? message(`Container inventory unavailable: ${state.errors.containers}`) : "");
      table.update(state.containers);
      controls.sync();
    },
  };
}

// ---- Detail page -------------------------------------------------------------------

/**
 * One container with tabs: Summary, Networking, Resources, Environment,
 * Storage and Logs.
 *
 * @param {object} ctx
 * @param {string} id   Container name.
 * @param {string} [tab]  Tab to show first.
 */
export function createContainerDetail(ctx, id, tab = "summary") {
  const actions = createContainerActions(ctx, { afterDelete: () => ctx.navigate("#/containers") });
  let container; // latest summary from the list
  let details; // latest GET /api/v1/containers/{id}
  let detailsKey = ""; // summary at the time details were loaded (see update)
  let loading = false;

  const controls = actions.buttons(() => container);
  const badge = element("span");
  const title = element("div", { className: "page-title" },
    element("div", { className: "title-icon" }, icon("box")),
    element("div", {}, element("h1", {}, id), element("div", { className: "title-meta" }, badge)));

  const summaryPanel = element("div", { className: "tab-content" });
  const networkPanel = element("div", { className: "tab-content" });
  const resourcePanel = element("div", { className: "tab-content" });
  const envPanel = element("div", { className: "tab-content" });
  const storagePanel = element("div", { className: "tab-content" });
  const logs = createLogsPanel(ctx, id);
  const terminal = createTerminalPanel(ctx, id);

  const tabStrip = tabs([
    { id: "summary", label: "Summary", panel: summaryPanel },
    { id: "networking", label: "Networking", panel: networkPanel },
    { id: "resources", label: "Resources", panel: resourcePanel },
    { id: "environment", label: "Environment", panel: envPanel },
    { id: "storage", label: "Storage", panel: storagePanel },
    { id: "logs", label: "Logs", panel: logs.element },
    { id: "terminal", label: "Terminal", panel: terminal.element },
  ], {
    selected: tab,
    onChange: (selected) => {
      // Keep the address bar in step without triggering a new page.
      history.replaceState(null, "", `#/containers/${encodeURIComponent(id)}/${selected}`);
      logs.setActive(selected === "logs");
      terminal.setActive(selected === "terminal");
    },
  });

  const problem = element("div");
  const view = element("div", { className: "page" },
    element("nav", { className: "breadcrumb" }, element("a", { href: "#/containers", className: "link" }, "Containers"), icon("chevron"), id),
    element("div", { className: "page-header" }, title),
    toolbar(controls.items),
    problem,
    tabStrip.element,
  );

  /** An "Edit" button that opens the settings dialog on one tab. */
  const editButton = (dialogTab) => {
    const control = button("Edit", () => actions.edit(id, dialogTab), { icon: "edit", kind: "ghost" });
    control.disabled = !availableActions(container).edit;
    return control;
  };

  /** A card with a title row holding an Edit button. */
  const section = (heading, dialogTab, ...content) => element("section", { className: "card" },
    element("div", { className: "card-head" }, element("h3", { className: "card-title" }, heading), dialogTab ? editButton(dialogTab) : null),
    ...content);

  function network() {
    return ctx.state.networks.find((item) => item.name === container.network);
  }

  function drawSummary() {
    const d = details || {};
    const net = network();
    summaryPanel.replaceChildren(element("div", { className: "grid-2" },
      section("General", "general", propertyList([
        ["State", containerBadge(container)],
        ["Image", container.image],
        ["Command", element("code", {}, formatCommand(d.command) || "-")],
        ["Command source", d.args?.length ? "Custom" : "Image default"],
        ["Process ID", container.pid || "-"],
        ["Last exit code", container.exit_code ?? "-"],
        ["Created", formatDate(d.created_at)],
        ["Last modified", formatDate(d.updated_at)],
      ])),
      element("div", { className: "stack" },
        section("Networking", "networking", propertyList([
          ["Network", net ? `${net.name} (${net.driver === "nat" ? "NAT" : `LAN ${net.driver}`})` : container.network],
          ["IP address", container.ip ? element("code", {}, container.ip) : (container.status === "running" ? "-" : "Assigned when powered on")],
          ["Address mode", container.static_ip ? `Static (${container.static_ip})` : "Automatic"],
          ["Published ports", formatPorts(container.ports)],
          ["Hostname", d.hostname],
        ])),
        section("Resources", "resources", propertyList([
          ["Memory limit", `${container.memory_mib} MiB`],
          ["CPU limit", formatCpus(container.cpus)],
          ["Maximum processes", container.pids_limit],
        ])),
        section("Restart policy", "restart", propertyList([
          ["Policy", restartPolicyLabel(container.restart)],
          ["Desired state", container.desired],
          ["Automatic restarts", `${container.restarts} since velod started`],
        ])),
      ),
      section("Storage", "storage", storageDescription(container.mounts)),
    ));
  }

  function drawStorage() {
    storagePanel.replaceChildren(
      section("Storage mappings", "storage",
        element("p", { className: "muted" }, "Managed volumes persist after container deletion. Host-folder mappings access the host filesystem."),
        storageDescription(container.mounts),
      ),
    );
  }

  function drawNetworking() {
    const net = network();
    const portRows = (container.ports || []).map((port) => element("tr", {},
      element("td", { className: "mono" }, port.host_ip || "All addresses"),
      element("td", { className: "mono" }, String(port.host_port)),
      element("td", { className: "mono" }, String(port.container_port)),
      element("td", {}, port.protocol.toUpperCase())));
    networkPanel.replaceChildren(element("div", { className: "grid-2" },
      section("Network adapter", "networking", propertyList([
        ["Connected to", net ? element("a", { className: "link", href: `#/networks/${encodeURIComponent(net.name)}/summary` }, net.name) : container.network],
        ["Type", net ? (net.driver === "nat" ? "NAT (private switch on this host)" : `LAN ${net.driver}`) : "None (isolated)"],
        ["Status", container.ip ? "Connected" : "Disconnected (container not running)"],
        ["IP address", container.ip ? element("code", {}, container.ip) : "-"],
        ["Address mode", container.static_ip ? "Static" : "Automatic (from the pool)"],
        ["Configured static IP", container.static_ip],
      ])),
      net ? section("Network details", null, propertyList([
        ["Subnet", element("code", {}, net.subnet)],
        ["Gateway", element("code", {}, net.gateway)],
        ["Addressing", describeAddressing(net)],
        ["Uplink", net.driver === "nat" ? `${net.bridge} (bridge)` : `${net.parent}${net.vlan ? `, VLAN ${net.vlan}` : ", untagged"}`],
      ])) : null,
    ),
    section("Published ports", "networking",
      portRows.length
        ? element("table", { className: "data-table" },
          element("thead", {}, element("tr", {}, ["Host address", "Host port", "Container port", "Protocol"].map((label) => element("th", {}, label)))),
          element("tbody", {}, portRows))
        : element("p", { className: "muted" }, "No ports are published."),
    ));
  }

  function drawResources() {
    resourcePanel.replaceChildren(section("Resource limits", "resources",
      element("p", { className: "muted" }, "Enforced by the Linux kernel (cgroups). Changing them does not need a restart."),
      propertyList([
        ["Memory limit", `${container.memory_mib} MiB`],
        ["CPU limit", formatCpus(container.cpus)],
        ["Maximum processes", container.pids_limit],
      ])));
  }

  function drawEnvironment() {
    const env = Object.entries(details?.env || {}).sort(([a], [b]) => a.localeCompare(b));
    envPanel.replaceChildren(section("Environment variables", "environment",
      element("p", { className: "muted" }, "Variables added on top of the image's own. Changing them restarts a running container."),
      env.length
        ? element("table", { className: "data-table" },
          element("thead", {}, element("tr", {}, element("th", {}, "Name"), element("th", {}, "Value"))),
          element("tbody", {}, env.map(([key, value]) => element("tr", {}, element("td", { className: "mono strong" }, key), element("td", { className: "mono" }, value)))))
        : element("p", { className: "muted" }, details ? "No variables are set." : "Loading..."),
    ));
  }

  /** Loads the full configuration (command, environment, dates). */
  async function loadDetails() {
    if (loading) return;
    loading = true;
    try {
      details = await ctx.api.request(`/api/v1/containers/${encodeURIComponent(id)}`);
    } catch (error) {
      if (error.status !== 404) ctx.handleError(error, { quiet: true });
    } finally {
      loading = false;
    }
    if (container) draw();
  }

  function draw() {
    badge.replaceChildren(containerBadge(container));
    controls.sync();
    drawSummary();
    drawNetworking();
    drawResources();
    drawEnvironment();
    drawStorage();
  }

  logs.setActive(tabStrip.current() === "logs");
  terminal.setActive(tabStrip.current() === "terminal");
  return {
    element: view,
    update(state) {
      container = state.containers.find((item) => item.id === id);
      if (!container) {
        controls.sync();
        problem.replaceChildren(state.errors.containers
          ? message(`Container inventory unavailable: ${state.errors.containers}`)
          : message(`Container ${id} does not exist (any more).`, "warning"));
        return;
      }
      problem.replaceChildren();
      // Reload the full details whenever the summary changed (e.g. after
      // Edit settings or a restart); otherwise reuse them.
      const key = JSON.stringify(container);
      if (key !== detailsKey) {
        detailsKey = key;
        void loadDetails();
      }
      draw();
    },
    dispose() {
      logs.setActive(false);
      terminal.dispose();
    },
  };
}

/** How often the Logs tab reloads while "Follow" is on, in milliseconds. */
const LOG_FOLLOW_MS = 2000;

/**
 * The Logs tab: output of the container's main process, refreshed every two
 * seconds while visible and "Follow" is on.
 *
 * @returns {{element: HTMLElement, setActive: (active: boolean) => void}}
 */
function createLogsPanel(ctx, id) {
  let timer;
  const output = element("pre", { className: "logs", tabindex: "0" }, "Loading...");
  const follow = element("input", { type: "checkbox", checked: true });
  const wrap = element("input", { type: "checkbox" });
  wrap.addEventListener("change", () => output.classList.toggle("wrap", wrap.checked));
  const status = element("small", { className: "muted" });

  async function load() {
    try {
      const data = await ctx.api.request(`/api/v1/containers/${encodeURIComponent(id)}/logs`);
      // Text, not HTML: log lines are untrusted (see components.js).
      const atBottom = output.scrollTop + output.clientHeight >= output.scrollHeight - 30;
      output.textContent = data.logs || "(no output yet)";
      if (follow.checked && atBottom) output.scrollTop = output.scrollHeight;
      status.textContent = `Updated ${new Date().toLocaleTimeString()}`;
    } catch (error) {
      if (!ctx.handleError(error, { quiet: true })) status.textContent = `Could not load logs: ${error.message}`;
    }
  }

  function setActive(active) {
    clearInterval(timer);
    timer = undefined;
    if (!active) return;
    void load().then(() => { output.scrollTop = output.scrollHeight; });
    timer = setInterval(() => { if (follow.checked) void load(); }, LOG_FOLLOW_MS);
  }

  const panel = element("div", { className: "tab-content" },
    toolbar([
      button("Refresh", () => void load(), { icon: "refresh", kind: "ghost" }),
      element("label", { className: "checkbox" }, follow, "Follow"),
      element("label", { className: "checkbox" }, wrap, "Wrap lines"),
    ], status),
    output);
  return { element: panel, setActive };
}
