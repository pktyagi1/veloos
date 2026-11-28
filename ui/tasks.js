// tasks.js - the "Recent Tasks" panel at the bottom of the console.
//
// Every action a user starts (power on, shut down, edit settings, ...) runs
// through run(). That gives one consistent behaviour everywhere:
//   - the task appears immediately with a spinner, so a slow action (a
//     graceful shutdown can take 10 seconds) never looks like "nothing happened";
//   - when it ends, the row shows "Completed" or the error message;
//   - the duration is recorded.
// Screens therefore never need their own "Saving..." / "Failed" messages.

import { element, icon, spinner, formatDate } from "./components.js";

/** How many finished tasks to keep in the list. */
const MAX_TASKS = 50;

/**
 * Creates the Recent Tasks panel.
 *
 * @param {object} options
 * @param {string} options.initiator  Name of the signed-in user, shown per task.
 * @returns {{element: HTMLElement, run: <T>(name: string, target: string, work: () => Promise<T>) => Promise<T>, running: () => number}}
 */
export function createTaskPanel({ initiator }) {
  /** @type {Array<{id: number, name: string, target: string, status: "running"|"completed"|"failed", detail: string, started: Date, ended?: Date}>} */
  const tasks = [];
  let nextId = 1;
  let open = true;

  const body = element("tbody");
  const counter = element("span", { className: "tasks-counter" });
  const toggle = element("button", { type: "button", className: "tasks-toggle", "aria-expanded": "true" },
    icon("chevron"), element("span", {}, "Recent Tasks"), counter);
  const table = element("div", { className: "tasks-body" },
    element("table", { className: "data-table compact" },
      element("thead", {}, element("tr", {},
        ["Task", "Target", "Status", "Details", "Initiator", "Start time", "Duration"].map((label) => element("th", { scope: "col" }, label)))),
      body));
  const panel = element("section", { className: "tasks-panel", "aria-label": "Recent tasks" }, toggle, table);

  toggle.addEventListener("click", () => {
    open = !open;
    panel.classList.toggle("collapsed", !open);
    toggle.setAttribute("aria-expanded", String(open));
  });

  /** Redraws the rows; called whenever a task starts or ends. */
  function draw() {
    const active = tasks.filter((task) => task.status === "running").length;
    counter.textContent = active ? `${active} running` : "";
    if (tasks.length === 0) {
      body.replaceChildren(element("tr", {}, element("td", { colspan: "7", className: "empty" }, "No tasks yet. Actions you start appear here.")));
      return;
    }
    body.replaceChildren(...tasks.map((task) => element("tr", {},
      element("td", {}, task.name),
      element("td", { className: "strong" }, task.target),
      element("td", {}, statusCell(task.status)),
      element("td", { className: task.status === "failed" ? "error-text" : "muted" }, task.detail),
      element("td", { className: "muted" }, initiator),
      element("td", { className: "muted" }, formatDate(task.started)),
      element("td", { className: "muted" }, task.ended ? formatDuration(task.ended - task.started) : "-"),
    )));
  }

  /**
   * Runs one action as a tracked task.
   *
   * @template T
   * @param {string} name    What is done, e.g. "Shut down container".
   * @param {string} target  What it is done to, e.g. "web".
   * @param {() => Promise<T>} work  The actual request(s).
   * @param {(result: T) => string} [describe]  Optional text for the Details column on success.
   * @returns {Promise<T>}  The result of work(). Errors are recorded AND re-thrown,
   *          so the caller can still react (e.g. keep a dialog open).
   */
  async function run(name, target, work, describe = () => "") {
    const task = { id: nextId++, name, target, status: "running", detail: "", started: new Date() };
    tasks.unshift(task); // newest first
    tasks.splice(MAX_TASKS); // drop the oldest
    draw();
    try {
      const result = await work();
      task.status = "completed";
      task.detail = describe(result) || "";
      return result;
    } catch (error) {
      task.status = "failed";
      task.detail = error.message;
      throw error;
    } finally {
      task.ended = new Date();
      draw();
    }
  }

  draw();
  return { element: panel, run, running: () => tasks.filter((task) => task.status === "running").length };
}

/** The Status cell: spinner, tick or warning sign plus a word. */
function statusCell(status) {
  if (status === "running") return element("span", { className: "task-status running" }, spinner(), "In progress");
  if (status === "completed") return element("span", { className: "task-status completed" }, icon("check"), "Completed");
  return element("span", { className: "task-status failed" }, icon("error"), "Failed");
}

/**
 * Formats milliseconds as "850 ms", "4.2 s" or "2 min 5 s".
 * @param {number} milliseconds
 * @returns {string}
 */
export function formatDuration(milliseconds) {
  if (milliseconds < 1000) return `${Math.max(0, Math.round(milliseconds))} ms`;
  const seconds = milliseconds / 1000;
  if (seconds < 60) return `${seconds.toFixed(1)} s`;
  return `${Math.floor(seconds / 60)} min ${Math.round(seconds % 60)} s`;
}
