import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Header from '@cloudscape-design/components/header';
import Pagination from '@cloudscape-design/components/pagination';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import TextFilter from '@cloudscape-design/components/text-filter';
import {useLocale} from './i18n.jsx';
import {EMULATOR_COLUMNS, InvalidList, compareResources, matchesResource, readEmulatorResources, resourceText, statusKind} from './emulator-resources.mjs';
import StackDetails from './stack-details.jsx';
import {pause} from './use-reading.mjs';

const pageSize = 20;
const loading = Object.freeze({items: [], truncated: false, busy: true, error: null});

// EmulatorResources shows what the AWS Emulator keeps for one delegated
// service. It has no control that changes a resource.
export default function EmulatorResources({view, label, region, request}) {
  const {locale, t} = useLocale();
  const [state, setState] = useState(loading), [filter, setFilter] = useState(''), [page, setPage] = useState(1);
  const [sort, setSort] = useState({column: 'name', descending: false}), [opened, setOpened] = useState(null);
  const pending = useRef(null);
  const load = useCallback(async quiet => {
    pending.current?.abort();
    const current = pending.current = new AbortController();
    if (!quiet) setState(previous => ({...previous, busy: true, error: null}));
    try {
      const answer = await readEmulatorResources(request, view.service, region, current.signal);
      if (current.signal.aborted) return;
      setState({...answer, busy: false, error: null});
      // CloudFormation lists no deleted stack.
      setOpened(old => old && (answer.items.find(item => item.id === old.id) ?? (answer.truncated ? old : {...old, status: 'DELETE_COMPLETE'})));
    } catch (failure) {
      if (current.signal.aborted) return;
      // The change that the list waits for can hold it. The rows stay until the next look.
      setState(previous => quiet && failure.status === 503 ? {...previous} : {items: [], truncated: false, busy: false, error: failure});
    }
  }, [request, view.service, region]);
  useEffect(() => { load(false); return () => pending.current?.abort(); }, [load]);
  useEffect(() => {
    if (state.busy || !view.follow && !state.items.some(item => item.status && statusKind(item.status) === 'in-progress')) return undefined;
    const timer = setTimeout(load, pause, true);
    return () => clearTimeout(timer);
  }, [load, state, view.follow]);

  const words = filter.trim().toLowerCase(), tag = locale === 'ja' ? 'ja-JP' : 'en-US';
  const found = state.items.filter(item => matchesResource(view, item, words, tag))
    .sort((a, b) => compareResources(sort.column, a, b) * (sort.descending ? -1 : 1));
  const pages = Math.max(1, Math.ceil(found.length / pageSize)), shown = Math.min(page, pages);
  const title = label + ' · ' + t(...view.title);
  // The list answers 503 while another request holds the stacks. The Emulator works then.
  const inUse = state.error?.status === 503;
  const extent = {
    all: t(' The list shows every Region.', '一覧にはすべてのリージョンのリソースが表示されます。'),
    global: t(' It is global, so the list is the same in every Region.', 'グローバルサービスのため、どのリージョンでも同じ一覧です。'),
  }[view.extent] ?? '';
  const columns = view.columns.map(column => ({
    id: column, header: t(...EMULATOR_COLUMNS[column]), sortingField: column, isRowHeader: column === 'name',
    // A narrow screen scrolls the table. It does not break a status in the middle.
    minWidth: column === 'status' ? 240 : 160,
    cell: item => column === 'status' && item.status
      ? <StatusIndicator type={statusKind(item.status)}>{item.status}</StatusIndicator>
      : column === 'name' && view.follow ? <Button variant="inline-link" onClick={() => setOpened(item)}>{item.name}</Button>
      : resourceText(column, item[column], tag),
  }));
  if (opened) return <StackDetails key={opened.id} stack={opened} region={region} request={request} onClose={() => setOpened(null)}/>;
  return <Table variant="container" wrapLines loading={state.busy} loadingText={t('Loading resources', 'リソースを読み込み中')}
    trackBy={item => item.id ?? item.arn ?? item.name} columnDefinitions={columns} items={found.slice((shown - 1) * pageSize, shown * pageSize)}
    sortingColumn={{sortingField: sort.column}} sortingDescending={sort.descending}
    onSortingChange={({detail}) => setSort({column: detail.sortingColumn.sortingField, descending: !!detail.isDescending})}
    ariaLabels={{tableLabel: title}}
    header={<SpaceBetween size="s">
      <Header variant={view.label ? 'h2' : 'h1'} counter={state.busy || state.error ? undefined : '(' + state.items.length + (state.truncated ? '+' : '') + ')'}
        description={(view.partial
          ? t('The AWS Emulator owns these resources. The page below belongs to the simulator and does not show them.',
            'この一覧のリソースは AWS Emulator が担当しています。下の画面はシミュレーターのもので、この一覧のリソースを表示しません。')
          : t('The AWS Emulator owns this service.', 'このサービスは AWS Emulator が担当しています。')) + extent + t(
          ' This list is read-only. With the AWS CLI or an SDK, you can change resources only through the operations supported for this service.',
          '一覧は読み取り専用です。AWS CLI や SDK で変更できるのは、このサービスで対応している操作の範囲だけです。')}
        actions={<Button iconName="refresh" ariaLabel={t('Refresh the list', '一覧を更新')} disabled={state.busy} onClick={() => load(false)}/>}>{title}</Header>
      {state.truncated && <Alert type="info">{t('Only the first ' + state.items.length + ' resources are shown. There can be more.', '先頭の ' + state.items.length + ' 件を表示しています。ほかにもある可能性があります。')}</Alert>}
    </SpaceBetween>}
    filter={<TextFilter filteringText={filter} filteringPlaceholder={t('Find resources', 'リソースを検索')} filteringAriaLabel={t('Find resources', 'リソースを検索')}
      countText={state.busy || state.error ? '' : t(found.length + (found.length === 1 ? ' match' : ' matches'), found.length + ' 件一致')} onChange={({detail}) => { setFilter(detail.filteringText); setPage(1); }}/>}
    pagination={<Pagination currentPageIndex={shown} pagesCount={pages} onChange={({detail}) => setPage(detail.currentPageIndex)}
      ariaLabels={{paginationLabel: title, nextPageLabel: t('Next page of ', '次のページ: ') + title, previousPageLabel: t('Previous page of ', '前のページ: ') + title,
        pageLabel: n => t('Page ' + n + ' of ', 'ページ ' + n + ': ') + title}}/>}
    empty={state.error
      ? <Alert type="error" header={inUse ? t('Another request is using these resources.', 'ほかの要求がこれらの資源を使っています。') : t('Could not read the AWS Emulator', 'AWS Emulator から読み込めませんでした')}
        action={<Button onClick={() => load(false)}>{t('Try again', '再試行')}</Button>}>
        {inUse ? <Box>{t('Try again later.', 'しばらくしてから、もう一度お試しください。')}</Box> : <>
          <Box>{t('Check that the AWS Emulator is running, then try again.', 'AWS Emulator が動作していることを確認してから、再試行してください。')}</Box>
          <Box>{state.error instanceof InvalidList ? t('The simulator returned an invalid list.', 'シミュレーターが返した一覧の形式が正しくありません。') : state.error.message}</Box></>}</Alert>
      : <Box textAlign="center" color="inherit" margin={{vertical: 'l'}}>{words
        ? t('No matching resources.', '一致するリソースはありません。')
        : view.extent ? t('The AWS Emulator has no resources of this kind.', 'AWS Emulator に、この種類のリソースはありません。')
          : t('The AWS Emulator has no resources of this kind in ' + region + '.', 'AWS Emulator の ' + region + ' に、この種類のリソースはありません。')}</Box>}/>;
}
