import React from 'react';
import {createRoot} from 'react-dom/client';
import {LocaleProvider} from './i18n.jsx';
import {Console} from './main.jsx';

// Browser hosts mount in a dedicated browsing context, so console routes and
// styles cannot take over the host document. Access is owned by the supplied
// authenticated request function; there is no fallback to a browser fetch.
export function mountSimulatorConsole(target, {request, onAuthenticationRequired, onSignedOut, readOnlyLogs = true, defaultRegion = 'us-east-1', language}) {
  if (!target || target.ownerDocument !== document || window === window.top ||
      typeof request !== 'function' || typeof onAuthenticationRequired !== 'function' ||
      typeof onSignedOut !== 'function') throw new TypeError('Expected an isolated console frame and authenticated transport');
  const transport = Object.freeze({request, onAuthenticationRequired, onSignedOut, readOnlyLogs, defaultRegion});
  const root = createRoot(target);
  root.render(<LocaleProvider hostLanguage={language}><Console transport={transport}/></LocaleProvider>);
  return () => root.unmount();
}
