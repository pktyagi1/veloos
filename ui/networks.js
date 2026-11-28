// networks.js - the Networks pages of the console: virtual switches that
// connect containers.
//
// Two kinds of network exist (see internal/runtime/networks.go):
//   - NAT:  a private virtual switch (Linux bridge) inside this host. Containers
//           reach the internet through the host and can publish ports.
//   - LAN:  containers appear directly on a physical network next to the host,
//           with their own address from that network (macvlan or ipvlan),
//           optionally on a tagged VLAN.
//
// Pages (same "view" contract as containers.js: {element, update(state)}):
//   createNetworkList(ctx)              #/networks
//   createNetworkDetail(ctx, name, tab) #/networks/{name}/{tab}
//
// Editing rule (enforced by the server, mirrored here): a network can be
// edited while no RUNNING container is attached. Stopped containers may use
// it; the server checks their settings (e.g. a static IP) still fit.

import { element, button, icon, message, field, selectInput, setSelectOptions, showDialog, toolbar, dataTable, tabs, propertyList, pageHeader, statusBadge, confirmDialog, toast, spinner } from "./components.js";
import { describeAddressing, suggestLanSettings } from "./forms.js";
import { containerBadge } from "./containers.js";

/** Human readable names of the network types (the API value is the key). */
const DRIVERS = [
  ["nat", "NAT - private switch on this host (internet via host, published ports)"],
  ["ipvlan", "LAN ipvlan - on a physical network, shares the host's MAC (works on Wi-Fi)"],
  ["macvlan", "LAN macvlan - on a physical network, own MAC per container (wired only)"],
];

/** "NAT" or "LAN (ipvlan)". */
function typeLabel(network) {
  return network.driver === "nat" ? "NAT" : `LAN (${network.driver})`;
}

/** The bridge (NAT) or the physical NIC and VLAN (LAN). */
function uplinkLabel(network) {
  if (network.driver === "nat") return `${network.bridge} (bridge)`;
  return `${network.parent}${network.vlan ? `, VLAN ${network.vlan}` : ", untagged"}`;
}

/**
 * Why a network cannot be edited or deleted right now, or "" if it can.
 * Shown as a tooltip on the disabled buttons.
 */
export function networkLocks(network) {
  const edit = network.connected.length
    ? `Shut down the running containers first: ${network.connected.join(", ")}.`
    : "";
  let remove = "";
  if (network.name === "default") remove = "The default network cannot be deleted.";
  else if (network.containers.length) remove = `Delete the containers using it, or move them to another network first: ${network.containers.join(", ")}.`;
  return { edit, remove };
}

/**
 * Shared network actions (used by the list and the detail page).
 * @param {object} ctx  Console context from app.js.
 */
function createNetworkActions(ctx, { afterDelete = () => {} } = {}) {
  async function remove(network) {
    const ok = await confirmDialog({
      title: "Delete network",
      text: `Delete network ${network.name}? Its virtual switch is removed from the host.`,
      confirm: "Delete", danger: true,
    });
    if (!ok) return;
    try {
      await ctx.tasks.run("Delete network", network.name,
        () => ctx.api.request(`/api/v1/networks/${encodeURIComponent(network.name)}`, { method: "DELETE" }));
      toast(`Network ${network.name} deleted.`);
      afterDelete();
    } catch (error) {
      ctx.handleError(error);
    } finally {
      void ctx.refresh();
    }
  }

  /**
   * Toolbar buttons that act on current().
   * @param {() => object|undefined} current
   */
  function buttons(current) {
    const edit = button("Edit settings", () => { const n = current(); if (n) openNetworkDialog(ctx, n); }, { icon: "edit", kind: "ghost" });
    const del = button("Delete", () => { const n = current(); if (n) void remove(n); }, { icon: "trash", kind: "ghost" });
    function sync() {
      const network = current();
      const locks = network ? networkLocks(network) : { edit: "Select a network.", remove: "Select a network." };
      edit.disabled = Boolean(locks.edit);
      del.disabled = Boolean(locks.remove);
      edit.title = locks.edit;
      del.title = locks.remove;
    }
    sync();
    return { items: [edit, del], sync };
  }

  return { buttons };
}

/** A network name that opens its detail page. */
function networkLink(name) {
  return element("a", { href: `#/networks/${encodeURIComponent(name)}/summary`, className: "link strong" }, icon("network"), name);
}

/** "2 (1 running)" or "-". */
function usageLabel(network) {
  if (!network.containers.length) return "-";
  return `${network.containers.length} (${network.connected.length} running)`;
}

// ---- List page --------------------------------------------------------------------

/** The list of networks with a toolbar. */
export function createNetworkList(ctx) {
  const actions = createNetworkActions(ctx);
  const table = dataTable({
    key: (row) => row.name,
    empty: "No networks.",
    onSelect: () => controls.sync(),
    onOpen: (row) => ctx.navigate(`#/networks/${encodeURIComponent(row.name)}/summary`),
    columns: [
      { label: "Name", render: (row) => networkLink(row.name), sort: (row) => row.name },
      { label: "Type", render: typeLabel, sort: typeLabel },
      { label: "Subnet", render: (row) => row.subnet, sort: (row) => row.subnet, className: "mono" },
      { label: "Gateway", render: (row) => row.gateway, className: "mono" },
      { label: "Automatic pool", render: (row) => `${row.range_start} - ${row.range_end}`, className: "mono" },
      { label: "Uplink", render: uplinkLabel, sort: uplinkLabel },
      { label: "Containers", render: usageLabel, sort: (row) => row.containers.length },
    ],
  });
  const controls = actions.buttons(() => table.selected());
  const problem = element("div");

  const view = element("div", { className: "page" },
    pageHeader("Networks", "Virtual switches for containers. Containers on different networks cannot reach each other, whatever their type. A network can be edited while none of its containers is running."),
    toolbar([button("New network", () => openNetworkDialog(ctx, null), { kind: "primary", icon: "plus" }), "|", ...controls.items]),
    problem,
    table.element,
  );

  return {
    element: view,
    update(state) {
      problem.replaceChildren(state.errors.networks ? message(`Networks unavailable: ${state.errors.networks}`) : "");
      table.update(state.networks);
      controls.sync();
    },
  };
}

// ---- Detail page -------------------------------------------------------------------

/** One network with tabs: Summary and Containers. */
export function createNetworkDetail(ctx, name, tab = "summary") {
  let network;
  const actions = createNetworkActions(ctx, { afterDelete: () => ctx.navigate("#/networks") });
  const controls = actions.buttons(() => network);
  const meta = element("div", { className: "title-meta" });
  const summaryPanel = element("div", { className: "tab-content" });
  const containersPanel = element("div", { className: "tab-content" });
  const problem = element("div");

  const containerTable = dataTable({
    key: (row) => row.id,
    empty: "No container uses this network.",
    onOpen: (row) => ctx.navigate(`#/containers/${encodeURIComponent(row.id)}/networking`),
    columns: [
      { label: "Container", render: (row) => element("a", { className: "link strong", href: `#/containers/${encodeURIComponent(row.id)}/networking` }, icon("box"), row.id), sort: (row) => row.id },
      { label: "State", render: containerBadge },
      { label: "IP address", render: (row) => row.ip || "-", className: "mono", sort: (row) => row.ip || "" },
      { label: "Address mode", render: (row) => (row.static_ip ? `Static (${row.static_ip})` : "Automatic") },
    ],
  });
  containersPanel.append(containerTable.element);

  const tabStrip = tabs([
    { id: "summary", label: "Summary", panel: summaryPanel },
    { id: "containers", label: "Containers", panel: containersPanel },
  ], {
    selected: tab,
    onChange: (selected) => history.replaceState(null, "", `#/networks/${encodeURIComponent(name)}/${selected}`),
  });

  const view = element("div", { className: "page" },
    element("nav", { className: "breadcrumb" }, element("a", { href: "#/networks", className: "link" }, "Networks"), icon("chevron"), name),
    element("div", { className: "page-header" }, element("div", { className: "page-title" },
      element("div", { className: "title-icon" }, icon("network")),
      element("div", {}, element("h1", {}, name), meta))),
    toolbar(controls.items),
    problem,
    tabStrip.element,
  );

  function drawSummary() {
    const lan = network.driver !== "nat";
    const locks = networkLocks(network);
    summaryPanel.replaceChildren(element("div", { className: "grid-2" },
      element("section", { className: "card" }, element("h3", { className: "card-title" }, "Settings"), propertyList([
        ["Type", lan ? `LAN ${network.driver} - on a physical network` : "NAT - private switch on this host"],
        ["Subnet", element("code", {}, network.subnet)],
        ["Gateway", element("code", {}, network.gateway)],
        ["Automatic pool", element("code", {}, `${network.range_start} - ${network.range_end}`)],
        ["Addressing", describeAddressing(network)],
        [lan ? "Parent interface" : "Bridge", lan ? network.parent : network.bridge],
        lan ? ["VLAN", network.vlan ? `${network.vlan} (tagged)` : "Untagged"] : ["Published ports", "Supported"],
      ])),
      element("section", { className: "card" }, element("h3", { className: "card-title" }, "Usage"), propertyList([
        ["Containers", String(network.containers.length)],
        ["Running (attached)", String(network.connected.length)],
        ["Can be edited", locks.edit ? `No - ${locks.edit}` : "Yes"],
        ["Can be deleted", locks.remove ? `No - ${locks.remove}` : "Yes"],
      ])),
    ));
  }

  return {
    element: view,
    update(state) {
      network = state.networks.find((item) => item.name === name);
      controls.sync();
      if (!network) {
        problem.replaceChildren(state.errors.networks
          ? message(`Networks unavailable: ${state.errors.networks}`)
          : message(`Network ${name} does not exist (any more).`, "warning"));
        return;
      }
      problem.replaceChildren();
      meta.replaceChildren(statusBadge("ok", typeLabel(network)), element("span", { className: "muted" }, ` ${network.subnet} on ${uplinkLabel(network)}`));
      tabStrip.setBadge("containers", network.containers.length ? String(network.containers.length) : "");
      drawSummary();
      containerTable.update(state.containers.filter((item) => item.network === name));
    },
  };
}

// ---- Create / edit dialog -------------------------------------------------------

/**
 * Opens the create (network = null) or edit dialog.
 * @param {object} ctx
 * @param {object|null} network  The network to edit.
 */
export function openNetworkDialog(ctx, network) {
  const editing = network !== null;
  const value = network || { name: "", driver: "nat", subnet: "", gateway: "", range_start: "", range_end: "", parent: "", vlan: 0 };

  // --- Inputs. Empty optional fields let the server choose good defaults.
  const name = element("input", { required: true, pattern: "[a-z][a-z0-9\\-]{0,30}", maxlength: "31", placeholder: "backend", value: value.name, disabled: editing });
  const driver = selectInput(DRIVERS, value.driver);
  const subnet = element("input", { required: true, placeholder: "10.88.1.0/24", value: value.subnet });
  const gateway = element("input", { placeholder: "automatic (first address)", value: value.gateway });
  const rangeStart = element("input", { placeholder: "automatic", value: value.range_start });
  const rangeEnd = element("input", { placeholder: "automatic", value: value.range_end });
  const parent = selectInput([["", "Loading host interfaces..."]]);
  const vlan = element("input", { type: "number", min: "0", max: "4094", value: String(value.vlan || 0) });
  const hint = element("p", { className: "help" });
  const feedback = element("div", { "aria-live": "polite" });

  // LAN-only fields are grouped so they can be hidden for NAT networks.
  const lanFields = element("div", { className: "field-row" },
    field("Parent interface (uplink)", parent),
    field("VLAN ID (0 = untagged)", vlan),
  );

  let interfaces = []; // filled by loadInterfaces()

  /** Updates which fields are visible and the explanation below them. */
  function updateHints() {
    const lan = driver.value !== "nat";
    lanFields.hidden = !lan;
    gateway.placeholder = lan ? "your router, e.g. 192.168.1.1" : "automatic (first address)";
    const nic = interfaces.find((item) => item.name === parent.value);
    const notes = [];
    if (lan && nic?.wireless && driver.value === "macvlan") {
      notes.push("Wi-Fi access points usually drop frames from unknown MAC addresses: choose ipvlan for a wireless parent.");
    }
    if (lan) {
      notes.push("Pick a pool your router's DHCP server does not use, so addresses never clash. Containers on a LAN network cannot publish ports and the host itself cannot reach them directly (a Linux macvlan/ipvlan rule).");
    }
    const addressing = describeAddressing({
      subnet: subnet.value, gateway: gateway.value, range_start: rangeStart.value, range_end: rangeEnd.value,
    });
    if (addressing) notes.push(addressing);
    hint.textContent = notes.join(" ");
  }

  /** Fills empty address fields from the chosen parent's own address. */
  function suggestFromParent() {
    const nic = interfaces.find((item) => item.name === parent.value);
    const suggestion = nic?.addresses?.length ? suggestLanSettings(nic.addresses[0]) : null;
    if (!suggestion || subnet.value !== "") return;
    subnet.value = suggestion.subnet;
    gateway.value = suggestion.gateway;
    rangeStart.value = suggestion.range_start;
    rangeEnd.value = suggestion.range_end;
  }

  /** Loads the host's NICs for the parent drop-down. */
  async function loadInterfaces() {
    try {
      const data = await ctx.api.request("/api/v1/host/interfaces");
      interfaces = data.interfaces;
      const options = interfaces.map((item) => [item.name,
        `${item.name}${item.wireless ? " (Wi-Fi)" : ""}${item.up ? "" : " (down)"} ${item.addresses.join(", ")}`.trim()]);
      if (options.length === 0) options.push(["", "No physical interfaces found"]);
      setSelectOptions(parent, options, value.parent || options[0][0]);
    } catch (error) {
      setSelectOptions(parent, [["", "Interfaces unavailable"]]);
      if (!ctx.handleError(error, { quiet: true })) feedback.replaceChildren(message(error.message));
    }
    updateHints();
  }

  for (const input of [subnet, gateway, rangeStart, rangeEnd]) input.addEventListener("input", updateHints);
  driver.addEventListener("change", () => {
    if (driver.value !== "nat") suggestFromParent();
    updateHints();
  });
  parent.addEventListener("change", () => { suggestFromParent(); updateHints(); });

  /** Builds the JSON body for POST /api/v1/networks or PUT /networks/{name}. */
  function readNetwork() {
    const lan = driver.value !== "nat";
    return {
      name: name.value,
      driver: driver.value,
      subnet: subnet.value.trim(),
      gateway: gateway.value.trim(),
      range_start: rangeStart.value.trim(),
      range_end: rangeEnd.value.trim(),
      parent: lan ? parent.value : "",
      vlan: lan ? (vlan.valueAsNumber || 0) : 0,
    };
  }

  const busy = element("span", { className: "footer-status" });
  const save = element("button", { className: "button primary", type: "submit" }, editing ? "Save" : "Create");
  const cancel = button("Cancel", () => dialog.close());
  const notice = editing && network.containers.length
    ? message(`Used by stopped containers (${network.containers.join(", ")}). Their settings, such as static IPs, must still fit the new subnet.`, "info")
    : null;
  const form = element("form", { className: "settings-form single" },
    element("div", { className: "settings-panel" },
      notice,
      field("Name", name, editing ? "The name identifies the network and cannot be changed." : "Lower-case letters, digits and dashes."),
      field("Type", driver), lanFields,
      element("div", { className: "field-row" }, field("Subnet (CIDR)", subnet), field("Gateway", gateway)),
      element("div", { className: "field-row" },
        field("Automatic pool: first address", rangeStart),
        field("Automatic pool: last address", rangeEnd),
      ),
      hint, feedback,
    ),
    element("footer", { className: "dialog-footer" }, busy, cancel, save),
  );

  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (!editing && !name.checkValidity()) {
      feedback.replaceChildren(message("Name: use 1-31 lower-case letters, digits or dashes, starting with a letter."));
      return;
    }
    save.disabled = true;
    busy.replaceChildren(spinner(), " Saving...");
    feedback.replaceChildren();
    try {
      const body = readNetwork();
      const path = editing ? `/api/v1/networks/${encodeURIComponent(network.name)}` : "/api/v1/networks";
      await ctx.tasks.run(editing ? "Reconfigure network" : "Create network", body.name,
        () => ctx.api.request(path, { method: editing ? "PUT" : "POST", body }));
      dialog.close();
      toast(`Network ${body.name} ${editing ? "updated" : "created"}.`);
    } catch (error) {
      if (!ctx.handleError(error, { quiet: true })) feedback.replaceChildren(message(error.message));
    } finally {
      save.disabled = false;
      busy.replaceChildren();
      void ctx.refresh();
    }
  });

  const dialog = showDialog(editing ? `Edit network - ${network.name}` : "New network", form, { size: "medium" });
  updateHints();
  void loadInterfaces();
}
