/* Gextto UI v2 — the only retained client script.
 *
 * HTMX does the requests and swaps; this file only covers the few things that
 * genuinely need the browser: theme and font preferences (localStorage + CSS
 * variables) and an accessible dialog contract for the server-rendered modals
 * (focus trap, Escape, click on the backdrop, focus restore).
 *
 * Keep it dependency-free and small. Everything else is server-side.
 */
(function () {
  "use strict";

  // t() reads the server-injected dictionary (window.__v2i18n); unknown keys fall back to Italian.
  function t(key) { var d = window.__v2i18n; return (d && d[key]) || key; }
  function ed2kCoreName() { return document.documentElement.getAttribute("data-ed2k-core") || "aMule"; }
  function ed2kLabel(key) { return t(key).replace(/aMule/g, ed2kCoreName()); }
  // th() is t() escaped for markup built with innerHTML: a translation is data
  // and must never become HTML.
  function th(key) {
    return t(key).replace(/[&<>"']/g, function (c) {
      return { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c];
    });
  }

  var doc = document.documentElement;

  function storageGet(key) {
    try { return window.localStorage.getItem(key); } catch (error) { return null; }
  }
  function storageSet(key, value) {
    try { window.localStorage.setItem(key, value); } catch (error) { /* storage may be unavailable */ }
  }

  // ---------------------------------------------------------------- theme --
  // The "Tema" dialog lists the hand-tuned themes (dark, light, cream: their
  // own CSS palette) and four-colour themes (editor palettes and the ones saved
  // on the server), painted as data-theme="custom". The active choice is per
  // browser: gextto_theme (mode), gextto_colors (the four colours, read by the
  // inline bootstrap before first paint) and gextto_theme_id (the card).
  var THEME_MODES = ["auto", "dark", "light", "cream", "custom"];
  // "Automatico" is a choice, not a palette: it paints with light or dark and
  // follows the system while the window stays open.
  function systemPrefersLight() {
    return !!(window.matchMedia && window.matchMedia("(prefers-color-scheme: light)").matches);
  }
  function storedColors() {
    try {
      var raw = storageGet("gextto_colors");
      if (!raw) return null;
      var c = JSON.parse(raw);
      if (c && c.bg && c.surface && c.text && c.accent) return c;
    } catch (error) { /* ignore a malformed value */ }
    return null;
  }
  function luminance(hex) {
    var h = String(hex || "").replace("#", "");
    if (h.length === 3) h = h[0] + h[0] + h[1] + h[1] + h[2] + h[2];
    if (h.length !== 6) return 0;
    function lin(v) { return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4); }
    return 0.2126 * lin(parseInt(h.slice(0, 2), 16) / 255) +
      0.7152 * lin(parseInt(h.slice(2, 4), 16) / 255) +
      0.0722 * lin(parseInt(h.slice(4, 6), 16) / 255);
  }
  function contrast(a, b) {
    var x = luminance(a), y = luminance(b);
    return (Math.max(x, y) + 0.05) / (Math.min(x, y) + 0.05);
  }
  // Text on accent-filled buttons: whichever of dark or white reads better.
  function accentOnColor(hex) {
    return contrast(hex, "#04121f") >= contrast(hex, "#ffffff") ? "#04121f" : "#ffffff";
  }
  function applyColors(c) {
    if (!c) return;
    doc.style.setProperty("--c-bg", c.bg);
    doc.style.setProperty("--c-surface", c.surface);
    doc.style.setProperty("--c-text", c.text);
    doc.style.setProperty("--c-accent", c.accent);
    doc.style.setProperty("--c-on-accent", accentOnColor(c.accent));
    if (luminance(c.bg) > 0.4) doc.setAttribute("data-tone", "light"); else doc.removeAttribute("data-tone");
  }
  function clearColors() {
    ["--c-bg", "--c-surface", "--c-text", "--c-accent", "--c-on-accent"].forEach(function (name) {
      doc.style.removeProperty(name);
    });
    doc.removeAttribute("data-tone");
  }
  function setTheme(mode) {
    if (THEME_MODES.indexOf(mode) < 0 || (mode === "custom" && !storedColors())) mode = "dark";
    if (mode === "custom") applyColors(storedColors()); else clearColors();
    doc.setAttribute("data-theme", mode === "auto" ? (systemPrefersLight() ? "light" : "dark") : mode);
    storageSet("gextto_theme", mode);
  }
  if (window.matchMedia) {
    var systemTheme = window.matchMedia("(prefers-color-scheme: light)");
    var onSystemTheme = function () {
      if (storageGet("gextto_theme") === "auto") setTheme("auto");
    };
    if (systemTheme.addEventListener) systemTheme.addEventListener("change", onSystemTheme);
    else if (systemTheme.addListener) systemTheme.addListener(onSystemTheme);
  }
  function storeColors(c) {
    // onAccent and tone are stored so the inline bootstrap paints readable
    // accent buttons and the right status colours on the first frame.
    storageSet("gextto_colors", JSON.stringify({
      bg: c.bg, surface: c.surface, text: c.text, accent: c.accent,
      onAccent: accentOnColor(c.accent), tone: luminance(c.bg) > 0.4 ? "light" : "dark"
    }));
  }
  setTheme(storageGet("gextto_theme") || "dark");

  var THEME_INPUTS = { bg: "v2-color-bg", surface: "v2-color-surface", text: "v2-color-text", accent: "v2-color-accent" };
  function cardColors(input) {
    return { bg: input.getAttribute("data-bg"), surface: input.getAttribute("data-surface"),
      text: input.getAttribute("data-text"), accent: input.getAttribute("data-accent") };
  }
  function editorColors() {
    var c = {};
    for (var key in THEME_INPUTS) {
      var el = document.getElementById(THEME_INPUTS[key]);
      if (!el || !/^#[0-9a-fA-F]{6}$/.test(el.value)) return null;
      c[key] = el.value;
    }
    return c;
  }
  function fillEditor(c) {
    for (var key in THEME_INPUTS) {
      var el = document.getElementById(THEME_INPUTS[key]);
      if (el && c && c[key]) el.value = c[key];
    }
    updateContrastHint();
  }
  function updateContrastHint() {
    var hint = document.getElementById("v2-theme-contrast");
    var c = editorColors();
    if (!hint || !c) return;
    var message = "";
    if (Math.min(contrast(c.text, c.bg), contrast(c.text, c.surface)) < 4.5) {
      message = t("Contrasto basso: il testo potrebbe essere difficile da leggere.");
    } else if (contrast(c.accent, c.surface) < 3) {
      message = t("Contrasto basso: l’accento si distingue poco dai pannelli.");
    }
    if (hint.textContent !== message) hint.textContent = message;
  }
  function selectThemeCard(input) {
    var c = cardColors(input);
    var mode = input.getAttribute("data-theme-mode");
    if (mode === "custom") storeColors(c);
    storageSet("gextto_theme_id", input.value);
    setTheme(mode);
    fillEditor(c);
    var name = document.getElementById("v2-theme-name");
    if (name) name.value = input.value.indexOf("saved:") === 0 ? input.value.slice(6) : "";
  }
  function editThemeColors() {
    var c = editorColors();
    if (!c) return;
    storeColors(c);
    storageSet("gextto_theme_id", "");
    setTheme("custom");
    var cards = document.querySelectorAll('.theme-modal input[name="v2-theme"]');
    for (var i = 0; i < cards.length; i++) cards[i].checked = false;
    updateContrastHint();
  }
  // Runs after the dialog is swapped in: marks the active card (or the one
  // just saved) and seeds the editor with the colours on screen.
  function initThemeModal() {
    var modal = document.querySelector(".theme-modal");
    if (!modal) return;
    var cards = modal.querySelectorAll('input[name="v2-theme"]');
    var wanted = modal.getAttribute("data-theme-selected") || storageGet("gextto_theme_id") || "";
    if (!wanted) {
      var active = storageGet("gextto_theme") || "";
      wanted = active === "auto" ? "auto" : (doc.getAttribute("data-theme") !== "custom" ? doc.getAttribute("data-theme") : "");
    }
    for (var i = 0; i < cards.length; i++) {
      if (cards[i].value === wanted) {
        cards[i].checked = true;
        if (modal.getAttribute("data-theme-selected")) { selectThemeCard(cards[i]); return; }
        fillEditor(cardColors(cards[i]));
        if (wanted.indexOf("saved:") === 0) document.getElementById("v2-theme-name").value = wanted.slice(6);
        return;
      }
    }
    fillEditor(storedColors() || { bg: "#0b0c0f", surface: "#131419", text: "#eef0f4", accent: "#3ddc97" });
  }
  document.addEventListener("change", function (event) {
    var target = event.target;
    if (target && (target.name === "v2-theme" || target.name === "v2-theme-quick") && target.checked) selectThemeCard(target);
  });

  // The "Aspetto" menu shows which of the four themes is active: the choice is
  // stored per browser, so the card is marked from storage when it opens.
  // The panel hangs from its button and must not leave the window: it opens to
  // the right when there is room and flips to the button's right edge when the
  // button sits at the far right of the bar (the Dashboard summary pushes it
  // there). Without this it was cut by the window edge.
  function placeAppearancePanel(menu) {
    var panel = menu.querySelector(".appearance-panel");
    if (!panel) return;
    panel.style.left = "0px";
    panel.style.right = "auto";
    var box = menu.getBoundingClientRect();
    var width = panel.offsetWidth || 360;
    var margin = 12;
    if (box.left + width <= window.innerWidth - margin) return;
    var left = box.width - width;
    if (box.left + left < margin) left = margin - box.left;
    panel.style.left = Math.round(left) + "px";
  }
  window.addEventListener("resize", function () {
    var open = document.querySelector(".appearance-menu[open]");
    if (open) placeAppearancePanel(open);
  });

  function syncAppearanceMenu() {
    var panel = document.querySelector(".appearance-panel");
    if (!panel) return;
    var stored = storageGet("gextto_theme") || "";
    var id = storageGet("gextto_theme_id") || "";
    if (!id) id = stored === "auto" ? "auto" : (doc.getAttribute("data-theme") || "");
    var cards = panel.querySelectorAll('input[name="v2-theme-quick"]');
    for (var i = 0; i < cards.length; i++) cards[i].checked = cards[i].value === id;
  }
  document.addEventListener("toggle", function (event) {
    var menu = event.target;
    if (!menu || !menu.classList || !menu.classList.contains("appearance-menu")) return;
    if (!menu.open) return;
    syncAppearanceMenu();
    placeAppearancePanel(menu);
  }, true);
  syncAppearanceMenu();
  document.addEventListener("input", function (event) {
    var target = event.target;
    if (target && target.type === "color" && target.closest && target.closest(".theme-editor")) editThemeColors();
  });

  // ----------------------------------------------------------- font scale --
  function readScale() {
    var value = parseInt(storageGet("gextto_font_scale") || "100", 10);
    if (!isFinite(value)) value = 100;
    return Math.min(140, Math.max(85, value));
  }
  function setScale(percent) {
    percent = Math.min(140, Math.max(85, percent));
    doc.style.fontSize = (17 * percent / 100) + "px";
    storageSet("gextto_font_scale", String(percent));
    var labels = document.querySelectorAll("[data-font-label]");
    for (var i = 0; i < labels.length; i++) labels[i].textContent = t("Testo ") + percent + "%";
  }
  setScale(readScale());

  // ---------------------------------------------------------- font family --
  // Geist ships with Gextto (static/geist-*.woff2) and is the default; the
  // others are the fonts the browser already has.
  var presets = {
    geist: '"Geist", -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, system-ui, sans-serif',
    system: '-apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, system-ui, sans-serif',
    sans: "sans-serif",
    serif: "serif",
    mono: "monospace"
  };
  function readFamily() {
    var value = storageGet("gextto_font_family") || "geist";
    if (presets[value] || value.indexOf("local:") === 0) return value;
    return "geist";
  }
  function fontFamilyCSS(value) {
    if (presets[value]) return presets[value];
    if (value.indexOf("local:") === 0 && value.length > 6) {
      var name = value.slice(6).slice(0, 160).replace(/[\\"]/g, "").replace(/[\r\n]/g, " ");
      return '"' + name + '", system-ui, sans-serif';
    }
    return presets.geist;
  }
  function setFamily(value, persist) {
    if (!presets[value] && value.indexOf("local:") !== 0) value = "geist";
    doc.style.setProperty("--ui-font-family", fontFamilyCSS(value));
    if (persist !== false) storageSet("gextto_font_family", value);
  }
  setFamily(readFamily(), false);

  // ------------------------------------------------ settings filter --------
  // «Solo modificate»: hide the rows still at their default. The hiding itself
  // is pure CSS on the row classes/attributes, so it keeps working after an
  // HTMX save and while a change is still unsaved, without re-running here.
  (function () {
    var toggle = document.querySelector("[data-v2-only-modified]");
    if (!toggle) return;
    function apply(on) {
      doc.classList.toggle("settings-only-modified", on);
      toggle.checked = on;
      storageSet("gextto_settings_only_modified", on ? "1" : "0");
    }
    apply(storageGet("gextto_settings_only_modified") === "1");
    toggle.addEventListener("change", function () { apply(toggle.checked); });
  }());

  // ------------------------------------------------------ mobile navigation --
  // The system group is a real control on phones, not just a visual label.
  function setSystemMenu(open) {
    var group = document.getElementById("app-system-menu");
    var toggle = document.querySelector("[data-mobile-system-toggle]");
    var backdrop = document.getElementById("app-system-backdrop");
    if (!group || !toggle) return;
    group.classList.toggle("open", open);
    toggle.setAttribute("aria-expanded", open ? "true" : "false");
    var indicator = toggle.querySelector(".nav-more-indicator");
    if (indicator) indicator.textContent = open ? "−" : "＋";
    if (backdrop) backdrop.hidden = !open;
  }
  // On a phone the menu is a panel over the page: never open it by itself
  // (the server marks it open on the pages it contains, for the sidebar).
  function isPhone() { return window.matchMedia && window.matchMedia("(max-width: 560px)").matches; }
  var systemGroup = document.getElementById("app-system-menu");
  if (systemGroup) setSystemMenu(systemGroup.classList.contains("open") && !isPhone());

  document.addEventListener("click", function (event) {
    if (event.target && event.target.id === "app-system-backdrop") {
      setSystemMenu(false);
      return;
    }
    var toggle = event.target.closest && event.target.closest("[data-mobile-system-toggle]");
    if (toggle) {
      var group = document.getElementById("app-system-menu");
      setSystemMenu(!(group && group.classList.contains("open")));
      return;
    }
    var group = document.getElementById("app-system-menu");
    if (group && group.classList.contains("open") && !event.target.closest("#app-system-menu")) {
      setSystemMenu(false);
    }
  });

  // ------------------------------------------------ collapsible panels -----
  // `data-mobile-collapse` panels (the add-torrent form, …) are expanded on
  // desktop and collapsed on small screens, as the attribute name says.
  (function () {
    if (!window.matchMedia || !window.matchMedia("(min-width: 901px)").matches) return;
    var panels = document.querySelectorAll("details[data-mobile-collapse]");
    for (var i = 0; i < panels.length; i++) panels[i].open = true;
  }());

  // -------------------------------- the setting reached from a search -----
  // A result of the settings search deep-links to one row: it may live in a
  // collapsed group or be hidden by a dependency, so it is brought into view
  // and flashed. This runs on the page as it arrives and again after a content
  // swap (the «Aggiorna» button, a new search): only the markup that carries
  // data-highlight asks for it, once.
  function revealHighlightedSetting(root) {
    var body = null;
    if (root && root.matches && root.matches("[data-highlight]")) body = root;
    if (!body && root && root.querySelector) body = root.querySelector("[data-highlight]");
    if (!body) body = document.querySelector("[data-highlight]");
    if (!body) return;
    var key = body.getAttribute("data-highlight");
    if (!key || body.getAttribute("data-highlight-done") === key) return;
    var row = document.getElementById("v2-setting-" + key);
    if (!row) return;
    body.setAttribute("data-highlight-done", key);
    row.hidden = false;
    var group = row.closest("details");
    if (group) group.open = true;
    try {
      if (location.hash !== "#v2-setting-" + key) history.replaceState(null, "", "#v2-setting-" + key);
    } catch (error) { /* history may be unavailable */ }
    var still = window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches;
    row.scrollIntoView({ block: "center", behavior: still ? "auto" : "smooth" });
    var control = row.querySelector("input:not([type=hidden]),select,textarea");
    if (control) control.focus({ preventScroll: true });
    row.classList.add("setting-flash");
    window.setTimeout(function () { row.classList.remove("setting-flash"); }, 2500);
  }
  // The page's own controls initialise on the same event and one of them sets
  // the switches above this row: the reveal runs just after them, so the focus
  // it takes is the last one.
  // Archive seed/leech column: the counts exist only for the page shown and
  // arrive after the table, so this column is sorted in the browser, on the
  // rows of the page, and sorted again as the counts arrive. Seeds first, then
  // leechers; a row without a number («- / -», «?», the lock, a dash, or a
  // count still on its way) goes to the bottom in either direction.
  function swarmSortValue(cell) {
    var text = cell ? cell.textContent : "";
    var match = /(\d+)\s*\/\s*(\d+)/.exec(text);
    if (!match) return null;
    return [parseInt(match[1], 10), parseInt(match[2], 10)];
  }
  function sortSwarmColumn(table) {
    var direction = table.getAttribute("data-v2-swarm-sorted");
    var header = table.querySelector("th [data-v2-swarm-sort]");
    var body = table.tBodies && table.tBodies[0];
    if (!direction || !header || !body) return;
    var index = header.closest("th").cellIndex;
    var rows = Array.prototype.slice.call(body.rows).filter(function (row) { return row.cells.length > index; });
    rows.forEach(function (row, position) { if (!row.hasAttribute("data-v2-swarm-order")) row.setAttribute("data-v2-swarm-order", position); });
    var sign = direction === "descending" ? -1 : 1;
    rows.sort(function (a, b) {
      var left = swarmSortValue(a.cells[index]), right = swarmSortValue(b.cells[index]);
      if (left && !right) return -1;
      if (!left && right) return 1;
      if (left && right) {
        if (left[0] !== right[0]) return sign * (left[0] - right[0]);
        if (left[1] !== right[1]) return sign * (left[1] - right[1]);
      }
      return parseInt(a.getAttribute("data-v2-swarm-order"), 10) - parseInt(b.getAttribute("data-v2-swarm-order"), 10);
    });
    rows.forEach(function (row) { body.appendChild(row); });
  }
  document.addEventListener("click", function (event) {
    var button = event.target.closest && event.target.closest("[data-v2-swarm-sort]");
    if (!button) return;
    var th = button.closest("th");
    var table = button.closest("table");
    if (!th || !table) return;
    var next = th.getAttribute("aria-sort") === "descending" ? "ascending" : "descending";
    Array.prototype.forEach.call(table.querySelectorAll("thead th[aria-sort]"), function (other) { other.removeAttribute("aria-sort"); });
    Array.prototype.forEach.call(table.querySelectorAll("thead .table-sort-button:not([data-v2-swarm-sort])"), function (other) {
      // The server's own sort arrow no longer describes the rows.
      var last = other.lastChild;
      if (last && last.nodeType === 3) last.textContent = last.textContent.replace(/ [▲▼]$/, "");
    });
    th.setAttribute("aria-sort", next);
    var arrow = button.querySelector(".swarm-sort-arrow");
    if (arrow) arrow.textContent = next === "descending" ? " ▼" : " ▲";
    table.setAttribute("data-v2-swarm-sorted", next);
    sortSwarmColumn(table);
  });
  var swarmResort = null;
  // A batch of counts swaps its cells out of band and settles on its hidden
  // loader: sort again every table the operator sorted by this column.
  document.addEventListener("htmx:afterSettle", function () {
    var tables = document.querySelectorAll("table[data-v2-swarm-sorted]");
    if (!tables.length) return;
    clearTimeout(swarmResort);
    swarmResort = setTimeout(function () { Array.prototype.forEach.call(tables, sortSwarmColumn); }, 50);
  });

  document.addEventListener("DOMContentLoaded", function () {
    window.setTimeout(function () { revealHighlightedSetting(document); }, 0);
  });
  document.addEventListener("htmx:afterSwap", function (event) { revealHighlightedSetting(event.target); });

  // ------------------------------------------------ torrent detail tabs --
  // HTMX replaces only the panel content. Keep the persistent tab bar in sync
  // with the panel requested by the user.
  document.addEventListener("click", function (event) {
    var tab = event.target.closest && event.target.closest("[data-v2-detail-tab]");
    if (!tab) return;
    var tablist = tab.closest('[role="tablist"]');
    if (!tablist) return;
    var tabs = tablist.querySelectorAll("[data-v2-detail-tab]");
    for (var i = 0; i < tabs.length; i++) {
      var active = tabs[i] === tab;
      tabs[i].classList.toggle("primary", active);
      tabs[i].setAttribute("aria-selected", active ? "true" : "false");
      tabs[i].setAttribute("tabindex", active ? "0" : "-1");
    }
    var panel = document.getElementById("v2-detail-panel");
    if (panel) panel.setAttribute("aria-labelledby", tab.id);
  });

  // A tablist is one tab stop: the arrow keys move between tabs and activate
  // them, as a screen reader expects. Clicking still works for mouse users.
  document.addEventListener("keydown", function (event) {
    if (["ArrowLeft", "ArrowRight", "Home", "End"].indexOf(event.key) < 0) return;
    // Every tablist follows the same pattern: one tab stop, arrows move and
    // activate. This covers the detail drawer and the page tabs (Health too).
    var tab = event.target.closest && event.target.closest('[role="tab"]');
    if (!tab) return;
    var tablist = tab.closest('[role="tablist"]');
    if (!tablist) return;
    var tabs = Array.prototype.slice.call(tablist.querySelectorAll('[role="tab"]'));
    var i = tabs.indexOf(tab);
    if (i < 0) return;
    var next = i;
    if (event.key === "ArrowRight") next = (i + 1) % tabs.length;
    else if (event.key === "ArrowLeft") next = (i - 1 + tabs.length) % tabs.length;
    else if (event.key === "Home") next = 0;
    else next = tabs.length - 1;
    event.preventDefault();
    tabs[next].focus();
    tabs[next].click();
  });

  document.addEventListener("keydown", function (event) {
    if (event.key !== "Escape") return;
    // The add-torrent panel floats over the page: Escape closes it first, the
    // way it closes a dialog, and the button that opened it keeps the focus.
    var addPanel = document.getElementById("v2-add-torrent");
    if (addPanel && addPanel.hasAttribute("open")) {
      closeAddTorrent();
      return;
    }
    var group = document.getElementById("app-system-menu");
    if (group && group.classList.contains("open")) {
      setSystemMenu(false);
      var toggle = document.querySelector("[data-mobile-system-toggle]");
      if (toggle) toggle.focus();
    }
    setAppMenu(false);
  });

  // -------------------------------------------------------------- dialogs --
  var activeDialog = null;
  var activeOpener = null;

  function focusables(root) {
    var nodes = root.querySelectorAll(
      'a[href],button:not([disabled]),input:not([disabled]),select:not([disabled]),textarea:not([disabled]),[tabindex]:not([tabindex="-1"])'
    );
    return Array.prototype.filter.call(nodes, function (node) {
      return !node.hidden && (node.offsetWidth || node.offsetHeight || node.getClientRects().length);
    });
  }
  function openDialog(overlay, opener) {
    activeDialog = overlay;
    activeOpener = opener || document.activeElement;
    var list = focusables(overlay);
    var target = list[0] || overlay;
    if (!target.matches("input,select,textarea,button,a") && !target.hasAttribute("tabindex")) target.tabIndex = -1;
    window.setTimeout(function () { try { target.focus(); } catch (error) { /* ignore */ } }, 0);
  }
  function restoreFocus() {
    if (activeOpener && document.contains(activeOpener) && !activeOpener.disabled) {
      try { activeOpener.focus(); } catch (error) { /* ignore */ }
    }
    activeOpener = null;
  }
  function closeDialog() {
    var modal = document.getElementById("v2-modal");
    if (modal) modal.innerHTML = "";
    activeDialog = null;
    restoreFocus();
  }
  function scanModal() {
    var modal = document.getElementById("v2-modal");
    if (!modal) return;
    var overlay = modal.querySelector(".overlay");
    if (overlay) {
      if (overlay !== activeDialog) openDialog(overlay, document.activeElement);
      return;
    }
    if (activeDialog) {
      activeDialog = null;
      restoreFocus();
    }
  }

  // ----------------------------------------------- peer column sorting --
  // The detail panel is replaced by HTMX on every refresh: the sort is kept
  // here and re-applied after each swap, so refreshing does not reset it.
  var v2PeerSort = { col: -1, dir: "asc" };

  function sortValue(cell) {
    if (!cell) return "";
    var raw = cell.getAttribute("data-sort-value");
    return raw !== null ? raw : (cell.textContent || "").trim();
  }

  function v2ApplyPeerSort(root) {
    var table = root && root.matches && root.matches("[data-v2-peers-table]")
      ? root : (root || document).querySelector("[data-v2-peers-table]");
    if (!table || !table.tBodies.length) return;
    var body = table.tBodies[0];
    if (v2PeerSort.col >= 0) {
      var rows = Array.prototype.slice.call(body.rows);
      rows.sort(function (a, b) {
        var x = sortValue(a.cells[v2PeerSort.col]);
        var y = sortValue(b.cells[v2PeerSort.col]);
        var nx = Number(x), ny = Number(y);
        var cmp = x !== "" && y !== "" && !isNaN(nx) && !isNaN(ny)
          ? nx - ny : String(x).localeCompare(String(y));
        return v2PeerSort.dir === "desc" ? -cmp : cmp;
      });
      rows.forEach(function (row) { body.appendChild(row); });
    }
    table.querySelectorAll("[data-v2-peer-sort]").forEach(function (button) {
      var active = Number(button.getAttribute("data-col")) === v2PeerSort.col;
      var th = button.closest("th");
      if (th) th.setAttribute("aria-sort", active
        ? (v2PeerSort.dir === "desc" ? "descending" : "ascending") : "none");
      var arrow = button.querySelector("[data-v2-peer-arrow]");
      if (arrow) arrow.textContent = active ? (v2PeerSort.dir === "desc" ? "↓" : "↑") : "↕";
    });
  }

  document.addEventListener("click", function (event) {
    var button = event.target.closest && event.target.closest("[data-v2-peer-sort]");
    if (!button) return;
    var col = Number(button.getAttribute("data-col"));
    if (v2PeerSort.col === col) {
      v2PeerSort.dir = v2PeerSort.dir === "asc" ? "desc" : "asc";
    } else {
      v2PeerSort.col = col;
      v2PeerSort.dir = "asc";
    }
    v2ApplyPeerSort(button.closest("[data-v2-peers-table]") || document);
  });

  document.addEventListener("htmx:afterSwap", function (event) {
    if (!event.target) return;
    var panel = event.target.id === "v2-detail-panel" ? event.target
      : (event.target.querySelector && event.target.querySelector("#v2-detail-panel"));
    if (panel) v2ApplyPeerSort(panel);
  });

  // ----------------------------------------------- torrent detail drawer --
  // The torrent detail opens as a bottom drawer (like gx-core) instead of a
  // centered modal, so the list stays visible while it is open. It is not
  // modal: focus moves in and is restored on close, but is not trapped.
  // The row that opened the drawer is replaced by the five-second refresh.
  // Keep its id, not the node: after the swap the old element is detached and
  // focusing it would leave the focus on <body> when the drawer is closed.
  var detailDrawerOpenerId = null;

  function openDetailDrawer() {
    var drawer = document.getElementById("v2-detail-drawer");
    if (!drawer) return;
    drawer.hidden = false;
    var close = drawer.querySelector("[data-v2-detail-close]");
    if (close) { try { close.focus(); } catch (error) { /* ignore */ } }
    // The frame sits in the page above the download history: bring it into
    // view rather than covering the content like an overlay. On a phone it is
    // a sheet anchored to the screen (see v2.css) and there is nothing to
    // scroll to: the row that opened it has to stay where it is, or tapping a
    // torrent in the middle of the list throws the page to the bottom.
    var fixed = false;
    try { fixed = window.getComputedStyle(drawer).position === "fixed"; } catch (error) { /* ignore */ }
    if (!fixed) { try { drawer.scrollIntoView({ block: "nearest" }); } catch (error) { /* ignore */ } }
  }

  function closeDetailDrawer() {
    var drawer = document.getElementById("v2-detail-drawer");
    if (!drawer || drawer.hidden) return;
    drawer.hidden = true;
    drawer.innerHTML = "";
    var opener = detailDrawerOpenerId ? document.getElementById(detailDrawerOpenerId) : null;
    if (opener && !opener.disabled) {
      try { opener.focus(); } catch (error) { /* ignore */ }
    }
    detailDrawerOpenerId = null;
  }
  window.gexttoCloseDetailDrawer = closeDetailDrawer;

  document.addEventListener("keydown", function (event) {
    if (event.key !== "Escape" || activeDialog) return;
    var drawer = document.getElementById("v2-detail-drawer");
    if (drawer && !drawer.hidden) { event.preventDefault(); closeDetailDrawer(); }
  });

  document.addEventListener("click", function (event) {
    if (!event.target.closest) return;
    if (event.target.closest("[data-v2-detail-close]")) {
      event.preventDefault();
      closeDetailDrawer();
      return;
    }
    // The torrent name button and the row itself open the same drawer: keep the
    // opener so focus returns to where the user was.
    var openBtn = event.target.closest("button[hx-get*='/downloads/detail']");
    if (openBtn) { detailDrawerOpenerId = openBtn.id || null; return; }
    // Anything interactive keeps its own meaning: the row opens the drawer only
    // from a "dead" area. <summary> matters as much as <button>: the row menu
    // is a <details> whose head is a summary, and the icon inside it is a plain
    // element, so without it a click on ⋯ opened the detail drawer.
    if (event.target.closest("button, a, input, select, textarea, label, summary, details")) return;
    var row = event.target.closest("tr[data-hash]");
    if (!row) return;
    var open = row.querySelector("button[hx-get*='/downloads/detail']");
    if (!open) return;
    detailDrawerOpenerId = open.id || null;
    open.click();
  });

  document.addEventListener("keydown", function (event) {
    if (!activeDialog || !document.contains(activeDialog)) return;
    if (event.key === "Escape") {
      event.preventDefault();
      if (activeDialog.id === "v2-browse-overlay") { closeFolderBrowser(); return; }
      if (activeDialog.id === "v2-font-overlay") { closeFontPicker(); return; }
      closeDialog();
      return;
    }
    if (event.key !== "Tab") return;
    var list = focusables(activeDialog);
    if (!list.length) { event.preventDefault(); return; }
    var first = list[0];
    var last = list[list.length - 1];
    if (event.shiftKey && document.activeElement === first) { event.preventDefault(); last.focus(); }
    else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first.focus(); }
  }, true);

  document.addEventListener("click", function (event) {
    if (!activeDialog) return;
    if (event.target === activeDialog && activeDialog.id === "v2-browse-overlay") { closeFolderBrowser(); return; }
    if (event.target === activeDialog && activeDialog.id !== "v2-font-overlay") { closeDialog(); return; }
    if (event.target === activeDialog && activeDialog.id === "v2-font-overlay") closeFontPicker();
  }, true);

  function updateTorrentSelection() {
    var selected = document.querySelectorAll("[data-v2-select]:checked");
    // On a phone the bulk actions appear only while something is selected.
    var downloadsView = document.querySelector(".downloads-view");
    if (downloadsView) downloadsView.classList.toggle("has-selection", selected.length > 0);
    var label = document.querySelector("[data-v2-selected-count]");
    if (label) label.textContent = selected.length + " " + t("selezionati");
    var all = document.querySelector("[data-v2-select-all]");
    var rows = document.querySelectorAll("[data-v2-select]");
    if (all) all.checked = rows.length > 0 && selected.length === rows.length;
  }

  var logsFollow = true;
  var pausedLogScrollTop = null;
  var isLogSelecting = false;

  function hasLogSelection() {
    var sel = window.getSelection();
    if (!sel || sel.isCollapsed || sel.rangeCount === 0) return false;
    var logView = document.getElementById("v2-logs-view");
    if (!logView) return false;
    try {
      for (var i = 0; i < sel.rangeCount; i++) {
        var range = sel.getRangeAt(i);
        var ancestor = range.commonAncestorContainer;
        if (ancestor && (ancestor === logView || logView.contains(ancestor))) {
          return true;
        }
      }
    } catch (e) {
      return false;
    }
    return false;
  }

  function canPollLogs() {
    return !document.hidden && logsFollow && !isLogSelecting && !hasLogSelection();
  }
  window.gexttoCanPollLogs = canPollLogs;

  // Nothing polls while the tab is in the background: this machine runs Gextto
  // and should not be woken for a page nobody is looking at. htmx asks this
  // condition before every periodic request; the elements marked
  // data-v2-poll catch up at once when the tab comes back.
  function canPoll() { return !document.hidden; }
  window.gexttoCanPoll = canPoll;
  document.addEventListener("visibilitychange", function () {
    if (document.hidden || !window.htmx) return;
    var polled = document.querySelectorAll("[data-v2-poll]");
    for (var i = 0; i < polled.length; i++) window.htmx.trigger(polled[i], "v2wake");
  });

  // The archive holds hundreds of thousands of rows, so its toolbar searches
  // live while typing. Two cases are left to the explicit "Cerca" button: the
  // "web" tick would start an online indexer/web search on every keystroke,
  // and very short terms (one or two characters) match a huge share of the
  // table, so the FTS prefix query would still have to count every hit. From
  // three characters on it is a cheap local FTS query and is fired
  // immediately. An empty term reloads the full first page.
  function archiveLiveAllowed(form, event) {
    // Ticking «Mostra seed/leech» redraws the page at once (the archive is
    // local, the counts follow); the other boxes wait for Cerca.
    if (event && event.target && event.target.type === "checkbox" && event.target.name !== "swarm") return false;
    var web = form && form.querySelector ? form.querySelector('input[name="web"]') : null;
    if (web && web.checked) return false;
    // An eD2k search through aMule takes seconds too: only on Cerca.
    var ed2k = form && form.querySelector ? form.querySelector('input[name="ed2k"]') : null;
    if (ed2k && ed2k.checked) return false;
    var input = form && form.querySelector ? form.querySelector('input[name="q"]') : null;
    var term = String(input && input.value || "").trim();
    return term.length === 0 || term.length >= 3;
  }
  window.gexttoArchiveLiveAllowed = archiveLiveAllowed;

  document.addEventListener("mousedown", function (event) {
    var logView = document.getElementById("v2-logs-view");
    if (logView && (event.target === logView || logView.contains(event.target))) {
      isLogSelecting = true;
    }
  }, true);
  document.addEventListener("mouseup", function () {
    isLogSelecting = false;
  }, true);
  document.addEventListener("touchstart", function (event) {
    var logView = document.getElementById("v2-logs-view");
    if (logView && (event.target === logView || logView.contains(event.target))) {
      isLogSelecting = true;
    }
  }, { passive: true, capture: true });
  document.addEventListener("touchend", function () {
    isLogSelecting = false;
  }, { passive: true, capture: true });

  function updateLogsFollowButton() {
    var button = document.querySelector("[data-v2-logs-follow]");
    if (button) button.textContent = logsFollow ? t("⏸ Ferma scorrimento") : t("▶ Segui ultime righe");
  }

  // Every interactive field gets at least a localized native tooltip. Pages
  // rendered by HTMX can add controls after the initial load, so this is
  // deliberately idempotent and runs after every swap. Explicit, explanatory
  // titles remain untouched.
  function ensureTooltips(root) {
    root = root || document;
    var nodes = root.querySelectorAll ? root.querySelectorAll('button,a.btn,input:not([type="hidden"]),select,textarea') : [];
    for (var i = 0; i < nodes.length; i++) {
      var node = nodes[i];
      if (node.disabled) continue;
      // A translated server-side title is more useful than the visible label.
      // If the active language is not Italian and the title was not translated
      // by the catalog, replace it with a label/aria description below rather
      // than exposing an Italian tooltip in another locale.
      if (document.documentElement.lang && document.documentElement.lang !== "it" && !node.hasAttribute("data-v2-title-translated")) {
        node.removeAttribute("title");
      }
      if (String(node.getAttribute("title") || "").trim()) continue;
      var text = node.getAttribute("aria-label") || node.getAttribute("placeholder") || "";
      if (!text) {
        var label = node.closest && node.closest("label");
        var labelText = label && label.querySelector("span:not(.sr-only)");
        text = labelText ? labelText.textContent : (label ? label.textContent : node.textContent);
      }
      text = String(text || "").replace(/\s+/g, " ").trim();
      if (!text) {
        if (node.matches("select")) text = t("Seleziona un valore");
        else if (node.matches("textarea,input")) text = t("Inserisci un valore");
        else text = t("Esegui azione");
      }
      node.setAttribute("title", text);
    }
  }

  // ------------------------------------------------------- dashboard search --
  // Match the classic/rextto layout: results stay below the form, the local
  // archive is rendered first, and a second request fills the same table.
  var dashboardSearchToken = 0;
  function searchBytes(value) {
    var number = Number(value || 0);
    if (!isFinite(number) || number <= 0) return "0 B";
    var units = ["B", "KB", "MB", "GB", "TB"];
    var index = 0;
    while (number >= 1024 && index < units.length - 1) { number /= 1024; index++; }
    return (index ? number.toFixed(1) : Math.round(number)) + " " + units[index];
  }
  function dashboardSearchRequest(path, query, kad) {
    return fetch(path, {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ query: query, kad: !!kad })
    }).then(function (response) {
      return response.json().then(function (data) {
        if (!response.ok) throw new Error(data.error || t("Ricerca non riuscita"));
        return data;
      });
    });
  }
  function renderDashboardSearchResults(panel, releases) {
    panel._searchItems = releases || [];
    var root = panel.querySelector("[data-v2-search-body]");
    var filter = panel.querySelector("[data-v2-dashboard-search-filter]");
    var count = panel.querySelector("[data-v2-search-count]");
    var terms = String(filter.value || "").trim().toLowerCase().split(/\s+/).filter(Boolean);
    var visible = terms.length ? panel._searchItems.filter(function (release) {
      var quality = release.quality || {};
      var text = (String(release.title || "") + " " + String(release.source || "") + " " + String(quality.resolution || "") + " " + String(quality.codec || "")).toLowerCase();
      return terms.every(function (term) { return term.charAt(0) === "-" ? text.indexOf(term.slice(1)) < 0 : text.indexOf(term) >= 0; });
    }) : panel._searchItems;
    var resultWord = panel._searchItems.length === 1 ? t("1 risultato trovato") : t("risultati trovati");
    count.textContent = (terms.length ? visible.length + "/" + panel._searchItems.length : panel._searchItems.length) + " " + resultWord;
    root.textContent = "";
    if (!releases.length) {
      var emptyRow = document.createElement("tr");
      var emptyCell = document.createElement("td");
      emptyCell.className = "muted";
      emptyCell.colSpan = 4;
      emptyCell.textContent = terms.length ? t("Nessun risultato con questo filtro.") : t("Nessun risultato compatibile.");
      emptyRow.appendChild(emptyCell);
      root.appendChild(emptyRow);
      return;
    }
    if (!visible.length) {
      var noMatch = document.createElement("tr");
      var noMatchCell = document.createElement("td");
      noMatchCell.className = "muted";
      noMatchCell.colSpan = 4;
      noMatchCell.textContent = t("Nessun risultato con questo filtro.");
      noMatch.appendChild(noMatchCell);
      root.appendChild(noMatch);
      return;
    }
    visible.forEach(function (release) {
      var row = document.createElement("tr");
      var isEd2k = release.network === "ed2k" || !!release.ed2k_link;
      var title = document.createElement("td");
      title.className = "release-title truncate";
      title.title = String(release.title || "");
      title.textContent = String(release.title || "—");
      row.appendChild(title);
      [isEd2k ? "eD2k/Kad" : (release.source || "—"), release.score || 0].forEach(function (value) {
        var cell = document.createElement("td");
        cell.textContent = String(value);
        row.appendChild(cell);
      });
      if (isEd2k) {
        var badge = document.createElement("span");
        badge.className = "badge";
        badge.title = t("Fonti eD2k");
        badge.textContent = String(release.sources || 0);
        row.children[1].appendChild(document.createTextNode(" "));
        row.children[1].appendChild(badge);
      }
      var actions = document.createElement("td");
      actions.className = "row-actions";
      var add = document.createElement("button");
      add.className = "btn sm primary";
      add.type = "button";
      add.textContent = t("Aggiungi");
      add.title = isEd2k ? ed2kLabel("Scarica con aMule") : t("Accoda questa release");
      add.addEventListener("click", function () {
        add.disabled = true;
        var form = new URLSearchParams();
        form.set("release", JSON.stringify(release));
        form.set("redirect", "/?view=dashboard");
        fetch("/search/add", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/x-www-form-urlencoded" }, body: form.toString() })
          .then(function (response) { if (!response.ok) throw new Error(t("Impossibile accodare la release")); add.textContent = t("Accodata"); })
          .catch(function (error) { add.disabled = false; add.textContent = error.message; });
      });
      actions.appendChild(add);
      var copy = document.createElement("button");
      copy.className = "btn sm";
      copy.type = "button";
      copy.textContent = t("Copia");
      copy.title = isEd2k ? t("Copia il link eD2k negli appunti") : t("Copia il magnet negli appunti");
      copy.addEventListener("click", function () {
        var value = isEd2k ? String(release.ed2k_link || "") : String(release.magnet || "");
        if (!navigator.clipboard || !value) return;
        navigator.clipboard.writeText(value).then(function () { copy.textContent = isEd2k ? t("Link eD2k copiato") : t("Copiato"); });
      });
      actions.appendChild(copy);
      row.appendChild(actions);
      root.appendChild(row);
    });
  }
  document.addEventListener("submit", function (event) {
    var form = event.target.closest && event.target.closest("[data-v2-dashboard-search]");
    if (!form) return;
    event.preventDefault();
    var input = form.querySelector("input[name=q]");
    var query = String(input && input.value || "").trim();
    if (!query) return;
    var kadInput = form.querySelector("[data-v2-dashboard-search-kad]");
    var kad = !!(kadInput && kadInput.checked);
    var token = ++dashboardSearchToken;
    var panel = form.closest(".dashboard-search-panel");
    var filter = panel.querySelector("[data-v2-dashboard-search-filter]");
    var status = panel.querySelector("[data-v2-search-status]");
    filter.disabled = false;
    filter.value = "";
    status.textContent = t("Ricerca nell’archivio…");
    panel.querySelector("[data-v2-search-body]").innerHTML = '<tr><td class="muted" colspan="4">' + th("Ricerca nell’archivio…") + '</td></tr>';
    var fullDone = false;
    dashboardSearchRequest("/api/search/archive", query, false).then(function (data) {
      if (token !== dashboardSearchToken || fullDone) return;
      var results = data.results || [];
      renderDashboardSearchResults(panel, results);
      status.textContent = t("Archivio: ") + results.length + " · " + t("ricerca RSS, indexer e web in corso…");
    }).catch(function () {});
    dashboardSearchRequest("/api/search/dashboard", query, kad).then(function (data) {
      if (token !== dashboardSearchToken) return;
      fullDone = true;
      var results = data.results || [];
      renderDashboardSearchResults(panel, results);
      status.textContent = results.length + " " + t("risultati trovati");
    }).catch(function (error) {
      if (token !== dashboardSearchToken) return;
      fullDone = true;
      status.textContent = t("Ricerca web non riuscita: ") + error.message;
    });
  });
  document.addEventListener("input", function (event) {
    var filter = event.target.matches && event.target.matches("[data-v2-dashboard-search-filter]") ? event.target : null;
    if (!filter) return;
    var panel = filter.closest(".dashboard-search-panel");
    if (panel && panel._searchItems) renderDashboardSearchResults(panel, panel._searchItems);
  });

  // Server-side folder picker: unlike a native browser picker this browses
  // the machine/container where Gextto is actually running.
  var folderBrowser = null;
  function closeFolderBrowser() {
    if (!folderBrowser) return;
    var overlay = folderBrowser;
    folderBrowser = null;
    if (activeDialog === overlay) activeDialog = null;
    overlay.remove();
    restoreFocus();
  }
  function loadFolderBrowser(overlay) {
    var list = overlay.querySelector("[data-v2-browse-list]");
    var path = overlay.querySelector("[data-v2-browse-path]");
    // A quick A → B navigation must not be overwritten by A's late answer.
    var seq = overlay._browseSeq = (overlay._browseSeq || 0) + 1;
    list.textContent = t("Caricamento…");
    fetch("/api/browse_dir?path=" + encodeURIComponent(overlay._current || "") + (overlay._files ? "&files=video" : ""), { credentials: "same-origin" })
      .then(function (response) { return response.json().then(function (data) { if (!response.ok) throw new Error(data.error || t("Impossibile leggere le cartelle")); return data; }); })
      .then(function (data) {
        if (seq !== overlay._browseSeq || !overlay.isConnected) return;
        overlay._current = String(data.path || overlay._current || "");
        overlay._parent = data.parent || "";
        path.value = overlay._current;
        list.textContent = "";
        var message = overlay.querySelector("[data-v2-browse-message]");
        if (message) message.textContent = data.error || "";
        var dirs = data.dirs || [];
        var files = overlay._files ? (data.files || []) : [];
        if (!dirs.length && !files.length) { list.textContent = t(overlay._files ? "Nessuna sottocartella né video." : "Nessuna sottocartella."); return; }
        dirs.forEach(function (dir) {
          var button = document.createElement("button");
          button.className = "path-item";
          button.type = "button";
          button.title = dir;
          button.textContent = dir;
          button.addEventListener("click", function () { overlay._current = dir; loadFolderBrowser(overlay); });
          list.appendChild(button);
        });
        // In file mode the videos follow the folders: a click picks the file.
        files.forEach(function (file) {
          var button = document.createElement("button");
          button.className = "path-item path-file";
          button.type = "button";
          button.title = t("Usa questo file");
          button.textContent = "\u25B6 " + file.split("/").pop();
          button.addEventListener("click", function () {
            overlay._target.value = file;
            overlay._target.dispatchEvent(new Event("input", { bubbles: true }));
            closeFolderBrowser();
          });
          list.appendChild(button);
        });
        ensureTooltips(overlay);
      })
      .catch(function (error) { if (seq === overlay._browseSeq) list.textContent = error.message; });
  }
  function createFolder(overlay) {
    var name = String(overlay.querySelector("[data-v2-browse-new]").value || "").trim();
    if (!name) return;
    var base = (overlay._current || "/").replace(/\/+$/, "");
    var target = (base || "/") + "/" + name;
    fetch("/api/mkdir", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ path: target }) })
      .then(function (response) { return response.json().then(function (data) { if (!response.ok) throw new Error(data.error || t("Impossibile creare la cartella")); return data; }); })
      .then(function () { overlay._target.value = target; overlay._target.dispatchEvent(new Event("input", { bubbles: true })); closeFolderBrowser(); })
      .catch(function (error) { overlay.querySelector("[data-v2-browse-message]").textContent = error.message; });
  }
  // openFolderBrowser opens the server folder picker for input. options.files
  // also lists the video files (a click picks one); options.start is where it
  // opens when the field is empty.
  function openFolderBrowser(input, options) {
    options = options || {};
    closeFolderBrowser();
    var overlay = document.createElement("div");
    overlay.id = "v2-browse-overlay";
    overlay.className = "overlay";
    overlay.innerHTML = '<div class="modal path-modal" role="dialog" aria-modal="true" aria-labelledby="v2-browse-title"><div class="modal-head"><h2 id="v2-browse-title">' + th("Sfoglia cartelle") + '</h2><button class="btn sm" type="button" data-v2-browse-close>' + th("Chiudi") + '</button></div><div class="modal-body"><div class="toolbar"><button class="btn sm" type="button" data-v2-browse-up title="' + th("Vai alla cartella superiore") + '">\u2191 ' + th("Su") + '</button><input class="input mono" type="text" data-v2-browse-path aria-label="' + th("Percorso corrente") + '" title="' + th("Modifica il percorso e premi Invio per navigare") + '" /><button class="btn sm primary" type="button" data-v2-browse-select title="' + th("Usa questa cartella") + '">' + th("Seleziona") + '</button><button class="btn sm" type="button" data-v2-browse-create-prompt title="' + th("Crea una nuova cartella dentro quella corrente") + '">' + th("Crea cartella") + '</button></div><div class="path-list" data-v2-browse-list></div><div class="toolbar"><input class="input" data-v2-browse-new aria-label="' + th("Nome nuova cartella") + '" placeholder="' + th("Nuova cartella") + '" title="' + th("Nome della nuova cartella") + '" /><button class="btn sm primary" type="button" data-v2-browse-create title="' + th("Crea la cartella e selezionala") + '">' + th("Crea e usa") + '</button></div><small class="muted" data-v2-browse-message aria-live="polite"></small></div></div>';
    document.body.appendChild(overlay);
    overlay._target = input;
    overlay._files = !!options.files;
    overlay._current = String(input.value || "").trim() || String(options.start || "");
    if (overlay._files) {
      // Choosing a file: the title says so and creating folders has no use.
      overlay.querySelector("#v2-browse-title").textContent = t("Scegli un video o una cartella");
      var hide = overlay.querySelectorAll("[data-v2-browse-create-prompt], [data-v2-browse-new], [data-v2-browse-create]");
      for (var h = 0; h < hide.length; h++) hide[h].hidden = true;
    }
    folderBrowser = overlay;
    overlay.addEventListener("click", function (event) {
      if (event.target === overlay || event.target.closest("[data-v2-browse-close]")) closeFolderBrowser();
      else if (event.target.closest("[data-v2-browse-up]")) { overlay._current = overlay._parent || overlay._current; loadFolderBrowser(overlay); }
      else if (event.target.closest("[data-v2-browse-select]")) { input.value = overlay._current; input.dispatchEvent(new Event("input", { bubbles: true })); closeFolderBrowser(); }
      else if (event.target.closest("[data-v2-browse-create-prompt]")) { var entered = window.prompt(t("Nome nuova cartella:"), ""); if (entered) { overlay.querySelector("[data-v2-browse-new]").value = entered; createFolder(overlay); } }
      else if (event.target.closest("[data-v2-browse-create]")) createFolder(overlay);
    });
    overlay.addEventListener("keydown", function (event) { if (event.key === "Enter" && event.target.matches("[data-v2-browse-path]")) { event.preventDefault(); overlay._current = event.target.value.trim(); loadFolderBrowser(overlay); } });
    openDialog(overlay, input);
    loadFolderBrowser(overlay);
  }

  function copyText(value, button) {
    if (!value) return;
    var done = function () {
      var previous = button.textContent;
      button.textContent = t("Copiato");
      window.setTimeout(function () { button.textContent = previous; }, 1200);
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(value).then(done).catch(function () {});
      return;
    }
    var area = document.createElement("textarea");
    area.value = value;
    area.style.position = "fixed";
    area.style.opacity = "0";
    document.body.appendChild(area);
    area.select();
    try { document.execCommand("copy"); done(); } catch (error) { /* clipboard unavailable */ }
    area.remove();
  }

  // setGenerateStatus writes the feedback of the access-key generator next to
  // the row. The target is a role="status" element, so it is announced too.
  function setGenerateStatus(key, message, isError) {
    var status = document.getElementById("gen-status-" + key);
    if (!status) return;
    status.textContent = message || "";
    status.classList.toggle("err", !!isError);
  }

  // generateAccessKey asks the server for a fresh random access secret, shows it
  // in the row (revealed so it can be read and copied) and reports the result.
  // The value is already stored server-side; copying is a separate button.
  function generateAccessKey(button, key) {
    if (!key) return;
    button.disabled = true;
    setGenerateStatus(key, "");
    fetch("/api/access/generate-key", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ key: key })
    }).then(function (response) {
      return response.json().catch(function () { return {}; }).then(function (data) {
        if (!response.ok || !data || !data.value) throw new Error((data && data.error) || "failed");
        return data;
      });
    }).then(function (data) {
      var input = document.getElementById("input-" + key);
      if (input) {
        input.type = "text";
        input.value = data.value;
        input.focus();
        if (input.select) input.select();
      }
      if (data.restart_required) {
        setGenerateStatus(key, t("Token generato: copialo e riavvia gx-torrent."), false);
      } else {
        setGenerateStatus(key, t("Chiave generata: copiala ora."), false);
      }
    }).catch(function () {
      setGenerateStatus(key, t("Generazione non riuscita."), true);
    }).then(function () {
      button.disabled = false;
    });
  }

  // copyGeneratedKey copies the value currently shown in a generated-secret row.
  function copyGeneratedKey(button, key) {
    var input = key ? document.getElementById("input-" + key) : null;
    var value = input ? String(input.value || "") : "";
    if (!value) {
      setGenerateStatus(key, t("Genera prima la chiave."), true);
      return;
    }
    copyText(value, button);
  }

  document.addEventListener("change", function (event) {
    if (event.target.matches && event.target.matches("[data-v2-create-folder]")) {
      var cfScope = event.target.closest("form") || event.target.closest(".modal");
      var cfPath = cfScope && cfScope.querySelector('[name="archive_path"]');
      if (cfPath) cfPath.readOnly = event.target.checked;
      return;
    }
    if (event.target.matches && event.target.matches("[data-v2-check-all]")) {
      var group = event.target.getAttribute("data-v2-check-all");
      var members = document.querySelectorAll('[data-v2-check-member="' + group + '"]');
      for (var m = 0; m < members.length; m++) members[m].checked = event.target.checked;
      return;
    }
    if (event.target.matches && event.target.matches("[data-v2-select-all]")) {
      var rows = document.querySelectorAll("[data-v2-select]");
      for (var i = 0; i < rows.length; i++) rows[i].checked = event.target.checked;
      updateTorrentSelection();
    } else if (event.target.matches && event.target.matches("[data-v2-select]")) {
      updateTorrentSelection();
    }
  });

  // Shift+click on a row checkbox selects (or clears) every row between it
  // and the previous one clicked, as in a file manager. The keyboard keeps the
  // plain toggle: Space on a focused box is a click without Shift.
  var lastSelectBox = null;
  document.addEventListener("click", function (event) {
    var box = event.target;
    if (!box.matches || !box.matches("[data-v2-select]")) return;
    var rows = Array.prototype.slice.call(document.querySelectorAll("[data-v2-select]"));
    var from = lastSelectBox && lastSelectBox.isConnected ? rows.indexOf(lastSelectBox) : -1;
    lastSelectBox = box;
    if (!event.shiftKey || from < 0) return;
    var to = rows.indexOf(box);
    var low = Math.min(from, to), high = Math.max(from, to);
    for (var i = low; i <= high; i++) {
      var row = rows[i].closest("tr");
      if (row && row.hidden) continue;
      rows[i].checked = box.checked;
    }
    updateTorrentSelection();
  });

  function v2Editable(node) {
    if (!node || !node.closest) return false;
    return !!node.closest("input, textarea, select, [contenteditable=''], [contenteditable='true']");
  }

  // "/" moves the focus to the filter of the page (the list filter on
  // Downloads, the search on Settings, the log filter): the first visible
  // search field, as in many web applications. Not while typing in a field.
  document.addEventListener("keydown", function (event) {
    if (event.key !== "/" || event.ctrlKey || event.metaKey || event.altKey || event.defaultPrevented) return;
    if (v2Editable(event.target) || (activeDialog && !activeDialog.hidden)) return;
    // The list filter first (querySelectorAll returns document order, which
    // would put the release search above it on Downloads), then the others.
    var fields = Array.prototype.slice.call(document.querySelectorAll("#v2-filter"))
      .concat(Array.prototype.slice.call(document.querySelectorAll("main input[type='search']")));
    for (var i = 0; i < fields.length; i++) {
      var field = fields[i];
      if (field.disabled || !(field.offsetWidth || field.offsetHeight || field.getClientRects().length)) continue;
      event.preventDefault();
      field.focus();
      if (field.select) field.select();
      return;
    }
  });

  // A .torrent file dropped anywhere on the page, or a magnet link pasted while
  // no field has the focus, fills the "Add torrent" form,
  // opens it and moves the focus to its Add button: the addition itself
  // stays one press away, with the options in view.
  function v2AddTorrentForm() {
    var panel = document.getElementById("v2-add-torrent");
    var form = panel && panel.querySelector("form.torrent-add-form");
    return form ? { panel: panel, form: form } : null;
  }
  function v2OfferTorrent(target, message) {
    target.panel.open = true;
    var add = target.form.querySelector("button[type='submit']");
    if (add) add.focus();
    showToast(t("Aggiungi torrent"), t(message), false);
  }
  function v2DragHasFiles(event) {
    var types = event.dataTransfer && event.dataTransfer.types;
    if (!types) return false;
    for (var i = 0; i < types.length; i++) if (types[i] === "Files") return true;
    return false;
  }
  var dragDepth = 0;
  document.addEventListener("dragenter", function (event) {
    if (!v2AddTorrentForm() || !v2DragHasFiles(event)) return;
    dragDepth++;
    document.body.classList.add("v2-drop-active");
  });
  document.addEventListener("dragleave", function () {
    if (dragDepth > 0 && --dragDepth === 0) document.body.classList.remove("v2-drop-active");
  });
  document.addEventListener("dragover", function (event) {
    if (!v2AddTorrentForm() || !v2DragHasFiles(event)) return;
    event.preventDefault();
    event.dataTransfer.dropEffect = "copy";
  });
  document.addEventListener("drop", function (event) {
    dragDepth = 0;
    document.body.classList.remove("v2-drop-active");
    var target = v2AddTorrentForm();
    if (!target || !v2DragHasFiles(event)) return;
    event.preventDefault();
    var files = event.dataTransfer.files;
    var picked = null;
    for (var i = 0; i < files.length; i++) {
      if (/\.torrent$/i.test(files[i].name)) { picked = files[i]; break; }
    }
    if (!picked) {
      showToast(t("Aggiungi torrent"), t("Si possono rilasciare solo file .torrent."), true);
      return;
    }
    var input = target.form.querySelector("input[type='file'][name='torrent']");
    if (!input || typeof DataTransfer === "undefined") return;
    var transfer = new DataTransfer();
    transfer.items.add(picked);
    input.files = transfer.files;
    v2OfferTorrent(target, "File .torrent pronto: premi Aggiungi.");
  });
  document.addEventListener("paste", function (event) {
    if (v2Editable(event.target)) return;
    var target = v2AddTorrentForm();
    if (!target || !event.clipboardData) return;
    var text = (event.clipboardData.getData("text") || "").trim();
    if (!/^magnet:\?/i.test(text)) return;
    var field = target.form.querySelector("input[name='magnet']");
    if (!field) return;
    event.preventDefault();
    field.value = text;
    v2OfferTorrent(target, "Magnet incollato: premi Aggiungi.");
  });

  // "Modifica selezionati" in the Series/Movies toolbar opens the bulk panel
  // under the toolbar and moves the focus to its first field.
  document.addEventListener("click", function (event) {
    var toggle = event.target.closest && event.target.closest("[data-v2-bulk-toggle]");
    if (!toggle) return;
    var panel = document.getElementById(toggle.getAttribute("data-v2-bulk-toggle"));
    if (!panel) return;
    panel.hidden = !panel.hidden;
    toggle.setAttribute("aria-expanded", panel.hidden ? "false" : "true");
    if (!panel.hidden) {
      var first = panel.querySelector("select, input");
      if (first) first.focus();
    }
  });

  document.addEventListener("click", function (event) {
    if (!event.target.closest || !event.target.closest("[data-v2-clear-selection]")) return;
    var rows = document.querySelectorAll("[data-v2-select]:checked");
    for (var i = 0; i < rows.length; i++) rows[i].checked = false;
    updateTorrentSelection();
    var filter = document.getElementById("v2-filter");
    if (filter) filter.focus();
  });

  // ------------------------------------------ episode search (inline) --
  // The 🔍 of an episode fills a frame under the row (on the Missing tab, under
  // the series block) instead of covering the page with a modal, so the episode
  // stays in sight while the online search runs. Closing the panel empties the
  // frame and the focus goes back to the button that opened it.
  var episodeSearchOpener = null;

  document.addEventListener("click", function (event) {
    var control = event.target.closest && event.target.closest("[data-v2-ep-search-target]");
    if (control) episodeSearchOpener = control;
  });

  document.addEventListener("htmx:afterSwap", function (event) {
    var target = event.detail && event.detail.target;
    if (!target || !target.hasAttribute || !target.hasAttribute("data-v2-ep-search-slot")) return;
    var open = target.innerHTML.trim() !== "";
    var row = target.closest("[data-v2-ep-search-row]");
    if (row) row.hidden = !open;
    var controls = document.querySelectorAll('[data-v2-ep-search-target="' + target.id + '"]');
    for (var i = 0; i < controls.length; i++) controls[i].setAttribute("aria-expanded", open ? "true" : "false");
    if (!open) {
      if (episodeSearchOpener && document.contains(episodeSearchOpener)) {
        try { episodeSearchOpener.focus(); } catch (error) { /* ignore */ }
      }
      episodeSearchOpener = null;
      return;
    }
    var panel = target.querySelector("[data-v2-ep-search-panel]");
    if (!panel) return;
    try { panel.focus(); } catch (error) { /* ignore */ }
    // The frame sits in the page, not over it: bring it into view.
    try { panel.scrollIntoView({ block: "nearest" }); } catch (error) { /* ignore */ }
  });

  // The torrent list is swapped every few seconds: carry the selection over,
  // including a box ticked while the request was in flight.
  var keptSelection = null;
  document.addEventListener("htmx:beforeSwap", function (event) {
    var target = event.detail && event.detail.target;
    if (!target || target.id !== "v2-torrents-wrap") return;
    keptSelection = {};
    var boxes = target.querySelectorAll("[data-v2-select]:checked");
    for (var i = 0; i < boxes.length; i++) keptSelection[boxes[i].value] = true;
  });
  document.addEventListener("htmx:afterSwap", function () {
    if (!keptSelection) return;
    var boxes = document.querySelectorAll("#v2-torrents-wrap [data-v2-select]");
    for (var i = 0; i < boxes.length; i++) if (keptSelection[boxes[i].value]) boxes[i].checked = true;
    keptSelection = null;
    updateTorrentSelection();
  });

  // Automatic refreshes replace whole panels. Keep the keyboard where it was:
  // if the focused control had an id and the refresh replaced its node, focus
  // the new node with the same id instead of falling back to <body>. Controls
  // that survive the swap are left alone.
  // One slot per swap target: a page can have several polls running at once,
  // and a global slot let the first (unrelated) swap consume the focus of
  // another request before the panel that really replaced the control arrived.
  // A control without an id is found again by its place among the focusable
  // controls of the panel (same tag, same position), so a Cancel button of the
  // jobs panel keeps the keyboard too.
  var focusByTarget = {};
  var focusableSelector = "a[href], button, input, select, textarea, summary, [tabindex]";
  function focusPlace(target, active) {
    if (active.id) return { id: active.id };
    var list = target.querySelectorAll(focusableSelector);
    for (var i = 0; i < list.length; i++) {
      if (list[i] === active) return { index: i, tag: active.tagName };
    }
    return null;
  }
  function focusFind(target, place) {
    if (place.id) return document.getElementById(place.id);
    var list = target.querySelectorAll(focusableSelector);
    var found = list[place.index];
    return found && found.tagName === place.tag ? found : null;
  }
  document.addEventListener("htmx:beforeRequest", function (event) {
    var detail = event.detail || {};
    var target = detail.target;
    var active = document.activeElement;
    if (!target || !target.id || !active || active === document.body || !target.contains(active)) return;
    var place = focusPlace(target, active);
    if (place) focusByTarget[target.id] = place;
  });
  document.addEventListener("htmx:afterSwap", function (event) {
    var target = (event.detail || {}).target;
    if (!target || !target.id) return;
    var place = focusByTarget[target.id];
    if (!place) return;
    delete focusByTarget[target.id];
    // An outerHTML swap leaves the old node detached: read the new one.
    var panel = document.getElementById(target.id);
    if (!panel) return;
    // The focus moved on by itself (the user went elsewhere): leave it.
    var active = document.activeElement;
    if (active && active !== document.body && document.contains(active)) return;
    var next = focusFind(panel, place);
    if (next && !next.disabled) { try { next.focus(); } catch (error) { /* ignore */ } }
  });

  // An automatic refresh must not pull a control from under the user: while a
  // button is pressed inside the panel (the click would land on a detached
  // node and be lost), while a field of it is being edited, or while one of its
  // menus is open, this refresh is skipped and the next one brings the data.
  var pressedNode = null;
  document.addEventListener("pointerdown", function (event) { pressedNode = event.target; }, true);
  function releasePress() {
    // Let the click that follows pointerup reach the control first.
    window.setTimeout(function () { pressedNode = null; }, 0);
  }
  document.addEventListener("pointerup", releasePress, true);
  document.addEventListener("pointercancel", releasePress, true);
  function isAutomaticRefresh(detail) {
    var config = detail.requestConfig || {};
    var trig = config.triggeringEvent;
    var elt = config.elt || detail.elt;
    if (!elt || !elt.hasAttribute || !elt.hasAttribute("data-v2-poll")) return false;
    return !trig || trig.type === "hx:poll:trigger" || trig.type === "v2wake";
  }
  function userIsWorkingIn(target) {
    if (pressedNode && target.contains(pressedNode)) return true;
    var active = document.activeElement;
    if (active && target.contains(active) && active.matches &&
        active.matches("input:not([type=hidden]):not([type=checkbox]):not([type=radio]):not([type=button]):not([type=submit]), select, textarea")) {
      return true;
    }
    return !!target.querySelector("details[data-v2-menu][open]");
  }
  window.gexttoRefreshWouldInterrupt = userIsWorkingIn;
  document.addEventListener("htmx:beforeSwap", function (event) {
    var detail = event.detail || {};
    var target = detail.target;
    if (!target || target.id === "v2-logs-view" || !isAutomaticRefresh(detail)) return;
    if (userIsWorkingIn(target)) detail.shouldSwap = false;
  });

  // ------------------------------------------------------------- menus --
  // A menu is a <details data-v2-menu>: the summary is the button, the panel
  // its list. One is open at a time; Esc or a click elsewhere closes it and
  // a chosen item closes it too.
  function closeMenus(except) {
    var open = document.querySelectorAll("details[data-v2-menu][open]");
    for (var i = 0; i < open.length; i++) if (open[i] !== except) open[i].open = false;
  }
  function resetMenuPanel(panel) {
    if (!panel) return;
    panel.style.position = "";
    panel.style.left = "";
    panel.style.right = "";
    panel.style.top = "";
    panel.style.bottom = "";
    panel.style.width = "";
    panel.style.transform = "";
    panel.style.maxWidth = "";
    panel.style.maxHeight = "";
  }
  // A menu opens downwards; near the bottom of the window it would be cut, so
  // it flips above its button when there is more room there. On a phone the
  // panel becomes a sheet at the bottom of the screen instead: a table that
  // scrolls sideways would clip a floating panel, and the bottom is where a
  // thumb already is.
  function flipMenuPanel(menu) {
    var panel = menu.querySelector(".v2-menu-panel");
    if (!panel) return;
    var margin = 8;
    if (window.matchMedia && window.matchMedia("(max-width: 900px)").matches) {
      resetMenuPanel(panel);
      panel.style.position = "fixed";
      panel.style.left = "50%";
      panel.style.right = "auto";
      panel.style.top = "auto";
      panel.style.transform = "translateX(-50%)";
      panel.style.width = "calc(100vw - 16px)";
      panel.style.bottom = "calc(68px + env(safe-area-inset-bottom))";
      panel.style.maxWidth = "none";
      panel.style.maxHeight = "60vh";
      return;
    }
    // A panel placed earlier as a phone sheet goes back to its own anchor; the
    // Aspetto panel is anchored by its own code and keeps that placement.
    if (panel.style.position === "fixed") resetMenuPanel(panel);
    panel.style.top = "";
    panel.style.bottom = "";
    var rect = panel.getBoundingClientRect();
    if (rect.bottom <= window.innerHeight - margin) return;
    if (menu.getBoundingClientRect().top < rect.height + margin) return;
    panel.style.top = "auto";
    panel.style.bottom = "calc(100% + 6px)";
  }
  document.addEventListener("toggle", function (event) {
    var menu = event.target;
    if (!menu || !menu.matches || !menu.matches("details[data-v2-menu]")) return;
    if (menu.open) {
      closeMenus(menu);
      flipMenuPanel(menu);
    } else {
      var panel = menu.querySelector(".v2-menu-panel");
      if (panel) {
        panel.style.top = "";
        panel.style.bottom = "";
        if (panel.style.position === "fixed") resetMenuPanel(panel);
      }
    }
  }, true);
  document.addEventListener("click", function (event) {
    var menu = event.target.closest && event.target.closest("details[data-v2-menu]");
    if (!menu) { closeMenus(null); return; }
    if (event.target.closest(".v2-menu-item")) {
      // Let the item's own request start before the panel goes away.
      setTimeout(function () { menu.open = false; }, 0);
    }
  });
  document.addEventListener("keydown", function (event) {
    var menu = event.target.closest && event.target.closest("details[data-v2-menu][open]");
    if (!menu) return;
    if (event.key === "Escape") {
      event.preventDefault();
      menu.open = false;
      var summary = menu.querySelector("summary");
      if (summary) summary.focus();
      return;
    }
    // Enter in the new-tag field creates that tag, not the form's first button.
    if (event.key === "Enter" && event.target.matches && event.target.matches(".v2-menu-new input")) {
      event.preventDefault();
      var create = event.target.parentNode.querySelector("button");
      if (create) create.click();
    }
  });
  // The automatic refresh would close an open menu under the pointer (and
  // refreshes the bandwidth menu out of band): skip it while one is open.
  document.addEventListener("htmx:beforeRequest", function (event) {
    var elt = event.detail && event.detail.elt;
    if (!elt || (elt.id !== "v2-torrent-form" && elt.id !== "v2-download-rows")) return;
    var trig = event.detail.triggeringEvent || (event.detail.requestConfig && event.detail.requestConfig.triggeringEvent);
    var polling = !trig || trig.type === "hx:poll:trigger";
    // The row menu is a <details> inside the rows: a swap would close it under
    // the pointer, so the tick waits until it is closed.
    if (polling && document.querySelector(".downloads-view details[data-v2-menu][open]")) event.preventDefault();
  });

  // ------------------------------------------------------ settings editing --
  // Every setting row is its own small form. The browser keeps each control's
  // initial value (defaultValue/defaultChecked/defaultSelected), so a row is
  // "dirty" when any control differs from it. Dirty rows are marked, counted
  // in the save bar, saved together by «Salva tutto», and protected from
  // being lost by a section change or by leaving the page.
  var TRACKED = "form.setting-row[data-setting-key], form[data-v2-track]";
  var savingAll = false;
  var pendingDirty = "";
  var focusHeading = false;
  // The markup of each tracked form before the first edit. It restores list
  // editors and language combos, which form.reset() alone cannot rebuild.
  var pristineForms = new WeakMap();
  function rememberPristine(form) {
    if (form && form.matches && form.matches(TRACKED) && !pristineForms.has(form)) {
      pristineForms.set(form, form.innerHTML);
    }
  }

  function controlDirty(control) {
    if (control.disabled || control.type === "hidden" || control.type === "submit" || control.type === "button") return false;
    if (control.type === "checkbox" || control.type === "radio") return control.checked !== control.defaultChecked;
    if (control.tagName === "SELECT") {
      for (var i = 0; i < control.options.length; i++) {
        if (control.options[i].selected !== control.options[i].defaultSelected) return true;
      }
      return false;
    }
    return typeof control.value === "string" && control.value !== control.defaultValue;
  }
  function formDirty(form) {
    if (form.getAttribute("data-v2-saving")) return false;
    if (form.getAttribute("data-v2-force-dirty")) return true;
    for (var i = 0; i < form.elements.length; i++) {
      if (controlDirty(form.elements[i])) return true;
    }
    return false;
  }
  function dirtyForms(scope) {
    return Array.prototype.filter.call((scope || document).querySelectorAll(TRACKED), formDirty);
  }
  function markForm(form) {
    var dirty = formDirty(form);
    if (dirty) form.setAttribute("data-dirty", "");
    else form.removeAttribute("data-dirty");
    var badges = form.querySelectorAll("[data-v2-dirty-badge]");
    for (var i = 0; i < badges.length; i++) badges[i].hidden = !dirty;
  }
  function refreshSavebar() {
    var bar = document.querySelector("[data-v2-savebar]");
    if (!bar) return;
    var rows = dirtyForms().filter(function (form) { return form.matches("form.setting-row[data-setting-key]"); });
    var count = bar.querySelector("[data-v2-dirty-count]");
    if (count) count.textContent = String(rows.length);
    bar.hidden = rows.length === 0;
  }
  function refreshAll() {
    Array.prototype.forEach.call(document.querySelectorAll(TRACKED), markForm);
    refreshSavebar();
  }
  function announce(text) {
    var live = document.getElementById("v2-settings-live");
    if (!live || !text) return;
    live.textContent = "";
    window.setTimeout(function () { live.textContent = text; }, 30);
  }
  function messageOf(selector) {
    var node = document.querySelector(selector);
    return node ? node.textContent.trim() : "";
  }

  // A switch shows or hides the rows that depend on it, before it is saved,
  // so the user immediately sees what turning it on means.
  function dependentsOf(key) {
    return document.querySelectorAll('[data-v2-depends-on="' + key + '"], [data-v2-depends-on^="' + key + '="]');
  }
  // A hidden row hides what depends on it too; a shown one decides again.
  function settleDependent(child) {
    if (!child.hidden) { applyDependents(child); return; }
    var key = child.getAttribute("data-setting-key");
    if (!key) return;
    var rows = dependentsOf(key);
    for (var i = 0; i < rows.length; i++) { rows[i].hidden = true; settleDependent(rows[i]); }
  }
  function applyDependents(row) {
    if (!row || !row.matches || !row.matches("form.setting-row[data-setting-key]")) return;
    var key = row.getAttribute("data-setting-key");
    var toggle = row.querySelector('input[role="switch"]');
    if (toggle) {
      var children = document.querySelectorAll('[data-v2-depends-on="' + key + '"]');
      for (var i = 0; i < children.length; i++) { children[i].hidden = !toggle.checked; settleDependent(children[i]); }
      return;
    }
    // A choice ("key=a|b"): the row shows while the choice is a or b.
    var choice = row.querySelector('select[name="value"]');
    if (!choice) return;
    var rows = document.querySelectorAll('[data-v2-depends-on^="' + key + '="]');
    for (var j = 0; j < rows.length; j++) {
      var values = rows[j].getAttribute("data-v2-depends-on").split("=")[1].split("|");
      rows[j].hidden = values.indexOf(choice.value) < 0;
      settleDependent(rows[j]);
    }
  }

  function setRowValue(row, value) {
    var toggle = row.querySelector('input[role="switch"]');
    if (toggle) { var want = value === toggle.value; if (toggle.checked === want) return false; toggle.checked = want; return true; }
    // The per-day schedule resets as a whole: the save clears it.
    var weekReset = row.querySelector('.setting-week input[name="week-reset"]');
    if (weekReset) { if (weekReset.value === "1") return false; weekReset.value = "1"; return true; }
    var days = row.querySelectorAll('.setting-days input[type="checkbox"]');
    if (days.length) {
      var wanted = {};
      String(value).split(",").forEach(function (day) { wanted[day.trim()] = true; });
      var changed = false;
      for (var i = 0; i < days.length; i++) {
        var on = !!wanted[days[i].value];
        if (days[i].checked !== on) { days[i].checked = on; changed = true; }
      }
      return changed;
    }
    var control = row.querySelector('select[name="value"], textarea[name="value"], input[name="value"]:not([type="hidden"])');
    if (control) { if (control.value === value) return false; control.value = value; return true; }
    return false;
  }

  document.addEventListener("focusin", function (event) {
    var form = event.target.closest && event.target.closest(TRACKED);
    if (form) rememberPristine(form);
  });
  document.addEventListener("input", function (event) {
    var form = event.target.closest && event.target.closest(TRACKED);
    if (!form) return;
    markForm(form);
    refreshSavebar();
  });
  document.addEventListener("change", function (event) {
    var form = event.target.closest && event.target.closest(TRACKED);
    if (form) {
      markForm(form);
      refreshSavebar();
      if (event.target.matches('input[role="switch"], select[name="value"]')) applyDependents(form);
    }
    if (event.target.matches && event.target.matches("[data-v2-show-keys]")) {
      showKeys(event.target.checked);
      storageSet("gextto_settings_keys", event.target.checked ? "1" : "0");
    }
  });

  function showKeys(on) {
    var view = document.querySelector("[data-v2-settings]");
    if (view) view.classList.toggle("show-keys", !!on);
  }
  function initSettingsView() {
    Array.prototype.forEach.call(document.querySelectorAll(TRACKED), rememberPristine);
    var toggle = document.querySelector("[data-v2-show-keys]");
    if (toggle) {
      toggle.checked = storageGet("gextto_settings_keys") === "1";
      showKeys(toggle.checked);
    }
    syncLanguageCombos(document);
    refreshAll();
  }

  // The audio language is a native dropdown with an «Other language…» entry:
  // choosing it reveals a free-text field, so any ISO 639 code can be typed.
  function applyLanguageCombo(select, input, focus) {
    var custom = select.value === "__custom__";
    input.hidden = !custom;
    if (custom) {
      select.removeAttribute("name");
      input.setAttribute("name", "value");
      if (focus) input.focus();
    } else {
      select.setAttribute("name", "value");
      input.removeAttribute("name");
      input.value = "";
    }
  }

  function syncLanguageCombos(root) {
    var scope = root && root.querySelectorAll ? root : document;
    var selects = scope.querySelectorAll("[data-v2-lang-combo]");
    for (var i = 0; i < selects.length; i++) {
      var select = selects[i];
      var input = select.parentNode ? select.parentNode.querySelector("[data-v2-lang-custom]") : null;
      if (!input) continue;
      if (select.getAttribute("data-v2-lang-ready") !== "1") {
        select.setAttribute("data-v2-lang-ready", "1");
        (function (select, input) {
          select.addEventListener("change", function () { applyLanguageCombo(select, input, true); });
        })(select, input);
      }
      applyLanguageCombo(select, input, false);
    }
  }
  document.addEventListener("htmx:afterSwap", function (event) {
    syncLanguageCombos(event.target || document);
  });
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", initSettingsView);
  else initSettingsView();

  // Keys of the rows «Salva tutto» is saving: their own result is not
  // announced one by one, a single summary is announced when the last row is
  // back (htmx inserts each row after its request promise has resolved).
  var batch = null;

  function finishBatch() {
    if (!batch || batch.pending > 0 || !batch.sent) return;
    var keys = batch.keys;
    var buttons = batch.buttons;
    var failedKeys = batch.failed;
    batch = null;
    savingAll = false;
    for (var j = 0; j < buttons.length; j++) buttons[j].disabled = false;
    var failed = keys.map(function (key) { return { key: key, row: document.getElementById("v2-setting-" + key) }; })
      .filter(function (item) { return failedKeys[item.key] || (item.row && item.row.querySelector(".htx-status.err")); })
      .map(function (item) { return item.row; })
      .filter(Boolean);
    refreshAll();
    if (failed.length) {
      announce(messageOf("[data-v2-errors-message]") + " " + failed.length);
      var control = failed[0].querySelector("input:not([type=hidden]), select, textarea");
      failed[0].hidden = false;
      if (control) control.focus();
    } else {
      announce(messageOf("[data-v2-saved-all-message]") + " " + keys.length);
    }
  }

  function saveAll() {
    var rows = dirtyForms().filter(function (form) { return form.matches("form.setting-row[data-setting-key]"); });
    if (!rows.length || !window.htmx || batch) return;
    var bar = document.querySelector("[data-v2-savebar]");
    var buttons = bar ? Array.prototype.slice.call(bar.querySelectorAll("button")) : [];
    for (var i = 0; i < buttons.length; i++) buttons[i].disabled = true;
    savingAll = true;
    var keys = rows.map(function (form) { return form.getAttribute("data-setting-key"); });
    batch = { keys: keys, waiting: {}, failed: {}, pending: keys.length, sent: false, buttons: buttons };
    keys.forEach(function (key) { batch.waiting[key] = true; });
    // One request at a time: every save opens the configuration database.
    var chain = Promise.resolve();
    rows.forEach(function (form) {
      chain = chain.then(function () {
        if (!form.isConnected) return null;
        return window.htmx.ajax("POST", form.getAttribute("hx-post") || "/settings/save", { source: form, target: form, swap: "outerHTML" });
      }).catch(function () {
        // A failed request leaves the row in place: stop waiting for it and
        // remember the failure, because no .htx-status.err may be inserted on
        // a transport error.
        var key = form.getAttribute("data-setting-key");
        if (batch) batch.failed[key] = true;
        if (batch && batch.waiting[key]) { delete batch.waiting[key]; batch.pending--; }
      });
    });
    chain.then(function () {
      if (!batch) return;
      batch.sent = true;
      // Rows that never came back (network error, removed) are not waited for.
      var current = batch;
      window.setTimeout(function () {
        if (batch === current) { batch.pending = 0; finishBatch(); }
      }, 3000);
      finishBatch();
    });
  }
  function discardAll() {
    dirtyForms().forEach(function (form) {
      if (pristineForms.has(form)) {
        form.innerHTML = pristineForms.get(form);
        syncLanguageCombos(form);
        if (window.htmx) window.htmx.process(form);
      } else {
        form.reset();
      }
      form.removeAttribute("data-v2-force-dirty");
      markForm(form);
      applyDependents(form);
    });
    refreshAll();
  }

  document.addEventListener("click", function (event) {
    var target = event.target;
    if (!target.closest) return;
    var reset = target.closest("[data-v2-reset]");
    if (reset) {
      var row = reset.closest("form.setting-row");
      if (row) {
        if (setRowValue(row, reset.getAttribute("data-v2-reset"))) {
          markForm(row);
          refreshSavebar();
          applyDependents(row);
        }
      }
      return;
    }
    if (target.closest("[data-v2-save-all]")) { saveAll(); return; }
    if (target.closest("[data-v2-discard]")) { discardAll(); }
  });

  document.body.addEventListener("htmx:beforeRequest", function (event) {
    var detail = event.detail || {};
    var elt = detail.elt;
    var target = detail.target;
    if (!elt || !elt.closest) return;
    // Changing section (or swapping the whole page) drops unsaved edits.
    var body = document.getElementById("v2-settings-body");
    if (body && target && (target === body || (target.contains && target.contains(body)))) {
      if (dirtyForms(body).length && !window.confirm(messageOf("[data-v2-leave-message]") || "?")) {
        event.preventDefault();
        var select = body.querySelector(".settings-nav-select select");
        if (select) select.value = body.getAttribute("data-active-tab") || select.value;
        return;
      }
      focusHeading = !!(elt.closest(".settings-nav") || elt.closest("#v2-settings-search"));
    }
    if (elt.matches && elt.matches(TRACKED)) {
      // The form is being saved: its edits are no longer pending.
      elt.setAttribute("data-v2-saving", "1");
      elt.removeAttribute("data-v2-force-dirty");
      markForm(elt);
      refreshSavebar();
      return;
    }
    if (elt.hasAttribute && elt.hasAttribute("data-v2-marks-dirty")) {
      var selector = elt.getAttribute("data-v2-marks-dirty");
      var owner = selector ? null : elt.closest("form[data-v2-track]");
      if (owner) { owner.setAttribute("data-v2-force-dirty", "1"); markForm(owner); }
      else pendingDirty = selector;
    }
  });
  document.body.addEventListener("htmx:afterRequest", function (event) {
    var detail = event.detail || {};
    var elt = detail.elt;
    if (batch && elt && elt.getAttribute && elt.getAttribute("data-setting-key") && !detail.successful) {
      batch.failed[elt.getAttribute("data-setting-key")] = true;
    }
    if (!elt || !elt.matches || !elt.matches(TRACKED) || !elt.isConnected) return;
    elt.removeAttribute("data-v2-saving");
    if (detail.successful) {
      // The current markup is the new starting point for a later discard.
      pristineForms.set(elt, elt.innerHTML);
      // Saved without a swap (hx-swap="none"): the current values become the
      // new baseline.
      for (var i = 0; i < elt.elements.length; i++) {
        var control = elt.elements[i];
        if (control.type === "checkbox" || control.type === "radio") control.defaultChecked = control.checked;
        else if (control.tagName === "SELECT") {
          for (var j = 0; j < control.options.length; j++) control.options[j].defaultSelected = control.options[j].selected;
        } else if (typeof control.value === "string" && control.type !== "hidden") control.defaultValue = control.value;
      }
    }
    markForm(elt);
    refreshSavebar();
  });
  document.body.addEventListener("htmx:load", function (event) {
    var elt = event.detail && event.detail.elt;
    if (!elt || !elt.matches) return;
    rememberPristine(elt);
    if (elt.querySelectorAll) {
      Array.prototype.forEach.call(elt.querySelectorAll(TRACKED), rememberPristine);
    }
    if (pendingDirty) {
      var marked = document.querySelector(pendingDirty);
      if (marked) marked.setAttribute("data-v2-force-dirty", "1");
      pendingDirty = "";
    }
    if (elt.id === "v2-settings-body") {
      if (focusHeading && !elt.hasAttribute("data-highlight")) {
        var heading = document.getElementById("v2-settings-heading");
        if (heading) heading.focus();
      }
      focusHeading = false;
    }
    if (elt.matches("form.setting-row[data-setting-key]") && batch && batch.waiting[elt.getAttribute("data-setting-key")]) {
      delete batch.waiting[elt.getAttribute("data-setting-key")];
      batch.pending--;
      refreshAll();
      finishBatch();
      return;
    }
    if (elt.matches("form.setting-row[data-setting-key]") && !savingAll) {
      var status = elt.querySelector(".setting-status");
      var label = elt.querySelector(".setting-label");
      if (status && status.textContent.trim()) announce((label ? label.textContent.trim() + ": " : "") + status.textContent.trim());
    }
    refreshAll();
  });
  window.addEventListener("beforeunload", function (event) {
    if (!dirtyForms().length) return;
    event.preventDefault();
    event.returnValue = "";
  });

  var discoverKind = "series";

  function setDiscoverKind(kind) {
    discoverKind = kind === "movie" ? "movie" : "series";
    document.querySelectorAll("[data-v2-discover-kind-input]").forEach(function (input) {
      input.value = discoverKind;
    });
    document.querySelectorAll("[data-v2-discover-kind]").forEach(function (button) {
      button.classList.toggle("primary", button.getAttribute("data-v2-discover-kind") === discoverKind);
    });
  }

  function setDiscoverChoice(choice) {
    document.querySelectorAll("[data-v2-discover-choice]").forEach(function (form) {
      var active = form.getAttribute("data-v2-discover-choice") === choice;
      var button = form.querySelector("button");
      if (button) {
        button.classList.toggle("primary", active);
        button.classList.toggle("active", active);
        button.setAttribute("aria-pressed", active ? "true" : "false");
      }
    });
  }

  function discoverChoiceTarget(event) {
    var target = event && event.target;
    return target && target.closest && target.closest("[data-v2-discover-choice]");
  }

  setDiscoverChoice("trending:week");

  document.addEventListener("click", function (event) {
    var discoverKind = event.target.closest && event.target.closest("[data-v2-discover-kind]");
    if (discoverKind) {
      var kind = discoverKind.getAttribute("data-v2-discover-kind");
      setDiscoverKind(kind);
    }
    var discoverChoice = discoverChoiceTarget(event);
    if (discoverChoice) {
      setDiscoverChoice(discoverChoice.getAttribute("data-v2-discover-choice"));
    }
    var browse = event.target.closest && event.target.closest("[data-v2-browse-for]");
    if (browse) {
      var scope = browse.closest("form") || browse.closest(".setting-row");
      var key = browse.getAttribute("data-v2-browse-for");
      var input = scope && (
        (key && scope.querySelector('[data-v2-browse-input][name="' + key + '"]')) ||
        (key && scope.querySelector('[name="' + key + '"]')) ||
        scope.querySelector("[data-v2-browse-input]") ||
        scope.querySelector('[name="value"]')
      );
      if (input) openFolderBrowser(input, { files: browse.hasAttribute("data-v2-browse-files"), start: browse.getAttribute("data-v2-browse-start") });
      return;
    }
    var generate = event.target.closest && event.target.closest("[data-v2-generate]");
    if (generate) {
      event.preventDefault();
      generateAccessKey(generate, generate.getAttribute("data-v2-generate") || "");
      return;
    }
    var copyField = event.target.closest && event.target.closest("[data-v2-copy-field]");
    if (copyField) {
      event.preventDefault();
      copyGeneratedKey(copyField, copyField.getAttribute("data-v2-copy-field") || "");
      return;
    }
    var copy = event.target.closest && event.target.closest("[data-v2-copy]");
    if (copy) {
      event.preventDefault();
      copyText(copy.getAttribute("data-v2-copy") || "", copy);
      return;
    }
    var copyLogs = event.target.closest && event.target.closest("[data-v2-logs-copy]");
    if (copyLogs) {
      event.preventDefault();
      var textToCopy = "";
      var sel = window.getSelection();
      var logView = document.getElementById("v2-logs-view");
      if (sel && !sel.isCollapsed && logView && logView.contains(sel.anchorNode)) {
        textToCopy = sel.toString();
      } else if (logView) {
        textToCopy = logView.innerText || logView.textContent || "";
      }
      if (textToCopy) copyText(textToCopy, copyLogs);
      return;
    }
    var follow = event.target.closest && event.target.closest("[data-v2-logs-follow]");
    if (follow) {
      event.preventDefault();
      logsFollow = !logsFollow;
      if (!logsFollow) {
        var logView = document.getElementById("v2-logs-view");
        pausedLogScrollTop = logView ? logView.scrollTop : 0;
      }
      updateLogsFollowButton();
      if (logsFollow) {
        pausedLogScrollTop = null;
        var form = document.querySelector(".logs-toolbar");
        if (form && window.htmx) {
          window.htmx.trigger(form, "submit");
        } else {
          pinLogTail();
        }
      }
      return;
    }
  });
  // Apply the visual state on pointer-down too. This happens before HTMX can
  // process the submit and also covers touch input where the click event can
  // be delayed or suppressed.
  document.addEventListener("pointerdown", function (event) {
    var discoverChoice = discoverChoiceTarget(event);
    if (discoverChoice) setDiscoverChoice(discoverChoice.getAttribute("data-v2-discover-choice"));
  }, true);
  // Capture submit as well as click: HTMX handles the form submission before
  // the bubbling click handler in some browsers, so this keeps the selected
  // list visible even when the response is very fast.
  document.addEventListener("submit", function (event) {
    var form = event.target && event.target.closest && event.target.closest("[data-v2-discover-choice]");
    var submitter = event.submitter;
    var kindButton = submitter && submitter.closest && submitter.closest("[data-v2-discover-kind]");
    if (kindButton) setDiscoverKind(kindButton.getAttribute("data-v2-discover-kind"));
    if (form) {
      var kindInput = form.querySelector('input[name="kind"]');
      if (kindInput) kindInput.value = discoverKind;
      setDiscoverChoice(form.getAttribute("data-v2-discover-choice"));
    }
  }, true);
  document.addEventListener("change", function (event) {
    // Quality profile select: show the summary of the chosen profile.
    var profileTarget = event.target.getAttribute && event.target.getAttribute("data-v2-profile-summary");
    if (profileTarget) {
      var chosen = event.target.options[event.target.selectedIndex];
      var summary = document.getElementById(profileTarget);
      if (summary && chosen) summary.textContent = chosen.getAttribute("data-summary") || "";
    }
    var select = event.target.matches && event.target.matches("[data-v2-discover-select]") ? event.target : null;
    if (!select) return;
    setDiscoverKind(select.value);
  });

  function pinLogTail() {
    if (!logsFollow) return;
    var logView = document.getElementById("v2-logs-view");
    if (logView) logView.scrollTop = logView.scrollHeight;
  }

  document.addEventListener("htmx:configRequest", function (event) {
    var path = event.detail && event.detail.path;
    if (!path || path.indexOf("/partial/logs") === -1) return;
    var trig = event.detail && event.detail.triggeringEvent;
    var isPolling = !trig || trig.type === "hx:poll:trigger";
    if (isPolling && !canPollLogs()) {
      event.preventDefault();
    }
  });

  document.addEventListener("htmx:beforeSwap", function (event) {
    var target = event.detail && event.detail.target;
    if (!target || target.id !== "v2-logs-view") return;
    // htmx exposes `triggeringEvent` on the request config, not on the swap
    // detail: reading it from the detail made every response look like the
    // automatic poll, so pausing the follow dropped the next filter result
    // (the filter stopped working until the page was reloaded). A real poll
    // arrives with no triggering event; anything the user did (typing, Filtra)
    // carries its event and must always be swapped.
    var trig = event.detail && event.detail.requestConfig && event.detail.requestConfig.triggeringEvent;
    var isPolling = !trig || trig.type === "hx:poll:trigger";
    if (isPolling && !canPollLogs()) {
      if (event.detail) event.detail.shouldSwap = false;
      return;
    }
    if (!logsFollow) {
      pausedLogScrollTop = target.scrollTop;
    }
  });

  document.addEventListener("htmx:afterSwap", function (event) {
    if (!event.target) return;
    updateProblemsChip();
    updateDownloadsBadge();
    ensureTooltips(event.target);
    if (event.target.id === "v2-modal") { scanModal(); initThemeModal(); return; }
    if (event.target.id === "v2-detail-drawer") { openDetailDrawer(); return; }
    updateTorrentSelection();
    if (event.target.id === "v2-logs-view") {
      updateLogsFollowButton();
      if (!logsFollow && pausedLogScrollTop !== null) {
        event.target.scrollTop = pausedLogScrollTop;
      }
    }
    pinLogTail();
  });

  // ------------------------------------------------------------ font picker --
  var fontOverlay = null;
  function buildFontOverlay() {
    fontOverlay = document.createElement("div");
    fontOverlay.className = "overlay";
    fontOverlay.id = "v2-font-overlay";
    fontOverlay.hidden = true;
    fontOverlay.innerHTML =
      '<div class="modal font-modal" role="dialog" aria-modal="true" aria-labelledby="v2-font-title">' +
      '<div class="modal-head"><h2 id="v2-font-title">' + th("Tipo di carattere") + '</h2>' +
      '<button class="btn sm" type="button" data-font-close>' + th("Chiudi") + '</button></div>' +
      '<div class="modal-body">' +
      '<p class="setting-hint">' + th("Scegli un font predisposto o rileva quelli installati. La scelta vale solo in questo browser.") + '</p>' +
      '<label class="field"><span>' + th("Font dell’interfaccia") + '</span><select class="input" data-font-family></select></label>' +
      '<div class="toolbar" style="margin-top:10px"><button class="btn" type="button" data-font-detect>' + th("Rileva font installati") + '</button>' +
      '<span class="font-detect-status muted" data-font-status role="status" aria-live="polite"></span></div>' +
      '<div class="toolbar" style="margin-top:10px"><input class="input" type="text" data-font-custom maxlength="160" placeholder="' + th("es. Noto Sans") + '" />' +
      '<button class="btn" type="button" data-font-apply-custom>' + th("Applica") + '</button></div>' +
      '</div></div>';
    document.body.appendChild(fontOverlay);

    var select = fontOverlay.querySelector("[data-font-family]");
    function option(value, label) {
      var node = document.createElement("option");
      node.value = value;
      node.textContent = label;
      select.appendChild(node);
    }
    option("geist", t("Geist (predefinito)"));
    option("system", t("Sistema"));
    option("sans", "Sans-serif");
    option("serif", "Serif");
    option("mono", "Monospace");

    function sync() {
      select.value = readFamily();
      var custom = fontOverlay.querySelector("[data-font-custom]");
      if (custom && readFamily().indexOf("local:") === 0) custom.value = readFamily().slice(6);
    }
    function addFamily(family) {
      family = String(family || "").trim().slice(0, 160);
      if (!family) return;
      var value = "local:" + family;
      var exists = Array.prototype.some.call(select.options, function (o) { return o.value === value; });
      if (!exists) option(value, family);
    }
    select.addEventListener("change", function () { setFamily(select.value); });
    fontOverlay.querySelector("[data-font-apply-custom]").addEventListener("click", function () {
      var input = fontOverlay.querySelector("[data-font-custom]");
      var name = String(input.value || "").trim();
      if (!name) return;
      addFamily(name);
      setFamily("local:" + name);
    });
    fontOverlay.querySelector("[data-font-custom]").addEventListener("keydown", function (event) {
      if (event.key === "Enter") { event.preventDefault(); fontOverlay.querySelector("[data-font-apply-custom]").click(); }
    });
    fontOverlay.querySelector("[data-font-detect]").addEventListener("click", function (event) {
      var status = fontOverlay.querySelector("[data-font-status]");
      if (!window.queryLocalFonts) { if (status) status.textContent = t("Rilevamento non supportato dal browser."); return; }
      event.currentTarget.disabled = true;
      if (status) status.textContent = t("Richiesta autorizzazione…");
      window.queryLocalFonts().then(function (fonts) {
        var families = {};
        (fonts || []).forEach(function (font) {
          var family = String(font.family || "").trim();
          if (family) families[family.toLocaleLowerCase()] = family;
        });
        Object.keys(families).sort(function (a, b) { return families[a].localeCompare(families[b]); })
          .forEach(function (key) { addFamily(families[key]); });
        if (status) status.textContent = Object.keys(families).length + " " + t("font rilevati.");
      }).catch(function (error) {
        if (status) status.textContent = error && error.name === "NotAllowedError" ? t("Accesso ai font non autorizzato.") : t("Rilevamento non riuscito.");
      }).then(function () { event.currentTarget.disabled = false; });
    });
    fontOverlay.querySelector("[data-font-close]").addEventListener("click", closeFontPicker);
    fontOverlay._sync = sync;
  }
  function openFontPicker(opener) {
    if (!fontOverlay) buildFontOverlay();
    fontOverlay.hidden = false;
    fontOverlay._sync();
    openDialog(fontOverlay, opener);
  }
  function closeFontPicker() {
    if (!fontOverlay) return;
    fontOverlay.hidden = true;
    activeDialog = null;
    restoreFocus();
  }

  // -------------------------------------------------------------- toolbar --
  document.addEventListener("click", function (event) {
    var target = event.target;
    var fontButton = target.closest("[data-font]");
    if (fontButton) {
      event.preventDefault();
      var raw = String(fontButton.getAttribute("data-font"));
      var current = readScale();
      setScale(raw.charAt(0) === "+" ? current + parseInt(raw.slice(1), 10) : raw.charAt(0) === "-" ? current - parseInt(raw.slice(1), 10) : parseInt(raw, 10));
      return;
    }
    if (target.closest("[data-font-open]")) { event.preventDefault(); openFontPicker(target.closest("[data-font-open]")); return; }
  });

  // --------------------------------------------------------------- toasts --
  // Transient feedback for actions whose server response arrives later (e.g.
  // the duplicate scan). The shell renders the toast for redirecting actions;
  // this one fires the moment the button is clicked, so the user knows the
  // work started before the panel updates with the results.
  function autoDismissToast(el) {
    if (!el || el._v2DismissTimer) return;
    // An error is announced as an alert and stays until the person closes it:
    // it is the only explanation of an action that did not happen.
    if (el.classList && (el.classList.contains("error") || el.getAttribute("data-v2-toast-sticky"))) return;
    el._v2DismissTimer = window.setTimeout(function () {
      if (el.parentNode) el.parentNode.removeChild(el);
    }, 6000);
  }

  // The toast carries its own close button: transient messages go away by
  // themselves, an error waits for this click.
  document.addEventListener("click", function (event) {
    var closer = event.target.closest ? event.target.closest("[data-v2-toast-close]") : null;
    if (!closer) return;
    var toast = closer.closest(".v2-toast");
    if (toast && toast.parentNode) toast.parentNode.removeChild(toast);
  });

  function initToastRegion() {
    var region = document.getElementById("v2-toast-region");
    if (!region) return;
    var existing = region.querySelectorAll(".v2-toast");
    for (var i = 0; i < existing.length; i++) autoDismissToast(existing[i]);
    if (window.MutationObserver) {
      new MutationObserver(function (mutations) {
        mutations.forEach(function (m) {
          for (var j = 0; j < m.addedNodes.length; j++) {
            var node = m.addedNodes[j];
            if (node.nodeType === 1) {
              if (node.classList && node.classList.contains("v2-toast")) {
                autoDismissToast(node);
              } else if (node.querySelectorAll) {
                var toasts = node.querySelectorAll(".v2-toast");
                for (var k = 0; k < toasts.length; k++) autoDismissToast(toasts[k]);
              }
            }
          }
        });
      }).observe(region, { childList: true, subtree: true });
    }
  }

  function showToast(title, message, isError) {
    var region = document.getElementById("v2-toast-region");
    if (!region) return;
    var toast = document.createElement("div");
    toast.className = "v2-toast" + (isError ? " error" : "");
    toast.setAttribute("role", isError ? "alert" : "status");
    var strong = document.createElement("strong");
    strong.textContent = title || t("Operazione");
    var span = document.createElement("span");
    span.textContent = message || "";
    var close = document.createElement("button");
    close.className = "v2-toast-close";
    close.type = "button";
    close.setAttribute("data-v2-toast-close", "");
    close.setAttribute("aria-label", t("Chiudi il messaggio"));
    close.setAttribute("title", t("Chiudi il messaggio"));
    close.textContent = "✕";
    toast.appendChild(strong);
    toast.appendChild(span);
    toast.appendChild(close);
    region.appendChild(toast);
    autoDismissToast(toast);
  }

  document.addEventListener("htmx:beforeRequest", function (event) {
    var detail = event.detail || {};
    var config = detail.requestConfig || {};
    var verb = String(config.verb || "").toLowerCase();
    var source = detail.elt;
    var userEvent = detail.triggeringEvent;
    if (!source || !userEvent) return; // Ignore polling and automatic page loads.

    var clicked = userEvent.submitter || userEvent.target;
    var trigger = clicked && clicked.closest ? clicked.closest("[data-v2-toast-message]") : null;
    if (!trigger && source.closest) trigger = source.closest("[data-v2-toast-message]");
    if (verb !== "post" && !trigger) return;

    var title = trigger && trigger.getAttribute("data-v2-toast-title");
    var message = trigger && trigger.getAttribute("data-v2-toast-message");
    if (!message) message = t("Richiesta avviata.");
    if (config._v2ToastShown) return;
    config._v2ToastShown = true;
    config._v2ToastTitle = title || "Operazione";
    showToast(config._v2ToastTitle, message, false);
  });

  document.addEventListener("htmx:afterRequest", function (event) {
    var detail = event.detail || {};
    var config = detail.requestConfig || {};
    if (!config._v2ToastShown) return;
    var xhr = detail.xhr;
    var response = xhr && xhr.responseText || "";
    // Some actions provide a more useful server-rendered completion toast.
    if (response.indexOf('id="v2-toast-region"') !== -1 || response.indexOf("id='v2-toast-region'") !== -1) return;
    if (detail.successful) showToast(config._v2ToastTitle, t("Richiesta completata."), false);
    else showToast(config._v2ToastTitle, t("Operazione non riuscita."), true);
  });

  document.addEventListener("keydown", function (event) {
    if (event.key === "Escape" && fontOverlay && !fontOverlay.hidden) { event.preventDefault(); closeFontPicker(); }
  });

  // ------------------------------------------------------ phone helpers --
  // New warnings: the status strip carries the daemon's WARN/ERROR count;
  // the page remembers the count seen on the Log page and shows the rest.
  function onLogsPage() { return /[?&]view=logs(&|$)/.test(window.location.search); }
  function updateProblemsChip() {
    var strip = document.getElementById("v2-live-mobile-metrics");
    if (!strip) return;
    var current = parseInt(strip.getAttribute("data-problems") || "0", 10) || 0;
    var stored = storageGet("gextto_seen_problems");
    var seen = stored === null ? current : (parseInt(stored, 10) || 0);
    if (stored === null || onLogsPage()) { seen = current; storageSet("gextto_seen_problems", String(current)); }
    // The counter restarts with the daemon: then everything counted is new.
    var unseen = current >= seen ? current - seen : current;
    var chip = strip.querySelector("[data-ms-problems]");
    if (chip) {
      chip.hidden = unseen === 0;
      var count = chip.querySelector("[data-ms-problems-count]");
      if (count) count.textContent = String(unseen);
    }
    var logNav = document.querySelector('#app-sidebar [data-nav="logs"]');
    if (logNav) logNav.classList.toggle("has-news", unseen > 0);
  }

  // "Scarico" badge: downloads in progress, refreshed with the live metrics.
  function updateDownloadsBadge() {
    var source = document.getElementById("v2-live-mobile-metrics") || document.getElementById("v2-live-top-metrics");
    if (!source || !source.hasAttribute("data-active-downloads")) return;
    var badgeStr = source.getAttribute("data-active-downloads") || "";
    var badges = document.querySelectorAll('#app-sidebar [data-nav="downloads"] .nav-count');
    for (var i = 0; i < badges.length; i++) {
      badges[i].textContent = badgeStr;
      badges[i].hidden = (badgeStr === "0/0" || badgeStr === "0" || badgeStr === "");
    }
  }

  // The add-torrent form starts closed for a compact page, unless it already
  // holds a shared link to act on (then it opens on every viewport, wherever
  // the link arrived: the form is in the chrome, not only on Scarico).
  function openAddFormWithLink() {
    var panel = document.querySelector("details.add-torrent-panel");
    if (!panel) return;
    var filled = panel.querySelector('input[name="magnet"]');
    if (filled && filled.value) panel.setAttribute("open", "");
  }
  // Panels marked data-mobile-collapse start closed on a phone, unless they
  // already hold something to act on (a shared link in the add form).
  function collapseOnPhone() {
    if (!isPhone()) return;
    var panels = document.querySelectorAll("details[data-mobile-collapse]");
    for (var i = 0; i < panels.length; i++) {
      var filled = panels[i].querySelector('input[name="magnet"]');
      if (!(filled && filled.value)) panels[i].removeAttribute("open");
    }
  }

  // The top-bar "Aggiungi torrent" button and the form it opens are both in
  // the chrome, on every page: clicking it drops the frame over the page you
  // are reading, with no jump to another view.
  function focusAddTorrent(panel) {
    var field = panel.querySelector('input[name="magnet"]');
    if (field) { try { field.focus(); } catch (error) { /* ignore */ } }
  }
  function closeAddTorrent() {
    var panel = document.getElementById("v2-add-torrent");
    if (!panel || !panel.hasAttribute("open")) return;
    panel.removeAttribute("open");
    var opener = document.querySelector("[data-add-torrent-toggle]");
    if (opener) { try { opener.focus(); } catch (error) { /* ignore */ } }
  }
  // The frame takes the keyboard while it is open: Tab stays inside it, as in a
  // dialog, so a keystroke cannot land on the page hidden behind.
  document.addEventListener("keydown", function (event) {
    if (event.key !== "Tab") return;
    var panel = document.getElementById("v2-add-torrent");
    if (!panel || !panel.hasAttribute("open")) return;
    var list = focusables(panel);
    if (!list.length) return;
    var first = list[0];
    var last = list[list.length - 1];
    if (event.shiftKey && document.activeElement === first) { event.preventDefault(); last.focus(); }
    else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first.focus(); }
  }, true);
  document.addEventListener("click", function (event) {
    var close = event.target.closest && event.target.closest("[data-add-torrent-close]");
    if (!close) return;
    event.preventDefault();
    closeAddTorrent();
  });
  document.addEventListener("click", function (event) {
    var toggle = event.target.closest && event.target.closest("[data-add-torrent-toggle]");
    if (!toggle) return;
    var panel = document.getElementById("v2-add-torrent");
    if (!panel) return;
    var open = !panel.hasAttribute("open");
    if (open) panel.setAttribute("open", ""); else panel.removeAttribute("open");
    toggle.setAttribute("aria-expanded", open ? "true" : "false");
    if (open) focusAddTorrent(panel);
  });

  // Old bookmarks still carry the #v2-add-torrent anchor: honour it, then drop
  // it so a reload does not keep opening the form.
  function openAddFormFromAnchor() {
    var panel = document.getElementById("v2-add-torrent");
    if (!panel || window.location.hash !== "#v2-add-torrent") return;
    panel.setAttribute("open", "");
    focusAddTorrent(panel);
    try { window.history.replaceState(null, "", window.location.pathname + window.location.search); } catch (error) { /* ignore */ }
  }

  // Keep the top-bar toggle's aria-expanded honest when the panel is opened or
  // closed elsewhere (its own summary, a shared link): toggle does not bubble.
  document.addEventListener("toggle", function (event) {
    var panel = event.target;
    if (!panel || panel.id !== "v2-add-torrent") return;
    var toggle = document.querySelector("[data-add-torrent-toggle]");
    if (toggle) toggle.setAttribute("aria-expanded", panel.open ? "true" : "false");
  }, true);

  // Pull to refresh for the installed app, where the browser's own gesture
  // is not available. In a normal browser tab the native gesture is used.
  function initPullToRefresh() {
    var standalone = (window.matchMedia && window.matchMedia("(display-mode: standalone)").matches) || window.navigator.standalone;
    if (!standalone || !("ontouchstart" in window)) return;
    var startY = null, pulled = 0;
    var hint = document.createElement("div");
    hint.className = "ptr-hint";
    hint.textContent = t("↓ Rilascia per aggiornare");
    hint.hidden = true;
    document.body.appendChild(hint);
    window.addEventListener("touchstart", function (event) {
      startY = window.scrollY <= 0 && !activeDialog ? event.touches[0].clientY : null;
      pulled = 0;
    }, { passive: true });
    window.addEventListener("touchmove", function (event) {
      if (startY === null) return;
      pulled = event.touches[0].clientY - startY;
      hint.hidden = pulled < 30;
      hint.classList.toggle("ready", pulled > 90);
    }, { passive: true });
    window.addEventListener("touchend", function () {
      if (startY !== null && pulled > 90) window.location.reload();
      startY = null;
      hint.hidden = true;
    });
  }
  // The clock in the top bar: the server writes its time once (epoch and time
  // zone offset) and the page moves it on every 5 s, hours and minutes only.
  // No request is spent on it.
  function initClock() {
    var clock = document.querySelector("[data-v2-clock]");
    if (!clock) return;
    var epoch = parseInt(clock.getAttribute("data-epoch") || "0", 10);
    var offset = parseInt(clock.getAttribute("data-tz-offset") || "0", 10);
    if (!isFinite(epoch) || epoch <= 0) return;
    var skew = epoch - Date.now();
    var lang = doc.getAttribute("lang") || "it";
    var dateFormat = null;
    try { dateFormat = new Intl.DateTimeFormat(lang, { weekday: "short", day: "numeric", month: "short", timeZone: "UTC" }); } catch (error) { dateFormat = null; }
    function pad(value) { return value < 10 ? "0" + value : String(value); }
    function tick() {
      var shifted = new Date(Date.now() + skew + offset * 60000);
      var time = clock.querySelector("strong");
      var date = clock.querySelector("small");
      if (time) time.textContent = pad(shifted.getUTCHours()) + ":" + pad(shifted.getUTCMinutes());
      if (date && dateFormat) date.textContent = dateFormat.format(shifted);
    }
    tick();
    window.setInterval(tick, 5000);
  }
  initClock();

  // The traffic chart interval is remembered per browser and in the URL, so
  // a reload or a shared dashboard link keeps the chosen minutes.
  function initTrafficPeriod() {
    var el = document.getElementById("v2-live-traffic");
    if (!el) return;
    function validPeriod(value) {
      var text = String(value || "").trim();
      if (text === "30m" || text === "24h" || text === "7d" || text === "30d") return true;
      if (!/^\d+$/.test(text)) return false;
      var number = Number(text);
      return number >= 5 && number <= 43200;
    }
    function remember(period, updateURL) {
      if (!validPeriod(period)) return;
      storageSet("gextto_traffic_period", period);
      if (!updateURL) return;
      try {
        var url = new URL(window.location.href);
        if (url.searchParams.get("traffic") !== period) {
          url.searchParams.set("traffic", period);
          window.history.replaceState(null, "", url.pathname + url.search + url.hash);
        }
      } catch (error) { /* the stored value still lasts */ }
    }
    var last = el.getAttribute("data-period") || "";
    var params = new URLSearchParams(window.location.search);
    var inURL = params.get("traffic");
    if (inURL && validPeriod(inURL)) {
      remember(inURL, false);
    } else {
      var saved = storageGet("gextto_traffic_period");
      if (validPeriod(saved) && saved !== last) {
        var url = "/dashboard/traffic?period=" + encodeURIComponent(saved);
        if (window.htmx && window.htmx.ajax) {
          window.htmx.ajax("GET", url, { target: "#v2-live-traffic", swap: "outerHTML" });
        } else {
          fetch(url, { credentials: "same-origin" }).then(function (response) {
            return response.ok ? response.text() : Promise.reject();
          }).then(function (html) {
            var fresh = document.getElementById("v2-live-traffic");
            if (!fresh) return;
            fresh.outerHTML = html;
            if (window.htmx) window.htmx.process(document.getElementById("v2-live-traffic"));
            sync();
          }).catch(function () {});
        }
      }
    }
    function sync() {
      var node = document.getElementById("v2-live-traffic");
      if (!node) return;
      var period = node.getAttribute("data-period") || "";
      if (!validPeriod(period)) return;
      if (last && period !== last) remember(period, true);
      last = period;
    }
    // The clamped-value notice lives outside #v2-live-traffic once shown, so
    // the live SSE refresh does not wipe it right away; a valid request clears it.
    function syncClampNotice() {
      var node = document.getElementById("v2-live-traffic");
      var box = document.getElementById("v2-traffic-clamped");
      if (!node || !box) return;
      var notice = node.querySelector(".traffic-period-clamped");
      if (notice) {
        box.textContent = notice.textContent;
        box.hidden = false;
        notice.remove();
      } else {
        box.textContent = "";
        box.hidden = true;
      }
    }
    document.addEventListener("htmx:afterSwap", sync);
    document.addEventListener("htmx:afterSettle", sync);
    document.addEventListener("htmx:afterSwap", syncClampNotice);
    syncClampNotice();
  }

  function initLiveMetrics() {
    if (!window.EventSource) return;
    var stream = null;
    var streamTraffic = "";
    // The chart interval the user set with the spinner: the SSE traffic
    // fragment is rendered for that same interval, not always the half hour.
    function currentTrafficPeriod() {
      var el = document.getElementById("v2-live-traffic");
      return el ? (el.getAttribute("data-period") || "30m") : "";
    }
    // Only the fragments this page actually hosts: the dashboard is the only
    // page with the traffic panel, and the stream used to build and send it
    // everywhere.
    function wantedParts() {
      var wanted = [["top", "v2-live-top-metrics"], ["mobile", "v2-live-mobile-metrics"],
        ["status", "v2-live-status"], ["traffic", "v2-live-traffic"], ["side", "v2-live-side"],
        ["dash", "v2-dash-stats"]];
      var parts = [];
      for (var i = 0; i < wanted.length; i++) {
        if (document.getElementById(wanted[i][1])) parts.push(wanted[i][0]);
      }
      return parts.join(",");
    }
    function openStream() {
      if (stream || document.hidden) return;
      var parts = wantedParts();
      streamTraffic = document.getElementById("v2-live-traffic") ? currentTrafficPeriod() : "";
      var url = "/partial/chrome/sse?parts=" + encodeURIComponent(parts);
      if (streamTraffic) url += "&traffic=" + encodeURIComponent(streamTraffic);
      stream = new EventSource(url);
      stream.addEventListener("chrome-top", function (e) {
        var el = document.getElementById("v2-live-top-metrics");
        if (el) el.outerHTML = e.data;
        updateDownloadsBadge();
      });
      stream.addEventListener("chrome-mobile", function (e) {
        var el = document.getElementById("v2-live-mobile-metrics");
        if (el) el.outerHTML = e.data;
        updateDownloadsBadge();
        updateProblemsChip();
      });
      stream.addEventListener("chrome-status", function (e) {
        var el = document.getElementById("v2-live-status");
        if (el) el.outerHTML = e.data;
      });
      stream.addEventListener("chrome-side", function (e) {
        var el = document.getElementById("v2-live-side");
        if (el) el.outerHTML = e.data;
      });
      stream.addEventListener("chrome-dash", function (e) {
        // The Dashboard strip of load, network, torrents, space and archive.
        var el = document.getElementById("v2-dash-stats");
        if (el) el.outerHTML = e.data;
      });
      stream.addEventListener("chrome-traffic", function (e) {
        // Only the Dashboard hosts this panel; elsewhere it is a no-op.
        var el = document.getElementById("v2-live-traffic");
        // The longer intervals refresh themselves every 10 minutes: the
        // stream updates only the charts drawn from the live samples.
        if (!el || el.getAttribute("data-live") !== "1") return;
        el.outerHTML = e.data;
        // The interval spinner inside it is htmx: wire the new node.
        var fresh = document.getElementById("v2-live-traffic");
        if (fresh && window.htmx) window.htmx.process(fresh);
      });
    }
    // Changing the interval redraws the panel with htmx. When the new interval
    // is still live, reopen the stream so its frames carry that interval too.
    function syncTrafficStream() {
      if (!stream) return;
      var el = document.getElementById("v2-live-traffic");
      if (!el || el.getAttribute("data-live") !== "1") return;
      if (currentTrafficPeriod() !== streamTraffic) { closeStream(); openStream(); }
    }
    document.addEventListener("htmx:afterSwap", syncTrafficStream);
    document.addEventListener("htmx:afterSettle", syncTrafficStream);
    // A hidden tab keeps no stream open: the server stops rendering four
    // fragments every 5 s for a page nobody sees. Coming back opens it again,
    // and the server answers with a fresh frame at once.
    function closeStream() {
      if (!stream) return;
      stream.close();
      stream = null;
    }
    document.addEventListener("visibilitychange", function () {
      if (document.hidden) closeStream(); else openStream();
    });
    openStream();
  }

  if ("serviceWorker" in navigator && window.isSecureContext) {
    window.addEventListener("load", function () { navigator.serviceWorker.register("/sw.js").catch(function () { /* optional */ }); });
  }

  // Setup wizard: a detected mount fills the library field; the login fields
  // follow their checkbox.
  document.addEventListener("click", function (event) {
    var button = event.target.closest ? event.target.closest("[data-v2-setup-fill]") : null;
    if (!button) return;
    var input = document.getElementById("v2-setup-" + button.getAttribute("data-v2-setup-fill"));
    if (input) { input.value = button.getAttribute("data-value") || ""; input.focus(); }
  });
  function syncSetupToggles() {
    var toggles = document.querySelectorAll("[data-v2-setup-toggle]");
    for (var i = 0; i < toggles.length; i++) {
      var target = document.getElementById(toggles[i].getAttribute("data-v2-setup-toggle"));
      if (target) target.hidden = !toggles[i].checked;
    }
  }
  document.addEventListener("change", function (event) {
    if (event.target.matches && event.target.matches("[data-v2-setup-toggle]")) syncSetupToggles();
  });
  document.addEventListener("DOMContentLoaded", syncSetupToggles);

  // Bandwidth schedule: one choice per day (Non attiva / Limite / Auto). Only
  // "Limite" uses the two speed numbers, so every other mode disables them while
  // the time fields stay editable.
  function syncScheduleRows(root) {
    var scope = (root && root.querySelectorAll) ? root : document;
    var rows = scope.querySelectorAll(".setting-week tbody tr");
    for (var i = 0; i < rows.length; i++) {
      var mode = rows[i].querySelector('select[name$="-mode"]');
      if (!mode) continue;
      var limited = mode.value === "limit";
      var speeds = rows[i].querySelectorAll('input[name$="-dl"], input[name$="-ul"]');
      for (var j = 0; j < speeds.length; j++) speeds[j].disabled = !limited;
    }
  }
  document.addEventListener("change", function (event) {
    if (event.target.matches && event.target.matches('select[name$="-mode"]')) {
      syncScheduleRows(event.target.closest(".setting-week"));
    }
  });
  document.addEventListener("htmx:afterSwap", function (event) { syncScheduleRows(event.target); });

  // ------------------------------------------------------ eD2k results --
  // The eD2k filters work on the files aMule already returned: narrowing the
  // list costs no new search (which would take the configured seconds again)
  // and behaves the same on the eD2k page and in the archive block.
  function applyEd2kFilter(panel) {
    var bar = panel.querySelector("[data-ed2k-filter]");
    var tbody = panel.querySelector("tbody");
    if (!bar || !tbody) return;
    var name = bar.querySelector("[data-ed2k-filter-name]");
    var sources = bar.querySelector("[data-ed2k-filter-sources]");
    var size = bar.querySelector("[data-ed2k-filter-size]");
    var unit = bar.querySelector("[data-ed2k-filter-unit]");
    var known = bar.querySelector("[data-ed2k-filter-known]");
    var sort = bar.querySelector("[data-ed2k-filter-sort]");
    var shown = panel.querySelector("[data-ed2k-shown]");
    var rows = Array.prototype.slice.call(tbody.querySelectorAll("tr[data-ed2k-name]"));
    var original = rows.slice();
    if (!name || !sources || !size || !unit || !known || !sort) return;
    function value(row, key) {
      return row.getAttribute("data-ed2k-" + key) || "";
    }
    function run() {
      var term = (name.value || "").trim().toLowerCase();
      var minSources = parseInt(sources.value, 10) || 0;
      var minSize = (parseFloat(size.value) || 0) * (parseInt(unit.value, 10) || 1048576);
      var hideKnown = known.checked;
      var visible = 0;
      for (var i = 0; i < rows.length; i++) {
        var row = rows[i];
        var ok = (!term || value(row, "name").toLowerCase().indexOf(term) >= 0) &&
          (parseInt(value(row, "sources"), 10) || 0) >= minSources &&
          (parseInt(value(row, "size"), 10) || 0) >= minSize &&
          (!hideKnown || value(row, "known") !== "1");
        row.hidden = !ok;
        if (ok) visible++;
      }
      if (shown) shown.textContent = String(visible);
      var order = sort.value;
      if (order === "name") {
        rows.slice().sort(function (a, b) {
          return value(a, "name").localeCompare(value(b, "name"));
        }).forEach(function (row) { tbody.appendChild(row); });
      } else if (order === "size-desc" || order === "size-asc") {
        var sign = order === "size-asc" ? 1 : -1;
        rows.slice().sort(function (a, b) {
          return sign * ((parseInt(value(a, "size"), 10) || 0) - (parseInt(value(b, "size"), 10) || 0));
        }).forEach(function (row) { tbody.appendChild(row); });
      } else {
        original.forEach(function (row) { tbody.appendChild(row); });
      }
    }
    var controls = [name, sources, size, unit, known, sort];
    for (var i = 0; i < controls.length; i++) {
      controls[i].addEventListener("input", run);
      controls[i].addEventListener("change", run);
    }
    var reset = bar.querySelector("[data-ed2k-filter-reset]");
    if (reset) {
      reset.addEventListener("click", function () {
        name.value = "";
        sources.value = "0";
        size.value = "0";
        unit.value = "1048576";
        known.checked = false;
        sort.value = "";
        run();
        name.focus();
      });
    }
    run();
  }
  function initEd2kFilters(root) {
    var scope = (root && root.querySelectorAll) ? root : document;
    var panels = Array.prototype.slice.call(scope.querySelectorAll("[data-ed2k-results]"));
    if (scope.matches && scope.matches("[data-ed2k-results]")) panels.push(scope);
    for (var i = 0; i < panels.length; i++) {
      if (panels[i].getAttribute("data-ed2k-ready")) continue;
      panels[i].setAttribute("data-ed2k-ready", "1");
      applyEd2kFilter(panels[i]);
    }
  }
  document.addEventListener("htmx:afterSwap", function (event) { initEd2kFilters(event.target); });

  document.addEventListener("DOMContentLoaded", function () { ensureTooltips(document); scanModal(); pinLogTail(); updateTorrentSelection(); updateLogsFollowButton(); initToastRegion(); updateProblemsChip(); updateDownloadsBadge(); collapseOnPhone(); openAddFormWithLink(); openAddFormFromAnchor(); initPullToRefresh(); initTrafficPeriod(); initLiveMetrics(); syncScheduleRows(document); initEd2kFilters(document); });
})();
