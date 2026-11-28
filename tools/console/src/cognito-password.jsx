import React, {useLayoutEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Link from '@cloudscape-design/components/link';
import SpaceBetween from '@cloudscape-design/components/space-between';
import {useLocale} from './i18n.jsx';
import {cognitoParticipantScope, currentParticipantScope, passwordClient} from './cognito-password.mjs';

const api = passwordClient();

export default function CognitoPasswordConsole({capabilities}) {
  const {t} = useLocale();
  const [client, setClient] = useState(''), [username, setUsername] = useState(''), [password, setPassword] = useState('');
  const [view, setView] = useState(null), [busy, setBusy] = useState(false), [held, setHeld] = useState(false);
  const [scopeExpired, setScopeExpired] = useState(false);
  const [notice, setNotice] = useState(null), [uncertain, setUncertain] = useState(false);
  const active = useRef(null), session = useRef(null), enrollment = useRef(null);
  useLayoutEffect(() => () => {
    const prior = active.current;
    active.current = null;
    prior?.abort();
    session.current = null;
    enrollment.current = null;
  }, []);
  function clearSession() {
    session.current = null;
    setHeld(false);
    setView(null);
  }
  function reset() {
    active.current?.abort();
    active.current = null;
    clearSession();
    enrollment.current = null;
    setBusy(false);
    setPassword('');
    setUncertain(false);
    setNotice(null);
  }
  function feedback(type, en, ja) { setNotice({type,en,ja}); }
  async function run(action) {
    if (active.current) return;
    const controller = new AbortController(), signal = controller.signal;
    active.current = controller;
    setBusy(true);
    setNotice(null);
    const existing = session.current, secret = password;
    if (action === 'signup' || action === 'signin') setPassword('');
    const current = () => active.current === controller && !signal.aborted;
    let acknowledged = false, submitted = false;
    try {
      const expectedScope = cognitoParticipantScope(capabilities);
      const actualScope = await currentParticipantScope(signal);
      if (!current()) return;
      if (!expectedScope || actualScope !== expectedScope) {
        clearSession();
        enrollment.current = null;
        setScopeExpired(true);
        feedback('error','The simulator session changed. Reload this page to select an application user.',
          'シミュレーターのセッションが変わりました。ページを再読み込みしてアプリの利用者を選択してください。');
        return;
      }
      submitted = true;
      if (action === 'signup') {
        const sub = await api.signUp(client, username, secret, signal);
        if (!current()) return;
        enrollment.current = {username, sub};
        setView({username,sub,confirmed:false});
        feedback('info','Sign-up received. A pool administrator must confirm this user before sign-in.',
          '登録を受け付けました。サインインするにはプール管理者の確認が必要です。');
      } else if (action === 'revoke') {
        await api.revoke(client, existing.refresh, signal);
        if (!current()) return;
        acknowledged = true;
        try {
          await api.current(existing.access, signal);
          throw Error('UnexpectedActiveSession');
        } catch (err) {
          if (!current()) return;
          if (err.status !== 400 || err.message !== 'NotAuthorizedException') throw err;
        }
        clearSession(); setUncertain(false);
        feedback('success','Session revoked. Cognito refused the previous access token.','セッションを失効しました。Cognito が以前のアクセストークンを拒否しました。');
      } else {
        let grant = existing;
        if (action === 'signin') grant = await api.signIn(client, username, secret, signal);
        if (action === 'refresh') grant = await api.renew(client, existing.refresh, signal);
        if (!current()) return;
        if (action !== 'check') {
          acknowledged = true;
          session.current = {...grant, sub:existing?.sub || enrollment.current?.sub};
          setHeld(true);
        }
        const user = await api.current(grant.access, signal);
        if (!current()) return;
        const expected = session.current?.sub;
        if (user.username !== username || (expected && expected !== user.sub)) {
          clearSession();
          throw Error('UnexpectedIdentity');
        }
        session.current.sub = user.sub;
        setView({...user,confirmed:true});
        setUncertain(false);
        feedback('success',action==='refresh' ? 'Session refreshed and user verified.' : 'Cognito verified the current user.',
          action==='refresh' ? 'セッションを更新し、利用者を確認しました。' : 'Cognito で現在の利用者を確認しました。');
      }
    } catch (err) {
      if (!current()) return;
      setView(null);
      if (!submitted) {
        feedback('error','The simulator session could not be checked. Try again after reconnecting.',
          'シミュレーターのセッションを確認できません。再接続してからやり直してください。');
      } else if (err.status === 401 || err.status === 403) {
        clearSession();
        setUncertain(false);
        feedback('error','The simulator session requires authentication.','シミュレーターへの再認証が必要です。');
      } else if (action==='check' || acknowledged) {
        if (acknowledged) setUncertain(true);
        feedback('warning','The current user could not be verified. You can check again or discard this local session.',
          '現在の利用者を確認できませんでした。再確認するか、この画面のセッションを破棄してください。');
      } else if (err.definitive) {
        const code = err.message;
        if (code==='UserNotConfirmedException') feedback('warning','The pool administrator has not confirmed this user.','プール管理者による利用者の確認が必要です。');
        else feedback('error','Cognito refused the request ('+code+').','Cognito がリクエストを拒否しました（'+code+'）。');
      } else {
        setUncertain(true);
        feedback('warning','The request outcome is unknown. Check the current session or ask the pool administrator before starting again.',
          '処理の結果を確認できません。再度操作する前に、現在のセッションを確認するか、プール管理者に問い合わせてください。');
      }
    } finally {
      if (current()) { active.current = null; setBusy(false); }
    }
  }
  const canSubmit = !scopeExpired && !busy && !held && !uncertain && !!client && !!username && !!password;
  return <SpaceBetween size="l">
    <Header variant="h1">{t('Cognito user pools','Cognito ユーザープール')}</Header>
    <Container header={<Header variant="h2">{t('Application user','アプリの利用者')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('App client ID','アプリクライアント ID')} description={t('Use the password-enabled public client issued by the pool administrator.','プール管理者が発行した、パスワード認証に対応する公開クライアントを指定します。')}>
          <Input value={client} disabled={scopeExpired || busy || held || uncertain} onChange={({detail})=>{reset();setClient(detail.value);}}/>
        </FormField>
        <FormField label={t('Username','ユーザー名')}>
          <Input value={username} disabled={scopeExpired || busy || held || uncertain} onChange={({detail})=>{reset();setUsername(detail.value);}}/>
        </FormField>
        {!held && <FormField label={t('Password','パスワード')} description={t('For sign-up, use 8–256 characters with an uppercase letter, a lowercase letter, a digit and a symbol, without spaces.','登録時は空白を除く8～256文字で、英大文字・英小文字・数字・記号をそれぞれ含めます。')}>
          <Input type="password" autoComplete={false} value={password} disabled={scopeExpired || busy || uncertain} onChange={({detail})=>setPassword(detail.value)}/>
        </FormField>}
        {!held && <SpaceBetween direction="horizontal" size="xs">
          <Button variant="primary" disabled={!canSubmit} onClick={()=>run('signin')}>{t('Sign in to application','アプリにサインイン')}</Button>
          <Button disabled={!canSubmit} onClick={()=>run('signup')}>{t('Sign up','利用者を登録')}</Button>
        </SpaceBetween>}
        {held && <SpaceBetween direction="horizontal" size="xs">
          <Button variant="primary" disabled={busy} onClick={()=>run('check')}>{t('Check current user','現在の利用者を確認')}</Button>
          <Button disabled={busy || uncertain} onClick={()=>run('refresh')}>{t('Refresh session','セッションを更新')}</Button>
          <Button disabled={busy || uncertain} onClick={()=>run('revoke')}>{t('Revoke session','セッションを失効')}</Button>
        </SpaceBetween>}
        {(uncertain || held) && <Button disabled={busy} onClick={reset}>{t('Discard local credentials','この画面の認証情報を破棄')}</Button>}
      </SpaceBetween>
    </Container>
    {notice && <Alert type={notice.type} statusIconAriaLabel={notice.type}>{t(notice.en,notice.ja)}</Alert>}
    {view && <Container header={<Header variant="h2">{view.confirmed ? t('Verified user','確認済みの利用者') : t('Pending confirmation','管理者の確認待ち')}</Header>}>
      <dl><dt>{t('Username','ユーザー名')}</dt><dd>{view.username}</dd><dt>{t('Subject (sub)','サブジェクト（sub）')}</dt><dd>{view.sub}</dd></dl>
    </Container>}
    <Link href="/_simulator/docs/cognito-password.html" external>{t('Cognito participant API reference','Cognito 利用者 API リファレンス')}</Link>
  </SpaceBetween>;
}
