// Filters the menu of branches and tags while the visitor types. The server
// rendered every name and link, and this only hides or shows them.
"use strict";
const menu = document.querySelector(".menu");
const input = menu.querySelector("input[type=search]");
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
menu.addEventListener("toggle", () => { if (menu.open) input.focus(); });
menu.addEventListener("keydown", (e) => {
  if (e.key !== "Escape") return;
  menu.open = false;
  menu.querySelector("summary").focus();
});
document.addEventListener("click", (e) => { if (!menu.contains(e.target)) menu.open = false; });
