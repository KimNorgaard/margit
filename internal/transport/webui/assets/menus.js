// Closes the menus, filters the repositories, branches and tags, finds files while the visitor types,
// copies the clone URL, commands, commit IDs, files and links to them, marks the lines in the
// address, opens storage's approval page in a small window, and changes the theme without a
// new page, which would lose a comment that isn't sent. The server rendered every name and
// link, and the script only hides or shows them, or takes them from the page that the form
// for files opens.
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
  else if (menu.matches(".goto")) find(menu, input);
  else if (input.type === "search") {
    input.placeholder = "Find a branch or tag";
    input.setAttribute("aria-label", "Find a branch or tag");
    filter(menu, input, menu.querySelector("[role=status]").textContent);
  }
  else copy(menu, input);
}

// In a list of repositories, Enter opens the first one that is left.
for (const list of document.querySelectorAll(".overview")) {
  const form = list.querySelector("form");
  form.querySelector("button").hidden = true;
  filter(list, form.querySelector("input"), "");
  form.addEventListener("submit", (e) => {
    e.preventDefault();
    list.querySelector("li:not([hidden]) a")?.click();
  });
}

if (navigator.clipboard) for (const button of document.querySelectorAll("[data-copy]")) {
  const status = document.getElementById("copy-status");
  let timer;
  button.hidden = false;
  button.addEventListener("click", async () => {
    let result = "Copied";
    try {
      const text = button.dataset.copy || document.querySelector(".code code").textContent;
      await navigator.clipboard.writeText(button.dataset.copy.startsWith("/") ? location.origin + text + location.hash : text);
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

for (const code of document.querySelectorAll(".code:has(.mark)")) lines(code);

const note = document.getElementById("approve-note");
if (note) approve(note.previousElementSibling, note, document.getElementById("approve-blocked"));

// Marks the lines that the address names, as in #L3 or #L3-L7. A click on a number names
// that line, and one with shift extends it to a range.
function lines(code) {
  const mark = code.querySelector(".mark");
  // Wrapped lines have an element each, and others have the numbers in a text of their own.
  const wrapped = code.querySelector(".wrapped");
  const rows = wrapped?.querySelectorAll("code > span");
  const numbers = rows ? wrapped.firstElementChild : code.firstElementChild;
  const last = rows ? rows.length : numbers.textContent.split("\n").length - 1;
  const style = getComputedStyle(numbers);
  const height = parseFloat(style.lineHeight);
  const top = parseFloat(style.paddingTop);
  // Where a line starts, from the top of the numbers or, if it is wrapped, of the code.
  const start = (line) => !rows ? top + (line - 1) * height : line > last ? numbers.getBoundingClientRect().bottom - code.getBoundingClientRect().top - code.clientTop : rows[line - 1].getBoundingClientRect().top - code.getBoundingClientRect().top - code.clientTop;
  const clicked = (e) => {
    if (!rows) return Math.min(Math.max(Math.floor((e.clientY - numbers.getBoundingClientRect().top - top) / height) + 1, 1), last);
    const row = e.target.closest(".wrapped code > span");
    if (!row || e.clientX > row.getBoundingClientRect().left + parseFloat(getComputedStyle(row).paddingLeft)) return 0;
    return [...rows].indexOf(row) + 1;
  };
  let first = 0;
  const show = () => {
    const found = /^#L(\d+)(?:-L(\d+))?$/.exec(location.hash);
    const [from, to] = found ? [+found[1], +(found[2] ?? found[1])].sort((a, b) => a - b) : [0, 0];
    mark.hidden = from < 1 || from > last;
    if (mark.hidden) return;
    first ||= from;
    mark.style.top = `${start(from)}px`;
    mark.style.height = `${start(Math.min(to, last) + 1) - start(from)}px`;
  };
  const jump = () => { if (!mark.hidden) mark.scrollIntoView({ block: mark.offsetHeight < innerHeight ? "center" : "start" }); };
  if (rows) wrapped.classList.add("lines");
  else numbers.style.cursor = "pointer";
  numbers.addEventListener("click", (e) => {
    const line = clicked(e);
    if (!line) return;
    if (!e.shiftKey || !first) first = line;
    history.replaceState(null, "", line === first ? `#L${line}` : `#L${Math.min(first, line)}-L${Math.max(first, line)}`);
    show();
  });
  addEventListener("hashchange", () => { first = 0; show(); jump(); });
  if (rows) addEventListener("resize", show);
  show();
  jump();
}

// Opens the link in a small window. If the browser blocks the window, the page stays, because
// it can hold a comment that isn't sent, and shows a plain link that opens in this tab.
function approve(link, note, blocked) {
  note.hidden = false;
  link.setAttribute("aria-describedby", note.id);
  link.addEventListener("click", (e) => {
    if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
    e.preventDefault();

    // With "noopener", open returns null even when it works, which would hide a blocked
    // window. So the window starts empty, and loses its opener before it loads storage's page.
    const opened = window.open("", "_blank", "popup,width=900,height=800");
    blocked.hidden = !!opened;
    if (!opened) return;
    opened.opener = null;
    opened.location.replace(link.href);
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

// Shows the results of the page that the form opens. The t key opens the menu, Enter opens
// the first file, and the button opens the page. See docs/adr/0117-page-updates.md.
function find(menu, input) {
  const form = menu.querySelector("form");
  const list = menu.querySelector("div > div");
  const status = menu.querySelector("[role=status]");
  let timer, request, shown = "";
  const load = async (open) => {
    const { signal } = request = new AbortController();
    const text = input.value;
    let page;
    let failure = "The search didn't work. Use Find files to try again.";
    try {
      const answer = await fetch(`${form.action}?${new URLSearchParams(new FormData(form))}`, { signal });
      if (answer.status === 401) failure = "Your session has ended. Use Find files to sign in again.";
      if (answer.ok) page = new DOMParser().parseFromString(await answer.text(), "text/html");
    } catch {}
    if (signal.aborted) return;
    list.replaceChildren(...(page?.querySelectorAll("#found") ?? []));
    status.textContent = page?.getElementById("found-count")?.textContent ?? failure;
    shown = text;
    if (open) list.querySelector("a")?.click();
  };
  const cancel = () => {
    clearTimeout(timer);
    request?.abort();
  };
  menu.addEventListener("toggle", () => { if (!menu.open) cancel(); });
  input.addEventListener("input", () => {
    cancel();
    if (input.value) timer = setTimeout(load, 200, false);
    else {
      list.replaceChildren();
      status.textContent = shown = "";
    }
  });
  input.addEventListener("keydown", (e) => {
    // Safari reports the Enter that ends an input method's text only by its code, 229.
    if (e.key !== "Enter" || e.isComposing || e.keyCode === 229 || !input.value) return;
    if (e.repeat) return e.preventDefault();
    const first = list.querySelector("a");
    if (shown === input.value && !first) return;
    e.preventDefault();
    if (shown === input.value) return first.click();
    cancel();
    load(true);
  });
  document.addEventListener("keydown", (e) => {
    if (e.key !== "t" || e.ctrlKey || e.metaKey || e.altKey || e.target.closest("input,textarea,select")) return;
    e.preventDefault();
    for (const other of document.querySelectorAll(".menu")) other.open = other === menu;
    input.focus();
  });
}

// Hides the names in list that don't contain the text of input. more is what the status
// says about a list that isn't complete.
function filter(list, input, more) {
  const status = list.querySelector("[role=status]");
  input.addEventListener("input", () => {
    const text = input.value.toLowerCase();
    let shown = 0;
    for (const group of list.querySelectorAll("section")) {
      let any = false;
      for (const row of group.querySelectorAll("li")) {
        row.hidden = !(row.dataset.name ?? row.querySelector("bdi").textContent).toLowerCase().includes(text);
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
