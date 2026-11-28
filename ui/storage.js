// storage.js - the managed-volume inventory and its create/grow/delete actions.
//
// The server creates a sparse ext4 filesystem with a capped virtual size.
// This page reports the filesystem's real available space and refuses to
// resize or delete a volume while any container configuration refers to it.
import { element, button, message, toolbar, dataTable, pageHeader, formatBytes, confirmDialog, showDialog, field, toast, spinner } from "./components.js";
import { availableVolumeActions, describeVolumeStatus } from "./forms.js";

/** Opens a form to create a new volume or grow an existing one. */
function openVolumeDialog(ctx, volume) {
  const editing = Boolean(volume);
  const name = element("input", {
    required: true,
    pattern: "[a-z][a-z0-9\\-]{0,62}",
    maxlength: "63",
    placeholder: "database",
    value: volume?.name || "",
    disabled: editing,
  });
  const size = element("input", {
    type: "number",
    required: true,
    min: String(editing ? volume.size_mib : 32),
    max: "1048576",
    step: "1",
    value: String(editing ? volume.size_mib : 1024),
  });
  const feedback = element("div");
  const busy = element("div", { className: "muted" });
  const form = element("form", { className: "form-stack" },
    editing ? null : field("Name", name, "Lower-case letters, digits and dashes; starts with a letter."),
    field("Maximum size (MiB)", size, editing
      ? "The volume can grow only. Its filesystem stays mounted and its data is kept while it grows. Growth changes virtual capacity without reserving host disk space."
      : "Minimum 32 MiB. This sets the virtual ext4 capacity; host disk space is consumed as data is written."),
    !editing ? message("A managed volume is a persistent sparse ext4 filesystem. It stays after its container is deleted, and must be deleted explicitly. Monitor host free space: if it fills, volume writes can fail.", "info") : null,
    feedback, busy,
  );
  const save = button(editing ? "Grow volume" : "Create volume", () => form.requestSubmit(), { kind: "primary" });
  const cancel = button("Cancel", () => dialog.close());
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    feedback.replaceChildren();
    if (!editing && !name.checkValidity()) {
      feedback.replaceChildren(message("Name: use lower-case letters, digits or dashes, starting with a letter."));
      return;
    }
    if (!size.checkValidity() || size.value === "") {
      feedback.replaceChildren(message(`Size must be a whole number between ${size.min} and ${size.max} MiB.`));
      return;
    }
    save.disabled = true;
    busy.replaceChildren(spinner(), editing ? " Growing filesystem..." : " Creating sparse filesystem image and formatting ext4...");
    try {
      const targetName = volume?.name || name.value;
      const body = editing ? { size_mib: size.valueAsNumber } : { name: targetName, size_mib: size.valueAsNumber };
      await ctx.tasks.run(editing ? "Grow volume" : "Create volume", targetName, () =>
        ctx.api.request(editing ? `/api/v1/volumes/${encodeURIComponent(targetName)}` : "/api/v1/volumes", {
          method: editing ? "PUT" : "POST", body,
        }));
      dialog.close();
      toast(`Volume ${targetName} ${editing ? "grown" : "created"}.`);
    } catch (error) {
      if (!ctx.handleError(error, { quiet: true })) feedback.replaceChildren(message(error.message));
    } finally {
      save.disabled = false;
      busy.replaceChildren();
      void ctx.refresh();
    }
  });
  const dialog = showDialog(editing ? `Grow volume - ${volume.name}` : "New volume", form, {
    size: "medium", footer: [cancel, save],
  });
  (editing ? size : name).focus();
}

/**
 * Shows the host's named volumes and protects any volume still referenced by
 * a container, including a container that is currently stopped.
 */
export function createVolumeList(ctx) {
  let selected;
  const problem = element("div");
  const table = dataTable({
    key: (volume) => volume.name,
    empty: "No managed volumes yet. Create one to keep application data outside a container's writable filesystem.",
    onSelect: (volume) => { selected = volume; sync(); },
    columns: [
      { label: "Name", render: (volume) => element("span", { className: "strong" }, volume.name), sort: (volume) => volume.name },
      { label: "Status", render: describeVolumeStatus, sort: (volume) => volume.status || "ready" },
      { label: "Maximum size", render: (volume) => `${volume.size_mib} MiB`, sort: (volume) => volume.size_mib },
      { label: "Used", render: (volume) => volume.status && volume.status !== "ready" ? "-" : formatBytes(volume.used_bytes), sort: (volume) => volume.used_bytes },
      { label: "Available", render: (volume) => volume.status && volume.status !== "ready" ? "-" : formatBytes(volume.available_bytes), sort: (volume) => volume.available_bytes },
      { label: "Attached containers", render: (volume) => volume.attached_to?.length ? volume.attached_to.join(", ") : "-", sort: (volume) => (volume.attached_to || []).join(", ") },
    ],
  });
  const grow = button("Grow", () => availableVolumeActions(selected).grow && openVolumeDialog(ctx, selected), { icon: "edit", kind: "ghost" });
  const remove = button("Delete", async () => {
    if (!availableVolumeActions(selected).delete) return;
    const name = selected.name;
    const pending = selected.status === "deletion-pending";
    const confirmed = await confirmDialog({
      title: "Delete volume",
      text: pending
        ? `Finish the requested deletion of ${name}? Any remaining filesystem data will be permanently erased.`
        : `Delete ${name} and permanently erase its filesystem and all data? This cannot be undone.`,
      confirm: pending ? "Finish deletion" : "Delete", danger: true,
    });
    if (!confirmed) return;
    remove.disabled = true;
    try {
      await ctx.tasks.run("Delete volume", name, () =>
        ctx.api.request(`/api/v1/volumes/${encodeURIComponent(name)}`, { method: "DELETE" }));
      toast(`Volume ${name} deleted.`);
    } catch (error) {
      ctx.handleError(error);
    } finally {
      void ctx.refresh();
    }
  }, { icon: "trash", kind: "ghost" });
  function sync() {
    const allowed = availableVolumeActions(selected);
    grow.disabled = !allowed.grow;
    grow.title = selected?.attached_to?.length ? "Detach from all containers before growing."
      : selected?.status === "deletion-pending" ? "Finish deleting this volume first."
        : selected && !allowed.grow ? "Volume status does not allow growth." : "Grow this volume.";
    remove.disabled = !allowed.delete;
    remove.querySelector("span").textContent = selected?.status === "deletion-pending" ? "Retry deletion" : "Delete";
    remove.title = selected?.attached_to?.length ? "Detach from all containers before deleting."
      : selected?.status === "deletion-pending" ? "Finish the already-requested deletion." : "Permanently erase this volume.";
  }
  sync();

  const view = element("div", { className: "page" },
    pageHeader("Volumes", "Persistent local filesystems for container data. Each volume has a capped virtual capacity and remains after its container is deleted."),
    element("p", { className: "muted" }, "Managed volumes use sparse files: host disk space is consumed as data is written, not reserved up front. Monitor free space; writes can fail if the host fills. Requires root, Linux loop-device and ext4 tools. Host-folder mappings are not size-limited."),
    toolbar([
      button("New volume", () => openVolumeDialog(ctx), { kind: "primary", icon: "plus" }), "|", grow, remove,
    ]),
    problem,
    table.element,
  );
  return {
    element: view,
    update(state) {
      problem.replaceChildren(state.errors.volumes ? message(`Volumes unavailable: ${state.errors.volumes}`) : "");
      table.update(state.volumes);
      selected = state.volumes.find((item) => item.name === selected?.name);
      sync();
    },
  };
}
