import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Textarea from '@cloudscape-design/components/textarea';
import {isAuthorized} from './verified-permissions.mjs';

const initial = {principalType: 'User', principalId: '', actionType: 'Action', actionId: '', resourceType: '', resourceId: '', context: ''};

export default function VerifiedPermissionsCheck({policyStoreId, region, request, t}) {
  const [form, setForm] = useState(initial);
  const [result, setResult] = useState(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  const field = (key, label, ja, props = {}) => <FormField label={t(label, ja)}>
    <Input value={form[key]} disabled={busy} {...props}
      onChange={({detail}) => setForm(current => ({...current, [key]: detail.value}))}/></FormField>;
  async function check() {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller;
    setBusy(true); setError(''); setResult(null);
    try {
      const decision = await isAuthorized(request, region, policyStoreId, form, controller.signal);
      if (active.current === controller) setResult(decision);
    } catch (failure) {
      if (active.current === controller) setError(failure.message);
    } finally {
      if (active.current === controller) { active.current = null; setBusy(false); }
    }
  }
  return <Container header={<Header variant="h2" description={t('Evaluates the stored static policies with the simulator\'s bounded Cedar subset.', '保存済みの静的ポリシーを、シミュレーターの限定的な Cedar サブセットで評価します。')}>{t('Check authorization', '認可を確認')}</Header>}>
    <SpaceBetween size="m">
      {field('principalType', 'Principal type', 'プリンシパルの種類')}
      {field('principalId', 'Principal ID', 'プリンシパル ID')}
      {field('actionType', 'Action type', 'アクションの種類')}
      {field('actionId', 'Action ID', 'アクション ID')}
      {field('resourceType', 'Resource type', 'リソースの種類')}
      {field('resourceId', 'Resource ID', 'リソース ID')}
      <FormField label={t('Context (JSON object)', 'コンテキスト (JSON オブジェクト)')} constraintText={t('Optional. Booleans, integers, strings, arrays and objects.', '任意。真偽値、整数、文字列、配列、オブジェクト。')}>
        <Textarea value={form.context} disabled={busy} rows={3}
          onChange={({detail}) => setForm(current => ({...current, context: detail.value}))}/></FormField>
      <Button variant="primary" disabled={busy} onClick={check}>{t('Check authorization', '認可を確認')}</Button>
      {error && <Alert type="error">{error}</Alert>}
      {result && <SpaceBetween size="xs">
        <StatusIndicator type={result.decision === 'ALLOW' ? 'success' : 'error'}>{result.decision}</StatusIndicator>
        <div>{t('Determining policies', '決定ポリシー')}: {result.determining.length ? result.determining.join(', ') : t('none (default deny)', 'なし (既定の拒否)')}</div>
        {result.errors.map((text, index) => <Alert key={index} type="warning">{text}</Alert>)}
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
