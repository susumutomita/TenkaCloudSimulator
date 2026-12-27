import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Link from '@cloudscape-design/components/link';
import Pagination from '@cloudscape-design/components/pagination';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {useLocale} from './i18n.jsx';
import {connectDecisionsClient, insightActions, shortageBoard} from './connect-decisions.mjs';

function Setup({selected, invalid}) {
  const {t} = useLocale();
  const title = invalid ? t('Check stock_risks','stock_risks を確認してください')
    : !selected ? t('No instances','インスタンスがありません')
    : !selected.hasDataset ? t('Set up stock_risks','stock_risks を設定')
    : t('No shortages','在庫不足はありません');
  return <Container header={<Header variant="h2">{title}</Header>}>
    <SpaceBetween size="s">
      {invalid && <Alert type="error">
        {t('This view needs the schema below and at most 100 rows with unique SKUs.',
          'この画面では、以下のスキーマを使い、SKU が重複しないように 100 行以内で登録してください。')}
      </Alert>}
      {!selected && <div>{t('Create an AWS Supply Chain instance in this Region using the AWS service catalog or the local SDK.',
        'AWS サービスカタログまたはローカル SDK で、このリージョンに AWS Supply Chain インスタンスを作成してください。')}</div>}
      {(!selected?.hasDataset || invalid) && <div>
        {t('In the default namespace, create stock_risks without partitions. Require exactly three fields and use sku as the primary key.',
          'default 名前空間にパーティションなしで stock_risks を作成します。以下の 3 項目をすべて必須にし、sku を主キーにしてください。')}
        <Box padding={{top:'xs'}}><code>sku STRING, stock INT, target INT</code></Box>
      </div>}
      {invalid && <div>{t('For sku use 1–64 letters (A–Z, a–z), digits, hyphens or underscores. Use 0–1,000,000 for stock and 1–1,000,000 for target.',
        'sku は半角英数字、ハイフン、アンダースコアで 1～64 文字にします。stock は 0～1,000,000、target は 1～1,000,000 です。')}</div>}
      <div>{t('Use SendDataIntegrationEvent with scn.data.dataset and UPSERT to load a row into stock_risks, then refresh.',
        'SendDataIntegrationEvent で scn.data.dataset と UPSERT を指定し、stock_risks にデータを読み込んでから画面を更新します。')}</div>
      <code style={{overflowWrap:'anywhere'}}>{'[{"sku":"part-1","stock":2,"target":9}]'}</code>
    </SpaceBetween>
  </Container>;
}

function Problem({error, writing}) {
  const {t} = useLocale();
  const denied = error.status === 403;
  const header = denied ? t('Access denied','アクセスが拒否されました')
    : error.status === 404 ? t('Instance or data no longer available','インスタンスまたはデータが見つかりません')
    : writing && error.status === 409 ? t('Action not applied','操作が反映されませんでした')
    : t('Could not confirm the request','リクエストの結果を確認できませんでした');
  return <Alert type="error" header={header}>{denied
    ? t('Use the operator session with the operator identity selected.', '運営者としてログインし、運営者の ID を選択してください。')
    : t('The data may have changed. Refresh and check the current status before trying again.',
      'データが変更された可能性があります。再試行する前に、画面を更新して現在の状況を確認してください。')}</Alert>;
}

function Summary({board, select, disabled}) {
  const {t, locale} = useLocale();
  const {instances, selected, insights} = board;
  const option = row => ({label:row.instanceName.trim() || row.instanceId, value:row.instanceId,
    description:row.instanceName.trim() ? row.instanceId : undefined});
  return <Container>
    <ColumnLayout columns={insights ? 3 : 1} variant="text-grid">
      <FormField label={t('Instance','インスタンス')}>
        <Select disabled={disabled} options={instances.map(option)} selectedOption={option(selected)}
          onChange={({detail}) => select(detail.selectedOption.value)}/>
      </FormField>
      {insights && <Box>
        <Box variant="awsui-key-label">{t('SKUs below target','目標未達の SKU 数')}</Box>
        <Box variant="awsui-value-large">{insights.filter(row => row.shortfall > 0).length}</Box>
      </Box>}
      {insights && <Box>
        <Box variant="awsui-key-label">{t('Total units short','合計不足数')}</Box>
        <Box variant="awsui-value-large">{insights.reduce((sum, row) => sum + row.shortfall, 0).toLocaleString(locale)}</Box>
      </Box>}
    </ColumnLayout>
  </Container>;
}

function Insight({row, pending, update, focus}) {
  const {t, locale} = useLocale();
  const state = {
    NotStarted: ['warning', t('Not started','未着手')],
    InProgress: ['in-progress', t('In progress','対応中')],
    PendingResolution: ['pending', t('Pending resolution','解消待ち')],
    Completed: ['success', t('Completed','完了')],
  }[row.status];
  const actions = insightActions(row.status);
  const status = useRef(null);
  useEffect(() => { if (focus) status.current?.focus(); }, [focus]);
  return <article aria-label={row.sku} style={{overflowWrap:'anywhere'}}>
    <Container header={<Header variant="h2" description={<span ref={status} tabIndex={-1}>
      <StatusIndicator type={state[0]}>{state[1]}</StatusIndicator>
    </span>}
      actions={actions.length > 0 && <SpaceBetween size="xs" direction="horizontal">
        {actions.map((action, index) => <Button key={action} variant={index ? 'normal' : 'primary'} disabled={!!pending}
          loading={pending?.row === row && pending.action === action} onClick={() => update(row, action)}>
          {action === 'Accept' ? t('Accept','引き受ける') : t('Action taken','対応済み')}
        </Button>)}
      </SpaceBetween>}>
      {row.sku}
    </Header>}>
      <KeyValuePairs columns={3} items={[
        {label:t('Stock','在庫数'), value:row.stock.toLocaleString(locale)},
        {label:t('Target','目標数'), value:row.target.toLocaleString(locale)},
        {label:t('Shortfall','不足数'), value:<Box variant="strong">{row.shortfall.toLocaleString(locale)}</Box>},
      ]}/>
    </Container>
  </article>;
}

export function ConnectDecisions({request, region, onSaving}) {
  const {t} = useLocale();
  const client = useMemo(() => connectDecisionsClient(request, region), [request, region]);
  const [selection, setSelection] = useState({});
  const [result, setResult] = useState(null);
  const [page, setPage] = useState(1);
  const [saving, setPending] = useState(null);
  const pending = saving?.client === client ? saving : null;
  const write = useRef(null);
  useEffect(() => {
    const controller = new AbortController();
    const {signal} = controller;
    shortageBoard(client, selection.id, signal).then(board => {
      if (!signal.aborted) setResult({client, selection, board});
    }, error => {
      if (!signal.aborted) setResult({client, selection, board:{error}});
    });
    return () => controller.abort();
  }, [client, selection]);
  useEffect(() => () => {
    if (write.current) {
      write.current.abort();
      write.current = null;
      onSaving(false);
    }
  }, [client, onSaving]);

  const board = result?.client === client && result.selection === selection ? result.board : null;
  const selected = board?.selected;
  async function update(row, action) {
    if (write.current) return;
    const controller = new AbortController();
    write.current = controller;
    setPending({client, row, action});
    onSaving(true);
    let failure;
    try {
      await board.api.update(row, action, controller.signal);
    } catch (error) {
      failure = error;
    } finally {
      if (!controller.signal.aborted) {
        write.current = null;
        setPending(null);
        onSaving(false);
        // Both accepted and stale writes require a fresh view of the data lake.
        setSelection({id:selected.instanceId, failure, focus:failure ? undefined : row.sku});
      }
    }
  }

  const pages = Math.ceil((board?.insights?.length ?? 0) / 5);
  const current = Math.min(page, pages);
  return <ContentLayout header={<Header variant="h1"
    description={t('Track stock below target in the local stock_risks dataset. Recording an action creates no orders or transfers.',
      'ローカルの stock_risks データセットで目標を下回った在庫を確認できます。操作を記録しても発注や在庫移動は行いません。')}
    actions={<SpaceBetween direction="horizontal" size="s" alignItems="center">
      <Link href="/_simulator/docs/connect-decisions.html">{t('Local API reference','ローカル API リファレンス')}</Link>
      <Button iconName="refresh" ariaLabel={t('Refresh','更新')} loading={!board} disabled={!!pending}
        onClick={() => setSelection({id:selected?.instanceId ?? selection.id})}/>
    </SpaceBetween>}>
    {t('Shortage insights','在庫不足のインサイト')}
  </Header>}>
    <SpaceBetween size="m">
      {selection.failure && <Problem error={selection.failure} writing/>}
      {!board && <StatusIndicator type="loading">{t('Loading insights','インサイトを読み込み中')}</StatusIndicator>}
      {selected && <Summary board={board} disabled={!!pending} select={id => { setPage(1); setSelection({id}); }}/>}
      {board && (board.error && board.error.status !== 409 ? <Problem error={board.error}/>
        : !board.insights?.length ? <Setup selected={selected} invalid={!!board.error}/>
        : <SpaceBetween size="m">
          <Box>{t('Choose Accept to start work, then Action taken after you respond. The shortage is resolved when stock reaches the target.',
            '「引き受ける」で対応を開始します。対応後は「対応済み」を選びます。在庫が目標に達すると「解消待ち」から「完了」に変わります。')}</Box>
          {pages > 1 && <Pagination currentPageIndex={current} pagesCount={pages} disabled={!!pending}
            ariaLabels={{paginationLabel:t('Shortage insights','在庫不足のインサイト')}} onChange={({detail}) => setPage(detail.currentPageIndex)}/>}
          {board.insights.slice((current - 1) * 5, current * 5).map(row =>
            <Insight key={row.sku} row={row} pending={pending} update={update}
              focus={selection.focus === row.sku && selection.id === selected.instanceId}/>)}
        </SpaceBetween>)}
    </SpaceBetween>
  </ContentLayout>;
}
