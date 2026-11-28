// overview.js - the host "Summary" page:
// capacity, runtime status and an inventory count at a glance.

import { element, metricCard, message, propertyList, pageHeader, statusBadge, formatBytes, formatUptime } from "./components.js";
import { describeState } from "./forms.js";

/**
 * Builds the Summary page (view contract: {element, update(state)}).
 * @param {object} ctx  Console context from app.js.
 */
export function createOverview(ctx) {
  const metrics = element("div", { className: "metrics" }, message("Loading host metrics...", "info"));
  const runtime = element("section", { className: "card" });
  const inventory = element("section", { className: "card" });
  const view = element("div", { className: "page" },
    pageHeader("Host summary", "Capacity and health of this VeloOS host."),
    metrics,
    element("div", { className: "grid-2" }, runtime, inventory),
  );

  return {
    element: view,
    update(state) {
      const host = state.host;
      if (host) {
        const used = host.memory_total_bytes - host.memory_available_bytes;
        metrics.replaceChildren(
          metricCard("Memory", formatBytes(used), `used of ${formatBytes(host.memory_total_bytes)}`, used / host.memory_total_bytes),
          metricCard("System load", host.load_average.map((load) => load.toFixed(2)).join("  "), "1 / 5 / 15 minute averages (runnable processes, not CPU %)"),
          metricCard("Uptime", formatUptime(host.uptime_seconds), "Time since the host booted"),
          metricCard("Containers", `${state.containers.filter((item) => item.status === "running").length} / ${state.containers.length}`, "running / total"),
        );
      } else if (state.errors.host) {
        metrics.replaceChildren(message(`Host metrics unavailable: ${state.errors.host}`));
      }

      runtime.replaceChildren(
        element("h3", { className: "card-title" }, "Host"),
        propertyList([
          ["Hostname", host?.hostname],
          ["Container runtime", state.runtime
            ? statusBadge("ok", `containerd ${state.runtime.version}`)
            : statusBadge("failed", state.errors.runtime ? `Unavailable: ${state.errors.runtime}` : "Checking...")],
          ["Namespace", state.runtime?.namespace],
          ["VeloOS version", state.runtime?.velod_version],
          ["Signed in as", `${ctx.session.username} (${ctx.session.role})`],
          ["Mode", "Single host"],
        ]),
        element("p", { className: "muted" }, "Only containers created by VeloOS are managed. Workloads in other containerd namespaces are untouched."),
      );

      // Count containers per state, e.g. {running: 2, stopped: 1}.
      const counts = {};
      for (const container of state.containers) {
        const style = describeState(container).style;
        counts[style] = (counts[style] || 0) + 1;
      }
      const lan = state.networks.filter((item) => item.driver !== "nat").length;
      inventory.replaceChildren(
        element("h3", { className: "card-title" }, "Inventory"),
        propertyList([
          ["Containers", element("a", { className: "link", href: "#/containers" }, String(state.containers.length))],
          ["By state", Object.keys(counts).length
            ? element("span", { className: "badges" }, Object.entries(counts).map(([style, count]) => statusBadge(style, `${count} ${style}`)))
            : "-"],
          ["Networks", element("a", { className: "link", href: "#/networks" }, `${state.networks.length} (${state.networks.length - lan} NAT, ${lan} LAN)`)],
          ["Volumes", element("a", { className: "link", href: "#/volumes" }, state.errors.volumes ? "Unavailable" : String(state.volumes.length))],
          ["Stacks (compose)", "Not available yet"],
        ]),
      );
    },
  };
}
