// terminal.js - a lightweight, line-oriented interactive shell for the console.

import { button, element, toolbar } from "./components.js";

const TYPE_START = 1;
const TYPE_INPUT = 2;
const TYPE_RESIZE = 3;
const TYPE_CLOSE_STDIN = 4;
const TYPE_OUTPUT = 5;
const TYPE_EXIT = 6;
const TYPE_ERROR = 7;
const OUTPUT_LIMIT = 512 * 1024;
const encoder = new TextEncoder();
const decoder = new TextDecoder();

export function createTerminalPanel(ctx, id) {
  const command = element("input", { value: "/bin/sh", maxlength: "4096", "aria-label": "Shell executable", spellcheck: "false" });
  const output = element("pre", { className: "terminal-output", tabindex: "0", "aria-live": "off" });
  const input = element("input", { placeholder: "Type a command and press Enter", maxlength: "8192", "aria-label": "Terminal input", disabled: true, autocomplete: "off" });
  const status = element("small", { className: "muted", role: "status" }, "Disconnected");
  const connect = button("Open terminal", () => {
    if (socket) close();
    else open();
  }, { kind: "primary" });
  let socket;
  let outputText = "";

  function append(text) {
    outputText += text;
    if (outputText.length > OUTPUT_LIMIT) outputText = outputText.slice(-OUTPUT_LIMIT);
    output.textContent = outputText;
    output.scrollTop = output.scrollHeight;
  }

  function send(frame) {
    if (!socket || socket.readyState !== WebSocket.OPEN) return false;
    socket.send(frame);
    return true;
  }

  function frame(type, payload = new Uint8Array()) {
    const data = new Uint8Array(payload.length + 1);
    data[0] = type;
    data.set(payload, 1);
    return data;
  }

  function resize() {
    const width = Math.max(20, Math.min(8192, Math.floor(output.clientWidth / 8)));
    const height = Math.max(5, Math.min(8192, Math.floor(output.clientHeight / 16)));
    const data = new Uint8Array(8);
    new DataView(data.buffer).setUint32(0, width, false);
    new DataView(data.buffer).setUint32(4, height, false);
    send(frame(TYPE_RESIZE, data));
  }

  function open() {
    outputText = "";
    output.textContent = "";
    decoder.decode();
    const scheme = location.protocol === "https:" ? "wss:" : "ws:";
    const url = new URL(`/api/v1/containers/${encodeURIComponent(id)}/terminal`, `${scheme}//${location.host}`);
    url.searchParams.set("csrf", ctx.api.csrfToken);
    const current = new WebSocket(url);
    socket = current;
    current.binaryType = "arraybuffer";
    connect.disabled = true;
    status.textContent = "Connecting...";
    current.addEventListener("open", () => {
      if (socket !== current) {
        current.close();
        return;
      }
      const shell = command.value.trim();
      if (!shell) {
        close();
        status.textContent = "Enter a shell command first.";
        return;
      }
      const payload = encoder.encode(JSON.stringify({ args: [shell], term: "xterm-256color", width: 80, height: 24 }));
      send(frame(TYPE_START, payload));
      input.disabled = false;
      input.focus();
      connect.textContent = "Close terminal";
      connect.disabled = false;
      status.textContent = "Connected. Enter sends a line; Ctrl+C interrupts the foreground command.";
      resize();
    });
    current.addEventListener("message", (event) => {
      if (socket !== current) return;
      if (!(event.data instanceof ArrayBuffer)) {
        status.textContent = "Invalid terminal response.";
        close();
        return;
      }
      const data = new Uint8Array(event.data);
      if (data.length === 0) return;
      switch (data[0]) {
        case TYPE_OUTPUT:
          append(decoder.decode(data.subarray(1), { stream: true }));
          break;
        case TYPE_EXIT: {
          const code = data.length === 5 ? new DataView(data.buffer).getUint32(1, false) : -1;
          status.textContent = code < 0 ? "Terminal ended." : `Shell exited with code ${code}.`;
          close();
          break;
        }
        case TYPE_ERROR:
          status.textContent = decoder.decode(data.subarray(1));
          close();
          break;
        default:
          status.textContent = "Invalid terminal response.";
          close();
      }
    });
    current.addEventListener("error", () => {
      if (socket === current) status.textContent = "Terminal connection failed. Check the container state and sign-in.";
    });
    current.addEventListener("close", () => {
      if (socket === current) {
        socket = undefined;
        input.disabled = true;
        connect.textContent = "Open terminal";
        connect.disabled = false;
        if (status.textContent === "Connected. Enter sends a line; Ctrl+C interrupts the foreground command.") {
          status.textContent = "Disconnected";
        }
      }
    });
  }

  function close() {
    const current = socket;
    socket = undefined;
    input.disabled = true;
    connect.textContent = "Open terminal";
    connect.disabled = false;
    if (status.textContent === "Connected. Enter sends a line; Ctrl+C interrupts the foreground command." ||
        status.textContent === "Connecting...") {
      status.textContent = "Disconnected";
    }
    if (current && current.readyState < WebSocket.CLOSING) current.close();
  }

  input.addEventListener("keydown", (event) => {
    if (event.key === "Enter") {
      event.preventDefault();
      if (send(frame(TYPE_INPUT, encoder.encode(`${input.value}\r`)))) {
        input.value = "";
      }
    } else if (event.ctrlKey && event.key.toLowerCase() === "c") {
      event.preventDefault();
      send(frame(TYPE_INPUT, encoder.encode("\u0003")));
    } else if (event.ctrlKey && event.key.toLowerCase() === "d") {
      event.preventDefault();
      send(new Uint8Array([TYPE_CLOSE_STDIN]));
    }
  });
  window.addEventListener("resize", resize);

  const panel = element("div", { className: "tab-content terminal-panel" },
    toolbar([connect], status),
    element("p", { className: "muted" }, "Line-oriented browser shell. For full-screen terminal programs, use veloctl exec -t."),
    element("label", { className: "terminal-command" }, "Shell executable", command),
    output,
    input,
  );
  return {
    element: panel,
    setActive(active) {
      if (!active) close();
    },
    dispose() {
      close();
      window.removeEventListener("resize", resize);
    },
  };
}
