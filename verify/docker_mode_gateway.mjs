// Browser half of docker_mode_gateway.py: opens the web example and the
// dashboard as a user does, with certificate checks on. Input is JSON on
// stdin because the dashboard address carries a login link.
import { readFileSync, writeFileSync } from 'node:fs';
import { chromium } from '@playwright/test';

const input = JSON.parse(readFileSync(0, 'utf8'));
const timeout = 20_000;
const report = { sockets: [], errors: [] };
const browser = await chromium.launch({ env: { ...process.env, HOME: input.home } });
try {
  const page = await (await browser.newContext({ ignoreHTTPSErrors: false })).newPage();
  page.on('websocket', socket => report.sockets.push(socket.url()));
  page.on('pageerror', error => report.errors.push(error.message));
  let loads = 0;
  page.on('load', () => { loads += 1; });
  const connected = page.waitForEvent('console', { predicate: message => message.text().includes('[vite] connected'), timeout });
  await page.goto(input.web, { timeout });
  await connected;
  report.address = await page.locator('#address').textContent();
  await page.click('#count');
  // Atomic enough for a watcher: one short write.
  writeFileSync(input.edit, `export const message = ${JSON.stringify(input.message)};\n`);
  await page.locator('#message', { hasText: input.message }).waitFor({ timeout });
  report.count = await page.locator('#count').textContent();
  report.loads = loads;

  const dashboard = await (await browser.newContext({ ignoreHTTPSErrors: false, viewport: { width: 1280, height: 800 } })).newPage();
  dashboard.on('pageerror', error => report.errors.push(error.message));
  await dashboard.goto(input.dashboard, { timeout });
  await dashboard.locator('body[data-connection="connected"]').waitFor({ timeout });
  await dashboard.click('#processes-nav');
  await dashboard.getByText(input.web.replace(/\/$/, '')).first().waitFor({ timeout });
  if (input.screenshot) await dashboard.screenshot({ path: input.screenshot, fullPage: true });

  // A login link opens one session; the second use names the host command.
  const again = await (await browser.newContext({ ignoreHTTPSErrors: false })).newPage();
  await again.goto(input.dashboard, { timeout });
  await again.locator('body[data-connection="disconnected"]').waitFor({ timeout });
  report.expired = await again.locator('#connection-status').textContent();
} finally {
  await browser.close();
}
console.log(JSON.stringify(report));
