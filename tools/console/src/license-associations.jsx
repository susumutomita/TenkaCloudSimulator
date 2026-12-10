import React, {useEffect, useReducer, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {associationRows, consumptionFacts, limitLabel, lmAll, lmCall, lmPage, pagerNext, pagerPrevious, pagerStart, panelReduce, panelStart,
  specificationInput, specificationRows, usageRows} from './license-associations.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// Associations of one license configuration with EC2 instances and AMIs, its
// derived consumption and the configurations of one resource, each read from
// the native API. Nothing is discovered or launched locally.
export default function LicenseAssociations({region, request, onPending}) {
  const {t} = useLocale();
  const [configs, setConfigs] = useState(null), [config, setConfig] = useState('');
  const [facts, setFacts] = useState(null), [rows, setRows] = useState(null), [usage, setUsage] = useState(null);
  const [pager, setPager] = useState(pagerStart()), [next, setNext] = useState('');
  const [resource, setResource] = useState('');
  const [panel, dispatch] = useReducer(panelReduce, panelStart);
  const [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const {errors, notice, specs} = panel;
  const pending = useRef(null);
  useEffect(() => () => { if (pending.current) { pending.current.abort(); pending.current = null; onPending(false); } }, []);

  useEffect(() => {
    const controller = new AbortController();
    dispatch({type: 'cleared', section: 'list'});
    lmAll(request, region, 'ListLicenseConfigurations', 'LicenseConfigurations', {}, controller.signal)
      .then(result => { if (!controller.signal.aborted) setConfigs(result); })
      .catch(cause => { if (!controller.signal.aborted) dispatch({type: 'failed', section: 'list', message: cause.message}); });
    return () => controller.abort();
  }, [request, region, revision]);

  useEffect(() => {
    if (!config) return undefined;
    const controller = new AbortController();
    dispatch({type: 'cleared', section: 'details'}); setRows(null); setUsage(null); setFacts(null);
    async function load() {
      const signal = controller.signal;
      const got = consumptionFacts(await lmCall(request, region, 'GetLicenseConfiguration', {LicenseConfigurationArn: config}, signal));
      const page = await lmPage(request, region, 'ListAssociationsForLicenseConfiguration', 'LicenseConfigurationAssociations',
        {LicenseConfigurationArn: config}, pager.tokens[pager.index], signal);
      const used = await lmAll(request, region, 'ListUsageForLicenseConfiguration', 'LicenseConfigurationUsageList', {LicenseConfigurationArn: config}, signal);
      if (signal.aborted) return;
      setFacts(got); setRows(associationRows(page.items)); setNext(page.next);
      setUsage({rows: usageRows(used.items), truncated: used.truncated});
    }
    load().catch(cause => { if (!controller.signal.aborted) dispatch({type: 'failed', section: 'details', message: cause.message}); });
    return () => controller.abort();
  }, [request, region, config, pager, revision]);

  async function run(section, action) {
    if (pending.current) return;
    const controller = new AbortController();
    pending.current = controller; setBusy(true); onPending(true); dispatch({type: 'cleared', section});
    try {
      await action(controller.signal);
    } catch (cause) {
      if (pending.current === controller) dispatch({type: 'failed', section, message: cause.message});
    } finally {
      if (pending.current === controller) { pending.current = null; setBusy(false); onPending(false); }
    }
  }
  async function readSpecs(target, signal) {
    const found = await lmAll(request, region, 'ListLicenseSpecificationsForResource', 'LicenseSpecifications', {ResourceArn: target}, signal);
    dispatch({type: 'specs', resource: target, rows: specificationRows(found.items), truncated: found.truncated});
  }
  // A write refreshes the details and the configurations of the written
  // resource, so the lookup table never shows a state from before the write.
  const update = mode => run('write', async signal => {
    const target = resource.trim();
    await lmCall(request, region, 'UpdateLicenseSpecificationsForResource', specificationInput(mode, target, config), signal);
    dispatch({type: 'written', message: mode === 'add' ? t('Associated', '関連付けました') : t('Disassociated', '関連付けを解除しました')});
    setPager(pagerStart()); setRevision(value => value + 1);
    await readSpecs(target, signal).catch(cause => dispatch({type: 'failed', section: 'lookup', message: cause.message}));
  });
  const lookup = () => run('lookup', signal => readSpecs(resource.trim(), signal));

  const options = (configs?.items || []).map(item => ({value: item.LicenseConfigurationArn, label: item.Name, description: item.LicenseConfigurationArn}));
  const truncated = list => list?.truncated &&
    <Alert type="warning">{t('More entries exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>;
  const columns = [
    {id: 'resource', header: t('Resource', 'リソース'), minWidth: 320, cell: row => exact(row.resource)},
    {id: 'type', header: t('Type', 'タイプ'), minWidth: 140, cell: row => row.type},
    {id: 'owner', header: t('Owner', '所有者'), minWidth: 140, cell: row => row.owner || '-'},
    {id: 'time', header: t('Associated (UTC)', '関連付け日時 (UTC)'), minWidth: 220, cell: row => row.time}];
  return <Container header={<Header variant="h2" description={t('Synthetic associations: the simulator counts each associated instance as one running instance and never checks that it exists.',
    '合成された関連付けです。関連付けたインスタンスは 1 台の実行中インスタンスとして数え、存在は確認しません。')}>
    {t('License associations', 'ライセンスの関連付け')}</Header>}>
    <SpaceBetween size="m">
      {errors.list && <Alert type="error">{errors.list}</Alert>}
      {truncated(configs)}
      <FormField label={t('License configuration', 'ライセンス設定')}>
        <Select selectedOption={options.find(o => o.value === config) || null} options={options} disabled={busy || !configs}
          placeholder={configs ? t('Choose a license configuration', 'ライセンス設定を選択') : t('Loading', '読み込み中')}
          empty={t('No license configurations', 'ライセンス設定はありません')}
          onChange={({detail}) => { setConfig(detail.selectedOption.value); setPager(pagerStart()); dispatch({type: 'written', message: ''}); }}/>
      </FormField>
      {facts && <KeyValuePairs columns={4} items={[
        {label: t('Counting type', 'カウント方式'), value: facts.counting},
        {label: t('Status', 'ステータス'), value: facts.status},
        {label: t('Consumed licenses', '消費ライセンス数'), value: facts.limit === null ? String(facts.consumed) : facts.consumed + ' / ' + facts.limit},
        {label: t('Limit', '上限'), value: {
          none: t('None', 'なし'), hard: t('Hard limit', 'ハード上限'), soft: t('Soft limit', 'ソフト上限'),
          'soft-exceeded': <StatusIndicator type="warning">{t('Soft limit exceeded', 'ソフト上限を超過')}</StatusIndicator>,
          'hard-exceeded': <StatusIndicator type="warning">{t('Over the hard limit: new instances are refused', 'ハード上限を超過: 新しいインスタンスは拒否されます')}</StatusIndicator>,
        }[limitLabel(facts)]}]}/>}
      {errors.details && <Alert type="error">{errors.details}</Alert>}
      {config && <FormField label={t('Resource ARN (EC2 instance or AMI)', 'リソース ARN (EC2 インスタンスまたは AMI)')}
        secondaryControl={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy || !resource.trim()} onClick={() => update('add')}>{t('Associate', '関連付け')}</Button>
          <Button disabled={busy || !resource.trim()} onClick={() => update('remove')}>{t('Disassociate', '関連付けを解除')}</Button>
          <Button disabled={busy || !resource.trim()} onClick={lookup}>{t('Show its configurations', 'このリソースの設定を表示')}</Button>
        </SpaceBetween>}>
        <Input value={resource} disabled={busy} onChange={({detail}) => { setResource(detail.value); dispatch({type: 'resource', resource: detail.value}); }}
          placeholder="arn:aws:ec2:region:account:instance/i-..."/>
      </FormField>}
      {errors.write && <Alert type="error">{errors.write}</Alert>}
      {notice && <Alert type="success">{notice}</Alert>}
      {errors.lookup && <Alert type="error">{errors.lookup}</Alert>}
      {specs && <>{truncated(specs)}<Table variant="embedded" items={specs.rows} trackBy="configuration"
        header={<Header counter={'(' + specs.rows.length + ')'}>{t('Configurations of the resource', 'リソースのライセンス設定')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No license configurations', 'ライセンス設定はありません')}</Box>}
        columnDefinitions={[
          {id: 'configuration', header: t('License configuration', 'ライセンス設定'), minWidth: 360, cell: row => exact(row.configuration)},
          {id: 'scope', header: t('AMI scope', 'AMI スコープ'), minWidth: 140, cell: row => row.scope || '-'}]}/></>}
      {rows && <Table variant="embedded" items={rows} trackBy="resource" columnDefinitions={[...columns, {id: 'scope', header: t('AMI scope', 'AMI スコープ'), minWidth: 140, cell: row => row.scope || '-'}]}
        header={<Header counter={'(' + rows.length + (next ? '+' : '') + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy || pager.index === 0} onClick={() => setPager(current => pagerPrevious(current))}>{t('Previous page', '前のページ')}</Button>
          <Button disabled={busy || !next} onClick={() => setPager(current => pagerNext(current, next))}>{t('Next page', '次のページ')}</Button>
        </SpaceBetween>}>{t('Associated resources', '関連付けたリソース')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No associated resources', '関連付けたリソースはありません')}</Box>}/>}
      {usage && <>{truncated(usage)}<Table variant="embedded" items={usage.rows} trackBy="resource"
        columnDefinitions={[...columns, {id: 'consumed', header: t('Consumed', '消費数'), minWidth: 100, cell: row => row.consumed}]}
        header={<Header counter={'(' + usage.rows.length + ')'}>{t('License usage', 'ライセンス使用状況')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No license usage', 'ライセンスの使用はありません')}</Box>}/></>}
    </SpaceBetween>
  </Container>;
}
