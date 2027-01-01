// Browser half of docker_mode_gateway.py: opens the web example as a user
// does, with certificate checks on. Input is JSON on stdin.
import { readFileSync, writeFileSync } from 'node:fs';
import { chromium } from '@playwright/test';

const input = JSON.parse(readFileSync(0, 'utf8'));
const timeout = 20_000;
const report = { sockets: [], errors: [] };
const browser = await chromium.launch({ env: { ...process.env, HOME: input.home } });
// What the browser saw, for a failure only.
const seen = [];
const observe = (name, page) => {
  const started = Date.now();
  const note = text => seen.push(`${name} +${Date.now() - started}ms ${text}`);
  const path = address => new URL(address).pathname;
  page.on('console', message => note(`console ${message.type()}`));
  page.on('response', response => note(`${response.status()} ${path(response.url())}`));
  page.on('requestfailed', request => note(`failed ${path(request.url())} ${request.failure()?.errorText}`));
  page.on('websocket', socket => {
    note(`socket ${path(socket.url())}`);
    socket.on('socketerror', error => note(`socket error ${error}`));
    socket.on('close', () => note('socket closed'));
  });
  return page;
};
try {
  const page = observe('web', await (await browser.newContext({ ignoreHTTPSErrors: false })).newPage());
  page.on('websocket', socket => report.sockets.push(socket.url()));
  page.on('pageerror', error => report.errors.push(error.message));
  let loads = 0;
  page.on('load', () => { loads += 1; });
  // Docker changes the network of this computer when it replaces a container, and
  // Chromium then drops what it is loading. Only that opens the page again.
  const dropped = text => text?.includes('ERR_NETWORK_CHANGED');
  const open = async () => {
    Object.assign(report, { sockets: [], errors: [] });
    loads = 0;
    const connected = page.waitForEvent('console', { predicate: message => message.text().includes('[vite] connected'), timeout });
    const lost = page.waitForEvent('requestfailed', { predicate: request => dropped(request.failure()?.errorText), timeout });
    const ready = Promise.race([connected.then(() => true), lost.then(() => false)]);
    // The one that does not happen ends with an error.
    for (const wait of [connected, lost, ready]) wait.catch(() => {});
    try {
      await page.goto(input.web, { timeout });
    } catch (error) {
      if (dropped(error.message)) return false;
      throw error;
    }
    return ready;
  };
  for (let tries = 1; !await open(); tries += 1) {
    if (tries === 5) throw new Error('the network of this computer kept changing');
    await page.waitForTimeout(1000);
  }
  report.address = await page.locator('#address').textContent();
  await page.click('#count');
  // Atomic enough for a watcher: one short write.
  writeFileSync(input.edit, `export const message = ${JSON.stringify(input.message)};\n`);
  await page.locator('#message', { hasText: input.message }).waitFor({ timeout });
  report.count = await page.locator('#count').textContent();
  report.loads = loads;
} catch (error) {
  throw new Error(`${error.message}\nBrowser:\n${seen.slice(-25).join('\n')}`);
} finally {
  await browser.close();
}
console.log(JSON.stringify(report));
