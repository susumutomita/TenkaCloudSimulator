import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {describeTemplate, draftProblem, listAppVersions, publishVersion, putDraft, resilienceHubTemplateBytes, templateLoader, versionNameProblem} from './resiliencehub-versions.mjs';

// Draft template and published versions of one application. Each section
// keeps its own error; a success in one never hides a failure in another.
export default function ResilienceHubVersions({request, region, app, busy, write, t}) {
  // The parent builds a new app object on every render; only its ARN identifies it.
  const arn = app.arn;
  const target = useMemo(() => ({arn}), [arn]);
  const [versions, setVersions] = useState([]);
  const [listing, setListing] = useState(true);
  const [listError, setListError] = useState('');
  const [revision, setRevision] = useState(0);
  const [shown, setShown] = useState({version: 'draft', loading: true, template: null, missing: '', error: ''});
  const [draft, setDraft] = useState('');
  const [name, setName] = useState('');
  const [feedback, setFeedback] = useState(null);
  const pending = useRef(null);
  const selected = useRef('draft');
  const loader = useMemo(() => templateLoader((version, signal) => describeTemplate(request, region, target, version, signal), setShown), [request, region, target]);
  useEffect(() => {
    const controller = new AbortController();
    setListing(true); setListError('');
    listAppVersions(request, region, target, controller.signal)
      .then(rows => {if (!controller.signal.aborted) setVersions(rows);})
      .catch(e => {if (!controller.signal.aborted) {setVersions([]); setListError(e.message);}})
      .finally(() => {if (!controller.signal.aborted) setListing(false);});
    return () => controller.abort();
  }, [request, region, target, revision]);
  useEffect(() => {loader.select(selected.current); return () => loader.stop();}, [loader]);
  useEffect(() => () => pending.current?.abort(), []);
  const show = version => {selected.current = version; loader.select(version);};
  const problem = draftProblem(draft), nameProblem = versionNameProblem(name);
  const problems = {
    size: t('The template is larger than the ' + resilienceHubTemplateBytes + '-byte template size quota.', 'テンプレートがテンプレートサイズのクォータ（' + resilienceHubTemplateBytes + ' バイト）を超えています。'),
    json: t('The template is not valid JSON.', 'テンプレートが有効な JSON ではありません。'),
    object: t('The template must be a JSON object.', 'テンプレートは JSON オブジェクトにしてください。'),
  };
  async function run(action, done) {
    if (pending.current) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setFeedback(null);
    try {
      const result = await action(controller.signal);
      if (!controller.signal.aborted) {setFeedback({type: 'success', message: done(result)}); setRevision(value => value + 1); loader.select(selected.current);}
    } catch (error) {
      if (!controller.signal.aborted) setFeedback({type: 'error', message: error.message});
    } finally {
      pending.current = null; release();
    }
  }
  const store = () => !problem && run(signal => putDraft(request, region, target, draft, signal), () => t('Draft template stored', 'ドラフトテンプレートを保存しました'));
  const publish = () => !nameProblem && run(signal => publishVersion(request, region, target, name, signal),
    identifier => {setName(''); return t('Published version ', '公開したバージョン: ') + identifier;});
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t('A version is a stored topology template. The simulator resolves no resources. StartAppAssessment assesses a published version with rules of the simulator, not of AWS.',
      'バージョンは保存されたトポロジーテンプレートです。シミュレーターはリソースを解決しません。StartAppAssessment は公開済みのバージョンを、AWS ではなくシミュレーターの規則で評価します。')}>{t('Draft and publish', 'ドラフトと公開')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('Draft template JSON', 'ドラフトテンプレート JSON')} controlId="resiliencehub-draft"
          constraintText={t('PutDraftAppVersionTemplate replaces the draft with this document.', 'PutDraftAppVersionTemplate はドラフトをこの文書で置き換えます。')}
          errorText={problem && problem !== 'empty' ? problems[problem] : undefined}>
          <Textarea value={draft} rows={8} disabled={busy} spellcheck={false} onChange={e => setDraft(e.detail.value)}/>
        </FormField>
        <Button variant="primary" disabled={busy || !!problem} onClick={store}>{t('Store draft template', 'ドラフトテンプレートを保存')}</Button>
        <FormField label={t('Version name', 'バージョン名')} controlId="resiliencehub-version-name" constraintText={t('Optional. 1 to 50 characters without spaces.', '任意。空白を含まない 1〜50 文字。')}
          errorText={nameProblem ? t('Use 1 to 50 characters without spaces.', '空白を含まない 1〜50 文字で入力してください。') : undefined}>
          <Input value={name} disabled={busy} onChange={e => setName(e.detail.value)}/>
        </FormField>
        <Button disabled={busy || !!nameProblem} onClick={publish}>{t('Publish draft as a version', 'ドラフトをバージョンとして公開')}</Button>
        {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      </SpaceBetween>
    </Container>
    <SpaceBetween size="s">
      {listError && <Alert type="error">{listError}</Alert>}
      <Table items={versions} trackBy="identifier" wrapLines loading={listing} loadingText={t('Loading versions', 'バージョンを読み込み中')}
        ariaLabels={{tableLabel: t('Published application versions', '公開済みのアプリケーションバージョン')}}
        empty={<Box textAlign="center" color="inherit">{t('This application has no published versions.', 'このアプリケーションに公開済みのバージョンはありません。')}</Box>}
        header={<Header variant="h2" counter={'(' + versions.length + ')'}
          description={t('From ListAppVersions, oldest first. The latest is the release.', 'ListAppVersions の結果（古い順）です。最新がリリースです。')}
          actions={<Button iconName="refresh" disabled={listing} ariaLabel={t('Refresh versions', 'バージョンを更新')}
            onClick={() => setRevision(value => value + 1)}/>}>{t('Published versions', '公開済みバージョン')}</Header>}
        columnDefinitions={[
          {id: 'version', header: t('Version', 'バージョン'), minWidth: 140, isRowHeader: true,
            cell: v => <Button variant="inline-link" ariaLabel={t('Show template of version ', 'テンプレートを表示: バージョン ') + v.identifier} onClick={() => show(v.version)}>{v.version}</Button>},
          {id: 'identifier', header: t('Identifier', '識別子'), minWidth: 120, cell: v => v.identifier},
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: v => v.name || '-'},
          {id: 'created', header: t('Published', '公開日時'), minWidth: 240, cell: v => v.created},
        ]}/>
    </SpaceBetween>
    <Container header={<Header variant="h2" description={t('From DescribeAppVersionTemplate, exactly as stored.', 'DescribeAppVersionTemplate の結果（保存されたまま）です。')}
      actions={<Button disabled={shown.version === 'draft' && shown.loading} onClick={() => show('draft')}>{t('Show draft', 'ドラフトを表示')}</Button>}>
      {t('Template of ', 'テンプレート: ') + shown.version}</Header>}>
      <SpaceBetween size="s">
        {shown.error && <Alert type="error">{shown.error}</Alert>}
        {shown.loading && <Box>{t('Loading template', 'テンプレートを読み込み中')}</Box>}
        {shown.missing && <Box>{t('Not stored: ', '保存されていません: ') + shown.missing}</Box>}
        {shown.template && <SpaceBetween size="s">
          <div>{t('Resources: ', 'リソース: ') + shown.template.summary.resources.length + t(', Application Components: ', '、アプリケーションコンポーネント: ') + shown.template.summary.components.length +
            t(', excluded resources: ', '、除外リソース: ') + shown.template.summary.excluded}</div>
          <ul>{shown.template.summary.components.map((c, index) => <li key={index}><span className="catalog-key">{c.name}</span> {c.type} ({c.resources})</li>)}</ul>
          <pre className="catalog-key" style={{whiteSpace: 'pre-wrap', overflowWrap: 'anywhere'}}>{shown.template.body}</pre>
        </SpaceBetween>}
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
