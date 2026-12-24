# Official Cloudscape console build

The production source is src/main.jsx. It imports actual @cloudscape-design/components and official global styles, React and ReactDOM. package-lock.json pins the graph. No custom imitation design system, remote CDN, telemetry endpoint, AWS logo or runtime package manager is used.

```sh
npm ci --prefix tools/console --ignore-scripts --no-audit --no-fund
node tools/console/build.mjs
npm audit --prefix tools/console --audit-level=high
python3 scripts/check-assets.py
```

build.mjs bundles self-contained app.js/app.css, data-URL fonts/images, verifies real Cloudscape inputs and collects original package-root license/notice files for every bundled package. Missing original evidence fails. bundle-inputs.json/digests and third_party/console-packages.json bind the output and original notice SHA256. Notices are copied byte-for-byte into third_party/CONSOLE-NOTICES.txt and internal/legal/assets/CONSOLE-NOTICES.txt. Preserve Open Sans/font notices. Runtime Go embed includes all assets automatically.

[Console flow and fidelity limits](../../docs/console.md). Use the development browser/SDK tests and accessibility audit; do not claim matching AWS solely from using Cloudscape.

Cloudscape 3.0.1408's visual-refresh/mobile-toolbar.js places aria-orientation on a nav landmark, which fails axe aria-allowed-attr. A narrow, fail-closed esbuild onLoad removes that single unsupported attribute while preserving the official component and original copyright. It does not suppress an axe rule. Reassess this documented modification when upgrading Cloudscape; a changed source shape fails the build.

Rows are selected only with `SelectableTable` (src/selectable-table.jsx). Its `label` names the table and its `rowName` returns the name or the ID of a row, which a screen reader reads on the radio button or checkbox of the row. build.mjs refuses a source file that uses the `selectionType` of a Cloudscape component, or a `<SelectableTable` that does not start with these two names.

## Optional browser embedding build

Run `node build.mjs --embedded-out /absolute/path/to/staging` after the same pinned dependency install as the standalone build. The output contains `embedded-console.js` (ES module), `embedded-console.css`, the original package notices, and build-input and digest manifests. It does not write to the standalone asset directory.

Load the stylesheet and module in a dedicated console iframe, then call `mountSimulatorConsole(element, {request, onAuthenticationRequired, onSignedOut, defaultRegion, language})`. `language` is `en` or `ja` and sets the first language; without it the console uses its saved preference. The function returns an unmount callback. It does not start a server, issue a credential, change routes in the parent, or provide a network fallback. The host owns authentication and the operation allowlist, and must advertise only capabilities that its transport actually implements. Keep credential handling and authorization in the backend. Embedded navigation and direct routes support only the transported S3, IAM, Lambda, CloudWatch Logs and CloudTrail event history views, and only for capabilities the host supplies. The event history view needs `services.cloudtrail.eventHistory: true` and calls `LookupEvents` only; trails stay standalone-only. Native handoffs, browser login, and terminal sessions remain standalone-only. CloudWatch Logs uses read-only controls by default in the embedded build. Use a dedicated frame with a restrictive network policy (for example, a CSP with `connect-src 'none'` when the host owns all API communication) and treat the host transport, not the visible UI, as the permission boundary.
