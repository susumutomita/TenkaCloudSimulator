import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Modal from '@cloudscape-design/components/modal';
import Multiselect from '@cloudscape-design/components/multiselect';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {awsSources, collectPages, detailLoader, errorText, firstPage, hasNext, operationRequest, pageLoaded, parseBody,
  sourceRows, sourceStatuses, sourcesLabel, subscriberProblem, subscriberSources} from './security-lake.mjs';

const PAGE = 25;

// Amazon Security Lake of one Region: the data lake, its log sources and subscribers.
// Each section keeps its own error; a write never hides a section's failure.
export default function SecurityLakePanel({region, request, onPending}) {
  const {t} = useLocale();
  const [lake, setLake] = useState(undefined);
  const [lakeError, setLakeError] = useState(null);
  const [sources, setSources] = useState([]);
  const [sourceError, setSourceError] = useState(null);
  const [statuses, setStatuses] = useState({});
  const [sourcesTruncated, setSourcesTruncated] = useState(false);
  const [pickedSource, setPickedSource] = useState([]);
  const [subs, setSubs] = useState([]);
  const [page, setPage] = useState(firstPage());
  const [subError, setSubError] = useState(null);
  const [picked, setPicked] = useState([]);
  const [view, setView] = useState({id: '', detail: null, error: null, loading: false});
  const [role, setRole] = useState('');
  const [awsName, setAwsName] = useState(null);
  const [awsVersion, setAwsVersion] = useState(null);
  const [form, setForm] = useState({name: '', principal: '', externalId: '', keys: []});
  const [busy, setBusy] = useState(false);
  const [feedback, setFeedback] = useState(null);
  const [confirm, setConfirm] = useState(null);
  const active = useRef(null);
  const alive = useRef(true);
  const hasLake = useRef(false);
  const call = useCallback(async (operation, input, signal) => {
    const {path, options} = operationRequest(operation, region, input);
    const response = await request(path, {...options, signal});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body));
    return body;
  }, [request, region]);
  const loader = useRef(null);
  if (!loader.current) loader.current = detailLoader((id, signal) => call('GetSubscriber', {subscriberId: id}, signal).then(out => out.subscriber),
    state => {if (alive.current) setView(state);});
  useEffect(() => () => {
    alive.current = false; loader.current.abort();
    if (active.current) {active.current.abort(); active.current = null; onPending(false);}
  }, []);

  async function loadLake(signal) {
    setLakeError(null);
    try {
      const out = await call('ListDataLakes', {}, signal);
      if (signal.aborted) return;
      const found = (out.dataLakes || []).find(l => l.region === region) || null;
      hasLake.current = Boolean(found); setLake(found);
    } catch (error) {if (!signal.aborted) setLakeError(error.message);}
  }
  async function loadSources(signal) {
    setSourceError(null);
    try {
      const {pages, truncated} = await collectPages(token => call('ListLogSources', {regions: [region], ...(token ? {nextToken: token} : {})}, signal));
      if (!signal.aborted) {setSources(sourceRows(pages, region)); setSourcesTruncated(truncated); setPickedSource([]);}
    } catch (error) {if (!signal.aborted) setSourceError(error.message);}
    if (signal.aborted) return;
    if (!hasLake.current) {setStatuses({}); return;} // Without a data lake there is no status.
    try {
      const {pages} = await collectPages(token => call('GetDataLakeSources', token ? {nextToken: token} : {}, signal));
      if (!signal.aborted) setStatuses(sourceStatuses(pages));
    } catch {if (!signal.aborted) setStatuses({});}
  }
  async function loadSubs(index, state, signal) {
    setSubError(null);
    try {
      const out = await call('ListSubscribers', {maxResults: PAGE, nextToken: state.tokens[index]}, signal);
      if (!signal.aborted) {setSubs(out.subscribers || []); setPage(pageLoaded(state, index, out.nextToken)); setPicked([]); loader.current.select('');}
    } catch (error) {if (!signal.aborted) setSubError(error.message);}
  }
  useEffect(() => {
    const controller = new AbortController();
    loadLake(controller.signal).then(() => loadSources(controller.signal)); loadSubs(0, firstPage(), controller.signal);
    return () => controller.abort();
  }, [region]);

  async function run(work, done) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null); setConfirm(null);
    try {
      await work(controller.signal);
      if (!controller.signal.aborted) setFeedback({type: 'success', message: done});
    } catch (error) {
      if (!controller.signal.aborted) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}
    }
  }
  const enable = () => run(async signal => {
    await call('CreateDataLake', {configurations: [{region}], metaStoreManagerRoleArn: role}, signal);
    setRole(''); await loadLake(signal); await loadSources(signal);
  }, t('Security Lake is enabled in this Region.', 'このリージョンで Security Lake を有効にしました。'));
  const disable = () => run(async signal => {
    await call('DeleteDataLake', {regions: [region]}, signal);
    await loadLake(signal); await loadSources(signal);
  }, t('The data lake is deleted; log sources and subscribers are kept.', 'データレイクを削除しました。ログソースとサブスクライバーは残ります。'));
  const addSource = () => run(async signal => {
    const source = {sourceName: awsName.value, regions: [region]};
    if (awsVersion?.value) source.sourceVersion = awsVersion.value;
    await call('CreateAwsLogSource', {sources: [source]}, signal);
    setAwsName(null); setAwsVersion(null); await loadSources(signal);
  }, t('Log source added.', 'ログソースを追加しました。'));
  const removeSource = row => run(async signal => {
    if (row.kind === 'aws') await call('DeleteAwsLogSource', {sources: [{sourceName: row.name, regions: [region]}]}, signal);
    else await call('DeleteCustomLogSource', {sourceName: row.name}, signal);
    await loadSources(signal);
  }, t('Log source removed.', 'ログソースを削除しました。'));
  const createSubscriber = () => run(async signal => {
    await call('CreateSubscriber', {subscriberName: form.name, subscriberIdentity: {principal: form.principal, externalId: form.externalId},
      ...(/^\d{12}$/.test(form.principal) ? {accessTypes: ['S3']} : {}), sources: subscriberSources(sources, form.keys)}, signal);
    setForm({name: '', principal: '', externalId: '', keys: []}); await loadSubs(0, firstPage(), signal);
  }, t('Subscriber created.', 'サブスクライバーを作成しました。'));
  const removeSubscriber = id => run(async signal => {
    await call('DeleteSubscriber', {subscriberId: id}, signal);
    await loadSubs(0, firstPage(), signal);
  }, t('Subscriber deleted.', 'サブスクライバーを削除しました。'));
  const turn = index => run(signal => loadSubs(index, page, signal), t('Page loaded.', 'ページを読み込みました。'));
  const select = items => {setPicked(items); loader.current.select(items[0]?.subscriberId || '');};

  const problem = subscriberProblem(form.name, form.principal, form.externalId, form.keys);
  const shown = view.detail && view.id === loader.current.current() && view.detail.subscriberId === view.id ? view.detail : null;
  const versions = awsName ? awsSources[awsName.value] : [];
  return <SpaceBetween size="l">
    <Alert type="info">{t('Security Lake here collects one source, CLOUD_TRAIL_MGMT version 2.0, from the simulator\'s own CloudTrail events. It writes OCSF records as JSON lines to the data lake\'s S3 bucket. A subscriber reads its sources with its IAM role; there is no query access.',
      'ここでの Security Lake が収集するソースは、シミュレーターの CloudTrail イベントを使う CLOUD_TRAIL_MGMT のバージョン 2.0 だけです。OCSF のレコードを JSON Lines でデータレイクの S3 バケットに書き込みます。サブスクライバーは自分の IAM ロールでソースを読み取ります。クエリアクセスはありません。')}</Alert>
    <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={busy} ariaLabel={t('Refresh data lake', 'データレイクを更新')}
      onClick={() => run(loadLake, t('Refreshed.', '更新しました。'))}/>}>{t('Data lake', 'データレイク')}</Header>}>
      <SpaceBetween size="m">
        {lakeError && <Alert type="error">{lakeError}</Alert>}
        {lake === undefined && !lakeError && <Box>{t('Loading', '読み込み中')}</Box>}
        {lake === null && <SpaceBetween size="s">
          <Box>{t('Security Lake is not enabled in this Region.', 'このリージョンでは Security Lake は有効ではありません。')}</Box>
          <FormField label={t('Metastore manager role ARN', 'メタストアマネージャーのロール ARN')} controlId="security-lake-role">
            <Input value={role} disabled={busy} onChange={({detail}) => setRole(detail.value)} placeholder="arn:aws:iam::000000000000:role/..."/>
          </FormField>
          <Button variant="primary" disabled={busy || !/^arn:aws[a-zA-Z-]*:iam::\d{12}:role\/?[a-zA-Z_0-9+=,.@\-/]+$/.test(role)} onClick={enable}>{t('Enable Security Lake', 'Security Lake を有効にする')}</Button>
        </SpaceBetween>}
        {lake && <SpaceBetween size="s">
          <KeyValuePairs columns={3} items={[
            {label: t('Data lake ARN', 'データレイク ARN'), value: lake.dataLakeArn},
            {label: t('S3 bucket ARN', 'S3 バケット ARN'), value: lake.s3BucketArn || '-'},
            {label: t('Create status', '作成ステータス'), value: lake.createStatus || '-'},
            {label: t('Encryption key', '暗号化キー'), value: lake.encryptionConfiguration?.kmsKeyId || '-'},
            {label: t('Expiration (days)', '有効期限（日）'), value: String(lake.lifecycleConfiguration?.expiration?.days ?? '-')},
            {label: t('Rollup Regions', 'ロールアップリージョン'), value: (lake.replicationConfiguration?.regions || []).join(', ') || '-'},
            {label: t('Last update', '最後の更新'), value: lake.updateStatus?.status || '-'}]}/>
          <Button disabled={busy} onClick={() => setConfirm({kind: 'lake'})}>{t('Delete data lake', 'データレイクを削除')}</Button>
        </SpaceBetween>}
      </SpaceBetween>
    </Container>
    <SelectableTable label={t('Log sources', 'ログソース')} rowName={item => item.name}
      items={sources} trackBy="key" selectedItems={pickedSource} onSelectionChange={({detail}) => setPickedSource(detail.selectedItems)}
      header={<Header variant="h2" counter={'(' + sources.length + (sourcesTruncated ? '+' : '') + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
        <Button iconName="refresh" disabled={busy} ariaLabel={t('Refresh log sources', 'ログソースを更新')} onClick={() => run(loadSources, t('Refreshed.', '更新しました。'))}/>
        <Button disabled={busy || !pickedSource[0]} onClick={() => setConfirm({kind: 'source', row: pickedSource[0]})}>{t('Remove source', 'ソースを削除')}</Button>
      </SpaceBetween>}>{t('Log sources', 'ログソース')}</Header>}
      empty={<Box textAlign="center">{t('No log sources', 'ログソースはありません')}</Box>}
      footer={<SpaceBetween size="s">
        {sourceError && <Alert type="error">{sourceError}</Alert>}
        {sourcesTruncated && <Alert type="warning">{t('More log sources exist than are shown.', '表示しきれない数のログソースがあります。')}</Alert>}
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('AWS source', 'AWS ソース')}><Select selectedOption={awsName} disabled={busy} placeholder={t('Choose a source', 'ソースを選択')}
            onChange={({detail}) => {setAwsName(detail.selectedOption); setAwsVersion(null);}} options={Object.keys(awsSources).map(v => ({value: v, label: v}))}/></FormField>
          <FormField label={t('Version (optional)', 'バージョン（任意）')}><Select selectedOption={awsVersion} disabled={busy || !awsName} placeholder={t('Not given', '指定しない')}
            onChange={({detail}) => setAwsVersion(detail.selectedOption)} options={versions.map(v => ({value: v, label: v}))}/></FormField>
          <Box margin={{top: 'l'}}><Button disabled={busy || !awsName || !lake} onClick={addSource}>{t('Add AWS source', 'AWS ソースを追加')}</Button></Box>
        </SpaceBetween>
      </SpaceBetween>}
      columnDefinitions={[
        {id: 'name', header: t('Source', 'ソース'), cell: item => item.name, minWidth: 160},
        {id: 'kind', header: t('Type', '種類'), cell: item => item.kind === 'aws' ? t('AWS service', 'AWS サービス') : t('Custom', 'カスタム'), minWidth: 120},
        {id: 'version', header: t('Version', 'バージョン'), cell: item => item.version || '-', minWidth: 100},
        {id: 'status', header: t('Collection', '収集'), cell: item => statuses[item.name] || '-', minWidth: 150}]}/>
    <SelectableTable label={t('Subscribers', 'サブスクライバー')} rowName={item => item.subscriberName}
      items={subs} trackBy="subscriberId" selectedItems={picked} onSelectionChange={({detail}) => select(detail.selectedItems)}
      header={<Header variant="h2" counter={'(' + subs.length + (hasNext(page) ? '+' : '') + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
        <Button iconName="refresh" disabled={busy} ariaLabel={t('Refresh subscribers', 'サブスクライバーを更新')} onClick={() => turn(page.index)}/>
        <Button disabled={busy || page.index === 0} onClick={() => turn(page.index - 1)}>{t('Previous page', '前のページ')}</Button>
        <Button disabled={busy || !hasNext(page)} onClick={() => turn(page.index + 1)}>{t('Next page', '次のページ')}</Button>
        <Button disabled={busy || !shown} onClick={() => setConfirm({kind: 'subscriber', id: shown.subscriberId})}>{t('Delete subscriber', 'サブスクライバーを削除')}</Button>
      </SpaceBetween>}>{t('Subscribers', 'サブスクライバー')}</Header>}
      empty={<Box textAlign="center">{t('No subscribers', 'サブスクライバーはいません')}</Box>}
      footer={subError && <Alert type="error">{subError}</Alert>}
      columnDefinitions={[
        {id: 'name', header: t('Name', '名前'), cell: item => item.subscriberName, minWidth: 160},
        {id: 'principal', header: t('Principal', 'プリンシパル'), cell: item => item.subscriberIdentity?.principal, minWidth: 140},
        {id: 'sources', header: t('Sources', 'ソース'), cell: item => sourcesLabel(item.sources) || '-', minWidth: 200},
        {id: 'id', header: t('Subscriber ID', 'サブスクライバー ID'), cell: item => item.subscriberId, minWidth: 300}]}/>
    {view.id && <Container header={<Header variant="h2">{t('Subscriber details', 'サブスクライバーの詳細')}</Header>}>
      {view.error ? <Alert type="error">{view.error}</Alert> : !shown ? <Box>{t('Loading', '読み込み中')}</Box> :
        <KeyValuePairs columns={2} items={[
          {label: t('Name', '名前'), value: shown.subscriberName},
          {label: t('Description', '説明'), value: shown.subscriberDescription || '-'},
          {label: t('Principal', 'プリンシパル'), value: shown.subscriberIdentity?.principal},
          {label: t('External ID', '外部 ID'), value: shown.subscriberIdentity?.externalId},
          {label: t('Access types', 'アクセスタイプ'), value: (shown.accessTypes || []).join(', ') || '-'},
          {label: t('Sources', 'ソース'), value: sourcesLabel(shown.sources) || '-'},
          {label: t('Role ARN', 'ロール ARN'), value: shown.roleArn || '-'},
          {label: t('S3 bucket ARN', 'S3 バケット ARN'), value: shown.s3BucketArn || '-'},
          {label: t('Notification endpoint', '通知先'), value: shown.subscriberEndpoint || '-'},
          {label: t('ARN', 'ARN'), value: shown.subscriberArn},
          {label: t('Updated', '更新日時'), value: shown.updatedAt || '-'}]}/>}
    </Container>}
    <Container header={<Header variant="h2">{t('Create subscriber', 'サブスクライバーを作成')}</Header>}>
      <SpaceBetween size="s">
        <FormField label={t('Subscriber name', 'サブスクライバー名')} errorText={form.name && problem === 'name' ? t('Up to 64 letters, digits and \\_-:/.@=+.', '英数字と \\_-:/.@=+ で 64 文字まで。') : undefined}>
          <Input value={form.name} disabled={busy} onChange={({detail}) => setForm(f => ({...f, name: detail.value}))}/></FormField>
        <FormField label={t('Principal (account ID or service)', 'プリンシパル（アカウント ID またはサービス）')} description={t('An account gets an IAM role with S3 access to its sources. A service is only stored.', 'アカウントには、ソースへの S3 アクセスを持つ IAM ロールを作成します。サービスは保存するだけです。')} errorText={form.principal && problem === 'principal' ? t('Enter a 12-digit account ID or a service principal.', '12 桁のアカウント ID かサービスプリンシパルを入力してください。') : undefined}>
          <Input value={form.principal} disabled={busy} onChange={({detail}) => setForm(f => ({...f, principal: detail.value}))}/></FormField>
        <FormField label={t('External ID', '外部 ID')} errorText={form.externalId && problem === 'externalId' ? t('2 to 1224 characters of letters, digits and +=,.@:/-.', '英数字と +=,.@:/- で 2〜1224 文字。') : undefined}>
          <Input value={form.externalId} disabled={busy} onChange={({detail}) => setForm(f => ({...f, externalId: detail.value}))}/></FormField>
        <FormField label={t('Sources (at most 10)', 'ソース（最大 10）')} errorText={problem === 'sources' ? t('Choose at most 10 sources.', 'ソースは 10 個までです。') : undefined}>
          <Multiselect selectedOptions={sources.filter(s => form.keys.includes(s.key)).map(s => ({value: s.key, label: s.name}))} disabled={busy}
            onChange={({detail}) => setForm(f => ({...f, keys: detail.selectedOptions.map(o => o.value)}))} options={sources.map(s => ({value: s.key, label: s.name}))}
            placeholder={t('Choose sources', 'ソースを選択')}/></FormField>
        <Button variant="primary" disabled={busy || !!problem || !lake} onClick={createSubscriber}>{t('Create subscriber', 'サブスクライバーを作成')}</Button>
      </SpaceBetween>
    </Container>
    {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    <Modal visible={!!confirm} onDismiss={() => setConfirm(null)} closeAriaLabel={t('Close', '閉じる')}
      header={confirm?.kind === 'lake' ? t('Delete data lake', 'データレイクを削除') : confirm?.kind === 'source' ? t('Remove log source', 'ログソースを削除') : t('Delete subscriber', 'サブスクライバーを削除')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(null)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" disabled={busy} onClick={() => confirm.kind === 'lake' ? disable() : confirm.kind === 'source' ? removeSource(confirm.row) : removeSubscriber(confirm.id)}>{t('Delete', '削除')}</Button></SpaceBetween>}>
      {confirm?.kind === 'lake' ? t('Disable Security Lake in ' + region + '. Log sources and subscribers are kept.', region + ' の Security Lake を無効にします。ログソースとサブスクライバーは残ります。') :
        confirm?.kind === 'source' ? (confirm.row?.name || '') : (confirm?.id || '')}
    </Modal>
  </SpaceBetween>;
}
