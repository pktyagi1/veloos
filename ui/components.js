// components.js - the reusable building blocks of the console.
//
// Every screen is assembled from these pieces, so the whole console looks and
// behaves the same everywhere (a small design system):
//
//   element / button / icon      basic DOM helpers
//   field / selectInput          form inputs with labels
//   statusBadge / message        coloured state labels and notices
//   toolbar                      a row of action buttons above a table or page
//   dataTable                    a sortable table with row selection
//   tabs                         tab strips (horizontal or vertical)
//   propertyList                 "label: value" sheets for detail pages
//   showDialog / confirmDialog   modal windows
//   toast                        short pop-up notifications
//
// Security rule: dynamic values (container names, log output, ...) are always
// inserted as TEXT, never as HTML. Text cannot run scripts, so a container that
// prints "<script>..." in its logs cannot attack the console (this is called XSS).

/**
 * Creates an HTML element - the basic helper every other component uses.
 *
 * @param {string} tag  Element name, e.g. "div" or "button".
 * @param {Object<string, any>} [attributes]  Attributes to set. Use "className"
 *        for the CSS class (like React does); false/null/undefined values are skipped.
 * @param {...(Node|string|Array|null|undefined|false)} children  Child elements or text.
 *        Strings become text nodes; arrays are flattened; empty values are skipped.
 * @returns {HTMLElement}
 *
 * @example
 *   element("p", { className: "muted" }, "Hello")   // <p class="muted">Hello</p>
 */
export function element(tag, attributes = {}, ...children) {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attributes)) {
    if (value === false || value === null || value === undefined) continue;
    if (name === "className") node.className = value;
    // The server's Content-Security-Policy forbids inline style="" attributes
    // (a defence against injected CSS). Setting styles through the DOM's
    // style object (CSSOM) is allowed, so dynamic widths still work.
    else if (name === "style") node.style.cssText = value;
    else node.setAttribute(name, value === true ? "" : String(value));
  }
  node.append(...flatten(children));
  return node;
}

/** Drops empty children (so `condition && node` can be used inline). */
function flatten(children) {
  return children.flat(Infinity).filter((child) => child !== undefined && child !== null && child !== false && child !== "");
}

// ---- Icons ------------------------------------------------------------------
// Small line icons drawn with SVG paths (24x24 grid). Building them with
// createElementNS keeps everything in this file: no image files to load.
const ICONS = {
  play: "M7 4l13 8-13 8z",
  stop: "M6 6h12v12H6z",
  power: "M12 3v9 M6.3 6.3a8 8 0 1 0 11.4 0",
  restart: "M20 11a8 8 0 1 0-2.3 5.7 M20 4v7h-7",
  edit: "M4 20h4L19 9l-4-4L4 16z M14 6l4 4",
  trash: "M4 7h16 M9 7V4h6v3 M6 7l1 13h10l1-13",
  plus: "M12 5v14 M5 12h14",
  logs: "M6 3h9l4 4v14H6z M9 12h7 M9 16h7 M9 8h3",
  host: "M3 5h18v6H3z M3 13h18v6H3z M7 8h.01 M7 16h.01",
  box: "M12 3l8 4.5v9L12 21l-8-4.5v-9z M12 12l8-4.5 M12 12v9 M12 12L4 7.5",
  network: "M12 3v6 M5 15v-3h14v3 M3 15h4v6H3z M10 15h4v6h-4z M17 15h4v6h-4z M9 3h6v6H9z",
  refresh: "M20 11a8 8 0 1 0-2.3 5.7 M20 4v7h-7",
  back: "M15 5l-7 7 7 7",
  check: "M5 12l5 5L20 7",
  error: "M12 8v5 M12 16h.01 M12 3l9.5 17h-19z",
  info: "M12 11v6 M12 7h.01 M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18z",
  close: "M6 6l12 12 M18 6L6 18",
  volume: "M4 6c0-2 16-2 16 0v12c0 2-16 2-16 0z M4 6c0 2 16 2 16 0 M4 12c0 2 16 2 16 0",
  stack: "M12 3l9 5-9 5-9-5z M3 13l9 5 9-5 M3 17l9 5 9-5",
  user: "M12 12a4 4 0 1 0 0-8 4 4 0 0 0 0 8z M4 21c0-4 4-6 8-6s8 2 8 6",
  chevron: "M9 6l6 6-6 6",
};

/**
 * Creates an icon from the ICONS table above.
 * @param {keyof ICONS} name
 * @returns {SVGSVGElement}
 */
export function icon(name) {
  const svgNamespace = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(svgNamespace, "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("class", "icon");
  svg.setAttribute("aria-hidden", "true"); // decorative: the button text says what it does
  const path = document.createElementNS(svgNamespace, "path");
  path.setAttribute("d", ICONS[name] || ICONS.info);
  svg.append(path);
  return svg;
}

/**
 * Creates a clickable button.
 *
 * @param {string} label  Text shown on the button.
 * @param {(event: MouseEvent) => void} action  Function called on click.
 * @param {object|string} [options]  Either a class name (older style) or
 *        { kind: "primary"|"secondary"|"danger"|"ghost", icon: "play", title: "tooltip" }.
 * @returns {HTMLButtonElement}
 */
export function button(label, action, options = {}) {
  if (typeof options === "string") options = { className: options };
  const kind = options.kind || "secondary";
  const className = options.className || `button ${kind}`;
  // type="button" stops the button from submitting a surrounding form.
  const node = element("button", { className, type: "button", title: options.title },
    options.icon ? icon(options.icon) : null, element("span", {}, label));
  node.addEventListener("click", action);
  return node;
}

/**
 * Creates a coloured notice box.
 *
 * @param {string} text
 * @param {"error"|"info"|"success"|"warning"} [kind]  Controls the colour (see styles.css).
 * @returns {HTMLElement}
 */
export function message(text, kind = "error") {
  const symbol = { error: "error", warning: "error", success: "check", info: "info" }[kind] || "info";
  // role="status" lets screen readers announce the message.
  return element("div", { className: `message ${kind}`, role: "status" }, icon(symbol), element("span", {}, text));
}

/** A small rotating circle that means "working on it". */
export function spinner() {
  return element("span", { className: "spinner", "aria-hidden": "true" });
}

// ---- Formatting ------------------------------------------------------------------

/**
 * Formats a byte count for people, e.g. 1536 -> "1.5 KiB".
 * Uses binary units (1 KiB = 1024 bytes), matching how Linux reports memory.
 *
 * @param {number} bytes  A non-negative number.
 * @returns {string}
 * @throws {Error} For negative or non-numeric input, so bugs are noticed early.
 */
export function formatBytes(bytes) {
  if (!Number.isFinite(bytes) || bytes < 0) throw new Error("Invalid byte count");
  if (bytes < 1024) return `${bytes} B`;
  const units = ["KiB", "MiB", "GiB", "TiB"];
  let value = bytes / 1024;
  let unit = 0;
  // Keep dividing by 1024 until the number is small enough (or we run out of units).
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  return `${value.toFixed(1)} ${units[unit]}`;
}

/**
 * Formats a duration in seconds as days, hours and minutes, e.g. "1d 1h 1m".
 *
 * @param {number} seconds  A non-negative number.
 * @returns {string}
 */
export function formatUptime(seconds) {
  if (!Number.isFinite(seconds) || seconds < 0) throw new Error("Invalid uptime");
  const minutes = Math.floor(seconds / 60);
  const hours = Math.floor(minutes / 60);
  const days = Math.floor(hours / 24);
  // "%" (remainder) keeps only the part that does not fit in the bigger unit.
  return `${days}d ${hours % 24}h ${minutes % 60}m`;
}

/**
 * Formats a date/time for tables, e.g. "22/11/2026, 17:30:05" (browser locale).
 * @param {string|number|Date} value
 * @returns {string}  "-" for missing or zero dates.
 */
export function formatDate(value) {
  const date = new Date(value);
  if (!value || Number.isNaN(date.getTime()) || date.getFullYear() < 1971) return "-";
  return date.toLocaleString();
}

// ---- Status, metrics and properties ------------------------------------------------

/**
 * A coloured label for a state such as "running" or "stopped". Unknown states
 * get the neutral style but still show the real text. "busy" adds a spinner.
 *
 * @param {string} style  CSS style name, e.g. "running".
 * @param {string} [label]  Text to show (defaults to style).
 * @returns {HTMLElement}
 */
export function statusBadge(style, label = style) {
  const known = ["running", "created", "stopped", "paused", "restarting", "busy", "ok", "warning", "failed"];
  const css = known.includes(style) ? style : "unknown";
  return element("span", { className: `badge ${css}` }, css === "busy" ? spinner() : element("i", { className: "dot" }), label);
}

/**
 * A summary card with a big value and, optionally, a usage bar.
 *
 * @param {string} label   Small title above the value.
 * @param {string} value   The main, large value.
 * @param {string} detail  Small explanation below the value.
 * @param {number} [usage] Optional fraction 0..1 drawn as a bar (e.g. memory used).
 * @returns {HTMLElement}
 */
export function metricCard(label, value, detail, usage) {
  const bar = usage === undefined ? null : element("div", { className: "usage" },
    element("div", { className: `usage-fill${usage > 0.85 ? " high" : ""}`, style: `width: ${Math.round(Math.min(Math.max(usage, 0), 1) * 100)}%` }));
  return element("article", { className: "card metric" },
    element("span", { className: "card-label" }, label),
    element("strong", {}, value),
    bar,
    element("small", { className: "muted" }, detail),
  );
}

/**
 * A "label: value" sheet, like the property panels of a detail page.
 *
 * @param {Array<[label: string, value: Node|string|number|null|undefined]>} rows
 *        Rows with an empty value show "-".
 * @returns {HTMLElement}
 */
export function propertyList(rows) {
  return element("dl", { className: "properties" },
    rows.map(([label, value]) => [
      element("dt", {}, label),
      element("dd", {}, value === undefined || value === null || value === "" ? "-" : (typeof value === "number" ? String(value) : value)),
    ]),
  );
}

/**
 * A titled box (card) that groups related content on a page.
 *
 * @param {string} title
 * @param {...(Node|string)} content
 * @returns {HTMLElement}
 */
export function card(title, ...content) {
  return element("section", { className: "card" }, title ? element("h3", { className: "card-title" }, title) : null, ...content);
}

/**
 * The title block at the top of a page.
 * @param {string} title
 * @param {string} [description]  One line explaining the page.
 * @returns {HTMLElement}
 */
export function pageHeader(title, description) {
  return element("div", { className: "page-header" },
    element("div", {}, element("h1", {}, title), description ? element("p", { className: "muted" }, description) : null));
}

// ---- Forms -------------------------------------------------------------------------

/**
 * Wraps a form input with a visible label and optional help text.
 *
 * @param {string} label  Text shown above the input.
 * @param {HTMLElement} input  An <input>, <textarea> or <select>.
 * @param {string|Node} [help]  Small explanation shown below the input.
 * @returns {HTMLLabelElement}
 */
export function field(label, input, help) {
  // Putting the input inside its <label> gives it an accessible name without
  // needing matching id/for attributes.
  return element("label", { className: "field" },
    element("span", { className: "field-label" }, label), input,
    help ? element("small", { className: "help" }, help) : null);
}

/**
 * Creates a drop-down list (<select>).
 *
 * @param {Array<[value: string, label: string]>} options  Pairs of [value sent to the API, text shown].
 * @param {string} [selected]  Value chosen at first; defaults to the first option.
 * @returns {HTMLSelectElement}  Read the choice with .value.
 *
 * @example
 *   selectInput([["no", "Never"], ["always", "Always"]], "always")
 */
export function selectInput(options, selected = options[0]?.[0] ?? "") {
  const select = element("select");
  setSelectOptions(select, options, selected);
  return select;
}

/**
 * Replaces the choices of an existing drop-down list, e.g. when the list of
 * networks changes. The current choice is kept if it still exists, so an
 * auto-refresh never resets what the user picked.
 *
 * @param {HTMLSelectElement} select
 * @param {Array<[value: string, label: string]>} options
 * @param {string} [preferred]  Value to choose if the current one is gone.
 */
export function setSelectOptions(select, options, preferred = options[0]?.[0] ?? "") {
  const current = select.value;
  select.replaceChildren(...options.map(([value, label]) => element("option", { value }, label)));
  const values = options.map(([value]) => value);
  select.value = values.includes(current) ? current : preferred;
}

/**
 * An editable list of rows, e.g. environment variables (name + value) or
 * port mappings. Each row has the same inputs plus a remove button, and an
 * "Add" button appends a new empty row. Easier and less error-prone than
 * typing a special text format.
 *
 * @param {object} options
 * @param {Array<{label: string, create: (value: any) => HTMLElement, read: (input: HTMLElement) => any, width?: string}>} options.columns
 *        create() builds the input for one cell from the row's value; read() gets the value back.
 * @param {any[][]} [options.rows]  Initial rows: one array of cell values per row.
 * @param {any[]} [options.blank]   Cell values for a newly added row.
 * @param {string} [options.addLabel]
 * @param {() => void} [options.onChange]  Called after any edit, add or remove.
 * @param {(inputs: HTMLElement[]) => void} [options.onRowCreate]  Connect related inputs in one row.
 * @returns {{element: HTMLElement, read: () => any[][], setDisabled: (disabled: boolean) => void}}
 *          read() returns the values of all rows that are not completely empty.
 */
export function listEditor({ columns, rows = [], blank = [], addLabel = "Add", onChange = () => {}, onRowCreate = () => {} }) {
  const lines = []; // [{row: HTMLElement, inputs: HTMLElement[]}]
  const body = element("div", { className: "list-editor-rows" });
  const template = columns.map((column) => column.width || "1fr").join(" ") + " auto";
  const header = element("div", { className: "list-editor-row head", style: `grid-template-columns: ${template}` },
    columns.map((column) => element("span", {}, column.label)), element("span"));
  const add = button(addLabel, () => { addRow(blank); onChange(); lines.at(-1)?.inputs[0]?.focus(); }, { kind: "ghost", icon: "plus" });

  function addRow(values) {
    const inputs = columns.map((column, index) => {
      const input = column.create(values[index]);
      input.setAttribute("aria-label", column.label);
      input.addEventListener("input", onChange);
      input.addEventListener("change", onChange);
      return input;
    });
    onRowCreate(inputs);
    const remove = element("button", { type: "button", className: "icon-button", title: "Remove" }, icon("trash"));
    const row = element("div", { className: "list-editor-row", style: `grid-template-columns: ${template}` }, inputs, remove);
    const line = { row, inputs, remove };
    remove.addEventListener("click", () => {
      lines.splice(lines.indexOf(line), 1);
      row.remove();
      onChange();
    });
    lines.push(line);
    body.append(row);
  }

  for (const values of rows) addRow(values);

  return {
    element: element("div", { className: "list-editor" }, header, body, add),
    read: () => lines
      .map((line) => line.inputs.map((input, index) => columns[index].read(input)))
      .filter((values) => values.some((value) => value !== "" && value !== undefined && value !== null)),
    setDisabled(disabled) {
      add.disabled = disabled;
      for (const line of lines) {
        line.remove.disabled = disabled;
        for (const input of line.inputs) input.disabled = disabled;
      }
    },
  };
}

// ---- Toolbar, tables and tabs ------------------------------------------------------------

/**
 * A toolbar: a row of action buttons, optionally with something on the right
 * (e.g. a filter box). Separators are written as "|".
 *
 * @param {Array<HTMLElement|"|">} buttons
 * @param {HTMLElement} [right]
 * @returns {HTMLElement}
 */
export function toolbar(buttons, right) {
  return element("div", { className: "toolbar", role: "toolbar" },
    buttons.map((item) => (item === "|" ? element("span", { className: "toolbar-separator" }) : item)),
    right ? element("div", { className: "toolbar-right" }, right) : null,
  );
}

/**
 * A data table with single-row selection and click-to-sort columns.
 *
 * The table keeps its own selection and sort order, so calling update() with
 * fresh data (every few seconds) never loses what the user selected.
 *
 * @param {object} options
 * @param {Array<{label: string, render: (row: any) => Node|string, sort?: (row: any) => string|number, className?: string}>} options.columns
 * @param {(row: any) => string} options.key  Unique id of a row, e.g. row => row.id.
 * @param {(row: any|undefined) => void} [options.onSelect]  Called when the selection changes.
 * @param {(row: any) => void} [options.onOpen]  Called on double click or Enter.
 * @param {string} [options.empty]  Text shown when there are no rows.
 * @param {(row: any) => boolean} [options.filter]  Rows for which this returns false are hidden.
 * @returns {{element: HTMLElement, update: (rows: any[]) => void, selected: () => any, select: (key: string) => void, refilter: () => void}}
 */
export function dataTable({ columns, key, onSelect = () => {}, onOpen = () => {}, empty = "Nothing to show.", filter = () => true }) {
  let rows = [];
  let selectedKey = null;
  let sortColumn = 0;
  let ascending = true;

  const head = element("thead");
  const body = element("tbody");
  const footer = element("div", { className: "table-footer" });
  const table = element("table", { className: "data-table" }, head, body);

  function drawHead() {
    head.replaceChildren(element("tr", {}, columns.map((column, index) => {
      const th = element("th", { scope: "col", className: column.sort ? "sortable" : "" }, column.label,
        index === sortColumn && column.sort ? element("span", { className: "sort-mark" }, ascending ? " ▲" : " ▼") : null);
      if (column.sort) {
        th.addEventListener("click", () => {
          ascending = sortColumn === index ? !ascending : true;
          sortColumn = index;
          draw();
        });
      }
      return th;
    })));
  }

  function visibleRows() {
    const sorter = columns[sortColumn]?.sort;
    const result = rows.filter(filter);
    if (sorter) {
      result.sort((a, b) => {
        const x = sorter(a);
        const y = sorter(b);
        const order = typeof x === "number" && typeof y === "number" ? x - y : String(x).localeCompare(String(y), undefined, { numeric: true });
        return ascending ? order : -order;
      });
    }
    return result;
  }

  function draw() {
    drawHead();
    const visible = visibleRows();
    if (visible.length === 0) {
      body.replaceChildren(element("tr", {}, element("td", { colspan: String(columns.length), className: "empty" }, empty)));
    } else {
      body.replaceChildren(...visible.map((row) => {
        const rowKey = key(row);
        const tr = element("tr", { tabindex: "0", className: rowKey === selectedKey ? "selected" : "", "aria-selected": String(rowKey === selectedKey) },
          columns.map((column) => element("td", { className: column.className || "" }, column.render(row))));
        tr.addEventListener("click", () => select(rowKey));
        tr.addEventListener("dblclick", () => onOpen(row));
        tr.addEventListener("keydown", (event) => {
          if (event.key === "Enter") onOpen(row);
          if (event.key === " ") { event.preventDefault(); select(rowKey); }
        });
        return tr;
      }));
    }
    footer.textContent = `${visible.length} item${visible.length === 1 ? "" : "s"}${visible.length !== rows.length ? ` (of ${rows.length})` : ""}`;
  }

  function select(rowKey) {
    selectedKey = rowKey;
    draw();
    onSelect(selected());
  }

  function selected() {
    return rows.find((row) => key(row) === selectedKey);
  }

  function update(nextRows) {
    rows = nextRows;
    // Forget a selection whose row disappeared (e.g. deleted elsewhere).
    if (selectedKey !== null && !rows.some((row) => key(row) === selectedKey)) selectedKey = null;
    draw();
    onSelect(selected());
  }

  draw();
  return { element: element("div", { className: "table-wrap" }, table, footer), update, selected, select, refilter: draw };
}

/**
 * A tab strip that switches between panels. Panels are created once and only
 * hidden/shown, so each keeps its own state (scroll position, inputs).
 *
 * @param {Array<{id: string, label: string, panel: HTMLElement, badge?: HTMLElement}>} items
 * @param {object} [options]
 * @param {string} [options.selected]  Id of the first tab to show.
 * @param {boolean} [options.vertical]  Tabs on the left (used in dialogs).
 * @param {(id: string) => void} [options.onChange]
 * @returns {{element: HTMLElement, select: (id: string) => void, current: () => string, setBadge: (id: string, text: string) => void}}
 */
export function tabs(items, { selected = items[0]?.id, vertical = false, onChange = () => {} } = {}) {
  let current = selected;
  const buttons = new Map();
  const strip = element("div", { className: "tab-strip", role: "tablist" });
  const panels = element("div", { className: "tab-panels" });
  for (const item of items) {
    const tab = element("button", { type: "button", role: "tab", className: "tab" }, item.label, element("span", { className: "tab-badge" }));
    tab.addEventListener("click", () => select(item.id));
    buttons.set(item.id, tab);
    strip.append(tab);
    item.panel.setAttribute("role", "tabpanel");
    panels.append(item.panel);
  }

  function select(id) {
    current = id;
    for (const item of items) {
      const active = item.id === id;
      buttons.get(item.id).classList.toggle("active", active);
      buttons.get(item.id).setAttribute("aria-selected", String(active));
      item.panel.hidden = !active;
    }
    onChange(id);
  }

  /** Shows a small marker next to a tab label, e.g. "•" for unsaved changes. */
  function setBadge(id, text) {
    const badge = buttons.get(id)?.querySelector(".tab-badge");
    if (badge) badge.textContent = text;
  }

  select(current);
  return { element: element("div", { className: `tabs${vertical ? " vertical" : ""}` }, strip, panels), select, current: () => current, setBadge };
}

// ---- Dialogs and notifications -------------------------------------------------------------

/**
 * A pop-up window (modal dialog). Every dialog in the console is built with
 * this one helper, so they all look and behave the same: Escape or the X
 * closes it, and it removes itself from the page when closed.
 *
 * @param {string} title  Heading shown at the top.
 * @param {Node|Node[]} body  The main content.
 * @param {object} [options]
 * @param {Node[]} [options.footer]  Buttons shown at the bottom right.
 * @param {"small"|"medium"|"large"} [options.size]
 * @returns {HTMLDialogElement}  Already added to the page and opened; call
 *          .close() on it to close it from code (e.g. after saving).
 */
export function showDialog(title, body, { footer = [], size = "medium" } = {}) {
  const dialog = element("dialog", { className: `dialog ${size}`, "aria-label": title });
  const closeButton = element("button", { type: "button", className: "icon-button", title: "Close" }, icon("close"));
  closeButton.addEventListener("click", () => dialog.close());
  dialog.append(
    element("header", { className: "dialog-header" }, element("h2", {}, title), closeButton),
    element("div", { className: "dialog-body" }, body),
  );
  // Native append() would print a literal "null", so add the footer only if present.
  if (footer.length) dialog.append(element("footer", { className: "dialog-footer" }, footer));
  dialog.addEventListener("close", () => dialog.remove());
  document.body.append(dialog);
  dialog.showModal();
  return dialog;
}

/**
 * Asks the user to confirm an action, e.g. a delete. Replaces window.confirm
 * with a dialog that matches the console and names the consequences.
 *
 * @param {object} options
 * @param {string} options.title
 * @param {string} options.text
 * @param {string} [options.confirm]  Label of the confirm button.
 * @param {boolean} [options.danger]  Red confirm button for destructive actions.
 * @returns {Promise<boolean>}  true if confirmed.
 */
export function confirmDialog({ title, text, confirm = "OK", danger = false }) {
  return new Promise((resolve) => {
    let answer = false;
    const ok = button(confirm, () => { answer = true; dialog.close(); }, { kind: danger ? "danger" : "primary" });
    const cancel = button("Cancel", () => dialog.close());
    const dialog = showDialog(title, element("p", {}, text), { footer: [cancel, ok], size: "small" });
    dialog.addEventListener("close", () => resolve(answer));
    ok.focus();
  });
}

/** The container for toasts, created on first use. */
let toastArea;

/**
 * Shows a short notification in the corner that disappears by itself.
 *
 * @param {string} text
 * @param {"success"|"error"|"info"} [kind]
 */
export function toast(text, kind = "success") {
  if (!toastArea || !toastArea.isConnected) {
    toastArea = element("div", { className: "toasts", "aria-live": "polite" });
    document.body.append(toastArea);
  }
  const item = element("div", { className: `toast ${kind}` }, icon(kind === "error" ? "error" : kind === "info" ? "info" : "check"), element("span", {}, text));
  toastArea.append(item);
  // Errors stay longer so there is time to read them.
  setTimeout(() => item.remove(), kind === "error" ? 9000 : 4000);
}
