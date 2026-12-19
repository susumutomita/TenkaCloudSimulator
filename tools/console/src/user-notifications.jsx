import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {createNotificationsController, errorText, hasNext, nextPage, parseBody, previousPage, splitRegions} from './user-notifications.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;
const statusType = status => status === 'ACTIVE' ? 'success' : status === 'PARTIALLY_ACTIVE' ? 'warning' : 'stopped';

function Pager({pager, onMove, disabled, t}) {
  return <SpaceBetween direction="horizontal" size="xs">
    <Button disabled={disabled || pager.index === 0} onClick={() => onMove(previousPage(pager))}>{t('Previous page', '前のページ')}</Button>
    <Button disabled={disabled || !hasNext(pager)} onClick={() => onMove(nextPage(pager))}>{t('Next page', '次のページ')}</Button>
  </SpaceBetween>;
}

// Configurations, event rules, channels and the notifications that actual
// CodeCommit branch changes produced in the selected Region. Requests and their
// ordering live in createNotificationsController.
export default function UserNotifications({region, request, onPending}) {
  const {t} = useLocale();
  const [view, setView] = useState(null);
  const [rule, setRule] = useState([]), [channel, setChannel] = useState([]);
  const [form, setForm] = useState({name: '', description: '', source: 'aws.codecommit', eventType: 'CodeCommit Repository State Change', regions: region, pattern: '', channel: ''});
  const controller = useRef(null);
  if (!controller.current) {
    controller.current = createNotificationsController(async (path, method, signal, body) => {
      const response = await request(path, {method, signal, headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'notifications', 'X-Simulator-Region': region},
        body: body === undefined ? undefined : JSON.stringify(body)});
      const data = parseBody(await response.text());
      if (!response.ok) throw Error(errorText(response.status, data));
      return data;
    }, setView);
  }
  const c = controller.current;
  const state = view || c.state;
  const {configs, configPager, chosen, rules, rulePager, channels, channelPager, events, eventPager, detail, writing, loading, feedback} = state;
  const config = chosen;
  const busy = writing;
  useEffect(() => { c.refresh(); return () => { c.dispose(); onPending(false); }; }, []);
  useEffect(() => { onPending(writing); }, [writing]);
  useEffect(() => { setRule([]); }, [rules]);
  useEffect(() => { setChannel([]); }, [channels]);
  const notice = panel => feedback[panel] && <Alert type={feedback[panel].type}>{feedback[panel].message}</Alert>;
  const set = key => ({detail: d}) => setForm(current => ({...current, [key]: d.value}));
  const configColumns = [
    {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: item => item.name},
    {id: 'status', header: t('Status', 'ステータス'), minWidth: 170, cell: item => <StatusIndicator type={statusType(item.status)}>{item.status}</StatusIndicator>},
    {id: 'aggregation', header: t('Aggregation', '集約'), minWidth: 120, cell: item => item.aggregation || '-'},
    {id: 'created', header: t('Created (UTC)', '作成日時 (UTC)'), minWidth: 230, cell: item => item.created},
    {id: 'arn', header: 'ARN', minWidth: 300, cell: item => exact(item.arn)},
  ];
  const ruleColumns = [
    {id: 'source', header: t('Source', 'ソース'), minWidth: 140, cell: item => item.source},
    {id: 'type', header: t('Event type', 'イベントタイプ'), minWidth: 220, cell: item => item.eventType},
    {id: 'regions', header: t('Status by Region', 'リージョン別ステータス'), minWidth: 260, cell: item => <SpaceBetween size="xxxs">{item.regions.map(r =>
      <span key={r.region} title={r.reason}><StatusIndicator type={statusType(r.status)}>{r.region + ' ' + r.status}</StatusIndicator></span>)}</SpaceBetween>},
    {id: 'pattern', header: t('Event pattern', 'イベントパターン'), minWidth: 200, cell: item => item.pattern ? exact(item.pattern) : '-'},
  ];
  const eventColumns = [
    {id: 'created', header: t('Time (UTC)', '時刻 (UTC)'), minWidth: 200, cell: item => item.created},
    {id: 'headline', header: t('Headline', '見出し'), minWidth: 260, cell: item => item.headline},
    {id: 'source', header: t('Source', 'ソース'), minWidth: 140, cell: item => item.source},
    {id: 'type', header: t('Type', '種類'), minWidth: 140, cell: item => item.type},
  ];
  return <SpaceBetween size="l">
    {notice('configs')}
    <Table items={configs} columnDefinitions={configColumns} trackBy="arn" selectionType="single" selectedItems={chosen ? configs.filter(item => item.arn === chosen.arn) : []} wrapLines
      onSelectionChange={({detail: d}) => c.select(d.selectedItems[0])} loading={!!loading.configs && !configs.length} loadingText={t('Loading configurations', '設定を読み込み中')}
      ariaLabels={{tableLabel: t('Notification configurations', '通知設定'), itemSelectionLabel: (_, item) => item.name, selectionGroupLabel: t('Select', '選択')}}
      header={<Header counter={'(' + configs.length + (hasNext(configPager) ? '+' : '') + ')'}
        description={t('ListNotificationConfigurations, newest first. Status follows the event rules of each configuration.', 'ListNotificationConfigurations（新しい順）。ステータスは各設定のイベントルールから決まります。')}
        actions={<SpaceBetween direction="horizontal" size="xs">
          <Button iconName="refresh" ariaLabel={t('Refresh', '更新')} disabled={busy} onClick={() => { c.select(null); c.refresh(); }}/>
          <Pager pager={configPager} disabled={busy} t={t} onMove={pager => c.loadConfigs(pager)}/>
          <Button disabled={busy || !config} onClick={() => c.deleteConfig(t('Configuration deleted', '設定を削除しました'))}>{t('Delete configuration', '設定を削除')}</Button>
        </SpaceBetween>}>{t('Notification configurations', '通知設定')}</Header>}
      empty={<Box textAlign="center" color="inherit">{t('No notification configuration.', '通知設定はありません。')}</Box>}/>
    <Container header={<Header variant="h2" description={t('The simulator does not aggregate notifications, so the aggregation is NONE.', 'シミュレーターは通知を集約しないため、集約は NONE です。')}>
      {t('Create configuration', '設定を作成')}</Header>}>
      <ColumnLayout columns={2}>
        <FormField label={t('Configuration name', '設定名')}><Input value={form.name} onChange={set('name')} disabled={busy}/></FormField>
        <FormField label={t('Configuration description', '設定の説明')}><Input value={form.description} onChange={set('description')} disabled={busy}/></FormField>
      </ColumnLayout>
      <Box margin={{top: 's'}}><Button variant="primary" disabled={busy || !form.name} onClick={() => c.createConfig(form.name, form.description, t('Configuration created', '設定を作成しました'))}>{t('Create configuration', '設定を作成')}</Button></Box>
    </Container>
    {config && notice('rules')}
    {config && <Table items={rules} columnDefinitions={ruleColumns} trackBy="arn" selectionType="single" selectedItems={rule} wrapLines
      onSelectionChange={({detail: d}) => setRule(d.selectedItems)}
      ariaLabels={{tableLabel: t('Event rules', 'イベントルール'), itemSelectionLabel: (_, item) => item.arn, selectionGroupLabel: t('Select', '選択')}}
      header={<Header counter={'(' + rules.length + (hasNext(rulePager) ? '+' : '') + ')'} description={config.name}
        actions={<SpaceBetween direction="horizontal" size="xs">
          <Pager pager={rulePager} disabled={busy} t={t} onMove={pager => c.moveRules(pager)}/>
          <Button disabled={busy || !rule[0]} onClick={() => c.deleteRule(rule[0].arn, t('Event rule deleted', 'イベントルールを削除しました'))}>{t('Delete rule', 'ルールを削除')}</Button>
        </SpaceBetween>}>{t('Event rules', 'イベントルール')}</Header>}
      footer={<SpaceBetween size="s">
        <ColumnLayout columns={3}>
          <FormField label={t('Source', 'ソース')}><Input value={form.source} onChange={set('source')} disabled={busy}/></FormField>
          <FormField label={t('Event type', 'イベントタイプ')}><Input value={form.eventType} onChange={set('eventType')} disabled={busy}/></FormField>
          <FormField label={t('Regions', 'リージョン')} constraintText={t('Separate with commas', 'カンマ区切り')}><Input value={form.regions} onChange={set('regions')} disabled={busy}/></FormField>
        </ColumnLayout>
        <FormField label={t('Event pattern', 'イベントパターン')} constraintText={t('Optional Amazon EventBridge pattern', '任意の Amazon EventBridge パターン')}>
          <Textarea value={form.pattern} onChange={set('pattern')} disabled={busy} rows={2}/></FormField>
        <Button disabled={busy || !form.source || !form.eventType || !splitRegions(form.regions).length} onClick={() => {
          const body = {source: form.source, eventType: form.eventType, regions: splitRegions(form.regions)};
          if (form.pattern) body.eventPattern = form.pattern;
          c.createRule(body, t('Event rule created', 'イベントルールを作成しました'));
        }}>{t('Create event rule', 'イベントルールを作成')}</Button>
      </SpaceBetween>}
      empty={<Box textAlign="center" color="inherit">{t('No event rule.', 'イベントルールはありません。')}</Box>}/>}
    {config && notice('channels')}
    {config && <Table items={channels} columnDefinitions={[{id: 'arn', header: t('Channel ARN', 'チャネル ARN'), minWidth: 320, cell: item => exact(item.arn)}]}
      trackBy="arn" selectionType="single" selectedItems={channel} onSelectionChange={({detail: d}) => setChannel(d.selectedItems)} wrapLines
      ariaLabels={{tableLabel: t('Channels', 'チャネル'), itemSelectionLabel: (_, item) => item.arn, selectionGroupLabel: t('Select', '選択')}}
      header={<Header counter={'(' + channels.length + (hasNext(channelPager) ? '+' : '') + ')'}
        description={t('Associations are recorded; the simulator delivers nothing to a channel.', '関連付けは記録されますが、シミュレーターはチャネルへ何も配信しません。')}
        actions={<SpaceBetween direction="horizontal" size="xs">
          <Pager pager={channelPager} disabled={busy} t={t} onMove={pager => c.moveChannels(pager)}/>
          <Button disabled={busy || !channel[0]} onClick={() => c.changeChannel('disassociate', channel[0].arn, t('Channel disassociated', 'チャネルの関連付けを解除しました'))}>{t('Disassociate', '関連付けを解除')}</Button>
        </SpaceBetween>}>{t('Channels', 'チャネル')}</Header>}
      footer={<FormField label={t('Channel ARN', 'チャネル ARN')} secondaryControl={<Button disabled={busy || !form.channel} onClick={() => c.changeChannel('associate', form.channel, t('Channel associated', 'チャネルを関連付けました'))}>{t('Associate', '関連付け')}</Button>}>
        <Input value={form.channel} onChange={set('channel')} disabled={busy} placeholder="arn:aws:consoleapp:..."/></FormField>}
      empty={<Box textAlign="center" color="inherit">{t('No channel.', 'チャネルはありません。')}</Box>}/>}
    {notice('events')}
    <Table items={events} columnDefinitions={eventColumns} trackBy="arn" wrapLines selectionType="single" selectedItems={detail ? events.filter(e => e.arn === detail.arn) : []}
      onSelectionChange={({detail: d}) => d.selectedItems[0] && c.showEvent(d.selectedItems[0].arn)}
      ariaLabels={{tableLabel: t('Notifications', '通知'), itemSelectionLabel: (_, item) => item.headline, selectionGroupLabel: t('Select', '選択')}}
      header={<Header counter={'(' + events.length + (hasNext(eventPager) ? '+' : '') + ')'}
        description={t('Notifications stored in this Region from actual CodeCommit branch changes, newest first, kept 90 days.', '実際の CodeCommit ブランチ変更からこのリージョンに保存された通知（新しい順、90 日間保持）。')}
        actions={<SpaceBetween direction="horizontal" size="xs">
          <Button iconName="refresh" ariaLabel={t('Refresh notifications', '通知を更新')} disabled={busy} onClick={() => c.loadEvents()}/>
          <Pager pager={eventPager} disabled={busy} t={t} onMove={pager => c.loadEvents(pager)}/>
        </SpaceBetween>}>{t('Notifications', '通知')}</Header>}
      empty={<Box textAlign="center" color="inherit">{t('No notification in this Region.', 'このリージョンに通知はありません。')}</Box>}/>
    {detail && <Container header={<Header variant="h2" description={detail.occurred + ' ' + detail.region}>{detail.headline}</Header>}>
      <SpaceBetween size="s">
        <Box variant="p">{detail.description}</Box>
        <ColumnLayout columns={3}>{detail.dimensions.map(d => <div key={d.name}><Box variant="awsui-key-label">{d.name}</Box>{exact(d.value)}</div>)}</ColumnLayout>
        <Box variant="small">{exact(detail.arn)}</Box>
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
