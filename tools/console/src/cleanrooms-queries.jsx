import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {SelectionLoads, fetchAll, fetchPage, nextPage, outcome, queryBody, send} from './cleanrooms-queries.mjs';

// Memberships, their configured table associations and protected queries.
// Each section keeps its own error; a new selection aborts the load of the
// previous one and clears its detail.
export default function CleanRoomsQueries({region, request, onPending}) {
  const {t} = useLocale();
  const [memberships, setMemberships] = useState([]);
  const [tokens, setTokens] = useState(['']);
  const [page, setPage] = useState(0);
  const [next, setNext] = useState('');
  const [listError, setListError] = useState('');
  const [chosen, setChosen] = useState(null);
  const [associations, setAssociations] = useState([]);
  const [queries, setQueries] = useState([]);
  const [detailError, setDetailError] = useState('');
  const [sql, setSql] = useState('');
  const [runResult, setRunResult] = useState(null);
  const [busy, setBusy] = useState(false);
  const loads = useRef(new SelectionLoads());
  const chosenRef = useRef(null);
  chosenRef.current = chosen;
  const pending = (value) => {setBusy(value); onPending(value);};
  async function loadMemberships(index, tokenList) {
    pending(true); setListError('');
    try {
      const result = await fetchPage(request, region, '/memberships', 'membershipSummaries', tokenList[index], {});
      setMemberships(result.items); setPage(index); setNext(result.next); setTokens(nextPage(tokenList, index, result.next));
    } catch (error) {
      setListError(error.message);
    } finally {
      pending(false);
    }
  }
  async function loadDetail(id) {
    const ticket = loads.current.begin(id);
    setAssociations([]); setQueries([]); setDetailError('');
    try {
      const base = '/memberships/' + id;
      const found = await fetchAll(request, region, base + '/configuredTableAssociations', 'configuredTableAssociationSummaries', ticket.controller.signal);
      const ran = await fetchAll(request, region, base + '/protectedQueries', 'protectedQueries', ticket.controller.signal);
      if (!loads.current.current(ticket)) return;
      setAssociations(found); setQueries(ran);
    } catch (error) {
      if (loads.current.current(ticket)) setDetailError(error.message);
    }
  }
  useEffect(() => {loadMemberships(0, ['']); return () => loads.current.clear();}, []);
  async function run() {
    const id = chosen;
    pending(true); setRunResult(null);
    try {
      const body = await send(request, region, '/memberships/' + id + '/protectedQueries', 'POST', queryBody(sql));
      setRunResult({type: body.protectedQuery?.status === 'SUCCESS' ? 'success' : 'warning', id, message: body.protectedQuery?.status + ' ' + outcome(body.protectedQuery)});
      if (id === chosenRef.current) await loadDetail(id);
    } catch (error) {
      setRunResult({type: 'error', id, message: error.message});
    } finally {
      pending(false);
    }
  }
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t('Protected queries run inside the request over local Glue and S3 data; only aggregation rules are enforced.', '保護クエリはリクエスト内でローカルの Glue と S3 のデータに対して実行されます。集計ルールのみを適用します。')}>{t('Clean Rooms memberships', 'Clean Rooms メンバーシップ')}</Header>}>
      <SpaceBetween size="m">
        {listError && <Alert type="error">{listError}</Alert>}
        <SelectableTable label={t('Memberships', 'メンバーシップ')} rowName={m => m.collaborationName + ' ' + m.id}
          items={memberships} trackBy="id" selectedItems={memberships.filter(m => m.id === chosen)}
          onSelectionChange={({detail}) => {
            const id = detail.selectedItems[0]?.id || null;
            setChosen(id); setRunResult(null);
            if (id) loadDetail(id); else {loads.current.clear(); setAssociations([]); setQueries([]); setDetailError('');}
          }}
          empty={<Box textAlign="center">{t('No memberships', 'メンバーシップがありません')}</Box>}
          header={<Header counter={'(' + memberships.length + (next ? '+' : '') + ')'}>{t('Memberships', 'メンバーシップ')}</Header>}
          columnDefinitions={[
            {id: 'collaboration', header: t('Collaboration', 'コラボレーション'), minWidth: 160, cell: m => m.collaborationName},
            {id: 'id', header: t('Membership ID', 'メンバーシップ ID'), minWidth: 280, cell: m => m.id},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: m => m.status},
            {id: 'abilities', header: t('Abilities', '権限'), minWidth: 200, cell: m => (m.memberAbilities || []).join(', ')}]}/>
        <SpaceBetween direction="horizontal" size="xs">
          <Button disabled={busy || page === 0} onClick={() => loadMemberships(page - 1, tokens)}>{t('Previous page', '前のページ')}</Button>
          <Button disabled={busy || !next} onClick={() => loadMemberships(page + 1, tokens)}>{t('Next page', '次のページ')}</Button>
          <Button disabled={busy} onClick={() => loadMemberships(page, tokens)}>{t('Refresh', '更新')}</Button>
        </SpaceBetween>
      </SpaceBetween>
    </Container>
    {chosen && <Container header={<Header variant="h2">{t('Membership ', 'メンバーシップ ') + chosen}</Header>}>
      <SpaceBetween size="m">
        {detailError && <Alert type="error">{detailError}</Alert>}
        <Table items={associations} trackBy="id" header={<Header counter={'(' + associations.length + ')'}>{t('Configured table associations', '設定済みテーブルの関連付け')}</Header>}
          empty={<Box textAlign="center">{t('No associations', '関連付けがありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Table name in SQL', 'SQL でのテーブル名'), minWidth: 160, cell: a => a.name},
            {id: 'table', header: t('Configured table ID', '設定済みテーブル ID'), minWidth: 280, cell: a => a.configuredTableId}]}/>
        <FormField label={t('SQL query', 'SQL クエリ')} constraintText={t('SELECT with COUNT, SUM or AVG FROM one association name, optional WHERE and GROUP BY.', 'COUNT、SUM、AVG を使う SELECT。FROM には関連付け名を 1 つ、WHERE と GROUP BY は任意です。')}>
          <Textarea value={sql} disabled={busy} onChange={({detail}) => setSql(detail.value)}/>
        </FormField>
        <Button variant="primary" disabled={busy || !sql.trim()} onClick={run}>{t('Run protected query', '保護クエリを実行')}</Button>
        {runResult && runResult.id === chosen && <Alert type={runResult.type}>{runResult.message}</Alert>}
        <Table items={queries} trackBy="id" header={<Header counter={'(' + queries.length + ')'}>{t('Protected queries', '保護クエリ')}</Header>}
          empty={<Box textAlign="center">{t('No protected queries', '保護クエリがありません')}</Box>}
          columnDefinitions={[
            {id: 'id', header: t('Query ID', 'クエリ ID'), minWidth: 280, cell: q => q.id},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: q => q.status},
            {id: 'outcome', header: t('Result or error', '結果またはエラー'), minWidth: 260, cell: q => outcome(q)}]}/>
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
