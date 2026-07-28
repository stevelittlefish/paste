const body = document.body;
const codeInput = document.querySelector("#code");
const content = document.querySelector("#content");
const empty = document.querySelector("#empty");
const editor = document.querySelector("#editor");
const publicInput = document.querySelector("#public");
const status = document.querySelector("#status");
const readPanel = document.querySelector("#read-panel");
const editPanel = document.querySelector("#edit-panel");
const readTab = document.querySelector("#read-tab");
const editTab = document.querySelector("#edit-tab");
const browseTab = document.querySelector("#browse-tab");
const browsePanel = document.querySelector("#browse-panel");
const pasteList = document.querySelector("#paste-list");
const pagination = document.querySelector("#pagination");
const loginButton = document.querySelector("#login-button");
const logoutButton = document.querySelector("#logout-button");
const loginDialog = document.querySelector("#login-dialog");
const deleteDialog = document.querySelector("#delete-dialog");
const deleteButton = document.querySelector("#delete-button");
const deletePrompt = document.querySelector("#delete-prompt");
const deleteError = document.querySelector("#delete-error");
const attachments = document.querySelector("#attachments");
const attachmentImages = document.querySelector("#attachment-images");
const attachmentFiles = document.querySelector("#attachment-files");
const editAttachmentList = document.querySelector("#edit-attachment-list");
const pendingAttachmentList = document.querySelector("#pending-attachment-list");
const existingAttachmentsHeading = document.querySelector("#existing-attachments-heading");

let authenticated = body.dataset.authenticated === "true";
let currentCode = body.dataset.initialCode || "";
let currentView = body.dataset.initialBrowse === "true" ? "browse" : "read";

function setAuth(value) {
  authenticated = value;
  loginButton.hidden = value;
  logoutButton.hidden = !value;
  editTab.hidden = !value;
  browseTab.hidden = !value;
  if (!value) showTab("read");
}

function showTab(name) {
  const editing = name === "edit" && authenticated;
  const browsing = name === "browse" && authenticated;
  currentView = browsing ? "browse" : editing ? "edit" : "read";
  editPanel.hidden = !editing;
  browsePanel.hidden = !browsing;
  readPanel.hidden = editing || browsing;
  editTab.classList.toggle("active", editing);
  browseTab.classList.toggle("active", browsing);
  readTab.classList.toggle("active", !editing && !browsing);
  editTab.setAttribute("aria-selected", String(editing));
  browseTab.setAttribute("aria-selected", String(browsing));
  readTab.setAttribute("aria-selected", String(!editing && !browsing));
  if (editing) editor.focus();
}

function message(text, isError = false) {
  status.textContent = text;
  status.classList.toggle("error", isError);
}

async function request(url, options) {
  const response = await fetch(url, options);
  const data = await response.json().catch(() => ({}));
  if (!response.ok) throw new Error(data.error || `Request failed (${response.status})`);
  return data;
}

function displayPaste(paste) {
  currentCode = paste.code;
  codeInput.value = paste.code;
  content.innerHTML = paste.html;
  editor.value = paste.content;
  publicInput.checked = paste.public;
  displayAttachments(paste.code, paste.attachments || []);
  empty.hidden = true;
  message(`${paste.code}${paste.public ? " · public" : " · private"}`);
  document.title = `${paste.code} · paste`;
}

function attachmentURL(code, id) {
  return `/api/pastes/${encodeURIComponent(code)}/attachments/${encodeURIComponent(id)}`;
}

function formatSize(bytes) {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}

function displayAttachments(code, items) {
  attachmentImages.replaceChildren();
  attachmentFiles.replaceChildren();
  editAttachmentList.replaceChildren();
  attachments.hidden = items.length === 0;
  existingAttachmentsHeading.hidden = items.length === 0;
  for (const item of items) {
    const url = attachmentURL(code, item.id);
    if (item.image) {
      const link = document.createElement("a");
      link.className = "attachment-image";
      link.href = url;
      link.target = "_blank";
      link.rel = "noopener";
      const image = document.createElement("img");
      image.src = url;
      image.alt = item.name;
      image.loading = "lazy";
      link.append(image);
      attachmentImages.append(link);
    } else {
      const link = document.createElement("a");
      link.className = "attachment-file";
      link.href = url;
      const icon = document.createElement("span");
      icon.className = "download-icon";
      icon.setAttribute("aria-hidden", "true");
      icon.textContent = "↓";
      const label = document.createElement("span");
      label.textContent = `${item.name} · ${formatSize(item.size)}`;
      link.append(icon, label);
      attachmentFiles.append(link);
    }

    const row = document.createElement("div");
    row.className = "edit-attachment";
    if (item.image) {
      const previewLink = document.createElement("a");
      previewLink.className = "edit-attachment-preview";
      previewLink.href = url;
      previewLink.target = "_blank";
      previewLink.rel = "noopener";
      const preview = document.createElement("img");
      preview.src = url;
      preview.alt = "";
      preview.loading = "lazy";
      previewLink.append(preview);
      row.append(previewLink);
    } else {
      row.classList.add("edit-attachment-file");
    }
    const name = document.createElement("span");
    name.textContent = `${item.name} · ${formatSize(item.size)}`;
    const remove = document.createElement("button");
    remove.type = "button";
    remove.className = "quiet danger";
    remove.textContent = "Remove";
    remove.addEventListener("click", async () => {
      remove.disabled = true;
      try {
        await request(url, { method: "DELETE" });
        // Only the attachment lists are redrawn. Reloading the whole paste
        // would overwrite the editor with the last saved content and throw
        // away whatever the user has typed but not saved yet.
        const paste = await request(`/api/pastes/${encodeURIComponent(code)}`);
        displayAttachments(code, paste.attachments || []);
        message(`${item.name} removed`);
      } catch (error) {
        remove.disabled = false;
        message(error.message, true);
      }
    });
    row.append(name, remove);
    editAttachmentList.append(row);
  }
}

function addAttachmentInput() {
  const row = document.createElement("div");
  row.className = "pending-attachment";
  const input = document.createElement("input");
  input.type = "file";
  input.name = "attachments";
  input.setAttribute("aria-label", "File to attach");
  const remove = document.createElement("button");
  remove.type = "button";
  remove.className = "quiet";
  remove.textContent = "Remove row";
  remove.addEventListener("click", () => {
    row.remove();
    if (pendingAttachmentList.children.length === 0) addAttachmentInput();
  });
  row.append(input, remove);
  pendingAttachmentList.append(row);
}

function resetAttachmentInputs() {
  pendingAttachmentList.replaceChildren();
  addAttachmentInput();
}

document.querySelector("#add-attachment-input").addEventListener("click", addAttachmentInput);
resetAttachmentInputs();

async function loadPaste(code = "") {
  message("Loading…");
  try {
    const paste = await request(code ? `/api/pastes/${encodeURIComponent(code)}` : "/api/pastes/latest");
    displayPaste(paste);
  } catch (error) {
    content.replaceChildren();
    empty.hidden = false;
    currentCode = code;
    codeInput.value = code;
    editor.value = "";
    publicInput.checked = false;
    displayAttachments(code, []);
    message(error.message, error.message !== "paste not found");
    if (code && authenticated && error.message === "paste not found") {
      message(`${code} does not exist yet — use Edit to create it.`);
    }
  }
}

function browsePageFromURL() {
  const page = Number(new URLSearchParams(location.search).get("page"));
  return Number.isInteger(page) && page > 0 ? page : 1;
}

function pageButton(label, page, disabled = false) {
  const button = document.createElement("button");
  button.type = "button";
  button.textContent = label;
  button.disabled = disabled;
  if (!disabled) button.addEventListener("click", () => openBrowse(page));
  return button;
}

async function loadBrowse(page = 1) {
  showTab("browse");
  message("Loading pastes…");
  try {
    const data = await request(`/api/pastes?page=${page}`);
    pasteList.replaceChildren();
    if (data.pastes.length === 0) {
      const emptyMessage = document.createElement("p");
      emptyMessage.className = "browse-empty";
      emptyMessage.textContent = "No pastes yet.";
      pasteList.append(emptyMessage);
    } else {
      for (const paste of data.pastes) {
        const link = document.createElement("a");
        link.className = "paste-list-item";
        link.href = `/p/${encodeURIComponent(paste.code)}`;
        link.addEventListener("click", (event) => {
          if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
          event.preventDefault();
          history.pushState({ code: paste.code }, "", link.href);
          showTab("read");
          loadPaste(paste.code);
        });

        const code = document.createElement("strong");
        code.textContent = paste.code;
        const details = document.createElement("span");
        const updated = paste.updated_at ? new Date(paste.updated_at) : null;
        const date =
          updated && !Number.isNaN(updated.valueOf()) ? updated.toLocaleString() : "unknown date";
        details.textContent = `${date} · ${paste.public ? "public" : "private"}`;
        link.append(code, details);
        pasteList.append(link);
      }
    }
    pagination.replaceChildren(
      pageButton("Previous", data.page - 1, data.page <= 1),
      Object.assign(document.createElement("span"), {
        textContent: `Page ${data.page} of ${data.total_pages}`
      }),
      pageButton("Next", data.page + 1, data.page >= data.total_pages)
    );
    message(`${data.total} paste${data.total === 1 ? "" : "s"} · newest first`);
    if (data.page !== page) history.replaceState({ browse: true }, "", `/browse?page=${data.page}`);
  } catch (error) {
    message(error.message, true);
  }
}

function openBrowse(page = 1) {
  const query = page > 1 ? `?page=${page}` : "";
  history.pushState({ browse: true }, "", `/browse${query}`);
  loadBrowse(page);
}

document.querySelector("#code-form").addEventListener("submit", (event) => {
  event.preventDefault();
  const code = codeInput.value.trim();
  if (!code) {
    history.pushState({ code: "" }, "", "/");
    showTab("read");
    loadPaste();
    return;
  }
  if (!/^[a-z0-9-]+$/.test(code)) {
    message("Codes may contain only lowercase letters, numbers, and hyphens.", true);
    return;
  }
  history.pushState({ code }, "", `/p/${code}`);
  showTab("read");
  loadPaste(code);
});

document.querySelector("#edit-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const code = codeInput.value.trim();
  if (!/^[a-z0-9-]+$/.test(code)) {
    message("Enter a valid paste code in the top bar first.", true);
    codeInput.focus();
    return;
  }
  try {
    const paste = await request(`/api/pastes/${encodeURIComponent(code)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ content: editor.value, public: publicInput.checked })
    });
    const files = Array.from(
      pendingAttachmentList.querySelectorAll('input[type="file"]'),
      (input) => input.files[0]
    ).filter(Boolean);
    if (files.length > 0) {
      const form = new FormData();
      for (const file of files) form.append("files", file);
      await request(`/api/pastes/${encodeURIComponent(code)}/attachments`, {
        method: "POST",
        body: form
      });
      resetAttachmentInputs();
      Object.assign(paste, await request(`/api/pastes/${encodeURIComponent(code)}`));
    }
    history.replaceState({ code }, "", `/p/${code}`);
    displayPaste(paste);
    showTab("read");
    message(`${code} saved${paste.public ? " · public" : " · private"}`);
  } catch (error) {
    message(error.message, true);
  }
});

// Captured when the dialog opens so that editing the code box behind it cannot
// retarget a delete the user has already read and agreed to.
let pendingDelete = "";

deleteButton.addEventListener("click", () => {
  const code = codeInput.value.trim();
  if (!/^[a-z0-9-]+$/.test(code)) {
    message("Enter a valid paste code in the top bar first.", true);
    codeInput.focus();
    return;
  }
  pendingDelete = code;
  deleteError.textContent = "";
  deletePrompt.textContent = `Delete ${code}? This cannot be undone.`;
  deleteDialog.showModal();
});

document.querySelector("#cancel-delete").addEventListener("click", () => deleteDialog.close());

document.querySelector("#delete-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  deleteError.textContent = "";
  try {
    await request(`/api/pastes/${encodeURIComponent(pendingDelete)}`, { method: "DELETE" });
  } catch (error) {
    deleteError.textContent = error.message;
    return;
  }
  deleteDialog.close();
  const deleted = pendingDelete;
  currentCode = "";
  history.pushState({ code: "" }, "", "/");
  showTab("read");
  await loadPaste();
  message(`${deleted} deleted`);
});

readTab.addEventListener("click", () => {
  const leavingBrowse = currentView === "browse";
  showTab("read");
  if (leavingBrowse) {
    const path = currentCode ? `/p/${encodeURIComponent(currentCode)}` : "/";
    history.pushState({ code: currentCode }, "", path);
    loadPaste(currentCode);
  }
});
editTab.addEventListener("click", () => showTab("edit"));
browseTab.addEventListener("click", () => openBrowse());
loginButton.addEventListener("click", () => loginDialog.showModal());
document.querySelector("#cancel-login").addEventListener("click", () => loginDialog.close());

document.querySelector("#login-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const errorBox = document.querySelector("#login-error");
  errorBox.textContent = "";
  try {
    await request("/api/login", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ password: document.querySelector("#password").value })
    });
    setAuth(true);
    loginDialog.close();
    document.querySelector("#password").value = "";
    await loadPaste(currentCode);
  } catch (error) {
    errorBox.textContent = error.message;
  }
});

logoutButton.addEventListener("click", async () => {
  try {
    await request("/api/logout", { method: "POST" });
  } catch (error) {
    message(error.message, true);
    return;
  }
  setAuth(false);
  if (location.pathname === "/browse") {
    const path = currentCode ? `/p/${encodeURIComponent(currentCode)}` : "/";
    history.replaceState({ code: currentCode }, "", path);
  }
  await loadPaste(currentCode);
});

window.addEventListener("popstate", () => {
  if (location.pathname === "/browse") {
    if (authenticated) {
      loadBrowse(browsePageFromURL());
      return;
    }
    history.replaceState({ code: currentCode }, "", currentCode ? `/p/${encodeURIComponent(currentCode)}` : "/");
  }
  const match = location.pathname.match(/^\/p\/([a-z0-9-]+)$/);
  showTab("read");
  loadPaste(match ? match[1] : "");
});

setAuth(authenticated);
if (currentView === "browse" && authenticated) {
  loadBrowse(browsePageFromURL());
} else {
  loadPaste(currentCode);
}
