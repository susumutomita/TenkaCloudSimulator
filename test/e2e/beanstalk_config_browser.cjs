/* Browser half of test/e2e/beanstalk_config_teams.py: Scalar Send readback and
 * the console panels at 1440x960 and 390x844, against one running team.
 * Input on stdin: {endpoint, token, application, template, environment,
 * template_settings, environment_settings, screenshots}. Uses the preinstalled
 * Node Playwright and Chromium. Run by hand through the Python script.
 */
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {join} = require('node:path');
const {chromium} = require('playwright');

const input = JSON.parse(readFileSync(0, 'utf8'));
const origin = new URL(input.endpoint).origin;

// The values of <member><Namespace/><OptionName/><Value/></member> elements of a Query response.
function optionMap(xml) {
  const out = {};
  for (const [, body] of xml.matchAll(/<member><Namespace>([\s\S]*?)<\/member>/g)) {
    const namespace = body.split('</Namespace>')[0];
    const name = /<OptionName>([^<]*)<\/OptionName>/.exec(body)?.[1];
    const value = /<Value>([^<]*)<\/Value>/.exec(body)?.[1] ?? '';
    out[`${namespace}/${name}`] = value;
  }
  return out;
}

async function scalarSend(page, operation, extra) {
  await page.getByText(operation, {exact: true}).first().click();
  await page.getByRole('button', {name: new RegExp(`^Test Request ?\\(post .#Action=${operation}\\)$`)}).click();
  await page.getByText('X-Simulator-Service').first().waitFor();
  await page.waitForTimeout(500);
  for (const [key, value] of Object.entries(extra)) {
    // Fill the request body's empty row: a key, then its value.
    const keys = page.getByLabel(' Key', {exact: true});
    const values = page.getByLabel(' Value', {exact: true});
    // Typing a key appends a new empty row, so take both positions first.
    const keyAt = (await keys.count()) - 1, valueAt = (await values.count()) - 1;
    await keys.nth(keyAt).click();
    await page.keyboard.type(key);
    await values.nth(valueAt).click();
    await page.keyboard.type(value);
    await page.waitForTimeout(300);
  }
  const [response] = await Promise.all([
    page.waitForResponse(r => r.request().method() === 'POST' && new URL(r.url()).pathname === '/'),
    page.getByRole('button', {name: /^Send post request to /}).click(),
  ]);
  const request = response.request();
  const headers = await request.allHeaders();
  assert.equal(headers['x-simulator-service'], 'elasticbeanstalk');
  assert.ok(headers.cookie && !('x-simulator-token' in headers) && !('authorization' in headers), JSON.stringify(headers));
  const fields = Object.fromEntries(new URLSearchParams(request.postData()));
  assert.equal(fields.Action, operation);
  const body = await response.text();
  assert.equal(response.status(), 200, body);
  await page.keyboard.press('Escape');
  return {fields, body};
}

async function choose(page, label, option) {
  await page.getByRole('button', {name: new RegExp('^' + label)}).click();
  await page.getByRole('option', {name: new RegExp('^' + option)}).first().click();
}

async function noSideScroll(page) {
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth + 1), 'horizontal page scroll');
}

(async () => {
  const browser = await chromium.launch();
  const outside = [], errors = [];
  const context = await browser.newContext({viewport: {width: 1440, height: 960}, serviceWorkers: 'block'});
  await context.route('**/*', route => {
    const url = new URL(route.request().url());
    if (url.origin === origin) return route.continue();
    outside.push(url.hostname);
    return route.abort();
  });
  try {
    const login = await context.request.post(origin + '/_simulator/login', {form: {token: input.token}, maxRedirects: 0});
    assert.equal(login.status(), 303);

    const reference = await context.newPage();
    reference.on('pageerror', error => errors.push(String(error)));
    await reference.goto(origin + '/_simulator/docs/catalog.html?api=elasticbeanstalk');
    const apps = await scalarSend(reference, 'DescribeApplications', {});
    assert.deepEqual(Object.keys(apps.fields).sort(), ['Action', 'Version']);
    const app = apps.body.split('<member><ApplicationArn>').find(part => part.includes(`<ApplicationName>${input.application}</ApplicationName>`));
    assert.ok(app && app.includes(`<ConfigurationTemplates><member>${input.template}</member></ConfigurationTemplates>`), apps.body);
    const settings = await scalarSend(reference, 'DescribeConfigurationSettings', {TemplateName: input.template});
    assert.equal(settings.fields.ApplicationName, input.application);
    assert.equal(settings.fields.TemplateName, input.template);
    assert.deepEqual(optionMap(settings.body), input.template_settings);
    await reference.close();

    const page = await context.newPage();
    page.on('pageerror', error => errors.push(String(error)));
    await page.goto(origin + '/_simulator/console/#/catalog');
    await choose(page, 'Catalog service', 'AWS Elastic Beanstalk');
    await page.getByRole('tab', {name: /^Configuration templates/}).click();
    await page.getByRole('radio', {name: `${input.application}/${input.template}`}).check();
    for (const [key, value] of Object.entries(input.template_settings)) {
      const [, name] = key.split(/\/(?=[^/]+$)/);
      await page.getByRole('row').filter({has: page.getByRole('cell', {name, exact: true})}).filter({has: page.getByRole('cell', {name: value || '-', exact: true})}).first().waitFor();
    }
    await page.screenshot({path: join(input.screenshots, 'beanstalk-templates-1440.png'), fullPage: true});
    await page.setViewportSize({width: 390, height: 844});
    await page.getByRole('cell', {name: 'DB_HOST', exact: true}).waitFor();
    await noSideScroll(page);
    await page.screenshot({path: join(input.screenshots, 'beanstalk-templates-390.png'), fullPage: true});

    await page.setViewportSize({width: 1440, height: 960});
    await page.getByRole('tab', {name: /^Environments/}).click();
    await page.getByRole('radio', {name: input.environment}).check();
    for (const [key, value] of Object.entries(input.environment_settings)) {
      const [, name] = key.split(/\/(?=[^/]+$)/);
      await page.getByRole('row').filter({has: page.getByRole('cell', {name, exact: true})}).filter({has: page.getByRole('cell', {name: value || '-', exact: true})}).first().waitFor();
    }
    await page.screenshot({path: join(input.screenshots, 'beanstalk-environment-1440.png'), fullPage: true});
    await page.setViewportSize({width: 390, height: 844});
    await page.getByRole('cell', {name: 'MinSize', exact: true}).waitFor();
    await noSideScroll(page);
    await page.screenshot({path: join(input.screenshots, 'beanstalk-environment-390.png'), fullPage: true});
    assert.deepEqual(outside, []);
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
  console.log('Scalar Send readback and console panels at 1440x960 and 390x844 passed.');
})().catch(error => { console.error(error); process.exit(1); });
