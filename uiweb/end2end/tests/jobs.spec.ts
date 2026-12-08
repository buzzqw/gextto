import { test, expect } from "@playwright/test";

const jobsPanel = (state: string, includeCancel: boolean) => `
  <div class="panel" id="v2-jobs-panel">
    <div class="panel-head"><h2>Operazioni in background</h2><small>1 in corso · 1 recenti</small></div>
    <div class="panel-body"><div class="table-wrap"><table class="data-table jobs-table"><tbody><tr>
      <td class="job-kind">scan-archives</td><td class="job-state"><span class="badge">${state}</span></td>
      <td class="job-progress-cell"><div class="progress" role="progressbar" aria-valuemin="0" aria-valuemax="100" aria-valuenow="25"><span style="width:25%"></span></div><small>25%</small></td>
      <td class="job-message truncate">Scansione archivi</td>
      <td class="row-actions job-actions">${includeCancel ? '<form hx-post="/jobs/cancel" hx-target="#v2-jobs-panel" hx-swap="outerHTML"><input type="hidden" name="id" value="test-job" /><button type="submit">Annulla</button></form>' : ""}</td>
    </tr></tbody></table></div></div>
  </div>`;

async function insertJobsPanel(page: import("@playwright/test").Page, html: string) {
  await page.evaluate((markup) => {
    const host = document.querySelector("#v2-page");
    if (!host) throw new Error("pagina v2 non trovata");
    host.querySelector("#v2-jobs-panel")?.remove();
    host.insertAdjacentHTML("beforeend", markup);
    const jobs = host.querySelector("#v2-jobs-panel");
    if (jobs) (window as unknown as { htmx: { process(node: Element): void } }).htmx.process(jobs);
  }, html);
}

test("la sezione operazioni mostra stato e permette di annullare un job", async ({ page }) => {
  let canceled = false;
  await page.route("**/partial/jobs", async (route) => {
    await route.fulfill({ status: 200, contentType: "text/html; charset=utf-8", body: jobsPanel("in corso", true) });
  });
  await page.route("**/jobs/cancel", async (route) => {
    canceled = true;
    await route.fulfill({ status: 200, contentType: "text/html; charset=utf-8", body: jobsPanel("annullato", false) });
  });

  await page.goto("/?view=maintenance");
  const panel = await page.evaluate(async () => {
    const response = await fetch("/partial/jobs");
    return response.text();
  });
  await insertJobsPanel(page, panel);

  await expect(page.locator("#v2-jobs-panel")).toContainText("in corso");
  await page.locator("#v2-jobs-panel button", { hasText: "Annulla" }).click();
  await expect(page.locator("#v2-jobs-panel")).toContainText("annullato");
  expect(canceled).toBe(true);
  expect(panel).toContain("Operazioni in background");
});

test.describe("operazioni in background su un telefono", () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });

  test("ogni operazione sta nella larghezza dello schermo", async ({ page }) => {
    await page.goto("/?view=maintenance");
    await insertJobsPanel(page, jobsPanel("in corso", true));

    const panel = page.locator("#v2-jobs-panel");
    await expect(panel).toContainText("Scansione archivi");
    await expect(panel.locator(".job-message")).toBeVisible();
    await expect(panel.locator(".job-actions button")).toBeVisible();

    // Nothing scrolls sideways: the message and the Cancel button end inside
    // the panel instead of past its right edge.
    const overflow = await panel
      .locator(".table-wrap")
      .evaluate((wrap) => wrap.scrollWidth - wrap.clientWidth);
    expect(overflow).toBeLessThanOrEqual(1);
    const panelBox = await panel.boundingBox();
    const viewport = page.viewportSize();
    if (!panelBox || !viewport) throw new Error("geometria non disponibile");
    expect(panelBox.x + panelBox.width).toBeLessThanOrEqual(viewport.width);
    for (const selector of [".job-message", ".job-actions button"]) {
      const box = await panel.locator(selector).boundingBox();
      if (!box) throw new Error(`${selector} senza geometria`);
      expect(box.x + box.width).toBeLessThanOrEqual(panelBox.x + panelBox.width + 1);
    }
  });
});

// The jobs panel refreshes itself every few seconds. Its Cancel buttons have
// no id: the keyboard must stay on the same button across the refresh, and a
// refresh that arrives while the button is pressed must not take it away.
const polledJobsPanel = (state: string) =>
  jobsPanel(state, true).replace('<div class="panel" id="v2-jobs-panel">',
    '<div class="panel" id="v2-jobs-panel" data-v2-poll hx-get="/partial/jobs" hx-trigger="v2wake" hx-target="this" hx-swap="outerHTML">');

test("l'aggiornamento automatico non toglie il focus né il click al pulsante Annulla", async ({ page }) => {
  let state = "in corso";
  let served = 0;
  await page.route("**/partial/jobs", async (route) => {
    served++;
    await route.fulfill({ status: 200, contentType: "text/html; charset=utf-8", body: polledJobsPanel(state) });
  });
  await page.goto("/?view=maintenance");
  await insertJobsPanel(page, polledJobsPanel(state));
  const wake = () => page.evaluate(() => {
    const panel = document.querySelector("#v2-jobs-panel");
    (window as unknown as { htmx: { trigger(node: Element, name: string): void } }).htmx.trigger(panel!, "v2wake");
  });

  // Keyboard: the button keeps the focus after the panel is replaced.
  await page.locator("#v2-jobs-panel button").focus();
  state = "al 50%";
  await wake();
  await expect(page.locator("#v2-jobs-panel")).toContainText("al 50%");
  await expect(page.locator("#v2-jobs-panel button")).toBeFocused();

  // Mouse: while the button is pressed the refresh is skipped.
  const box = (await page.locator("#v2-jobs-panel button").boundingBox())!;
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.mouse.down();
  state = "al 75%";
  const before = served;
  await wake();
  await expect.poll(() => served).toBeGreaterThan(before);
  await page.waitForTimeout(200);
  await expect(page.locator("#v2-jobs-panel")).toContainText("al 50%");
  // Release away from the button, so no cancel is sent.
  await page.mouse.move(2, 2);
  await page.mouse.up();
  // The next refresh brings the data again.
  await wake();
  await expect(page.locator("#v2-jobs-panel")).toContainText("al 75%");
});
