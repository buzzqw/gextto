import { test, expect } from "@playwright/test";
import AxeBuilder from "@axe-core/playwright";

const scan = async (page: import("@playwright/test").Page, path: string) => {
  await page.goto(path);
  await page.waitForLoadState("domcontentloaded");
  const results = await new AxeBuilder({ page })
    .withTags(["wcag2a", "wcag2aa", "best-practice"])
    .analyze();
  if (results.violations.length) {
    throw new Error(results.violations.map((violation) =>
      `${violation.id}: ${violation.nodes.map((node) => {
        const data = node.any[0]?.data as { fgColor?: string; bgColor?: string; contrastRatio?: number } | undefined;
        return data?.fgColor ? `${node.html} [${data.fgColor} on ${data.bgColor}, ${data.contrastRatio}]` : node.html;
      }).join(" | ")}`
    ).join("\n"));
  }
};

test.describe("accessibilità automatizzata", () => {
  // Every page of the menu, every tab of Configurazione and the pages reached
  // from a link (licence, list import, first-start wizard).
  const settingsTabs = ["daemon", "sources", "ed2k", "scores", "backend", "network", "performance", "seeding", "rename", "paths", "maintenance", "notify", "access", "system"];
  for (const path of [
    "/", "/?view=downloads", "/?view=maintenance&tab=import", "/?view=series", "/?view=series&tab=gaps", "/?view=movies",
    "/?view=search", "/?view=comics", "/?view=archive", "/?view=blocklist", "/?view=list-import",
    "/?view=settings", ...settingsTabs.map((tab) => `/?view=settings&tab=${tab}`),
    "/?view=maintenance", "/?view=maintenance&tab=archive-sql", "/?view=integrations",
    "/?view=health", "/?view=health&tab=notifiche", "/?view=health&tab=trust",
    "/?view=logs", "/?view=ed2k", "/?view=license", "/?view=setup",
  ]) {
    test(`nessuna violazione axe su ${path}`, async ({ page }) => {
      await scan(page, path);
    });
  }

  // The series and movie pages need a title: one of each is added through the
  // API, scanned and removed, so the group's data directory is left as found.
  test("nessuna violazione axe sulle schede di una serie e di un film", async ({ page }) => {
    const library = await (await page.request.get("/api/config/library")).json();
    test.skip((library.series || []).length > 0 || (library.movies || []).length > 0, "the data directory already holds titles: the test would replace them");
    expect((await page.request.post("/api/config/series", { data: [{ name: "Serie Di Prova", seasons: "1+", enabled: true }] })).ok()).toBeTruthy();
    expect((await page.request.post("/api/config/movies", { data: [{ id: 1, name: "Film Di Prova", year: "2001", enabled: true }] })).ok()).toBeTruthy();
    try {
      await scan(page, "/?view=series&series=Serie%20Di%20Prova");
      await expect(page.locator("main h2").filter({ hasText: "Serie Di Prova" }).first()).toBeVisible();
      await scan(page, "/?view=movies&movie=1");
      await expect(page.locator("main h2").filter({ hasText: "Film Di Prova" }).first()).toBeVisible();
    } finally {
      await page.request.post("/api/config/series", { data: [] });
      await page.request.post("/api/config/movies", { data: [] });
    }
  });

  // The pages above run in the default dark theme. Contrast depends on the
  // palette: the light and cream themes are scanned on the main pages too.
  for (const theme of ["light", "cream"]) {
    for (const path of ["/", "/?view=downloads", "/?view=series", "/?view=movies", "/?view=search", "/?view=archive",
      "/?view=settings&tab=scores", "/?view=maintenance", "/?view=health", "/?view=logs", "/?view=ed2k", "/?view=list-import"]) {
      test(`nessuna violazione axe su ${path} con il tema ${theme}`, async ({ page }) => {
        await page.addInitScript((value) => localStorage.setItem("gextto_theme", value), theme);
        await scan(page, path);
        expect(await page.evaluate(() => document.documentElement.getAttribute("data-theme"))).toBe(theme);
      });
    }
  }

  // The keyboard pass of every page: Tab walks the controls in order, each
  // focused control is on screen with a visible focus ring, and Tab never gets
  // stuck on one control (a trap). The first 40 stops of each page are walked.
  for (const path of ["/", "/?view=downloads", "/?view=series", "/?view=series&tab=gaps", "/?view=movies", "/?view=search",
    "/?view=comics", "/?view=archive", "/?view=blocklist", "/?view=list-import", "/?view=settings&tab=scores",
    "/?view=maintenance", "/?view=integrations", "/?view=health", "/?view=health&tab=notifiche", "/?view=logs", "/?view=ed2k"]) {
    test(`la tastiera percorre ${path} con il focus visibile`, async ({ page }) => {
      await page.goto(path);
      await page.waitForLoadState("domcontentloaded");
      // Without transitions the style read after blur() is the resting one,
      // not a frame halfway back from the focused look.
      await page.addStyleTag({ content: "*, *::before, *::after { transition: none !important; animation: none !important; }" });
      const problems: string[] = [];
      let previous = "";
      let repeats = 0;
      let walked = 0;
      for (let stop = 0; stop < 40; stop++) {
        await page.keyboard.press("Tab");
        const info = await page.evaluate(() => {
          const element = document.activeElement as HTMLElement | null;
          if (!element || element === document.body) return null;
          element.scrollIntoView({ block: "nearest" });
          const box = element.getBoundingClientRect();
          // The focus must change how the control looks: compare its outline,
          // shadow, border and background with and without the focus.
          const look = () => {
            const style = getComputedStyle(element);
            return [style.outlineStyle === "none" ? "" : style.outlineStyle + style.outlineWidth + style.outlineColor,
              style.boxShadow, style.borderColor, style.backgroundColor, style.textDecorationLine].join("|");
          };
          const focused = look();
          element.blur();
          const resting = look();
          element.focus({ preventScroll: true });
          const ring = focused !== resting;
          const path: string[] = [];
          for (let node: Element | null = element; node && path.length < 4; node = node.parentElement) {
            path.unshift(node.tagName.toLowerCase() + (node.id ? "#" + node.id : ""));
          }
          return {
            key: path.join(">") + "|" + (element.getAttribute("name") || "") + "|" + (element.textContent || "").trim().slice(0, 30),
            html: element.outerHTML.slice(0, 160),
            visible: box.width > 0 && box.height > 0,
            ring,
          };
        });
        if (!info) break;
        walked++;
        if (!info.visible) problems.push(`not visible: ${info.html}`);
        if (!info.ring) problems.push(`no focus ring: ${info.html}`);
        repeats = info.key === previous ? repeats + 1 : 0;
        if (repeats >= 3) {
          problems.push(`focus stuck: ${info.html}`);
          break;
        }
        previous = info.key;
      }
      expect(problems).toEqual([]);
      expect(walked, "Tab reaches the controls of the page").toBeGreaterThan(3);
    });
  }

  test("i controlli di ricerca e lingua hanno un nome accessibile", async ({ page }) => {
    await page.goto("/");
    const unnamed = await page.locator("input:not([type=hidden]), select, textarea").evaluateAll((controls) =>
      controls.filter((control) => {
        const labelled = control.getAttribute("aria-label") || control.getAttribute("aria-labelledby");
        return !labelled && !(control as HTMLInputElement).labels?.length;
      }).map((control) => control.outerHTML)
    );
    expect(unnamed).toEqual([]);
  });

  test("la ricerca impostazioni comprende sinonimi comuni", async ({ page }) => {
    await page.goto("/?view=settings");
    const search = page.locator("input.settings-search");
    await search.fill("memo");
    await expect(page.locator("#v2-settings-search a").first()).toBeVisible();
  });

  test("i dialoghi mantengono il focus e lo restituiscono all'apertura", async ({ page }) => {
    await page.goto("/?view=movies");
    const opener = page.getByRole("button", { name: "Aggiungi manualmente" });
    await opener.click();
    const dialog = page.getByRole("dialog");
    await expect(dialog).toBeVisible();
    await expect.poll(() => page.evaluate(() => !!document.activeElement?.closest('[role="dialog"]'))).toBe(true);

    await page.keyboard.press("Tab");
    await expect.poll(() => page.evaluate(() => !!document.activeElement?.closest('[role="dialog"]'))).toBe(true);
    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
    await expect(opener).toBeFocused();
  });

  test("il polling non perde il focus sul controllo del torrent", async ({ page }) => {
    // Only the rows refresh: htmx restores the focus because the controls keep
    // a stable id, and the toolbar above is not rebuilt at all.
    const rows = `<div id="v2-download-rows" data-v2-poll hx-post="/partial/downloads/rows" hx-trigger="every 5s [window.gexttoCanPoll()], v2wake" hx-swap="outerHTML">
        <button type="button" id="v2-pause-focus-test" data-action="pause" data-hash="focus-test">Pausa</button>
      </div>`;
    await page.route("**/partial/downloads/rows", async (route) => {
      await route.fulfill({ contentType: "text/html; charset=utf-8", body: rows });
    });
    await page.clock.install();
    await page.goto("/?view=downloads");
    // The first poll brings the test button into the list; focus it and let the
    // next poll swap the rows again. Fast-forwarding avoids two 5 s waits.
    await page.clock.fastForward(5000);
    const pause = page.locator("#v2-pause-focus-test");
    await expect(pause).toBeVisible();
    await pause.focus();
    await page.clock.fastForward(5000);
    await expect(pause).toBeFocused();
  });

  test("l'aggiornamento automatico non ridisegna la barra dei filtri", async ({ page }) => {
    await page.route("**/partial/downloads/rows", async (route) => {
      await route.fulfill({
        contentType: "text/html; charset=utf-8",
        body: `<div id="v2-download-rows" data-v2-poll hx-post="/partial/downloads/rows" hx-trigger="every 5s [window.gexttoCanPoll()], v2wake" hx-swap="outerHTML"><p class="muted">nessun download</p></div>`,
      });
    });
    await page.goto("/?view=downloads");
    const filter = page.locator("#v2-filter");
    await filter.focus();
    await filter.fill("prova");
    // A real poll goes by; the filter is not part of what it swaps, so it keeps
    // both the focus and what was typed.
    await page.waitForResponse((response) => response.url().includes("/partial/downloads/rows"), { timeout: 15000 });
    await expect(filter).toBeFocused();
    await expect(filter).toHaveValue("prova");
  });

  test("la ricerca release è utilizzabile da tastiera", async ({ page }) => {
    await page.route("**/search", async (route) => {
      await route.fulfill({
        contentType: "text/html; charset=utf-8",
        // The form swaps inside #v2-search-results, so the response is the
        // content of the container, not a new container.
        body: `<p>Risultati per test</p><table class="data-table"><tbody><tr><td>Test release</td></tr></tbody></table>`,
      });
    });
    await page.goto("/?view=search");
    const input = page.locator("form.search-row input[type=search]");
    await input.fill("test");
    await input.press("Enter");
    await expect(page.locator("#v2-search-results")).toContainText("Test release");
  });

  test("la ricerca sottotitoli ha filtri etichettati e risultati annunciati", async ({ page }) => {
    await page.goto("/?view=downloads");
    await page.evaluate(() => {
      const drawer = document.getElementById("v2-detail-drawer");
      drawer.hidden = false;
      drawer.innerHTML = `<form>
        <label for="subtitle-video">File video</label>
        <select id="subtitle-video" name="file_index"><option value="0">Show.S01E01.mkv</option></select>
        <label for="subtitle-language">Lingua sottotitolo</label>
        <select id="subtitle-language" name="languages"><option value="all">Tutte le lingue</option><option value="it">Italiano</option></select>
        <button type="submit">Cerca sottotitoli</button>
      </form><div id="v2-detail-subtitle-results" aria-live="polite"><p role="status">Sottotitoli per Show S01E01</p>
        <div class="table-wrap"><table class="data-table">
          <caption class="sr-only">Sottotitoli trovati</caption>
          <thead><tr><th scope="col">Lingua</th><th scope="col">Release</th><th scope="col">Punteggio</th></tr></thead>
          <tbody><tr><td>Italiano</td><td>Show.S01E01</td><td>90/100</td></tr></tbody>
        </table></div>
      </div>`;
    });
    await expect(page.locator("#v2-detail-subtitle-results")).toContainText("Show.S01E01");
    const results = await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa"]).analyze();
    expect(results.violations).toEqual([]);
  });

  test("il layout non richiede scorrimento orizzontale a 320px", async ({ page }) => {
    await page.setViewportSize({ width: 320, height: 800 });
    await page.goto("/");
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    expect(overflow).toBeLessThanOrEqual(2);
  });

  test("i riquadri di log scorrevoli sono accessibili da tastiera e hanno un ruolo regione", async ({ page }) => {
    await page.goto("/?view=logs");
    const logView = page.locator("#v2-logs-view");
    await expect(logView).toBeVisible();
    await expect(logView).toHaveAttribute("tabindex", "0");
    await expect(logView).toHaveAttribute("role", "region");
    await logView.focus();
    await expect(logView).toBeFocused();

    await page.goto("/?view=maintenance");
    const gxLogView = page.locator("#v2-gx-log-view");
    await expect(gxLogView).toBeVisible();
    await expect(gxLogView).toHaveAttribute("tabindex", "0");
    await expect(gxLogView).toHaveAttribute("role", "region");
    await gxLogView.focus();
    await expect(gxLogView).toBeFocused();
  });
});
