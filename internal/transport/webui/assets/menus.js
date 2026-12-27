// Closes the menus, filters the branches and tags while the visitor types, copies the
// clone URL and commit IDs, and changes the theme without a new page, which would lose a comment that
// isn't sent. The server rendered every name and link, and the script only hides or
// shows them.
"use strict";
for (const menu of document.querySelectorAll(".menu")) {
  const input = menu.querySelector("input:not([type=hidden])");
  menu.addEventListener("toggle", () => { if (menu.open) (input ?? menu.querySelector("[aria-pressed=true]")).focus(); });
  menu.addEventListener("keydown", (e) => {
    if (e.key !== "Escape") return;
    menu.open = false;
    menu.querySelector("summary").focus();
  });
  document.addEventListener("click", (e) => { if (!menu.contains(e.target)) menu.open = false; });
  if (!input) theme(menu);
  else if (input.type === "search") filter(menu, input);
  else copy(menu, input);
}

if (navigator.clipboard) for (const button of document.querySelectorAll("[data-copy]")) {
  const status = document.getElementById("copy-status");
  let timer;
  button.hidden = false;
  button.addEventListener("click", async () => {
    let result = "Copied";
    try {
      await navigator.clipboard.writeText(button.dataset.copy);
    } catch {
      result = "Can't copy";
    }
    button.dataset.result = status.textContent = result;
    clearTimeout(timer);
    timer = setTimeout(() => {
      delete button.dataset.result;
      status.textContent = "";
    }, 2000);
  });
}

function theme(menu) {
  const form = menu.querySelector("form");
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const button = e.submitter;
    const body = new URLSearchParams(new FormData(form, button));
    try {
      const answer = await fetch(form.action, { method: "POST", body, redirect: "manual" });
      if (answer.type !== "opaqueredirect") return;
    } catch {
      return;
    }
    const root = document.documentElement;
    const old = root.dataset.theme;
    for (const source of document.querySelectorAll("picture source")) {
      // The server wrote "all" or "not all" for a chosen theme.
      const dark = old ? (source.media === "all") === (old === "dark") : source.media.includes("dark");
      const scheme = dark ? "dark" : "light";
      source.media = button.value === "system" ? `(prefers-color-scheme: ${scheme})` : button.value === scheme ? "all" : "not all";
    }
    if (button.value === "system") delete root.dataset.theme;
    else root.dataset.theme = button.value;
    for (const b of form.querySelectorAll("button")) b.setAttribute("aria-pressed", b === button);
    menu.open = false;
    menu.querySelector("summary").focus();
  });
}

function filter(menu, input) {
  const status = menu.querySelector("[role=status]");
  const more = status.textContent;
  input.placeholder = "Find a branch or tag";
  input.setAttribute("aria-label", "Find a branch or tag");
  input.addEventListener("input", () => {
    const text = input.value.toLowerCase();
    let shown = 0;
    for (const group of menu.querySelectorAll("section")) {
      let any = false;
      for (const row of group.querySelectorAll("li")) {
        row.hidden = !row.querySelector("bdi").textContent.toLowerCase().includes(text);
        any ||= !row.hidden;
        shown += !row.hidden;
      }
      group.hidden = !any;
    }
    status.textContent = shown ? more : "No name in this list matches. " + more;
    status.hidden = !status.textContent;
  });
}

function copy(menu, input) {
  input.addEventListener("focus", () => input.select());
  if (!navigator.clipboard) return; // The page isn't on https or localhost.
  const button = menu.querySelector("button");
  const status = menu.querySelector("[role=status]");
  button.hidden = false;
  button.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(input.value);
      status.textContent = "Copied";
    } catch {
      input.focus();
      status.textContent = "Can't copy, so the URL is selected";
    }
  });
  menu.addEventListener("toggle", () => { status.textContent = ""; });
}
