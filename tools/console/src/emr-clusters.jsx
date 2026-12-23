import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {cancelRows, clusterRow, currentToken, emrCall, emrStates, firstPager, listPage, nextPager, previousPager, stepPayload, stepRow} from './emr-clusters.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;

// Clusters and S3DistCp steps of Amazon EMR. No instance exists: a step copies
// S3 objects and nothing runs on a cluster.
export default function EmrClusters({region, request, onPending}) {
  const {t} = useLocale();
  const [state, setState] = useState('');
  const [pager, setPager] = useState(firstPager());
  const [clusters, setClusters] = useState([]);
  const [next, setNext] = useState(undefined);
  const [selected, setSelected] = useState(null);
  const [steps, setSteps] = useState([]);
  const [stepPager, setStepPager] = useState(firstPager());
  const [stepNext, setStepNext] = useState(undefined);
  const [detail, setDetail] = useState(null);
  const [name, setName] = useState('copy'), [src, setSrc] = useState('s3://'), [dest, setDest] = useState('s3://');
  const [cancelled, setCancelled] = useState([]);
  const [error, setError] = useState(''), [notice, setNotice] = useState(''), [loading, setLoading] = useState(true), [busy, setBusy] = useState(false);
  const [revision, setRevision] = useState(0);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError('');
    const input = {...(state ? {ClusterStates: [state]} : {}), ...(currentToken(pager) ? {Marker: currentToken(pager)} : {})};
    emrCall(request, region, 'ListClusters', input, controller.signal).then(output => {
      if (controller.signal.aborted) return;
      const page = listPage(output, 'Clusters');
      setClusters(page.items.map(clusterRow)); setNext(page.marker);
    }).catch(cause => { if (!controller.signal.aborted) setError(cause.message); })
      .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [request, region, state, pager, revision]);

  useEffect(() => {
    if (!selected) { setSteps([]); setDetail(null); setStepNext(undefined); return undefined; }
    const controller = new AbortController();
    const marker = currentToken(stepPager);
    Promise.all([emrCall(request, region, 'DescribeCluster', {ClusterId: selected.id}, controller.signal),
      emrCall(request, region, 'ListSteps', {ClusterId: selected.id, ...(marker ? {Marker: marker} : {})}, controller.signal)]).then(([described, listed]) => {
      if (controller.signal.aborted) return;
      const page = listPage(listed, 'Steps');
      setDetail(clusterRow(described.Cluster ?? {})); setSteps(page.items.map(stepRow)); setStepNext(page.marker);
    }).catch(cause => { if (!controller.signal.aborted) setError(cause.message); });
    return () => controller.abort();
  }, [request, region, selected?.id, stepPager, revision]);

  async function act(run) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true); setError(''); setNotice('');
    try { await run(controller.signal); if (!controller.signal.aborted) setRevision(value => value + 1); }
    catch (cause) { if (!controller.signal.aborted) setError(cause.message); }
    finally { if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); } }
  }
  const terminate = () => act(async signal => {
    await emrCall(request, region, 'TerminateJobFlows', {JobFlowIds: [selected.id]}, signal);
    setNotice(t('Termination requested.', '終了を要求しました。'));
  });
  const addStep = () => act(async signal => {
    const built = stepPayload(selected.id, name, src, dest);
    if (built.error) throw Error({name: t('Enter a step name.', 'ステップ名を入力してください。'), src: t('The source must be s3://BUCKET/PREFIX/.', '入力元は s3://BUCKET/PREFIX/ の形式にしてください。'),
      dest: t('The destination must be s3://BUCKET/PREFIX/.', '出力先は s3://BUCKET/PREFIX/ の形式にしてください。'), overlap: t('The source and destination prefixes must not overlap.', '入力元と出力先のプレフィックスは重複できません。')}[built.error]);
    const output = await emrCall(request, region, 'AddJobFlowSteps', built.input, signal);
    setNotice(t('Step added: ', 'ステップを追加しました: ') + (output.StepIds ?? []).join(', '));
  });
  const cancel = step => act(async signal => {
    const rows = cancelRows(await emrCall(request, region, 'CancelSteps', {ClusterId: selected.id, StepIds: [step.id]}, signal));
    setCancelled(rows);
  });

  return <Container header={<Header variant="h2" description={t('Nothing runs on instances: no instance exists and a step only copies S3 objects (S3DistCp) with the permissions of the instance profile role.',
    'インスタンス上では何も実行されません。インスタンスは存在せず、ステップは S3 オブジェクトのコピー（S3DistCp）だけをインスタンスプロファイルのロールの権限で行います。')}
    actions={<Button iconName="refresh" ariaLabel={t('Refresh', '更新')} disabled={loading || busy} onClick={() => setRevision(value => value + 1)}/>}>
    {t('EMR clusters', 'EMR クラスター')}</Header>}>
    <SpaceBetween size="m">
      {error && <Alert type="error">{error}</Alert>}
      {notice && <Alert type="success">{notice}</Alert>}
      <FormField label={t('State', '状態')}><Select selectedOption={{value: state, label: state || t('All states', 'すべての状態')}} disabled={busy}
        options={[{value: '', label: t('All states', 'すべての状態')}, ...emrStates.map(value => ({value, label: value}))]}
        onChange={({detail: change}) => { setState(change.selectedOption.value); setPager(firstPager()); setSelected(null); }}/></FormField>
      <SelectableTable label={t('Clusters', 'クラスター')} rowName={item => item.name + ' ' + item.id}
        loading={loading} loadingText={t('Loading', '読み込み中')} items={clusters} trackBy="id"
        selectedItems={selected ? clusters.filter(item => item.id === selected.id) : []}
        onSelectionChange={({detail: change}) => { setSelected(change.selectedItems[0] ?? null); setStepPager(firstPager()); setCancelled([]); }}
        empty={t('No clusters', 'クラスターはありません')}
        header={<Header counter={'(' + clusters.length + (next ? '+' : '') + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button disabled={pager.index === 0 || loading} onClick={() => { setPager(previousPager(pager)); setSelected(null); }}>{t('Previous', '前へ')}</Button>
          <Button disabled={!next || loading} onClick={() => { setPager(nextPager(pager, next)); setSelected(null); }}>{t('Next', '次へ')}</Button></SpaceBetween>}>{t('Clusters', 'クラスター')}</Header>}
        columnDefinitions={[
          {id: 'id', header: t('Cluster ID', 'クラスター ID'), minWidth: 170, cell: item => exact(item.id)},
          {id: 'name', header: t('Name', '名前'), minWidth: 120, cell: item => item.name},
          {id: 'state', header: t('State', '状態'), minWidth: 130, cell: item => item.state},
          {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: item => item.created}]}/>
      {selected && <SpaceBetween size="s">
        <Header variant="h3" actions={<Button disabled={busy || !detail || ['TERMINATING', 'TERMINATED', 'TERMINATED_WITH_ERRORS'].includes(detail.state)} onClick={terminate}>{t('Terminate cluster', 'クラスターを終了')}</Button>}
          description={detail ? detail.state + (detail.reason ? ' - ' + detail.reason : '') : ''}>{exact(selected.id)}</Header>
        <Table items={steps} trackBy="id" empty={t('No steps', 'ステップはありません')}
          header={<Header counter={'(' + steps.length + (stepNext ? '+' : '') + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
            <Button disabled={stepPager.index === 0} onClick={() => setStepPager(previousPager(stepPager))}>{t('Previous', '前へ')}</Button>
            <Button disabled={!stepNext} onClick={() => setStepPager(nextPager(stepPager, stepNext))}>{t('Next', '次へ')}</Button></SpaceBetween>}>{t('Steps', 'ステップ')}</Header>}
          columnDefinitions={[
            {id: 'id', header: t('Step ID', 'ステップ ID'), minWidth: 170, cell: item => exact(item.id)},
            {id: 'name', header: t('Name', '名前'), minWidth: 100, cell: item => item.name},
            {id: 'state', header: t('State', '状態'), minWidth: 140, cell: item => item.state},
            {id: 'src', header: t('Source', '入力元'), minWidth: 200, cell: item => exact(item.src)},
            {id: 'dest', header: t('Destination', '出力先'), minWidth: 200, cell: item => exact(item.dest)},
            {id: 'failure', header: t('Detail', '詳細'), minWidth: 200, cell: item => item.failure},
            {id: 'act', header: '', minWidth: 120, cell: item => item.state === 'PENDING' && <Button disabled={busy} onClick={() => cancel(item)}>{t('Cancel step', 'ステップを取消')}</Button>}]}/>
        {cancelled.map(row => <Alert key={row.id} type={row.status === 'SUBMITTED' ? 'success' : 'warning'}>{row.id + ': ' + row.status + (row.reason ? ' - ' + row.reason : '')}</Alert>)}
        <Header variant="h3">{t('Add an S3DistCp step', 'S3DistCp ステップを追加')}</Header>
        <FormField label={t('Step name', 'ステップ名')}><Input value={name} onChange={({detail: change}) => setName(change.value)}/></FormField>
        <FormField label={t('Source prefix', '入力元プレフィックス')}><Input value={src} onChange={({detail: change}) => setSrc(change.value)}/></FormField>
        <FormField label={t('Destination prefix', '出力先プレフィックス')}><Input value={dest} onChange={({detail: change}) => setDest(change.value)}/></FormField>
        <Button variant="primary" disabled={busy} onClick={addStep}>{t('Add step', 'ステップを追加')}</Button>
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
