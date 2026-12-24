// Browser half of test/e2e/managedblockchain_teams.py: a Scalar Send readback
// and the console panels at 1440x960 and 390x844, through the Node Playwright
// that drives a Chromium binary. Prints one JSON object with what it saw.
//
//   node test/e2e/managedblockchain_browser.cjs <endpoint> <token> <network> <proposal> <screenshot dir>
const {chromium} = require('playwright');
const path = require('node:path');

async function main() {
  const [endpoint, token, network, proposal, shots] = process.argv.slice(2);
  // Identifiers are matched as plain text, never compiled into a pattern.
  if (!/^n-[A-Z0-9]{26}$/.test(network) || !/^p-[A-Z0-9]{26}$/.test(proposal)) throw new Error('unexpected network or proposal ID');
  const origin = new URL(endpoint).host;
  const browser = await chromium.launch({executablePath: process.env.CHROMIUM_EXECUTABLE || undefined});
  const result = {outside: [], errors: []};
  try {
    const context = await browser.newContext({viewport: {width: 1440, height: 960}, serviceWorkers: 'block'});
    // Nothing may leave the simulator's own origin.
    await context.route('**/*', route => {
      const url = new URL(route.request().url());
      if (url.protocol === 'http:' && url.host === origin) return route.continue();
      result.outside.push(url.hostname);
      return route.abort();
    });
    const login = await context.request.post(endpoint + '/_simulator/login', {form: {token}, maxRedirects: 0});
    if (login.status() !== 303) throw new Error('login answered ' + login.status());

    // Scalar: the embedded reference sends ListInvitations and ListNetworks with the session cookie only.
    const reference = await context.newPage();
    reference.on('pageerror', error => result.errors.push(String(error)));
    await reference.goto(endpoint + '/_simulator/docs/catalog.html?api=managedblockchain');
    result.scalar = {};
    for (const [operation, route] of [['ListInvitations', '/invitations'], ['ListNetworks', '/networks']]) {
      await reference.getByText(operation, {exact: true}).first().click();
      await reference.getByRole('button', {name: new RegExp('^Test Request\\s*\\(get ' + route.replace('/', '\\/') + '\\)$')}).first().click();
      await reference.getByText('X-Simulator-Service').first().waitFor();
      await reference.waitForTimeout(500);
      const [response] = await Promise.all([
        reference.waitForResponse(r => new URL(r.url()).pathname === route && r.request().method() === 'GET'),
        reference.getByRole('button', {name: /^Send get request to /}).first().click()]);
      const headers = await response.request().allHeaders();
      result.scalar[operation] = {status: response.status(), body: await response.json(), service: headers['x-simulator-service'] || null,
        cookie: Boolean(headers.cookie), token: 'x-simulator-token' in headers || 'authorization' in headers};
      await reference.keyboard.press('Escape');
    }
    await reference.close();

    // Console: the networks panel lists the members and proposals the SDK wrote,
    // and the invitations panel lists this account's invitations.
    const page = await context.newPage();
    page.on('pageerror', error => result.errors.push(String(error)));
    await page.goto(endpoint + '/_simulator/console/#/catalog');
    await page.getByRole('button', {name: /^Catalog service/}).click();
    await page.getByRole('option', {name: /^Amazon Managed Blockchain/}).first().click();
    // The invitations name the network too, so match the cell of the networks table.
    await page.getByRole('row').filter({has: page.getByRole('cell', {name: network, exact: true})}).getByRole('radio').check();
    await page.getByText('Members and nodes of ' + network).waitFor();
    // The cell that selects a row has the name of the row, too.
    await page.getByRole('cell', {name: proposal, exact: true}).filter({hasText: proposal}).waitFor();
    await page.getByRole('row', {name: /in-[A-Z0-9]+/}).first().waitFor();
    result.console = {
      members: await page.getByText(/\(m-[A-Z0-9]+\) AVAILABLE/).count(),
      proposalRow: await page.getByRole('row').filter({hasText: proposal}).innerText(),
      invitations: await page.getByRole('row', {name: /in-[A-Z0-9]+/}).count(),
    };
    await page.getByRole('row').filter({hasText: proposal}).getByRole('radio').check();
    await page.getByText(/^YES \d+ \/ NO \d+/).waitFor();
    result.console.counts = await page.getByText(/^YES \d+ \/ NO \d+/).innerText();
    await page.screenshot({path: path.join(shots, 'managedblockchain-1440.png'), fullPage: true});
    await page.setViewportSize({width: 390, height: 844});
    await page.getByText('Members and nodes of ' + network).waitFor();
    result.console.narrowFits = await page.locator('html').evaluate(el => el.scrollWidth <= window.innerWidth + 1);
    await page.screenshot({path: path.join(shots, 'managedblockchain-390.png'), fullPage: true});
    await context.close();
  } finally {
    await browser.close();
  }
  process.stdout.write(JSON.stringify(result) + '\n');
}

main().catch(error => { process.stderr.write(String(error && error.stack || error) + '\n'); process.exit(1); });
