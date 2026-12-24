import React, {useEffect, useLayoutEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import Pagination from '@cloudscape-design/components/pagination';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {buildKind, buildLog, elapsed, phaseReason, recentBuilds} from './build-activity.mjs';

const pageSize = 10;
const pause = 5000;

// useReading reads now, and again after a pause as long as "again" holds. A
// failure keeps what was read before. Another key starts anew.
function useReading(key, again, read) {
  const [state, setState] = useState({key, value: undefined, error: null});
  useEffect(() => {
    const own = new AbortController();
    let timer;
    const look = async () => {
      let next;
      try { const value = await read(own.signal); next = () => ({key, value, error: null}); }
      catch (failure) { next = old => ({key, value: old.key === key ? old.value : undefined, error: failure}); }
      if (own.signal.aborted) return;
      setState(next);
      if (again) timer = setTimeout(look, pause);
    };
    look();
    return () => { own.abort(); clearTimeout(timer); };
  }, [key, again]);
  return state.key === key ? state : {value: undefined, error: null};
}

// BuildActivity shows how far each build of the simulator is. Nothing in it
// changes a build.
export default function BuildActivity({region, request, logsInEmulator}) {
  const {locale, t} = useLocale();
  const {value: builds, error} = useReading(region, true, signal => recentBuilds(request, region, signal));
  const [chosen, setChosen] = useState(''), [page, setPage] = useState(1);
  const items = builds ?? [], pages = Math.max(1, Math.ceil(items.length / pageSize)), shown = Math.min(page, pages);
  // Without a choice, it follows the newest build.
  const build = items.find(item => item.id === chosen) ?? items[0];
  const time = seconds => typeof seconds === 'number' ? new Date(seconds * 1000).toLocaleString(locale === 'ja' ? 'ja-JP' : 'en-US') : '—';
  const title = t('Builds in the simulator', 'シミュレーターが実行するビルド');
  return <Container header={<Header variant="h2" counter={builds ? '(' + items.length + ')' : undefined}
    description={t('The simulator runs the builds of the projects below. This page follows them.', '下のプロジェクトのビルドは、シミュレーターが実行します。この画面は自動で更新されます。')}>{title}</Header>}>
    <SpaceBetween size="l">
      {error && <Alert type="error" header={t('Builds could not be read', 'ビルドを読み込めませんでした')}>{error.message}</Alert>}
      <SelectableTable label={title} rowName={item => item.id} variant="embedded" wrapLines trackBy="id" loading={!builds && !error} loadingText={t('Loading builds', 'ビルドを読み込み中')}
        items={items.slice((shown - 1) * pageSize, shown * pageSize)} selectedItems={build ? [build] : []} onSelectionChange={({detail}) => setChosen(detail.selectedItems[0]?.id ?? '')}
        empty={<Box textAlign="center" color="inherit">{t('No build has started yet.', 'ビルドはまだ始まっていません。')}</Box>}
        pagination={pages > 1 && <Pagination currentPageIndex={shown} pagesCount={pages} onChange={({detail}) => setPage(detail.currentPageIndex)}
          ariaLabels={{paginationLabel: title, nextPageLabel: t('Next page of builds', 'ビルドの次のページ'), previousPageLabel: t('Previous page of builds', 'ビルドの前のページ'), pageLabel: n => t('Page ' + n + ' of builds', 'ビルドの ' + n + ' ページ')}}/>}
        columnDefinitions={[
          {id: 'project', header: t('Project', 'プロジェクト'), minWidth: 240, isRowHeader: true, cell: item => item.projectName + ' #' + item.buildNumber},
          {id: 'status', header: t('Status', '状態'), minWidth: 180, cell: item => <StatusIndicator type={buildKind(item)}>{item.buildStatus}</StatusIndicator>},
          {id: 'phase', header: t('Current phase', '現在のフェーズ'), minWidth: 150, cell: item => item.currentPhase},
          {id: 'start', header: t('Started', '開始'), minWidth: 180, cell: item => time(item.startTime)},
          {id: 'time', header: t('Elapsed', '経過時間'), minWidth: 100, cell: item => elapsed(item, Date.now())}]}/>
      {build && <Table variant="embedded" wrapLines items={build.phases ?? []} ariaLabels={{tableLabel: t('Phases', 'フェーズ')}}
        header={<Header variant="h3" description={build.id}>{t('Phases', 'フェーズ')}</Header>}
        columnDefinitions={[
          {id: 'phase', header: t('Phase', 'フェーズ'), minWidth: 170, isRowHeader: true, cell: phase => phase.phaseType},
          {id: 'status', header: t('Status', '状態'), minWidth: 150, cell: phase => phase.phaseType === 'COMPLETED' ? '—' : phase.phaseStatus ?? 'IN_PROGRESS'},
          {id: 'time', header: t('Elapsed', '経過時間'), minWidth: 100, cell: phase => phase.phaseType === 'COMPLETED' ? '—' : elapsed(phase, Date.now())},
          {id: 'reason', header: t('Message', 'メッセージ'), minWidth: 260, cell: phase => phaseReason(phase) || '—'}]}/>}
      {build && <BuildLog build={build} region={region} request={request} inEmulator={logsInEmulator} t={t}/>}
    </SpaceBetween>
  </Container>;
}

function BuildLog({build, region, request, inEmulator, t}) {
  const {value: log, error} = useReading(build.id, !build.buildComplete, signal => buildLog(request, region, build.logs, inEmulator, signal));
  const box = useRef(null), atEnd = useRef(true);
  useLayoutEffect(() => { atEnd.current = true; }, [build.id]);
  // It follows the end of the log unless somebody scrolled back.
  useLayoutEffect(() => { if (box.current && atEnd.current) box.current.scrollTop = box.current.scrollHeight; }, [log, build.id]);
  const follow = ({currentTarget: it}) => { atEnd.current = it.scrollHeight - it.scrollTop - it.clientHeight < 24; };
  const title = t('Build log', 'ビルドのログ');
  return <SpaceBetween size="s">
    <Header variant="h3" description={log?.truncated ? t('Only the last ' + log.lines.length + ' lines are shown.', '最後の ' + log.lines.length + ' 行を表示しています。') : undefined}>{title}</Header>
    {error && <Alert type="error" header={t('The log could not be read', 'ログを読み込めませんでした')}>{error.message}</Alert>}
    {log?.lines.length ? <pre ref={box} onScroll={follow} role="region" tabIndex={0} aria-label={title}
      style={{margin: 0, padding: 12, maxHeight: 420, overflow: 'auto', whiteSpace: 'pre-wrap', overflowWrap: 'anywhere', border: '1px solid #8c8c94', borderRadius: 8}}>{log.lines.map(line => line.replace(/\n$/, '')).join('\n')}</pre>
      : !error && <Box color="text-body-secondary">{log === undefined ? t('Loading the log', 'ログを読み込み中') : t('This build has no log yet.', 'このビルドのログは、まだありません。')}</Box>}
  </SpaceBetween>;
}
