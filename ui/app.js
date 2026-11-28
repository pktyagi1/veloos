// app.js - the main program of the web console.
//
// Layout once signed in:
//
//   +--------------------------------------------------------------+
//   | header: VeloOS | host name                 refresh | user     |
//   +-----------+--------------------------------------------------+
//   | sidebar   | page (Summary, Containers, Networks, ...)        |
//   | navigation|                                                  |
//   +-----------+--------------------------------------------------+
//   | Recent Tasks                                                  |
//   +--------------------------------------------------------------+
//
// How the pieces fit together:
//   - The ROUTER reads the address after "#" (e.g. #/containers/web/logs)
//     and shows the matching page. Links and the browser's Back button
//     work because every page has its own address.
//   - The STORE (state + refresh()) loads data from the server every few
//     seconds, and every second while an action is running. Pages never
//     fetch the lists themselves: they receive the data in update(state).
//   - The CONTEXT object (ctx) is handed to every page. It is the only way
//     pages reach shared things (API, tasks, navigation), which keeps each
//     page module independent and reusable.

import { ApiClient, ApiError } from "./api.js";
import { element, button, icon, message, field, toast } from "./components.js";
import { createTaskPanel } from "./tasks.js";
import { createOverview } from "./overview.js";
import { createContainerList, createContainerDetail } from "./containers.js";
import { createNetworkList, createNetworkDetail } from "./networks.js";
import { createVolumeList } from "./storage.js";
import { createSessionsPage } from "./sessions.js";
import { parseRoute } from "./forms.js";

/** Normal refresh interval, and the faster one while something is in progress. */
const REFRESH_IDLE_MS = 5000;
const REFRESH_BUSY_MS = 1000;

const api = new ApiClient(); // shared by every page
const root = document.querySelector("#app"); // the <div id="app"> in index.html

/**
 * Stops the current console (timers, listeners) when signing out. Set by
 * showConsole(); a no-op while the login page is shown.
 */
let stopConsole = () => {};

/**
 * True when an error means "not signed in any more" (HTTP 401).
 * @param {unknown} error
 */
function isSessionExpired(error) {
  return error instanceof ApiError && error.status === 401;
}

// ---- Login -------------------------------------------------------------------------

/**
 * Shows the sign-in screen.
 * @param {string} [errorText] Optional message shown above the form.
 */
function showLogin(errorText = "") {
  stopConsole();
  stopConsole = () => {};
  api.csrfToken = ""; // forget the old session's token

  // autocomplete hints help password managers.
  const username = element("input", { name: "username", autocomplete: "username", required: true });
  const password = element("input", { name: "password", type: "password", autocomplete: "current-password", required: true });
  const feedback = element("div", { "aria-live": "polite" }, errorText ? message(errorText) : null);
  const submit = element("button", { className: "button primary wide", type: "submit" }, "Sign in");
  const form = element("form", { className: "login-form" },
    field("Username", username), field("Password", password), feedback, submit);

  form.addEventListener("submit", async (event) => {
    event.preventDefault(); // stop the browser's default full-page form submission
    submit.disabled = true; // prevent double clicks while waiting
    feedback.replaceChildren();
    try {
      const session = await api.request("/api/v1/auth/login", {
        method: "POST", body: { username: username.value, password: password.value },
      });
      password.value = ""; // do not keep the password in the page longer than needed
      api.csrfToken = session.csrf_token;
      showConsole(session);
    } catch (error) {
      feedback.replaceChildren(message(error.message));
    } finally {
      submit.disabled = false;
    }
  });

  root.replaceChildren(element("main", { className: "login" },
    element("section", { className: "login-card" },
      element("div", { className: "login-brand" }, icon("stack"), element("span", {}, "VeloOS")),
      element("h1", {}, "Container Console"),
      element("p", { className: "muted" }, "Sign in with the administrator created by velod init."),
      form,
      element("p", { className: "footnote" }, "Single-host edition. Use HTTPS for access from other machines."),
    ),
  ));
  username.focus();
}

// ---- Router ------------------------------------------------------------------------

/** Builds the page for a route. Every page has {element, update(state), dispose?()}. */
function createPage(ctx, route) {
  if (route.section === "sessions") return createSessionsPage(ctx);
  if (route.section === "containers") return route.page === "detail" ? createContainerDetail(ctx, route.id, route.tab) : createContainerList(ctx);
  if (route.section === "networks") return route.page === "detail" ? createNetworkDetail(ctx, route.id, route.tab) : createNetworkList(ctx);
  if (route.section === "volumes") return createVolumeList(ctx);
  return createOverview(ctx);
}

// ---- Console -------------------------------------------------------------------------

/**
 * Shows the main console and starts the store and router.
 * @param {{username: string, role: string}} session  Returned by the login API.
 */
function showConsole(session) {
  stopConsole();
  let stopped = false; // set on sign-out: late responses are then ignored

  /** All data the pages show. Replaced piece by piece by refresh(). */
  const state = { host: null, runtime: null, containers: [], networks: [], volumes: [], errors: {}, loaded: false };
  /** Containers with an action started in this browser: id -> {operation, token}. */
  const busy = new Map();
  /** Functions called after every data change (e.g. open dialogs). */
  const listeners = new Set();
  let rawContainers = [];
  let page; // the page currently shown
  let timer;
  let refreshing = null; // the running refresh, so calls can share it
  let refreshAgain = false;

  const tasks = createTaskPanel({ initiator: session.username });

  /** The context handed to every page (see the comment at the top). */
  const ctx = {
    api,
    tasks,
    session,
    state,
    refresh,
    navigate: (hash) => { if (location.hash !== hash) location.hash = hash; else showPage(); },
    /**
     * Reports an error. A 401 (session expired) returns to the login page.
     * Other errors appear as a toast unless quiet is set (the caller shows
     * them itself, e.g. inside a dialog).
     * @returns {boolean} true if the error was handled completely (401).
     */
    handleError(error, { quiet = false } = {}) {
      if (isSessionExpired(error)) {
        showLogin("Your session has expired. Please sign in again.");
        return true;
      }
      if (!quiet) toast(error.message, "error");
      return false;
    },
    /**
     * Marks a container as busy at once, before the server confirms. Returns
     * a function to call when the action ends. Tokens make sure a finished
     * Shut down does not clear the mark of a later Power off.
     */
    markBusy(id, operation) {
      const token = Symbol(operation);
      busy.set(id, { operation, token });
      render();
      return () => {
        if (busy.get(id)?.token === token) busy.delete(id);
        render();
      };
    },
    /** Calls listener after every data change; returns a function that stops it. */
    subscribe(listener) {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
  };

  /**
   * Loads everything from the server. The four requests run in parallel and
   * each part of the page is updated on its own: if containerd is down, host
   * metrics still show. Calls while a refresh runs share it, plus one more
   * round afterwards so the newest state is always fetched.
   */
  function refresh() {
    if (refreshing) {
      refreshAgain = true;
      return refreshing;
    }
    refreshing = (async () => {
      do {
        refreshAgain = false;
        const results = await Promise.allSettled([
          api.request("/api/v1/host/vitals"),
          api.request("/api/v1/runtime"),
          api.request("/api/v1/containers"),
          api.request("/api/v1/networks"),
          api.request("/api/v1/volumes"),
        ]);
        if (stopped) return;
        if (results.some((result) => result.status === "rejected" && isSessionExpired(result.reason))) {
          showLogin("Your session has expired. Please sign in again.");
          return;
        }
        const [host, runtime, containers, networks, volumes] = results;
        const take = (result, name, pick) => {
          if (result.status === "fulfilled") {
            delete state.errors[name];
            return pick(result.value);
          }
          state.errors[name] = result.reason.message;
          return undefined;
        };
        state.host = take(host, "host", (value) => value) ?? state.host;
        state.runtime = take(runtime, "runtime", (value) => value) ?? null;
        rawContainers = take(containers, "containers", (value) => value.containers) ?? rawContainers;
        state.networks = take(networks, "networks", (value) => value.networks) ?? state.networks;
        state.volumes = take(volumes, "volumes", (value) => value.volumes) ?? state.volumes;
        state.loaded = true;
        lastUpdated.textContent = `Updated ${new Date().toLocaleTimeString()}`;
        render();
      } while (refreshAgain && !stopped);
    })().finally(() => { refreshing = null; });
    return refreshing;
  }

  /** Pushes the current state to the page, sidebar and listeners. */
  function render() {
    // A busy mark from this browser shows until the server reports its own
    // operation, so buttons are disabled from the very first click.
    state.containers = rawContainers.map((item) => (item.operation || !busy.has(item.id) ? item : { ...item, operation: busy.get(item.id).operation }));
    counts.containers.textContent = String(state.containers.length);
    counts.networks.textContent = String(state.networks.length);
    counts.volumes.textContent = String(state.volumes.length);
    if (state.loaded) page?.update(state);
    for (const listener of listeners) listener(state);
  }

  /** Reloads often while something is happening, otherwise every 5 seconds. */
  function schedule() {
    const active = busy.size > 0 || tasks.running() > 0 || state.containers.some((item) => item.operation);
    timer = setTimeout(async () => {
      await refresh();
      if (!stopped) schedule();
    }, active ? REFRESH_BUSY_MS : REFRESH_IDLE_MS);
  }

  // ---- Shell (header, sidebar, content) ----
  const counts = { containers: element("span", { className: "nav-count" }), networks: element("span", { className: "nav-count" }), volumes: element("span", { className: "nav-count" }) };
  const navLinks = {
    overview: navItem("#/overview", "host", "Summary"),
    containers: navItem("#/containers", "box", "Containers", counts.containers),
    networks: navItem("#/networks", "network", "Networks", counts.networks),
    volumes: navItem("#/volumes", "volume", "Volumes", counts.volumes),
    sessions: navItem("#/sessions", "user", "Sessions"),
  };
  const content = element("main", { className: "content", id: "content" });
  const lastUpdated = element("span", { className: "header-meta" }, "Loading...");

  const signOut = button("Sign out", async () => {
    try {
      await api.request("/api/v1/auth/logout", { method: "POST" });
    } catch (error) {
      if (!isSessionExpired(error)) { toast(error.message, "error"); return; }
    }
    showLogin();
  }, { kind: "header", icon: "user", title: "Sign out" });

  root.replaceChildren(element("div", { className: "shell" },
    element("header", { className: "topbar" },
      element("div", { className: "topbar-brand" }, icon("stack"), element("span", {}, "VeloOS"), element("small", {}, "Container Console")),
      element("div", { className: "topbar-right" },
        lastUpdated,
        button("Refresh", () => void refresh(), { kind: "header", icon: "refresh", title: "Reload all data now" }),
        element("span", { className: "header-user" }, `${session.username}`),
        signOut,
      ),
    ),
    element("nav", { className: "sidebar", "aria-label": "Inventory" },
      element("div", { className: "nav-group" }, "Inventory"),
      navLinks.overview, navLinks.containers, navLinks.networks,
      element("div", { className: "nav-group" }, "Storage"),
      navLinks.volumes,
      element("div", { className: "nav-group" }, "Administration"),
      navLinks.sessions,
      element("div", { className: "nav-group" }, "Coming soon"),
      navItem(null, "stack", "Stacks"),
    ),
    content,
    tasks.element,
  ));

  /** Shows the page for the current address. */
  function showPage() {
    const route = parseRoute(location.hash);
    page?.dispose?.();
    page = createPage(ctx, route);
    for (const [section, link] of Object.entries(navLinks)) link.classList.toggle("active", section === route.section);
    content.replaceChildren(page.element);
    content.scrollTop = 0;
    if (state.loaded) page.update(state);
  }

  window.addEventListener("hashchange", showPage);
  stopConsole = () => {
    stopped = true;
    clearTimeout(timer);
    window.removeEventListener("hashchange", showPage);
    page?.dispose?.();
    for (const dialog of document.querySelectorAll("dialog")) dialog.close();
  };

  showPage();
  void refresh().then(() => { if (!stopped) schedule(); });
}

/**
 * One entry of the sidebar navigation. Without an address it is shown
 * greyed out (a feature that is not available yet).
 */
function navItem(href, iconName, label, extra) {
  if (!href) return element("span", { className: "nav-item disabled", title: "Not implemented yet" }, icon(iconName), element("span", {}, label));
  return element("a", { className: "nav-item", href }, icon(iconName), element("span", {}, label), extra);
}

// ---- Start-up ------------------------------------------------------------
// Top-level "await" works because index.html loads this file as a module.
// If the browser already has a valid session cookie, go straight to the console.
try {
  const session = await api.request("/api/v1/auth/session");
  api.csrfToken = session.csrf_token;
  showConsole(session);
} catch (error) {
  // 401 just means "not signed in": show the form without an error message.
  showLogin(isSessionExpired(error) ? "" : error.message);
}
