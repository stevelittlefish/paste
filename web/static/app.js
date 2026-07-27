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
const loginButton = document.querySelector("#login-button");
const logoutButton = document.querySelector("#logout-button");
const loginDialog = document.querySelector("#login-dialog");

let authenticated = body.dataset.authenticated === "true";
let currentCode = body.dataset.initialCode || "";

function setAuth(value) {
  authenticated = value;
  loginButton.hidden = value;
  logoutButton.hidden = !value;
  editTab.hidden = !value;
  if (!value) showTab("read");
}

function showTab(name) {
  const editing = name === "edit" && authenticated;
  editPanel.hidden = !editing;
  readPanel.hidden = editing;
  editTab.classList.toggle("active", editing);
  readTab.classList.toggle("active", !editing);
  editTab.setAttribute("aria-selected", String(editing));
  readTab.setAttribute("aria-selected", String(!editing));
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
  empty.hidden = true;
  message(`${paste.code}${paste.public ? " · public" : " · private"}`);
  document.title = `${paste.code} · paste`;
}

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
    message(error.message, error.message !== "paste not found");
    if (code && authenticated && error.message === "paste not found") {
      message(`${code} does not exist yet — use Edit to create it.`);
    }
  }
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
    history.replaceState({ code }, "", `/p/${code}`);
    displayPaste(paste);
    showTab("read");
    message(`${code} saved${paste.public ? " · public" : " · private"}`);
  } catch (error) {
    message(error.message, true);
  }
});

readTab.addEventListener("click", () => showTab("read"));
editTab.addEventListener("click", () => showTab("edit"));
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
  await loadPaste(currentCode);
});

window.addEventListener("popstate", () => {
  const match = location.pathname.match(/^\/p\/([a-z0-9-]+)$/);
  loadPaste(match ? match[1] : "");
});

setAuth(authenticated);
loadPaste(currentCode);
