// Closes the menus of a repository page, filters the branches and tags while the
// visitor types, and copies the clone URL. The server rendered every name and link,
// and the script only hides or shows them.
"use strict";
for (const menu of document.querySelectorAll(".menu")) {
  const input = menu.querySelector("input:not([type=hidden])");
  menu.addEventListener("toggle", () => { if (menu.open) input.focus(); });
  menu.addEventListener("keydown", (e) => {
    if (e.key !== "Escape") return;
    menu.open = false;
    menu.querySelector("summary").focus();
  });
  document.addEventListener("click", (e) => { if (!menu.contains(e.target)) menu.open = false; });
  if (input.type === "search") filter(menu, input);
  else copy(menu, input);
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
