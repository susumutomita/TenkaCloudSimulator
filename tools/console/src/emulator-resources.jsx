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
import {EMULATOR_COLUMNS, compareResources, readEmulatorResources, resourceText, statusKind} from './emulator-resources.mjs';

const pageSize = 20;
const loading = Object.freeze({items: [], truncated: false, busy: true, error: ''});

// aboveNative puts a list above a page of the simulator. The page keeps its
// place with and without a list, so that React keeps its state: the catalog
// would otherwise lose the selection that made the list appear.
export function aboveNative(list, page) {
  return <>{list ? <Box margin={{bottom: 'l'}}>{list}</Box> : null}{page}</>;
}

// EmulatorResources shows what the AWS Emulator keeps for one delegated
// service. It has no control that changes a resource.
export default function EmulatorResources({view, label, region, request, onCatalog}) {
  const {locale, t} = useLocale();
  const [state, setState] = useState(loading), [filter, setFilter] = useState(''), [page, setPage] = useState(1);
  const [sort, setSort] = useState({column: 'name', descending: false});
  const pending = useRef(null);
  const load = useCallback(async () => {
    pending.current?.abort();
    const current = pending.current = new AbortController();
    setState(previous => ({...previous, busy: true, error: ''}));
    try {
      const answer = await readEmulatorResources(request, view.service, region, current.signal);
      if (!current.signal.aborted) setState({...answer, busy: false, error: ''});
    } catch (failure) {
      if (!current.signal.aborted) setState({items: [], truncated: false, busy: false, error: failure.message});
    }
  }, [request, view.service, region]);
  useEffect(() => { load(); return () => pending.current?.abort(); }, [load]);

  const words = filter.trim().toLowerCase();
  const found = state.items.filter(item => view.columns.some(column => String(item[column] ?? '').toLowerCase().includes(words)))
    .sort((a, b) => compareResources(sort.column, a, b) * (sort.descending ? -1 : 1));
  const pages = Math.max(1, Math.ceil(found.length / pageSize)), shown = Math.min(page, pages);
  const title = label + ' · ' + t(...view.title), tag = locale === 'ja' ? 'ja-JP' : 'en-US';
  const columns = view.columns.map(column => ({
    id: column, header: t(...EMULATOR_COLUMNS[column]), sortingField: column, isRowHeader: column === 'name',
    // A narrow screen scrolls the table. It does not break a status in the middle.
    minWidth: column === 'status' ? 240 : 160,
    cell: item => column === 'status' && item.status
      ? <StatusIndicator type={statusKind(item.status)}>{item.status}</StatusIndicator>
      : resourceText(column, item[column], tag),
  }));
  return <Table variant="container" wrapLines loading={state.busy} loadingText={t('Loading resources', 'リソースを読み込み中')}
    trackBy={item => item.id ?? item.arn ?? item.name} columnDefinitions={columns} items={found.slice((shown - 1) * pageSize, shown * pageSize)}
    sortingColumn={{sortingField: sort.column}} sortingDescending={sort.descending}
    onSortingChange={({detail}) => setSort({column: detail.sortingColumn.sortingField, descending: !!detail.isDescending})}
    ariaLabels={{tableLabel: title}}
    header={<SpaceBetween size="s">
      <Header variant="h1" counter={state.busy || state.error ? undefined : '(' + state.items.length + (state.truncated ? '+' : '') + ')'}
        description={(view.partial
          ? t('The AWS Emulator owns these resources. The page below belongs to the simulator and does not show them.',
            'この一覧のリソースは AWS Emulator が担当しています。下の画面はシミュレーターのもので、この一覧のリソースを表示しません。')
          : t('The AWS Emulator owns this service.', 'このサービスは AWS Emulator が担当しています。')) + t(
          ' This list is read-only. Use the AWS CLI or an SDK to change resources.', '一覧は読み取り専用です。リソースの変更には AWS CLI か SDK を使ってください。')}
        actions={<SpaceBetween direction="horizontal" size="xs">
          {onCatalog && <Button onClick={onCatalog}>{t('All catalog services', 'すべてのカタログサービス')}</Button>}
          <Button iconName="refresh" ariaLabel={t('Refresh the list', '一覧を更新')} disabled={state.busy} onClick={load}/>
        </SpaceBetween>}>{title}</Header>
      {state.truncated && <Alert type="info">{t('Only the first ' + state.items.length + ' resources are shown.', '先頭の ' + state.items.length + ' 件だけを表示しています。')}</Alert>}
    </SpaceBetween>}
    filter={<TextFilter filteringText={filter} filteringPlaceholder={t('Find resources', 'リソースを検索')} filteringAriaLabel={t('Find resources', 'リソースを検索')}
      countText={t(found.length + ' matches', found.length + ' 件一致')} onChange={({detail}) => { setFilter(detail.filteringText); setPage(1); }}/>}
    pagination={<Pagination currentPageIndex={shown} pagesCount={pages} onChange={({detail}) => setPage(detail.currentPageIndex)}
      ariaLabels={{nextPageLabel: t('Next page', '次のページ'), previousPageLabel: t('Previous page', '前のページ'), pageLabel: n => t('Page ', 'ページ ') + n}}/>}
    empty={state.error
      ? <Alert type="error" header={t('Could not read the AWS Emulator', 'AWS Emulator から読み込めませんでした')}
        action={<Button onClick={load}>{t('Try again', '再試行')}</Button>}>
        <Box>{t('Check that the AWS Emulator is running, then try again.', 'AWS Emulator が動作していることを確認してから、再試行してください。')}</Box>
        <Box>{state.error}</Box></Alert>
      : <Box textAlign="center" color="inherit" margin={{vertical: 'l'}}>{words
        ? t('No matching resources.', '一致するリソースはありません。')
        : t('The AWS Emulator has no resources of this kind in ' + region + '.', 'AWS Emulator の ' + region + ' に、この種類のリソースはありません。')}</Box>}/>;
}
