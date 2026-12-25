'use strict';
// Browser half of test/e2e/ssm_incidents_workflow.py, which starts the
// simulator and passes SIMULATOR_ENDPOINT, SIMULATOR_TOKEN, INCIDENT_ARN,
// INCIDENT_TITLE and the absolute PLAYWRIGHT_MODULE. It resolves the incident
// and adds a note in the Cloudscape panel at 1440x960, checks the panel at
// 390x844, and reads the incident back with the Scalar "Send" button of the
// embedded API reference. SHOTS, if set, is a directory for screenshots.
// Every request outside the simulator origin is aborted.
const assert = require('node:assert/strict');
const {isAbsolute} = require('node:path');

for (const key of ['SIMULATOR_ENDPOINT', 'SIMULATOR_TOKEN', 'INCIDENT_ARN', 'INCIDENT_TITLE', 'PLAYWRIGHT_MODULE']) {
  if (!process.env[key]) throw Error('Missing ' + key);
}
if (!isAbsolute(process.env.PLAYWRIGHT_MODULE)) throw Error('PLAYWRIGHT_MODULE must be absolute');
const {chromium} = require(process.env.PLAYWRIGHT_MODULE);
const endpoint = process.env.SIMULATOR_ENDPOINT, arn = process.env.INCIDENT_ARN, title = process.env.INCIDENT_TITLE;
const origin = new URL(endpoint).host;
const escape = s => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');

async function main() {
  const browser = await chromium.launch();
  const outside = [], errors = [];
  try {
    const ctx = await browser.newContext({serviceWorkers: 'block', viewport: {width: 1440, height: 960}});
    await ctx.route('**/*', route => {
      const url = new URL(route.request().url());
      if (url.protocol === 'http:' && url.host === origin) return route.continue();
      outside.push(url.hostname);
      return route.abort();
    });
    const login = await ctx.request.post(endpoint + '/_simulator/login', {form: {token: process.env.SIMULATOR_TOKEN}, maxRedirects: 0});
    assert.equal(login.status(), 303);
    const page = await ctx.newPage();
    page.on('pageerror', error => errors.push(String(error)));
    await page.goto(endpoint + '/_simulator/console/#/catalog');
    await page.getByRole('button', {name: /^Catalog service/}).click();
    await page.getByRole('option', {name: /^AWS Systems Manager Incident Manager(?! Contacts)/}).click();
    await page.getByText('Replication set: ACTIVE').waitFor();
    await page.getByRole('heading', {name: /^Incident Manager \(3\)$/}).waitFor();
    await page.getByRole('link', {name: title, exact: true}).click();
    await page.getByText(arn, {exact: true}).waitFor();
    await page.getByRole('heading', {name: /^Timeline \(3\)$/}).waitFor();
    await page.getByRole('heading', {name: /^Related items \(1\)$/}).waitFor();
    await page.getByPlaceholder('Note text').fill('Mitigated from the console');
    await page.getByRole('button', {name: 'Add note', exact: true}).click();
    await page.getByRole('heading', {name: /^Timeline \(4\)$/}).waitFor();
    await page.getByRole('button', {name: 'Resolve incident', exact: true}).click();
    const resolve = page.getByRole('button', {name: 'Resolve incident', exact: true});
    await page.waitForFunction(() => [...document.querySelectorAll('button')].some(b => b.textContent.trim() === 'Resolve incident' && b.disabled));
    assert.ok(await resolve.isDisabled());
    await page.getByRole('row', {name: new RegExp('^' + escape(title) + ' RESOLVED')}).waitFor();
    if (process.env.SHOTS) await page.screenshot({path: process.env.SHOTS + '/incidents-1440.png', fullPage: true});

    await page.setViewportSize({width: 390, height: 844});
    await page.getByRole('heading', {name: /^Timeline \(5\)$/}).waitFor();
    assert.ok(await page.locator('html').evaluate(el => el.scrollWidth <= window.innerWidth + 1), 'horizontal page scroll at 390 px');
    if (process.env.SHOTS) await page.screenshot({path: process.env.SHOTS + '/incidents-390.png', fullPage: true});
    const status = page.getByRole('row', {name: new RegExp('^' + escape(title) + ' RESOLVED')}).getByText('RESOLVED', {exact: true});
    const lines = await status.evaluate(el => el.getClientRects().length);
    assert.equal(lines, 1, 'the status breaks inside the word at 390 px');

    const reference = await ctx.newPage();
    reference.on('pageerror', error => errors.push(String(error)));
    await reference.goto(endpoint + '/_simulator/docs/catalog.html?api=ssm-incidents');
    await reference.getByText('ListIncidentRecords', {exact: true}).first().click();
    await reference.getByRole('button', {name: 'Test Request (post /listIncidentRecords)', exact: true}).click();
    // The generated example body holds placeholder filters; send a real request instead.
    const editor = reference.locator('.cm-content[contenteditable=true]:visible').last();
    await editor.click();
    await editor.press('ControlOrMeta+a');
    await reference.keyboard.insertText(JSON.stringify({maxResults: 100}));
    const [response] = await Promise.all([
      reference.waitForResponse(r => new URL(r.url()).pathname === '/listIncidentRecords' && r.request().method() === 'POST'),
      reference.getByRole('button', {name: /^Send post request to /}).click(),
    ]);
    assert.equal(response.status(), 200, (response.request().postData() || "") + " -> " + await response.text());
    assert.equal(await response.request().headerValue('x-simulator-service'), 'ssm-incidents');
    assert.deepEqual(JSON.parse(response.request().postData()), {maxResults: 100});
    const data = await response.json();
    const sent = data.incidentRecordSummaries.find(r => r.arn === arn);
    assert.ok(sent, JSON.stringify(data));
    assert.equal(sent.status, 'RESOLVED');
    assert.equal(typeof sent.resolvedTime, 'number');
    assert.deepEqual(outside, []);
    assert.deepEqual(errors, []);
    // The workflow compares these values with the SDK's GetIncidentRecord.
    console.log('SCALAR ' + JSON.stringify({status: sent.status, resolvedTime: sent.resolvedTime}));
    console.log('Console resolve and note at 1440x960, 390x844 layout and Scalar Send readback of ' + data.incidentRecordSummaries.length + ' incidents passed.');
  } finally {
    await browser.close();
  }
}

main().catch(error => { console.error(error); process.exit(1); });
