import React, {useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import Pagination from '@cloudscape-design/components/pagination';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import Tabs from '@cloudscape-design/components/tabs';
import TextFilter from '@cloudscape-design/components/text-filter';
import {useLocale} from './i18n.jsx';
import {InvalidList, statusKind} from './emulator-resources.mjs';
import {eventTime, matchingRows, readStack, stackChanges} from './stack-details.mjs';
import {useReading} from './use-reading.mjs';

const pageSize = 50;
const identifier = value => <span className="resource-identifier">{value || '—'}</span>;
const status = value => <StatusIndicator type={statusKind(value)}>{value}</StatusIndicator>;

// StackDetails follows one stack of the AWS Emulator while it changes. The
// list that opened it keeps the status of the stack up to date.
export default function StackDetails({stack, region, request, onClose}) {
  const {locale, t} = useLocale();
  const [tab, setTab] = useState('stack-events');
  const live = stackChanges(stack.status ?? '');
  const tag = locale === 'ja' ? 'ja-JP' : 'en-US';
  const column = (id, title, minWidth, cell) => ({id, header: t(...title), minWidth, cell});
  const time = title => column('time', title, 210, item => eventTime(item.time, tag));
  const logical = {...column('logical', ['Logical ID', '論理 ID'], 260, item => identifier(item.logical)), isRowHeader: true};
  const state = column('status', ['Status', '状態'], 240, item => status(item.status));
  const reason = column('reason', ['Status reason', '状態の理由'], 300, item => item.reason || '—');
  const lists = [
    ['stack-events', t('Events', 'イベント'), [time(['Timestamp', 'タイムスタンプ']), logical, state, reason], t('No events yet.', 'イベントはまだありません。')],
    ['stack-resources', t('Resources', 'リソース'), [logical, column('physical', ['Physical ID', '物理 ID'], 260, item => identifier(item.physical)), column('type', ['Type', 'タイプ'], 220, item => item.type), state, reason],
      t('No resources yet.', 'リソースはまだありません。')],
    ['stack-outputs', t('Outputs', '出力'), [{...column('key', ['Key', 'キー'], 200, item => identifier(item.key)), isRowHeader: true}, column('value', ['Value', '値'], 320, item => identifier(item.value)),
      column('description', ['Description', '説明'], 200, item => item.description || '—'), column('export', ['Export name', 'エクスポート名'], 200, item => item.export || '—')], t('No outputs.', '出力はありません。')],
  ];
  const [, title, columns, empty] = lists.find(([id]) => id === tab);
  return <Container header={<Header variant="h1" description={stack.id} actions={<Button iconName="arrow-left" onClick={onClose}>{t('All stacks', 'スタックの一覧')}</Button>}>{stack.name}</Header>}>
    <SpaceBetween size="m">
      <Box>{status(stack.status)}</Box>
      <Tabs activeTabId={tab} ariaLabel={t('Stack details', 'スタックの詳細')} onChange={({detail}) => setTab(detail.activeTabId)} tabs={lists.map(([id, label]) => ({id, label}))}/>
      <StackRows key={tab} list={tab} title={title} columns={columns} empty={empty} live={live} stack={stack.id} region={region} request={request} t={t}/>
    </SpaceBetween>
  </Container>;
}

function StackRows({list, title, columns, empty, live, stack, region, request, t}) {
  // The last look follows the end of the change, and so shows how it ended.
  const {value, error} = useReading(list, live, signal => readStack(request, list, region, stack, signal), answer => answer.partial);
  const [words, setWords] = useState(''), [page, setPage] = useState(1);
  const items = value?.items ?? [], found = matchingRows(items, words);
  const pages = Math.max(1, Math.ceil(found.length / pageSize)), shown = Math.min(page, pages);
  const search = t('Search ' + title.toLowerCase(), title + 'を検索');
  return <SpaceBetween size="s">
    {error && <Alert type="error" header={t('Could not read the AWS Emulator', 'AWS Emulator から読み込めませんでした')}>
      {error instanceof InvalidList ? t('The simulator returned an invalid list.', 'シミュレーターが返した一覧の形式が正しくありません。') : error.message}</Alert>}
    <Table variant="embedded" wrapLines loading={!value && !error} loadingText={t('Loading', '読み込み中')} columnDefinitions={columns} ariaLabels={{tableLabel: title}}
      items={found.slice((shown - 1) * pageSize, shown * pageSize)} empty={<Box textAlign="center" color="inherit">{words ? t('No matches.', '一致する項目はありません。') : empty}</Box>}
      header={<Header variant="h2" counter={value ? '(' + items.length + (value.truncated ? '+' : '') + ')' : undefined}
        description={live ? t('This page follows the change.', '変更が終わるまで、自動で更新されます。') : undefined}>{title}</Header>}
      filter={<TextFilter filteringText={words} filteringPlaceholder={search} filteringAriaLabel={search} countText={t(found.length + (found.length === 1 ? ' match' : ' matches'), found.length + ' 件一致')}
        onChange={({detail}) => { setWords(detail.filteringText); setPage(1); }}/>}
      pagination={pages > 1 && <Pagination currentPageIndex={shown} pagesCount={pages} onChange={({detail}) => setPage(detail.currentPageIndex)}
        ariaLabels={{paginationLabel: title, nextPageLabel: t('Next page of ', '次のページ: ') + title, previousPageLabel: t('Previous page of ', '前のページ: ') + title, pageLabel: n => t('Page ' + n + ' of ', 'ページ ' + n + ': ') + title}}/>}/>
  </SpaceBetween>;
}
