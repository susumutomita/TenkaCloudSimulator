'use strict';

// Linux-only, opt-in witness. Use an isolated runner with loopback only, a
// clean built Simulator, node/certutil on PATH and an installed Chromium with
// its sandbox enabled. This test installs nothing and never changes host trust.
// From the same clean Simulator checkout:
//   LOCAL_SAML_CHROMIUM_E2E=1 LOCAL_SAML_EXPECT_VCS="$(git rev-parse HEAD)" \
//   SIMULATOR_BINARY=/absolute/tenkacloud-simulator PLAYWRIGHT_MODULE=/absolute/playwright-core \
//   CHROMIUM_BINARY=/absolute/chromium go test -p 1 ./cmd/simulator \
//     -run '^TestLocalSAMLSetupExactResaveThroughProtectedRelyingPartyChromium$' -count=1 -v
// The Go harness is the entry point: it launches the real CLI and owns the
// signed setup and test app. Only the browser portion runs here.

const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const { X509Certificate } = require('node:crypto');
const { readFileSync } = require('node:fs');
const { lstat, mkdir, readFile, rm } = require('node:fs/promises');
const { isAbsolute, join } = require('node:path');

const pass = 'PASS managed SAML Chromium: verified TLS, real Entra and ACS, verified app callback, protected 401/200/401 and isolated trust cleanup';
let checkpoint = 'fixture inputs';
let activeBrowser;
let interrupted = false;
process.once('SIGTERM', () => {
  interrupted = true;
  if (activeBrowser) void activeBrowser.close().catch(() => {});
});

function admitFixture() {
  assert.equal(process.platform, 'linux');
  for (const name of ['PLAYWRIGHT_MODULE', 'CHROMIUM_BINARY', 'LOCAL_SAML_CERTUTIL']) {
    assert.ok(isAbsolute(process.env[name] || ''));
  }
  const raw = readFileSync(0, 'utf8');
  assert.ok(raw.length > 0 && raw.length <= 4096);
  const input = JSON.parse(raw);
  const wantsLogout = Object.hasOwn(input, 'logout');
  assert.deepEqual(Object.keys(input).sort(), wantsLogout ?
    ['app', 'client', 'entra', 'idpLogout', 'issuer', 'logout', 'management', 'root'] :
    ['app', 'entra', 'issuer', 'management', 'root']);
  assert.ok(typeof input.root === 'string' && isAbsolute(input.root) && input.root === process.cwd());
  function numericTLS(rawURL) {
    const url = new URL(rawURL);
    assert.ok(url.protocol === 'https:' && url.hostname === '127.0.0.1' && url.port &&
      !url.username && !url.password && !url.search && !url.hash);
    assert.ok(rawURL === url.origin || rawURL === url.origin + url.pathname);
    return url;
  }
  const app = numericTLS(input.app);
  const cognito = numericTLS(input.issuer);
  const entra = numericTLS(input.entra);
  const management = numericTLS(input.management);
  assert.equal(input.app, app.origin);
  assert.equal(input.management, management.origin);
  assert.match(cognito.pathname, /^\/_simulator\/cognito\/us-east-1_[A-Za-z0-9]+$/);
  assert.match(entra.pathname, /^\/[a-f0-9-]+\/saml2$/);
  const origins = new Set([app.origin, cognito.origin, entra.origin]);
  assert.equal(origins.size, 3);
  assert.ok(!origins.has(management.origin));
  let signout;
  if (wantsLogout) {
    const appURL = numericTLS(input.logout);
    const idpURL = numericTLS(input.idpLogout);
    assert.equal(appURL.href, app.origin + '/signed-out');
    assert.equal(idpURL.href, entra.href + '/logout');
    assert.match(input.client, /^[0-9a-f]{24}$/);
    signout = { appURL, idpURL, client: input.client };
  }
  return { root: input.root, app, cognito, entra, origins, signout };
}

async function requireMode(path, value, directory = false) {
  const info = await lstat(path);
  assert.ok(directory ? info.isDirectory() : info.isFile());
  assert.equal(info.mode & 0o777, value);
}

async function certificateRefusal(page, url) {
  let refused = false;
  try {
    await page.goto(url, { waitUntil: 'domcontentloaded' });
  } catch (err) {
    refused = typeof err?.message === 'string' && err.message.includes('net::ERR_CERT_AUTHORITY_INVALID');
  }
  assert.ok(refused);
}

async function withBrowser(chromium, env, origins, work) {
  assert.ok(!interrupted);
  const browser = await chromium.launch({
    headless: true,
    executablePath: process.env.CHROMIUM_BINARY,
    chromiumSandbox: true,
    timeout: 16000,
    env,
    args: ['--disable-background-networking', '--disable-component-update', '--disk-cache-size=1'],
  });
  activeBrowser = browser;
  try {
    assert.ok(!interrupted);
    const context = await browser.newContext({ ignoreHTTPSErrors: false, serviceWorkers: 'block' });
    let outside = false;
    function admitted(raw) {
      try {
        const url = new URL(raw);
        return url.protocol === 'https:' && !url.username && !url.password && origins.has(url.origin);
      } catch {
        return false;
      }
    }
    await context.route('**/*', route => {
      // Containment only. Allowed requests go through with no overrides,
      // synthetic responses, fallback routing or TLS changes.
      if (admitted(route.request().url())) return route.continue();
      outside = true;
      return route.abort('blockedbyclient');
    });
    context.on('request', request => {
      if (!admitted(request.url())) outside = true;
    });
    try {
      const page = await context.newPage();
      page.setDefaultTimeout(8500);
      page.setDefaultNavigationTimeout(8500);
      await work(page);
      assert.ok(!outside && !interrupted);
    } finally {
      await context.close();
    }
  } finally {
    try {
      await browser.close();
    } finally {
      activeBrowser = undefined;
    }
  }
}

async function protectedPage(page, app, status) {
  const response = await page.goto(app.origin + '/protected', { waitUntil: 'domcontentloaded' });
  assert.equal(response.status(), status);
  assert.equal(page.url(), app.origin + '/protected');
  const expected = status === 200 ? 'Protected synthetic fixture' : 'Sign-in required.';
  assert.equal((await page.locator('body').textContent()).trim(), expected);
}

async function main() {
  const { root, app, cognito, entra, origins, signout } = admitFixture();
  const { chromium } = require(process.env.PLAYWRIGHT_MODULE);
  await requireMode(root, 0o700, true);
  const fixture = join(root, 'fixture');
  await requireMode(fixture, 0o700, true);
  const simulatorCA = join(fixture, 'local-ca.pem');
  const appCA = join(root, 'rp-ca.pem');
  const privateCode = join(fixture, 'login-code');
  for (const file of [simulatorCA, appCA, privateCode]) await requireMode(file, 0o600);
  const [simPEM, appPEM] = await Promise.all([readFile(simulatorCA), readFile(appCA)]);
  assert.notEqual(new X509Certificate(simPEM).fingerprint256, new X509Certificate(appPEM).fingerprint256);
  const code = (await readFile(privateCode, 'utf8')).trim();
  assert.match(code, /^[A-Za-z0-9_-]{43}$/);

  const browserDir = join(root, 'browser');
  await mkdir(browserDir, { mode: 0o700 });
  try {
    const home = join(browserDir, 'home');
    const temp = join(browserDir, 'tmp');
    const nss = join(home, '.pki', 'nssdb');
    await mkdir(nss, { recursive: true, mode: 0o700 });
    await mkdir(temp, { mode: 0o700 });
    // Playwright itself also allocates disposable profiles and artifact dirs.
    process.env.TMPDIR = temp;
    const env = {
      PATH: process.env.PATH, HOME: home, TMPDIR: temp, LANG: 'C.UTF-8', TZ: 'UTC',
      XDG_CONFIG_HOME: join(home, 'config'), XDG_CACHE_HOME: join(home, 'cache'),
    };
    const certutil = (...args) => execFileSync(process.env.LOCAL_SAML_CERTUTIL, args, {
      env, stdio: 'ignore', timeout: 3500,
    });
    checkpoint = 'isolated NSS trust';
    certutil('-N', '--empty-password', '-d', 'sql:' + nss);

    checkpoint = 'untrusted TLS refusal';
    await withBrowser(chromium, env, origins, async page => {
      await certificateRefusal(page, cognito.href + '/.well-known/jwks.json');
      await certificateRefusal(page, app.origin + '/');
    });

    checkpoint = 'isolated NSS trust';
    certutil('-A', '-d', 'sql:' + nss, '-n', 'Disposable Simulator CA', '-t', 'C,,', '-i', simulatorCA);
    certutil('-A', '-d', 'sql:' + nss, '-n', 'Disposable relying-party CA', '-t', 'C,,', '-i', appCA);

    checkpoint = 'unprotected request refusal';
    await withBrowser(chromium, env, origins, async page => {
      await protectedPage(page, app, 401);
      const observed = [];
      const expected = [
        [app.origin, '/start', 'GET', 303],
        [cognito.origin, cognito.pathname + '/oauth2/authorize', 'GET', 302],
        [entra.origin, entra.pathname, 'GET', 200],
        [entra.origin, entra.pathname, 'POST', 200],
        [cognito.origin, cognito.pathname + '/saml2/idpresponse', 'POST', 200],
        [app.origin, '/callback', 'GET', 200],
      ];
      page.on('response', response => {
        if (observed.length < 48) {
          const url = new URL(response.url());
          // Keep only the origin, fixed path, method and status. Never store
          // headers, query strings, request bodies, tokens or cookies.
          observed.push([url.origin, url.pathname, response.request().method(), response.status()]);
        }
      });

      checkpoint = 'Entra sign-in form';
      const homePage = await page.goto(app.origin + '/', { waitUntil: 'domcontentloaded' });
      assert.equal(homePage.status(), 200);
      await page.getByRole('link', { name: 'Sign in with local Entra', exact: true }).click();
      const input = page.getByLabel('One-time synthetic login code', { exact: true });
      await input.waitFor({ state: 'visible' });
      const signIn = new URL(page.url());
      assert.equal(signIn.origin, entra.origin);
      assert.equal(signIn.pathname, entra.pathname);
      await input.fill(code);

      checkpoint = 'SAML and protected callback';
      await page.getByRole('button', { name: 'Sign in synthetic identity', exact: true }).click();
      await page.getByRole('heading', { name: 'Local sign-in verified', exact: true }).waitFor({ state: 'visible' });
      const callback = new URL(page.url());
      assert.equal(callback.origin, app.origin);
      assert.equal(callback.pathname, '/callback');
      let index = 0;
      for (const row of observed) {
        if (expected[index]?.every((value, i) => value === row[i])) index++;
      }
      assert.equal(index, expected.length);
      await protectedPage(page, app, 200);
      if (signout) {
        checkpoint = 'signed SAML logout';
        observed.length = 0;
        const query = new URLSearchParams({ client_id: signout.client, logout_uri: signout.appURL.href });
        const start = cognito.href + '/logout?' + query;
        await page.goto(start, { waitUntil: 'domcontentloaded' });
        await page.waitForURL(signout.appURL.href);
        assert.equal((await page.locator('body').textContent()).trim(), 'Signed out of the synthetic app');
        const logoutSteps = [
          [cognito.origin, cognito.pathname + '/logout', 'GET', 302],
          [entra.origin, signout.idpURL.pathname, 'GET', 200],
          [cognito.origin, cognito.pathname + '/saml2/logout', 'POST', 200],
          [app.origin, signout.appURL.pathname, 'GET', 200],
        ];
        let logoutIndex = 0;
        for (const row of observed) {
          if (logoutSteps[logoutIndex]?.every((value, i) => value === row[i])) logoutIndex++;
        }
        assert.equal(logoutIndex, logoutSteps.length);
        await protectedPage(page, app, 401);
        assert.equal((await page.goto(start, { waitUntil: 'domcontentloaded' })).status(), 400);
      }
    });

    checkpoint = 'fresh browser refusal';
    // Re-open Chromium itself, not only a page. The NSS trust remains inside
    // the disposable home; no authenticated browser storage is carried over.
    await withBrowser(chromium, env, origins, page => protectedPage(page, app, 401));
  } finally {
    const stage = checkpoint;
    checkpoint = 'isolated cleanup';
    await rm(browserDir, { recursive: true });
    await assert.rejects(lstat(browserDir), err => err?.code === 'ENOENT');
    checkpoint = stage;
  }
  assert.ok(!interrupted);
  return signout ? '; signed SAML logout and protected access revoked' : '';
}

main().then(suffix => console.log(pass + suffix)).catch(() => {
  // Browser/Node error text can contain a filled secret or a callback query.
  // Publish only a fixed checkpoint, never the error, URL or browser logs.
  console.log('STOP managed SAML Chromium: ' + checkpoint);
  process.exitCode = 1;
});
