import { test, expect } from "@playwright/test";

const navViews: Record<string, string> = {
  "Salute": "health",
  "Configurazione": "settings",
  "Scarico": "downloads",
  "Film": "movies",
  "Archivio": "archive",
  "Manutenzione": "maintenance",
  "Log": "logs",
};
const nav = (page: import("@playwright/test").Page, label: string) =>
  page.locator(`aside .nav-item:not(.nav-search):not(.nav-mobile-system-extra)[href="/?view=${navViews[label]}"]`);

test("salute e configurazione sono raggiungibili", async ({ page }) => {
  await page.goto("/");
  await expect(page.locator("h1").filter({ hasText: "Dashboard" })).toBeVisible();

  await nav(page, "Salute").click();
  await expect(page.locator("h2").filter({ hasText: "Percorsi" })).toBeVisible();
  await expect(page.locator("h2").filter({ hasText: "Dischi" })).toBeVisible();
  await expect(page.locator("h2").filter({ hasText: "Stato sorgenti" })).toBeVisible();

  await nav(page, "Configurazione").click();
  await expect(page.locator("input.settings-search")).toBeVisible({ timeout: 20000 });
});

test("una singola impostazione può essere salvata", async ({ page }) => {
  await page.route("**/settings/save", async (route) => {
    const key = new URL(route.request().url()).searchParams.get("key") || "refresh_interval";
    await route.fulfill({
      contentType: "text/html; charset=utf-8",
      body: `<form class="setting-row" data-setting-key="${key}"><small class="setting-status"><span class="htx-status ok">Salvato</span></small></form>`,
    });
  });
  await page.goto("/");
  await nav(page, "Configurazione").click();
  const form = page.locator("#v2-setting-refresh_interval");
  const input = form.locator('input[name="value"]');
  await expect(input).toBeVisible({ timeout: 20000 });
  await input.fill("17");
  await form.getByRole("button", { name: "Salva" }).click();
  await expect(page.locator('[data-setting-key] .htx-status')).toHaveText("Salvato");
});

test("il menu non ha voci duplicate", async ({ page }) => {
  await page.goto("/");
  // Su desktop il gruppo Sistema è espanso: eventuali voci "mobile" riattivate
  // per errore comparirebbero qui come duplicati.
  const ids: string[] = await page.locator("aside .nav-item:visible").evaluateAll((nodes) =>
    nodes.map((node) => node.getAttribute("data-nav")).filter((id): id is string => Boolean(id))
  );
  const counts = new Map<string, number>();
  for (const id of ids) counts.set(id, (counts.get(id) ?? 0) + 1);
  const duplicates = [...counts.entries()].filter(([, count]) => count > 1).map(([id]) => id);
  expect(duplicates).toEqual([]);
});

test("la navigazione desktop conserva la barra laterale verticale", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto("/");
  const navStyle = await page.locator(".sidebar nav:not(.nav-docs)").evaluate((nav) => ({
    display: getComputedStyle(nav).display,
    direction: getComputedStyle(nav).flexDirection,
  }));
  expect(navStyle).toEqual({ display: "flex", direction: "column" });
});

test("scarico espone aggiunta torrent e registrazione magnet", async ({ page }) => {
  await page.goto("/");
  await nav(page, "Scarico").click();
  // The form is hidden behind the top-bar toggle so the closed block costs no
  // vertical space; the toggle opens it.
  const toggle = page.locator("[data-add-torrent-toggle]");
  await expect(toggle).toBeVisible();
  await expect(page.locator("details.add-torrent-panel")).toBeHidden();
  await toggle.click();
  await expect(page.locator("details.add-torrent-panel")).toBeVisible();
  await expect(page.locator("h2").filter({ hasText: "Aggiungi torrent" })).toBeVisible();
  await expect(page.locator("label.check").filter({ hasText: "Scarica subito" })).toBeVisible();
});

test("il pulsante Aggiungi torrent apre il modulo nella pagina in cui si trova", async ({ page }) => {
  await page.goto("/");
  // Both the button and the form are in the chrome: the frame opens over the
  // page you are reading, with no jump to another view.
  const toggle = page.locator("[data-add-torrent-toggle]");
  await expect(toggle).toBeVisible();
  const before = page.url();
  await toggle.click();
  await expect(page).toHaveURL(before);
  await expect(page.locator("#v2-page")).toHaveAttribute("data-view", "dashboard");
  await expect(page.locator("details.add-torrent-panel")).toBeVisible();
  await expect(page.locator('input[name="magnet"]')).toBeFocused();
});

test("stato, metriche e comandi stanno su una riga, il titolo sotto", async ({ page }) => {
  await page.setViewportSize({ width: 1920, height: 900 });
  await page.goto("/?view=downloads");
  const chrome = await page.evaluate(() => {
    const box = (selector: string) => {
      const element = document.querySelector(selector);
      if (!element) return null;
      const rect = element.getBoundingClientRect();
      return { x: Math.round(rect.x), top: Math.round(rect.top), bottom: Math.round(rect.bottom), middle: Math.round(rect.y + rect.height / 2) };
    };
    return {
      pill: box(".system-pill"),
      metrics: box("#v2-live-top-metrics .top-metric"),
      clock: box(".current-time"),
      refresh: box(".btn-refresh"),
      appearance: box(".appearance-toggle"),
      add: box("[data-add-torrent-toggle]"),
      title: box(".topbar-title h1"),
    };
  });
  for (const key of ["pill", "metrics", "clock", "refresh", "appearance", "add", "title"] as const) {
    expect(chrome[key], key).not.toBeNull();
  }
  // Left to right: state, live figures, clock, Aggiorna, Aspetto, Aggiungi.
  expect(chrome.pill!.x).toBeLessThan(chrome.metrics!.x);
  expect(chrome.metrics!.x).toBeLessThan(chrome.clock!.x);
  expect(chrome.clock!.x).toBeLessThan(chrome.refresh!.x);
  expect(chrome.refresh!.x).toBeLessThan(chrome.appearance!.x);
  expect(chrome.appearance!.x).toBeLessThan(chrome.add!.x);
  for (const key of ["metrics", "clock", "refresh", "appearance", "add"] as const) {
    expect(Math.abs(chrome[key]!.middle - chrome.pill!.middle), key).toBeLessThanOrEqual(4);
  }
  // The page title is on its own row, under the controls.
  expect(chrome.title!.top).toBeGreaterThanOrEqual(chrome.add!.bottom);
});

test("la Dashboard apre con la fascia dei numeri, senza ripeterli nella barra in alto", async ({ page }) => {
  await page.setViewportSize({ width: 1920, height: 900 });
  await page.goto("/");
  await expect(page.locator("#v2-dash-stats")).toBeVisible();
  await expect(page.locator("#v2-dash-stats .dash-tile")).toHaveCount(5);
  await expect(page.locator("#v2-live-top-metrics")).toHaveCount(0);
  await expect(page.locator(".top-kpis")).toHaveCount(0);
  await expect(page.locator("#v2-dash-now")).toBeVisible();
  await expect(page.locator("#v2-dash-health")).toBeVisible();
  await expect(page.locator(".dash-week .dash-day")).toHaveCount(7);
  // Every other page keeps the live figures in the top bar and has no strip.
  await page.goto("/?view=downloads");
  await expect(page.locator("#v2-dash-stats")).toHaveCount(0);
  await expect(page.locator("#v2-live-top-metrics")).toHaveCount(1);
});

test("la selezione torrent aggiorna il riepilogo delle azioni", async ({ page }) => {
  await page.route("**/downloads/table", async (route) => {
    await route.fulfill({
      contentType: "text/html; charset=utf-8",
      body: `<div id="v2-torrents-wrap"><form id="v2-torrent-form">
        <span data-v2-selected-count>0 selezionati</span>
        <input type="checkbox" data-v2-select value="selection-test" aria-label="Seleziona test" />
      </form></div>
      <div class="view" data-torrents-slot>
      </div>`,
    });
  });
  await page.goto("/?view=downloads");
    const checkbox = page.locator("[data-v2-select]").first();
    if (!(await checkbox.isVisible())) {
      await page.locator('#v2-torrent-form button[name="refresh"]').click();
    }
  await expect(checkbox).toBeVisible();
  await checkbox.check();
  await expect(page.locator("[data-v2-selected-count]")).toContainText("1 selezionati");
});

test("shift+clic seleziona l'intervallo di righe", async ({ page }) => {
  await page.route("**/downloads/table", async (route) => {
    const rows = [1, 2, 3, 4].map((n) => `<tr><td><input type="checkbox" data-v2-select value="range-${n}" aria-label="Seleziona ${n}" /></td></tr>`).join("");
    await route.fulfill({
      contentType: "text/html; charset=utf-8",
      body: `<div id="v2-torrents-wrap"><form id="v2-torrent-form">
        <span data-v2-selected-count>0 selezionati</span>
        <table><tbody>${rows}</tbody></table>
      </form></div>
      <div class="view" data-torrents-slot>
      </div>`,
    });
  });
  await page.goto("/?view=downloads");
  const boxes = page.locator("[data-v2-select]");
  if (!(await boxes.first().isVisible())) {
    await page.locator('#v2-torrent-form button[name="refresh"]').click();
  }
  await expect(boxes).toHaveCount(4);
  await boxes.nth(0).click();
  await boxes.nth(3).click({ modifiers: ["Shift"] });
  for (let i = 0; i < 4; i++) await expect(boxes.nth(i)).toBeChecked();
  await expect(page.locator("[data-v2-selected-count]")).toContainText("4 selezionati");
});

test("/ porta al filtro e un magnet incollato compila Aggiungi torrent", async ({ page }) => {
  await page.goto("/?view=downloads");
  await page.locator("body").click({ position: { x: 5, y: 5 } });
  await page.keyboard.press("/");
  await expect(page.locator("#v2-filter")).toBeFocused();
  await page.locator("h1").first().click();
  const magnet = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567";
  await page.evaluate((text) => {
    const data = new DataTransfer();
    data.setData("text/plain", text);
    document.body.dispatchEvent(new ClipboardEvent("paste", { clipboardData: data, bubbles: true, cancelable: true }));
  }, magnet);
  await expect(page.locator("#v2-add-torrent")).toHaveAttribute("open", "");
  await expect(page.locator("#v2-add-torrent input[name='magnet']")).toHaveValue(magnet);
});

test("selettore lingua presente e selezionabile", async ({ page }) => {
  await page.goto("/");
  // Language, text size, font and theme live in the Aspetto menu of the top bar.
  await expect(page.locator(".lang-select")).toBeHidden();
  await page.locator(".appearance-toggle").click();
  await expect(page.locator(".lang-select")).toBeVisible();
  await page.locator(".lang-select").selectOption("en");
  await page.waitForLoadState("domcontentloaded");
  await expect(page.locator("aside .nav-item").first()).toBeVisible();
  await page.locator(".appearance-toggle").click();
  await page.locator(".lang-select").selectOption("it");
  await expect(page.locator("aside .nav-item").filter({ hasText: "Scarico" }).first()).toBeVisible({ timeout: 15000 });
});

test("manuale e changelog puntano alla documentazione online", async ({ page }) => {
  await page.goto("/");
  const manual = page.locator('aside .nav-docs .nav-doc[data-nav="manual"]');
  await expect(manual).toHaveAttribute("href", "https://github.com/buzzqw/gextto/blob/main/docs/MANUAL.it.md");
  await expect(manual).toHaveAttribute("target", "_blank");
  const changelog = page.locator('aside .nav-docs .nav-doc[data-nav="changelog"]');
  await expect(changelog).toHaveAttribute("href", "https://github.com/buzzqw/gextto/blob/main/changelog.md");
  await expect(changelog).toHaveAttribute("target", "_blank");
});

test("manutenzione espone la revisione rinomina cartella", async ({ page }) => {
  await page.goto("/");
  await nav(page, "Manutenzione").click();
  await expect(page.locator("h2").filter({ hasText: "Rinomina contenuto cartella" })).toBeVisible();
  await expect(page.getByRole("textbox", { name: "Cartella", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Scansiona e proponi" })).toBeVisible();
});

test("manutenzione SQL dell'archivio ha un tab e usa la lingua scelta", async ({ page }) => {
  await page.goto("/?view=maintenance");
  await page.getByRole("tab", { name: "Manutenzione SQL dell'archivio" }).click();
  await expect(page.locator("#v2-archive-sql-panel")).toBeVisible();
  const language = page.locator("#v2-archive-sql-language");
  await expect(language).toBeVisible();
  await language.selectOption("eng");
  const languageOp = page.locator(".v2-archive-sql-op", { hasText: "Release nella lingua selezionata più vecchie di 6 mesi" });
  await languageOp.getByRole("button", { name: "Anteprima", exact: true }).click();
  await expect(page.locator("#v2-archive-sql-output")).toContainText("righe corrispondenti");
  await expect(page.locator("#v2-archive-sql-output")).toContainText("English");
});

test("le diagnostiche SQL mostrano il risultato in vista", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 480 });
  await page.goto("/?view=maintenance&tab=archive-sql");
  const operation = page.locator(".v2-archive-sql-op", { hasText: "Stato dell'archivio" });
  await operation.scrollIntoViewIfNeeded();
  await operation.getByRole("button", { name: "Esegui", exact: true }).click();
  const output = page.locator("#v2-archive-sql-output");
  await expect(output).toContainText("righe corrispondenti");
  await expect(output).toBeInViewport();
});

test("manutenzione SQL mostra l'indicatore mentre la query lavora", async ({ page }) => {
  await page.goto("/?view=maintenance&tab=archive-sql");
  await page.route("**/maintenance/archive-sql/preview", async (route) => {
    await new Promise((resolve) => setTimeout(resolve, 1200));
    await route.fulfill({ contentType: "text/html; charset=utf-8", body: "<div>ok</div>" });
  });
  const operation = page.locator(".v2-archive-sql-op", { hasText: "Release più vecchie di 6 mesi" }).first();
  await operation.getByRole("button", { name: "Anteprima", exact: true }).click();
  const working = page.locator("#v2-archive-sql-working");
  await expect(working).toHaveClass(/htmx-request/);
  await expect(working).toContainText("Query in corso");
  await expect(working).not.toHaveClass(/htmx-request/);
});

test("manutenzione chiude con build completa e commit", async ({ page }) => {
  await page.goto("/?view=maintenance");
  const info = page.locator(".v2-build-info");
  await expect(info).toBeVisible();
  await expect(info).toContainText("Versione");
  await expect(info).toContainText("build");
  await expect(info).toContainText("commit");
  // The short hash is shown, the full commit is in the tooltip.
  const commit = info.locator("code");
  await expect(commit).toHaveText(/^[0-9a-f]{7,8}$|^—$/);
  await expect(commit).toHaveAttribute("title", /^([0-9a-f]{40})?$/);
});

test("ricerca impostazioni apre la tab e raggiunge il campo", async ({ page }) => {
  await page.goto("/?view=settings");
  const search = page.locator("input.settings-search");
  await expect(search).toBeVisible({ timeout: 20000 });
  await search.fill("ram disk");
  const hit = page.locator("#v2-settings-search a").filter({ hasText: "Cartella RAM disk" }).first();
  await expect(hit).toBeVisible();
  await hit.click();
  await expect(page.locator("h1").filter({ hasText: "Configurazione" })).toBeVisible();
  await expect(page.locator("#input-torrent_ramdisk_dir")).toBeVisible();
});

test("il menu Aspetto resta dentro la finestra della Dashboard", async ({ page }) => {
  // The Dashboard pushes the button to the far right of its row: the panel used
  // to be cut by the window edge there.
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto("/");
  await page.locator(".appearance-toggle").click();
  const panel = page.locator(".appearance-panel");
  await expect(panel).toBeVisible();
  const box = await panel.boundingBox();
  const width = await page.evaluate(() => window.innerWidth);
  expect(box).not.toBeNull();
  expect(box!.x).toBeGreaterThanOrEqual(0);
  expect(box!.x + box!.width).toBeLessThanOrEqual(width);
});

test("il menu «⋯» di una riga non apre il dettaglio del torrent", async ({ page }) => {
  // The row opens the detail drawer when the click lands on a dead area. The
  // menu is a <details> whose head is a summary: it must stay its own thing.
  await page.route("**/partial/downloads/rows", async (route) => {
    await route.fulfill({
      contentType: "text/html; charset=utf-8",
      body: `<div id="v2-download-rows" data-v2-poll hx-post="/partial/downloads/rows" hx-target="this" hx-include="#v2-torrent-form" hx-trigger="every 5s [window.gexttoCanPoll()], v2wake" hx-swap="outerHTML">
        <table class="data-table torrent-table"><tbody><tr id="v2-torrent-abc" data-hash="abc"><td class="torrent-card-cell"><div class="torrent-card">
          <button class="torrent-open" type="button" hx-get="/downloads/detail?hash=abc&tab=general" hx-target="#v2-detail-drawer" hx-swap="innerHTML">Nome</button>
          <div class="row-actions"><details class="v2-menu" data-v2-menu><summary class="btn sm icon-action" aria-label="Altre azioni">⋯</summary>
            <div class="v2-menu-panel v2-menu-end"><button class="v2-menu-item" type="submit" name="row_action" value="recheck:abc">Verifica dati</button></div>
          </details></div>
        </div></td></tr></tbody></table></div>`,
    });
  });
  let details = 0;
  page.on("request", (request) => { if (request.url().includes("/downloads/detail")) details += 1; });
  await page.goto("/?view=downloads");
  const menu = page.locator("#v2-download-rows details.v2-menu");
  await expect(menu).toBeVisible({ timeout: 15000 });
  await page.locator("#v2-download-rows details.v2-menu > summary").click();
  await expect(menu).toHaveAttribute("open", "");
  await page.waitForTimeout(500);
  expect(details).toBe(0);
  await expect(page.locator("#v2-detail-drawer")).toBeHidden();
});

test("la tabella peer si ordina cliccando le intestazioni", async ({ page }) => {
  // The detail panel is fetched and replaced on every refresh: the sort must
  // live in the page and toggle the direction on a second click.
  const panel = `<table class="data-table" data-v2-peers-table><thead><tr>
    <th scope="col"><button type="button" class="table-sort-button" data-v2-peer-sort data-col="0" aria-label="Ordina per Peer">Peer <span data-v2-peer-arrow aria-hidden="true">↕</span></button></th>
    <th scope="col"><button type="button" class="table-sort-button" data-v2-peer-sort data-col="1" aria-label="Ordina per Download">↓ <span data-v2-peer-arrow aria-hidden="true">↕</span></button></th>
    </tr></thead><tbody>
      <tr><td>192.0.2.2:6881</td><td data-sort-value="100">100 kB/s</td></tr>
      <tr><td>192.0.2.1:6881</td><td data-sort-value="900">900 kB/s</td></tr>
    </tbody></table>`;
  await page.goto("/?view=downloads");
  await page.evaluate((html) => {
    const drawer = document.getElementById("v2-detail-drawer");
    drawer.hidden = false;
    drawer.innerHTML = html;
  }, panel);
  const rows = page.locator("[data-v2-peers-table] tbody tr");
  const speed = page.locator('[data-v2-peer-sort][data-col="1"]');
  await speed.click();
  await expect(rows.first()).toContainText("192.0.2.2:6881");
  await expect(page.locator("[data-v2-peers-table] th").nth(1)).toHaveAttribute("aria-sort", "ascending");
  await speed.click();
  await expect(rows.first()).toContainText("192.0.2.1:6881");
  await expect(page.locator("[data-v2-peers-table] th").nth(1)).toHaveAttribute("aria-sort", "descending");
});

test.describe("mobile", () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true });

  test("navigazione di base usabile senza overflow", async ({ page }) => {
    await page.goto("/");
    await expect(page.locator("h1")).toBeVisible();
    await nav(page, "Film").click();
    await expect(page.locator("h2").filter({ hasText: "Film monitorati" })).toBeVisible({ timeout: 20000 });
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    expect(overflow).toBeLessThanOrEqual(2);
  });

  test("la striscia di stato mostra servizio e velocità e porta alle pagine", async ({ page }) => {
    await page.goto("/");
    const strip = page.locator(".mobile-status-strip");
    await expect(strip).toBeVisible();
    await expect(strip.locator('a[href="/?view=health"]')).toBeVisible();
    await expect(strip.locator('a[href="/?view=downloads"]').first()).toContainText("↓");
    // A dry-run daemon says so in the strip.
    await expect(strip).toContainText("DRY-RUN");
    // CPU and RAM live in Salute, not on every page.
    await expect(strip).not.toContainText("CPU");
  });

  test("un link condiviso apre Scarico con il modulo già compilato", async ({ page }) => {
    const magnet = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Test";
    await page.goto("/share?text=" + encodeURIComponent("guarda " + magnet));
    await expect(page).toHaveURL(/view=downloads/);
    await expect(page.locator('input[name="magnet"]')).toHaveValue(magnet);
    await expect(page.locator("details.add-torrent-panel")).toHaveAttribute("open", "");
  });

  test("Scarico accetta più link eD2k e le impostazioni eD2k sono leggibili", async ({ page }) => {
    await page.goto("/?view=downloads");
    // The search block (release search and eD2k links) is collapsed under the
    // queue: on a phone it is one tap, and the list of transfers comes first.
    await page.locator(".downloads-search-panel > summary").click();
    const links = page.locator('textarea[name="ed2k_link"]');
    await expect(links).toBeVisible();
    await expect(links).toHaveAttribute("rows", "2");
    await expect(page.locator('button:has-text("Apri link eD2k")')).toBeVisible();
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    expect(overflow).toBeLessThanOrEqual(2);

    await page.goto("/?view=settings");
    await page.locator("input.settings-search").fill("aMule");
    await expect(page.locator("#v2-settings-search").getByText("aMule — porta connessioni esterne (EC)")).toBeVisible();
    const settingsOverflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    expect(settingsOverflow).toBeLessThanOrEqual(2);
  });

  test("il dettaglio di un torrent non porta la pagina in fondo", async ({ page }) => {
    // On a desktop the detail is a frame in the page, below the list; on a
    // phone it is a sheet anchored to the screen. As a frame it sat below the
    // whole list, so opening a torrent from the middle of the list threw the
    // page to the bottom, away from the row that had been tapped.
    await page.route("**/partial/downloads/rows", async (route) => {
      const rows = Array.from({ length: 24 }, (_, index) => `
        <tr id="v2-torrent-t${index}" data-hash="t${index}"><td class="torrent-card-cell"><div class="torrent-card">
          <div class="torrent-head"><span class="torrent-name"><button class="torrent-open" type="button" hx-get="/downloads/detail?hash=t${index}&tab=general" hx-target="#v2-detail-drawer" hx-swap="innerHTML">Torrent numero ${index} con un nome abbastanza lungo da andare a capo una volta</button></span>
          <span class="torrent-state badge">In corso</span></div>
          <div class="torrent-body"><div class="torrent-progress"><small class="muted">10%</small></div></div>
        </div></td></tr>`).join("");
      await route.fulfill({
        contentType: "text/html; charset=utf-8",
        body: `<div id="v2-download-rows" data-v2-poll hx-post="/partial/downloads/rows" hx-target="this" hx-include="#v2-torrent-form" hx-trigger="every 5s [window.gexttoCanPoll()], v2wake" hx-swap="outerHTML">
          <table class="data-table torrent-table"><tbody>${rows}</tbody></table></div>`,
      });
    });
    await page.route("**/downloads/detail**", async (route) => {
      await route.fulfill({
        contentType: "text/html; charset=utf-8",
        body: `<div class="torrent-drawer-head"><h2 id="v2-detail-title">Torrent</h2><button class="btn sm" type="button" data-v2-detail-close>Chiudi</button></div><div class="torrent-drawer-body"><p>Dettaglio</p></div>`,
      });
    });
    await page.goto("/?view=downloads");
    const row = page.locator("#v2-torrent-t8");
    // The rows arrive with the first poll of the page.
    await expect(row).toBeVisible({ timeout: 15000 });
    // Put the row in the middle of the screen, far from the end of the page.
    const placed = await page.evaluate(() => {
      const target = document.querySelector("#v2-torrent-t8");
      if (!target) return -1;
      const top = Math.round(target.getBoundingClientRect().top + window.scrollY - 300);
      window.scrollTo(0, top);
      return window.scrollY;
    });
    const max = await page.evaluate(() => document.documentElement.scrollHeight - window.innerHeight);
    expect(placed).toBeGreaterThan(0);
    // Far from the end of the page: a jump there is what the test looks for.
    expect(max - placed, "the row must sit far from the end of the page").toBeGreaterThan(400);

    await row.locator(".torrent-open").tap();
    const drawer = page.locator("#v2-detail-drawer");
    await expect(drawer).toBeVisible();
    const after = await page.evaluate(() => window.scrollY);
    expect(Math.abs(after - placed), "the page moved when the detail opened").toBeLessThanOrEqual(2);
    // A sheet on the screen, not a block at the end of the page.
    expect(await drawer.evaluate((el) => getComputedStyle(el).position)).toBe("fixed");
    const box = await drawer.boundingBox();
    const height = await page.evaluate(() => window.innerHeight);
    expect(box).not.toBeNull();
    expect(box!.y).toBeGreaterThanOrEqual(0);
    expect(box!.y + box!.height).toBeLessThanOrEqual(height + 1);
  });

  test("la pagina eD2k spiega come collegare aMule quando è spento", async ({ page }) => {
    await page.goto("/?view=ed2k");
    await expect(page.locator("#v2-ed2k-state")).toContainText("L'integrazione con aMule è spenta");
    const settingsLink = page.locator('#v2-ed2k-state a[href*="highlight=ed2k_enabled"]');
    await expect(settingsLink).toBeVisible();
    await settingsLink.focus();
    await expect(settingsLink).toBeFocused();
    await expect(page.locator('a[data-nav="ed2k"]').first()).toBeAttached();
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    expect(overflow).toBeLessThanOrEqual(2);
  });

  test("Scarico usa schede compatte e conserva l'ordinamento touch", async ({ page }) => {
    await page.goto("/?view=downloads");
    await expect(page.locator("#v2-sort")).toBeVisible();
    await expect(page.locator(".torrent-sort")).toContainText("Ordina per");
    const cardStyles = await page.evaluate(() => {
      const table = document.createElement("table");
      table.className = "data-table torrent-table";
      table.innerHTML = `<thead><tr><th>Nome</th></tr></thead><tbody><tr><td class="torrent-name">Torrent</td><td class="torrent-state">In scarico</td><td class="torrent-progress">50%</td><td class="row-actions">Azioni</td></tr></tbody>`;
      document.querySelector(".content")?.append(table);
      const row = table.querySelector("tbody tr")!;
      const result = { table: getComputedStyle(table).display, row: getComputedStyle(row).display };
      table.remove();
      return result;
    });
    expect(cardStyles).toEqual({ table: "block", row: "block" });
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    expect(overflow).toBeLessThanOrEqual(2);
  });

  test("le sezioni della configurazione si scelgono da una tendina", async ({ page }) => {
    await page.goto("/?view=settings");
    const picker = page.locator(".settings-nav-select select");
    await expect(picker).toBeVisible();
    await expect(page.locator(".settings-nav-list")).toBeHidden();
    await picker.selectOption("notify");
    await expect(page.locator("#v2-settings-heading")).toHaveText("Notifiche");
    await expect(page).toHaveURL(/tab=notify/);
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    expect(overflow).toBeLessThanOrEqual(2);
  });

  test("mobile tiene Log nella barra e raccoglie il resto in Altro", async ({ page }) => {
    await page.goto("/");
    await expect(nav(page, "Log")).toBeVisible();
    await expect(nav(page, "Salute")).toBeHidden();
    await expect(page.locator('aside .nav-mobile-hidden[href="/?view=archive"]')).toBeHidden();

    await page.locator("[data-mobile-system-toggle]").click();
    await expect(nav(page, "Salute")).toBeVisible();
    await expect(nav(page, "Configurazione")).toBeVisible();
    // The toggle stays in the bottom bar. The appearance controls left this
    // panel for the Aspetto menu of the top bar; the donation link is still
    // here, because the floating one is hidden on a phone.
    await expect(page.locator("[data-mobile-system-toggle]")).toBeVisible();
    await expect(page.locator(".nav-prefs .nav-prefs-donate")).toBeVisible();
    await expect(page.locator(".top-controls .appearance-toggle")).toBeVisible();
    await expect(page.locator(".nav-mobile-system-extra").filter({ hasText: "Esplora" })).toBeVisible();
    await expect(page.locator(".nav-mobile-system-extra").filter({ hasText: "Archivio" })).toBeVisible();
    // Le voci facoltative (Blocklist, Licenza) vivono solo nel pannello: se non
    // comparissero qui resterebbero irraggiungibili dal telefono.
    await expect(page.locator('aside .nav-item[data-nav="blocklist"]')).toBeVisible();
    await expect(page.locator('#app-system-menu .nav-mobile-system-extra').filter({ hasText: "Licenza" })).toBeVisible();
  });

  test("le pagine di sistema non aprono il menu da sole", async ({ page }) => {
    await page.goto("/?view=settings");
    await expect(page.locator("#app-system-menu")).not.toHaveClass(/\bopen\b/);
  });

  test("la navigazione inferiore usa una riga leggibile senza coprire il contenuto", async ({ page }) => {
    await page.goto("/");
    const metrics = await page.evaluate(() => {
      const nav = document.querySelector(".sidebar nav")!;
      const sidebar = document.querySelector(".sidebar")!;
      const content = document.querySelector(".content")!;
      const visibleLinks = Array.from(nav.querySelectorAll<HTMLElement>(".nav-item, .nav-more"))
        .filter((item) => item.getBoundingClientRect().height > 0);
      return {
        rows: getComputedStyle(nav).gridTemplateRows.split(" ").length,
        sidebarHeight: sidebar.getBoundingClientRect().height,
        largestLabel: Math.max(...visibleLinks.map((item) => parseFloat(getComputedStyle(item).fontSize))),
        contentPaddingBottom: parseFloat(getComputedStyle(content).paddingBottom),
      };
    });
    expect(metrics.rows).toBe(1);
    expect(metrics.sidebarHeight).toBeLessThan(90);
    expect(metrics.largestLabel).toBeGreaterThanOrEqual(12);
    expect(metrics.contentPaddingBottom).toBeGreaterThanOrEqual(metrics.sidebarHeight);
  });
});

test("la ricerca archivio mostra l'indicatore web solo se richiesto", async ({ page }) => {
  // Slow down the archive table request so the spinner would stay visible while
  // it is in flight, which is exactly the window the user sees.
  await page.route("**/table?*", async (route) => {
    if (!route.request().url().includes("view=archive")) {
      await route.continue();
      return;
    }
    await new Promise((resolve) => setTimeout(resolve, 1200));
    await route.continue();
  });

  await page.goto("/?view=archive");
  const indicator = page.locator(".archive-indicator");
  const indicatorShown = () =>
    indicator.evaluate((element) => getComputedStyle(element).display !== "none");

  await page.fill('input[name="q"]', "matrix");
  await page.getByRole("button", { name: "Cerca" }).click();
  await page.waitForTimeout(300);
  expect(await indicatorShown(), "local search must not advertise a web query").toBe(false);

  await page.check('input[name="web"]');
  await page.getByRole("button", { name: "Cerca" }).click();
  await page.waitForTimeout(300);
  expect(await indicatorShown(), "web search must show its indicator").toBe(true);
});

test("integrazioni raggruppa le voci con intestazioni sticky", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto("/?view=integrations");
  const labels = page.locator(".section-group-label");
  await expect(labels).toHaveText(["Servizi", "Media server", "Sorgenti", "Collegamenti"]);
  await expect(labels.first()).toHaveCSS("position", "sticky");
  await expect(labels.first()).toBeVisible();
});

test("il dettaglio torrent è un frame sopra lo storico, non un modale", async ({ page }) => {
  await page.goto("/?view=downloads");
  const drawer = page.locator("#v2-detail-drawer");
  await expect(drawer).toHaveCount(1);
  await expect(drawer).toBeHidden();
  // The frame is placed above the download history, not overlaid on the viewport.
  const position = await drawer.evaluate((el) => getComputedStyle(el).position);
  expect(position).not.toBe("fixed");
  // The old centered torrent modal must be gone.
  await expect(page.locator(".modal.torrent-modal")).toHaveCount(0);
});

test("lo storico download lascia una colonna nome leggibile a ogni larghezza", async ({ page }) => {
  // Between 701px and ~1000px the history table switches to a fixed layout: if
  // the secondary columns are not folded early enough the name column keeps
  // only a few pixels and wraps one character per line.
  for (const width of [720, 800, 900, 1024]) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto("/?view=downloads");
    const name = page.locator("table.download-history-table thead th").first();
    await expect(name).toBeVisible();
    const box = await name.boundingBox();
    expect(box, `history name column at ${width}px`).not.toBeNull();
    expect(box!.width, `history name column at ${width}px`).toBeGreaterThan(150);
  }
});

test("Salute affianca Motore torrent e Stato provider", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.goto("/?view=health");
  const engine = page.locator("#v2-health-engine");
  const provider = page.locator("main .panel").filter({ has: page.locator("h2", { hasText: "Stato provider" }) });
  await expect(engine).toBeVisible();
  await expect(provider).toBeVisible();
  const [e, p] = await Promise.all([engine.boundingBox(), provider.boundingBox()]);
  expect(e).not.toBeNull();
  expect(p).not.toBeNull();
  // Same row, provider to the right of the engine panel.
  expect(Math.abs(e!.y - p!.y)).toBeLessThan(60);
  expect(p!.x).toBeGreaterThan(e!.x + e!.width - 5);
});

test("il filtro del log funziona anche con lo scorrimento fermo", async ({ page }) => {
  await page.goto("/?view=logs");
  const view = page.locator("#v2-logs-view");
  const count = page.locator("#v2-logs-count");
  const follow = page.locator("[data-v2-logs-follow]");
  await expect(view).toBeVisible();
  await expect(count).not.toHaveText("0");

  // Pause the automatic follow: its label flips whatever the interface language.
  const before = await follow.innerText();
  await follow.click();
  await expect(follow).not.toHaveText(before);

  // The filter must still be applied while paused: a term that matches nothing
  // empties the view and the line count. Before the fix every response was
  // treated as a poll and dropped, so the filter looked broken until a reload.
  await page.fill("#v2-log-filter", "nessuna-riga-corrisponde-zzz");
  await expect(count).toHaveText("0");
  await expect(view).not.toContainText("INFO");

  // Clearing the filter brings the lines and the count back.
  await page.fill("#v2-log-filter", "");
  await expect(count).not.toHaveText("0");
});


test("la pagina Importa file analizza un percorso", async ({ page }) => {
  await page.goto("/?view=maintenance&tab=import");
  await page.getByRole("button", { name: "Sfoglia" }).click();
  await expect(page.getByRole("dialog", { name: "Scegli un video o una cartella" })).toBeVisible();
  await page.getByRole("button", { name: "Chiudi" }).click();
  await expect(page.getByRole("heading", { name: "Importa un file esistente" })).toBeVisible();
  const input = page.locator('input[name="path"]');
  await expect(input).toBeVisible();
  await input.fill("/definitely/not/a/video.mkv");
  await page.getByRole("button", { name: "Analizza" }).click();
  await expect(page.locator("#v2-import-result [role=alert]")).toBeVisible();
});

test("la tabella delle serie modifica le righe selezionate", async ({ page }) => {
  await page.goto("/?view=series&layout=list");
  const toggle = page.getByRole("button", { name: "Modifica selezionati" });
  const refresh = page.getByRole("button", { name: "Aggiorna elenco" });
  // The two buttons sit on the same toolbar row, "Modifica selezionati" first.
  const [t, r] = [await toggle.boundingBox(), await refresh.boundingBox()];
  expect(t && r && Math.abs(t.y - r.y) < 4 && t.x < r.x).toBeTruthy();
  await toggle.click();
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await expect(page.getByRole("button", { name: "Applica ai titoli selezionati" })).toBeVisible();
  await expect(page.locator('input[name="set_quality"]')).toBeVisible();
});

test("Serie TV ha la scheda Mancanti al posto della pagina separata", async ({ page }) => {
  await page.goto("/?view=gaps");
  await expect(page).toHaveURL(/view=series&tab=gaps/);
  await expect(page.getByRole("tab", { name: /Mancanti/ })).toHaveAttribute("aria-selected", "true");
  await expect(page.getByRole("heading", { name: "Puntate mancanti" })).toBeVisible();
  await expect(page.getByRole("searchbox", { name: "Filtra per serie" })).toBeVisible();
});

test("il filtro per stato della vista Download mostra Tutti i torrent premuto", async ({ page }) => {
  await page.goto("/?view=downloads");
  const group = page.locator(".state-chips");
  await expect(group).toBeVisible();
  const all = group.locator('button[value="all"]');
  await expect(all).toHaveAttribute("aria-pressed", "true");
  await expect(all.locator(".n")).toHaveText(/^\d+$/);
});

// The episode table of a series shows the name of the file in the library,
// which is long. It must not widen the table and push the row actions — the
// search button above all — beyond the right edge: the geometry is checked on
// the real stylesheet with the real markup.
const episodeTableHTML = `<table class="data-table series-episodes"><thead><tr>
  <th scope="col">S</th><th scope="col">E</th><th scope="col">Titolo</th>
  <th scope="col">Stato</th><th scope="col">Qualità</th><th scope="col">Dimensione</th>
  <th scope="col">Azioni</th></tr></thead><tbody><tr>
  <td class="numeric">3</td><td class="numeric">2</td>
  <td class="truncate" title="Serie - S03E02 - Il Titolo Della Puntata - [WEB-DL][1080p][h264][Ddp 5.1][IT+EN]">Serie - S03E02 - Il Titolo Della Puntata - [WEB-DL][1080p][h264][Ddp 5.1][IT+EN]</td>
  <td>archiviato</td><td class="numeric">90</td><td class="numeric">4.3 GB</td>
  <td class="row-actions"><button class="btn sm icon-action primary" type="button">cerca</button><button class="btn sm icon-action" type="button">forza</button><details class="v2-menu"><summary class="btn sm icon-action">⋯</summary></details></td>
  </tr><tr class="v2-ep-search-row"><td colspan="7"><section class="v2-ep-search">
  <div class="v2-ep-search-body"><div class="table-wrap"><table class="data-table sources-table">
  <thead><tr><th class="sources-title">Titolo</th><th class="sources-source">Sorgente</th><th class="sources-score">Punteggio</th><th class="sources-size">Dimensione</th><th class="sources-actions">Azioni</th></tr></thead>
  <tbody><tr><td class="sources-title">Il Signore degli Anelli - Gli Anelli del Potere - S03E02 Il Dono degli Uomini 1080p H264 ITA ENG AAC SUB ITA NUENG.mkv</td>
  <td class="sources-source">bt4g</td><td class="numeric sources-score">1090</td><td class="numeric sources-size">—</td>
  <td class="row-actions sources-actions"><button class="btn sm" type="button">Copia magnet</button><button class="btn sm primary" type="button">Scarica</button></td></tr></tbody>
  </table></div></div></section></td></tr></tbody></table>`;

test("la tabella degli episodi non spinge le azioni fuori dal pannello", async ({ page }) => {
  await page.goto("/");
  const geometry = await page.evaluate((html) => {
    const wrap = document.createElement("div");
    wrap.className = "table-wrap";
    wrap.style.width = "760px";
    wrap.innerHTML = html;
    document.querySelector(".content")?.append(wrap);
    const cell = wrap.querySelector("td.truncate") as HTMLElement;
    const actions = wrap.querySelector("td.row-actions") as HTMLElement;
    const search = actions?.querySelector("button") as HTMLElement;
    const sources = wrap.querySelector(".sources-table") as HTMLTableElement;
    const sourcesTitle = sources.querySelector("thead .sources-title") as HTMLElement;
    const sourceButtons = Array.from(sources.querySelectorAll(".sources-actions button")).map((button) =>
      button.getBoundingClientRect(),
    );
    const result = {
      wrapScrolls: wrap.scrollWidth - wrap.clientWidth,
      cellClipped: cell.scrollWidth - cell.clientWidth,
      actionsRight: actions.getBoundingClientRect().right,
      searchRight: search.getBoundingClientRect().right,
      wrapRight: wrap.getBoundingClientRect().right,
      sourcesTitleWidth: sourcesTitle.getBoundingClientRect().width,
      sourcesWidth: sources.getBoundingClientRect().width,
      sourcesScrolls: (sources.closest(".table-wrap") as HTMLElement).scrollWidth - (sources.closest(".table-wrap") as HTMLElement).clientWidth,
      sourcesButtonsOnOneLine: sourceButtons.length === 2 && Math.abs(sourceButtons[0].top - sourceButtons[1].top) < 1,
    };
    wrap.remove();
    return result;
  }, episodeTableHTML);
  expect(geometry.wrapScrolls).toBeLessThanOrEqual(1);
  // The long name is cut inside its column instead of widening the table.
  expect(geometry.cellClipped).toBeGreaterThan(0);
  expect(geometry.actionsRight).toBeLessThanOrEqual(geometry.wrapRight + 1);
  expect(geometry.searchRight).toBeLessThanOrEqual(geometry.wrapRight + 1);
  // The search opened under the row holds a second table: the widths of this
  // one must not reach it, or its title column collapses to a few characters.
  expect(geometry.sourcesTitleWidth).toBeGreaterThan(140);
  // «Copia magnet» and «Scarica» sit side by side, so a result is one row tall
  // and its two buttons do not spill over the table.
  expect(geometry.sourcesButtonsOnOneLine).toBe(true);
  expect(geometry.sourcesScrolls).toBeLessThanOrEqual(1);
});

test("il filtro delle notifiche cambia l'elenco senza ricaricare la pagina", async ({ page }) => {
  await page.goto("/?view=health&tab=notifiche");
  const panel = page.locator("#v2-notifications-panel");
  await expect(panel).toBeVisible();
  // A full reload would lose this marker.
  await page.evaluate(() => { (window as unknown as { keptAcross: boolean }).keptAcross = true; });
  await panel.locator('select[name="outcome"]').selectOption("failed");
  const filter = panel.locator('button[type="submit"]', { hasText: "Filtra" });
  await filter.focus();
  await page.keyboard.press("Enter");
  await expect(page).toHaveURL(/outcome=failed/);
  await expect(panel.locator('select[name="outcome"]')).toHaveValue("failed");
  expect(await page.evaluate(() => (window as unknown as { keptAcross?: boolean }).keptAcross)).toBe(true);
  // The keyboard stays on the button it pressed.
  await expect(panel.locator('button[type="submit"]', { hasText: "Filtra" })).toBeFocused();
});

test("l'intervallo del grafico del traffico si imposta dallo spinner in minuti", async ({ page }) => {
  await page.goto("/?view=dashboard");
  const traffic = page.locator("#v2-live-traffic");
  await expect(traffic).toHaveAttribute("data-period", "30m");
  const input = traffic.locator('input[name="period"]');
  await expect(input).toHaveAttribute("type", "number");
  await expect(input).toHaveValue("30");
  await expect(input).toHaveAttribute("min", "5");
  await expect(input).toHaveAttribute("max", "43200");
  await expect(traffic.locator(".traffic-period-label")).toHaveText("Ultimi 30 minuti");
  // A custom interval: 120 minutes is shown as two hours and redrawn by htmx.
  await input.fill("120");
  await input.blur();
  await expect(page.locator("#v2-live-traffic")).toHaveAttribute("data-period", "120");
  await expect(page.locator("#v2-live-traffic input[name=period]")).toHaveValue("120");
  await expect(page.locator("#v2-live-traffic .traffic-period-label")).toHaveText("Ultime 2 ore");
  // The chosen interval survives a reload (URL and local storage).
  await expect(page).toHaveURL(/traffic=120/);
  await page.reload();
  await expect(page.locator("#v2-live-traffic")).toHaveAttribute("data-period", "120");
  await expect(page.locator("#v2-live-traffic input[name=period]")).toHaveValue("120");
  // A standard interval keeps its key; 7 days is 10080 minutes.
  await page.locator("#v2-live-traffic input[name=period]").fill("10080");
  await page.locator("#v2-live-traffic input[name=period]").blur();
  await expect(page.locator("#v2-live-traffic")).toHaveAttribute("data-period", "7d");
  await expect(page.locator("#v2-live-traffic input[name=period]")).toHaveValue("10080");
  await expect(page.locator("#v2-live-traffic .traffic-period-label")).toHaveText("Ultimi 7 giorni");
  // An interval up to half an hour is live again.
  await page.locator("#v2-live-traffic input[name=period]").fill("20");
  await page.locator("#v2-live-traffic input[name=period]").blur();
  await expect(page.locator("#v2-live-traffic")).toHaveAttribute("data-period", "20");
  await expect(page.locator("#v2-live-traffic")).toHaveAttribute("data-live", "1");
  // An out-of-range value is clamped and the page says so.
  await page.locator("#v2-live-traffic input[name=period]").fill("1");
  await page.locator("#v2-live-traffic input[name=period]").blur();
  await expect(page.locator("#v2-live-traffic")).toHaveAttribute("data-period", "5");
  await expect(page.locator("#v2-live-traffic input[name=period]")).toHaveValue("5");
  await expect(page.locator("#v2-traffic-clamped")).toBeVisible();
  await expect(page.locator("#v2-traffic-clamped")).toHaveText("Valore fuori intervallo: impostato a 5 minuti (da 5 a 43200).");
});
