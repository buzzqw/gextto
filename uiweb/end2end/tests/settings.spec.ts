import { test, expect } from "@playwright/test";

// Configurazione: section navigation, unsaved-changes handling, switches with
// dependent rows and restoring defaults. Saves are intercepted so the shared
// dry-run data directory is never changed by these tests.

test.beforeEach(async ({ page }) => {
  await page.route("**/settings/save", async (route) => {
    const form = new URLSearchParams(route.request().postData() || "");
    const key = form.get("key") || "";
    await route.fulfill({
      contentType: "text/html; charset=utf-8",
      body: `<form class="setting-row" data-setting-key="${key}" id="v2-setting-${key}"><label class="setting-label" id="label-${key}">${key}</label><small class="setting-status" id="status-${key}"><span class="htx-status ok">salvata</span></small></form>`,
    });
  });
});

test("l'interruttore Facilitata/Esperto cambia le righe mostrate ed è ricordato", async ({ page }) => {
  // Esperto: the cache row is present (it lives in the collapsed «Per esperti»
  // group, so its presence is the signal, not its visibility).
  await page.goto("/?view=settings&tab=performance&mode=expert");
  await expect(page.locator("#v2-setting-torrent_cache_size")).toHaveCount(1);

  await page.getByRole("link", { name: "Facilitata" }).click();
  // The internals disappear; the guided panel stays reachable.
  await expect(page.locator("#v2-setting-torrent_cache_size")).toHaveCount(0);
  await expect(page.locator("#v2-tuning-panel")).toBeVisible();
  // The choice is remembered on the next settings page (cookie).
  await page.goto("/?view=settings&tab=paths");
  await expect(page.locator("#v2-setting-min_free_space_gb")).toBeVisible();
  await expect(page.locator("#v2-setting-torrent_cache_size")).toHaveCount(0);
});

test("la navigazione aggiorna titolo, sezione attiva e indirizzo", async ({ page }) => {
  await page.goto("/?view=settings");
  const nav = page.getByRole("navigation", { name: "Sezioni della configurazione" });
  await expect(nav.getByText("Cosa cercare")).toBeVisible();
  await expect(nav.getByText("Sistema")).toBeVisible();
  await nav.getByRole("link", { name: /Seed e completamento/ }).click();
  await expect(page.locator("#v2-settings-heading")).toHaveText("Seed e completamento");
  await expect(page.locator("#v2-settings-heading")).toBeFocused();
  await expect(nav.locator('[aria-current="page"]')).toContainText("Seed e completamento");
  await expect(page).toHaveURL(/tab=seeding/);
  // An old link still opens the section that took over its content.
  await page.goto("/?view=settings&tab=acquisition");
  await expect(page.locator("#v2-settings-heading")).toHaveText("Manutenzione automatica");
});

test("la configurazione non fa sparire il menu principale", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto("/?view=settings");
  // The main navigation stays where it is: opening Configuration is not a
  // place to get lost. The «Cosa cercare» list is a second column beside it.
  await expect(page.locator("#app-sidebar")).toBeVisible();
  await expect(page.getByRole("navigation", { name: "Sezioni della configurazione" })).toBeVisible();
  await expect(page.locator("[data-app-menu-toggle]")).toHaveCount(0);
  // A window too narrow for both columns keeps the menu and turns the section
  // list into the same «Sezione» picker a phone uses.
  await page.setViewportSize({ width: 1024, height: 800 });
  await expect(page.locator("#app-sidebar")).toBeVisible();
  await expect(page.locator(".settings-nav-select")).toBeVisible();
  await expect(page.locator(".settings-nav-list")).toBeHidden();
});

test("l'impostazione raggiunta da una ricerca viene mostrata e messa a fuoco", async ({ page }) => {
  await page.goto("/?view=settings&tab=backend&highlight=gxtorrent_auto");
  const row = page.locator("#v2-setting-gxtorrent_auto");
  await expect(row).toBeVisible();
  await expect.poll(() => page.evaluate(() => !!document.activeElement?.closest("#v2-setting-gxtorrent_auto"))).toBe(true);
});

test("il menu principale resta visibile fuori dalla configurazione", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto("/");
  await expect(page.locator("#app-sidebar")).toBeVisible();
  await expect(page.locator("[data-app-menu-toggle]")).toHaveCount(0);
});

test("le modifiche non salvate si vedono, si annullano e si salvano insieme", async ({ page }) => {
  await page.goto("/?view=settings&tab=daemon");
  const bar = page.locator("[data-v2-savebar]");
  await expect(bar).toBeHidden();
  await page.locator("#input-refresh_interval").fill("7200");
  await page.locator("#input-max_release_age_days").fill("30");
  await expect(bar).toBeVisible();
  await expect(bar.locator("[data-v2-dirty-count]")).toHaveText("2");
  await expect(page.locator("#v2-setting-refresh_interval [data-v2-dirty-badge]")).toBeVisible();

  await bar.getByRole("button", { name: "Annulla modifiche" }).click();
  await expect(bar).toBeHidden();
  await expect(page.locator("#input-refresh_interval")).not.toHaveValue("7200");

  await page.locator("#input-refresh_interval").fill("7200");
  await page.locator("#input-max_release_age_days").fill("30");
  await bar.getByRole("button", { name: "Salva tutto" }).click();
  await expect(page.locator("#v2-setting-refresh_interval .htx-status")).toHaveText("salvata");
  await expect(page.locator("#v2-setting-max_release_age_days .htx-status")).toHaveText("salvata");
  await expect(bar).toBeHidden();
  await expect(page.locator("#v2-settings-live")).toContainText("Impostazioni salvate: 2");
});

test("cambiare sezione con modifiche in sospeso chiede conferma", async ({ page }) => {
  await page.goto("/?view=settings&tab=daemon");
  await page.locator("#input-refresh_interval").fill("7200");
  page.once("dialog", (dialog) => dialog.dismiss());
  await page.getByRole("link", { name: /Notifiche/ }).first().click();
  await expect(page.locator("#v2-settings-heading")).toHaveText("Generale");
  await expect(page.locator("#input-refresh_interval")).toHaveValue("7200");

  page.once("dialog", (dialog) => dialog.accept());
  await page.getByRole("link", { name: /Notifiche/ }).first().click();
  await expect(page.locator("#v2-settings-heading")).toHaveText("Notifiche");
});

test("la scelta della velocità mostra i campi che dipendono da lei", async ({ page }) => {
  await page.goto("/?view=settings&tab=network");
  const week = page.locator("#v2-setting-torrent_sched_week");
  const outside = page.locator("#v2-setting-torrent_speed_auto");
  const limit = page.locator("#v2-setting-torrent_dl_limit");
  const mode = page.locator("#input-torrent_speed_mode");
  await expect(mode).toHaveValue("fixed");
  await expect(week).toBeHidden();
  await expect(outside).toBeHidden();
  await expect(limit).toBeVisible();
  await mode.selectOption("schedule");
  await expect(week).toBeVisible();
  await expect(outside).toBeVisible();
  // The per-day table has one row per day, each with a single mode select:
  // Non attiva / Limite / Auto.
  await expect(week.locator('select[name$="-mode"]')).toHaveCount(7);
  // The older single-window settings are superseded by the per-day table and
  // stay hidden; so does the schedule switch, set by the choice.
  await expect(page.locator("#v2-setting-torrent_sched_start")).toBeHidden();
  await expect(page.locator("#v2-setting-torrent_sched_enabled")).toBeHidden();
  await mode.selectOption("auto");
  await expect(week).toBeHidden();
  await expect(limit).toBeHidden();
});

test("la modalità del giorno spegne i limiti di velocità tranne in «Limite»", async ({ page }) => {
  await page.goto("/?view=settings&tab=network");
  await page.locator("#input-torrent_speed_mode").selectOption("schedule");
  const row = page.locator("#v2-setting-torrent_sched_week tbody tr").first();
  const mode = row.locator('select[name$="-mode"]');
  const dl = row.locator('input[name$="-dl"]');
  await mode.selectOption("limit");
  await expect(dl).toBeEnabled();
  await mode.selectOption("auto");
  await expect(dl).toBeDisabled();
  await mode.selectOption("off");
  await expect(dl).toBeDisabled();
});

test("predefinito ripristina il valore e va salvato", async ({ page }) => {
  await page.goto("/?view=settings&tab=daemon");
  const row = page.locator("#v2-setting-refresh_interval");
  // The server renders «Predefinito» only when the saved value differs from
  // the default; on a pristine data directory add the same control.
  if (!(await row.locator("[data-v2-reset]").count())) {
    await row.evaluate((form) => {
      const button = document.createElement("button");
      button.type = "button";
      // The interval is edited in hours (the default is 6).
      button.setAttribute("data-v2-reset", "6");
      button.textContent = "Predefinito";
      form.querySelector(".setting-actions")!.prepend(button);
    });
  }
  await page.locator("#input-refresh_interval").evaluate((input: HTMLInputElement) => { input.value = "60"; input.defaultValue = "60"; });
  await row.locator("[data-v2-reset]").first().click();
  await expect(page.locator("#input-refresh_interval")).toHaveValue("6");
  await expect(page.locator("[data-v2-savebar]")).toBeVisible();
});

test("le chiavi tecniche si mostrano a richiesta", async ({ page }) => {
  await page.goto("/?view=settings&tab=daemon");
  const key = page.locator("#v2-setting-refresh_interval .setting-key");
  await expect(key).toBeHidden();
  await page.getByLabel("Mostra chiavi tecniche").check();
  await expect(key).toBeVisible();
  await page.reload();
  await expect(page.locator("#v2-setting-refresh_interval .setting-key")).toBeVisible();
  await page.getByLabel("Mostra chiavi tecniche").uncheck();
});

test("ogni sezione è senza violazioni di accessibilità", async ({ page }) => {
  test.setTimeout(180000);
  const AxeBuilder = (await import("@axe-core/playwright")).default;
  for (const tab of ["daemon", "sources", "scores", "backend", "network", "performance", "seeding", "rename", "paths", "maintenance", "notify", "access", "system"]) {
    await page.goto(`/?view=settings&tab=${tab}`);
    const results = await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa"]).analyze();
    expect(results.violations.map((violation) => `${tab}: ${violation.id} ${violation.nodes.map((node) => node.html).join(" | ")}`)).toEqual([]);
  }
});

test("il tema chiaro mantiene leggibili stato salvato e sezione attiva", async ({ page }) => {
  await page.goto("/?view=settings&tab=daemon");
  await page.evaluate(() => document.documentElement.setAttribute("data-theme", "light"));
  const AxeBuilder = (await import("@axe-core/playwright")).default;
  const results = await new AxeBuilder({ page }).withRules(["color-contrast"]).analyze();
  expect(results.violations.map((violation) => violation.nodes.map((node) => node.html).join(" | "))).toEqual([]);
});

test("l'indice dei gruppi salta al gruppo scelto", async ({ page }) => {
  await page.goto("/?view=settings&tab=network");
  const index = page.getByRole("navigation", { name: "Gruppi di questa sezione" });
  await expect(index).toBeVisible();
  const chip = index.getByRole("link", { name: "Ricerca peer e tracker" });
  await expect(chip).toBeVisible();
  const target = await chip.getAttribute("href");
  await chip.click();
  await expect(page.locator(target!)).toBeInViewport();
});

test("il filtro «Solo modificate» mostra solo le impostazioni cambiate", async ({ page }) => {
  await page.goto("/?view=settings&tab=daemon");
  const rows = page.locator(".setting-row:visible");
  const before = await rows.count();
  expect(before).toBeGreaterThan(1);
  await page.locator("#input-refresh_interval").fill("7200");
  await page.getByLabel("Solo modificate").check();
  await expect(page.locator("#v2-setting-refresh_interval")).toBeVisible();
  // Only the changed row (and the group holding it) stays.
  await expect(rows).toHaveCount(1);
  await expect(page.locator(".settings-group-index")).toBeHidden();
  await page.getByLabel("Solo modificate").uncheck();
  await expect(rows).toHaveCount(before);
  await expect(page.locator(".settings-group-index")).toBeVisible();
});

// The profile editor is a real list editor: a row added and saved survives a
// reload, and a duplicated name is reported instead of losing the row.
test("i profili di qualità si aggiungono e si rimuovono", async ({ page }) => {
  await page.goto("/?view=settings&tab=scores");
  const editor = page.locator("#v2-editor-quality_profiles");
  await expect(editor).toBeVisible();
  const names = editor.locator('input[name^="name__"]');
  const before = await names.count();
  await editor.getByRole("button", { name: "Aggiungi riga" }).click();
  await expect(names).toHaveCount(before + 1);
  await names.last().fill("E2E 1080p");
  await editor.locator('input[name^="qualities__"]').last().fill("1080p");
  await editor.locator('select[name^="upgrade__"]').last().selectOption("freeze");
  await editor.getByRole("button", { name: "Salva", exact: true }).click();
  await expect(page.locator('input[name^="name__"][value="E2E 1080p"]')).toHaveCount(1);

  // Remove it again, so the shared dry-run data directory is left as found.
  const row = editor.locator(".list-row").filter({ has: page.locator('input[value="E2E 1080p"]') });
  await row.getByRole("button", { name: "Rimuovi" }).click();
  await editor.getByRole("button", { name: "Salva", exact: true }).click();
  await expect(page.locator('input[value="E2E 1080p"]')).toHaveCount(0);
});

test("un nome di profilo doppio viene segnalato", async ({ page }) => {
  await page.goto("/?view=settings&tab=scores");
  const editor = page.locator("#v2-editor-quality_profiles");
  const names = editor.locator('input[name^="name__"]');
  const before = await names.count();
  await editor.getByRole("button", { name: "Aggiungi riga" }).click();
  await expect(names).toHaveCount(before + 1);
  await names.last().fill("E2E Doppio");
  await editor.getByRole("button", { name: "Aggiungi riga" }).click();
  await expect(names).toHaveCount(before + 2);
  await names.last().fill("E2E Doppio");
  await editor.getByRole("button", { name: "Salva", exact: true }).click();
  // The save is refused and the reason is shown on the section.
  await expect(page.locator('.settings-section-head p[role="alert"]')).toContainText("Nome del profilo già usato: E2E Doppio");
  // Nothing was stored: the rejected rows are not in the saved list.
  await expect(page.locator('input[value="E2E Doppio"]')).toHaveCount(0);
});

test("Salva tutto segnala la riga che non è arrivata al server", async ({ page }) => {
  // The shared beforeEach route answers every save; this one is registered
  // later, so it wins, and it aborts one key only: a transport error inserts no
  // status into the row, which is exactly the case that used to look saved.
  await page.route("**/settings/save", async (route) => {
    const form = new URLSearchParams(route.request().postData() || "");
    if (form.get("key") === "max_release_age_days") {
      await route.abort();
      return;
    }
    const key = form.get("key") || "";
    await route.fulfill({
      contentType: "text/html; charset=utf-8",
      body: `<form class="setting-row" data-setting-key="${key}" id="v2-setting-${key}"><label class="setting-label" id="label-${key}">${key}</label><small class="setting-status" id="status-${key}"><span class="htx-status ok">salvata</span></small></form>`,
    });
  });
  await page.goto("/?view=settings&tab=daemon");
  await page.locator("#input-refresh_interval").fill("7200");
  await page.locator("#input-max_release_age_days").fill("30");
  await page.locator("[data-v2-savebar]").getByRole("button", { name: "Salva tutto" }).click();
  await expect(page.locator("#v2-settings-live")).toContainText("Impostazioni non salvate per un errore: 1");
  await expect(page.locator("#v2-setting-max_release_age_days [data-v2-dirty-badge]")).toBeVisible();
});

test("Annulla modifiche ripristina il campo lingua personalizzato", async ({ page }) => {
  await page.goto("/?view=settings&tab=rename");
  // The language row only shows when the cleanup switch is on. The switch stays
  // blocked (and disabled) while ffprobe, ffmpeg and mkvmerge are missing, so
  // the row cannot be reached on a machine without them.
  const toggle = page.locator("#input-audio_cleanup");
  test.skip(await toggle.isDisabled(), "audio cleanup needs ffprobe, ffmpeg and mkvmerge on PATH");
  if (!(await toggle.isChecked())) await toggle.check();
  const row = page.locator("#v2-setting-audio_cleanup_language");
  const select = row.locator("select[data-v2-lang-combo]");
  const custom = row.locator("[data-v2-lang-custom]");
  await select.selectOption("__custom__");
  await expect(custom).toBeVisible();
  await custom.fill("xyz");

  await page.locator("[data-v2-savebar]").getByRole("button", { name: "Annulla modifiche" }).click();
  await expect(select).not.toHaveValue("__custom__");
  await expect(custom).toBeHidden();
  await expect(page.locator("[data-v2-savebar]")).toBeHidden();
});

// Editing a profile shared by titles asks, in a dialog, whether they should
// follow. A series with the values of a test profile is added through the API
// and removed at the end, so the group's data directory is left as found.
test("modificare un profilo condiviso chiede se aggiornare i titoli", async ({ page }) => {
  const library = await (await page.request.get("/api/config/library")).json();
  test.skip((library.series || []).length > 0, "the data directory already holds series: the test would replace them");
  const name = "E2E Profilo Condiviso";
  const editor = page.locator("#v2-editor-quality_profiles");
  await page.goto("/?view=settings&tab=scores");
  await editor.getByRole("button", { name: "Aggiungi riga" }).click();
  await editor.locator('input[name^="name__"]').last().fill(name);
  await editor.locator('input[name^="qualities__"]').last().fill("720p,1080p");
  await editor.getByRole("button", { name: "Salva", exact: true }).click();
  await expect(page.locator(`input[name^="name__"][value="${name}"]`)).toHaveCount(1);
  const row = () => editor.locator(".list-row").filter({ has: page.locator(`input[value="${name}"]`) });
  const language = await row().locator('[name^="language__"]').inputValue();
  const saved = await page.request.post("/api/config/series", {
    data: [{ name: "E2E Serie Condivisa", qualities: ["720p", "1080p"], language, enabled: true }],
  });
  expect(saved.ok()).toBeTruthy();
  try {
    await page.goto("/?view=settings&tab=scores");
    await row().locator('input[name^="qualities__"]').fill("1080p");
    await editor.getByRole("button", { name: "Salva", exact: true }).click();
    const dialog = page.getByRole("alertdialog", { name: "Aggiornare anche i titoli che usano il profilo?" });
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText("E2E Serie Condivisa");
    // The dialog takes the focus, and the keyboard answers it.
    const apply = dialog.getByRole("button", { name: "Aggiorna i titoli" });
    await expect(apply).toBeFocused();
    await page.keyboard.press("Tab");
    await expect(dialog.getByRole("button", { name: "Lascia come sono" })).toBeFocused();
    await page.keyboard.press("Shift+Tab");
    await page.keyboard.press("Enter");
    await expect(dialog).toHaveCount(0);
    await expect(page.locator(".settings-section-head [role=status]")).toContainText("Titoli aggiornati con il profilo: 1");
  } finally {
    await page.request.post("/api/config/series", { data: [] });
    await page.goto("/?view=settings&tab=scores");
    await row().getByRole("button", { name: "Rimuovi" }).click();
    await editor.getByRole("button", { name: "Salva", exact: true }).click();
    await expect(page.locator(`input[value="${name}"]`)).toHaveCount(0);
  }
});
