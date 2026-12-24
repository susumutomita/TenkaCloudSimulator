import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {attackFacts, groupRows, protectionRows, shieldAll, shieldCall, subscriptionFacts} from './shield-subscription.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// The subscription, protections, protection groups and attack count of the
// account, each read from the native API. No attack is ever detected locally:
// the count is of the synthetic records the simulator operator supplied.
export default function ShieldSubscription({region, request}) {
  const {t} = useLocale();
  const [state, setState] = useState(null), [facts, setFacts] = useState(null), [attacks, setAttacks] = useState(null);
  const [protections, setProtections] = useState(null), [groups, setGroups] = useState(null);
  const [error, setError] = useState(''), [loading, setLoading] = useState(true), [revision, setRevision] = useState(0);
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError(''); setState(null); setFacts(null); setProtections(null); setGroups(null); setAttacks(null);
    async function load() {
      const current = (await shieldCall(request, region, 'GetSubscriptionState', {}, controller.signal)).SubscriptionState;
      if (current !== 'ACTIVE' && current !== 'INACTIVE') throw Error('Invalid AWS Shield subscription state.');
      if (controller.signal.aborted) return;
      setState(current);
      setAttacks(attackFacts(await shieldCall(request, region, 'DescribeAttackStatistics', {}, controller.signal)));
      if (current !== 'ACTIVE') return;
      setFacts(subscriptionFacts(await shieldCall(request, region, 'DescribeSubscription', {}, controller.signal)));
      const found = await shieldAll(request, region, 'ListProtections', 'Protections', {}, controller.signal);
      const grouped = await shieldAll(request, region, 'ListProtectionGroups', 'ProtectionGroups', {}, controller.signal);
      if (controller.signal.aborted) return;
      setProtections({rows: protectionRows(found.items), truncated: found.truncated});
      setGroups({rows: groupRows(grouped.items), truncated: grouped.truncated});
    }
    load().catch(cause => { if (!controller.signal.aborted) setError(cause.message); })
      .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [request, region, revision]);

  async function subscribe() {
    if (pending.current) return;
    const controller = new AbortController();
    pending.current = controller; setError('');
    try {
      await shieldCall(request, region, 'CreateSubscription', {}, controller.signal);
      if (!controller.signal.aborted) setRevision(value => value + 1);
    } catch (cause) {
      if (!controller.signal.aborted) setError(cause.message);
    } finally { pending.current = null; }
  }

  const truncated = list => list?.truncated &&
    <Alert type="warning">{t('More entries exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>;
  return <Container header={<Header variant="h2" description={t('Local configuration only: no traffic is inspected and nobody is contacted.',
    'ローカル設定のみです。トラフィックは検査されず、誰にも連絡されません。')}
    actions={<Button onClick={() => setRevision(value => value + 1)} disabled={loading}>{t('Refresh', '更新')}</Button>}>
    {t('Shield Advanced subscription', 'Shield Advanced サブスクリプション')}</Header>}>
    <SpaceBetween size="m">
      {error && <Alert type="error">{error}</Alert>}
      {loading && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
      {state === 'INACTIVE' && <SpaceBetween size="xs">
        <StatusIndicator type="stopped">{t('No active subscription', '有効なサブスクリプションはありません')}</StatusIndicator>
        <Button variant="primary" onClick={subscribe}>{t('Create subscription', 'サブスクリプションを作成')}</Button></SpaceBetween>}
      {facts && <KeyValuePairs columns={3} items={[
        {label: t('State', '状態'), value: <StatusIndicator type="success">ACTIVE</StatusIndicator>},
        {label: t('Term (UTC)', '期間 (UTC)'), value: facts.start.slice(0, 10) + ' - ' + facts.end.slice(0, 10) + ' (' + facts.termDays + ' ' + t(facts.termDays === 1 ? 'day' : 'days', '日') + ')'},
        {label: t('Auto renew', '自動更新'), value: facts.autoRenew},
        {label: t('Proactive engagement', 'プロアクティブエンゲージメント'), value: facts.proactive || '-'},
        {label: t('Subscription ARN', 'サブスクリプション ARN'), value: exact(facts.arn)}]}/>}
      {attacks && <KeyValuePairs columns={2} items={[
        {label: t('Synthetic attack records', '合成の攻撃記録'), value: attacks.count},
        {label: t('Period (UTC)', '期間 (UTC)'), value: attacks.from + ' - ' + attacks.to}]}/>}
      {protections && <>{truncated(protections)}<Table variant="embedded" items={protections.rows} trackBy="id"
        header={<Header counter={'(' + protections.rows.length + ')'}>{t('Protections', '保護')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No protections', '保護はありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: row => row.name},
          {id: 'type', header: t('Type', 'タイプ'), minWidth: 200, cell: row => row.type},
          {id: 'resource', header: t('Resource', 'リソース'), minWidth: 320, cell: row => exact(row.resource)},
          {id: 'id', header: 'ID', minWidth: 300, cell: row => exact(row.id)}]}/></>}
      {groups && <>{truncated(groups)}<Table variant="embedded" items={groups.rows} trackBy="id"
        header={<Header counter={'(' + groups.rows.length + ')'}>{t('Protection groups', '保護グループ')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No protection groups', '保護グループはありません')}</Box>}
        columnDefinitions={[
          {id: 'id', header: 'ID', minWidth: 160, cell: row => row.id},
          {id: 'pattern', header: t('Pattern', 'パターン'), minWidth: 170, cell: row => row.pattern},
          {id: 'aggregation', header: t('Aggregation', '集計'), minWidth: 120, cell: row => row.aggregation},
          {id: 'type', header: t('Resource type', 'リソースタイプ'), minWidth: 220, cell: row => row.resourceType || '-'}]}/></>}
    </SpaceBetween>
  </Container>;
}
