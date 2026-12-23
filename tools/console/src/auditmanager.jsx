import React, {useEffect, useMemo, useState} from 'react';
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
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {createAudit} from './auditmanager.mjs';

// Assessments, their evidence, the report selection and report records,
// through the native Audit Manager API. Controls, frameworks and assessments
// are created with an SDK or the API reference.
export default function AuditManager({region, request}) {
  const {t} = useLocale();
  const [view, setView] = useState(null);
  const audit = useMemo(() => createAudit(request, region, setView), [request, region]);
  useEffect(() => { audit.loadAssessments(); audit.loadReports(); return () => audit.close(); }, [audit]);
  const [control, setControl] = useState(null);
  const [evidence, setEvidence] = useState('');
  const [report, setReport] = useState({name: '', description: ''});
  const state = view || audit.state;
  const {assessments, reports, detail, folder, notice, busy} = state;
  const ready = !!detail.assessment && !detail.loading && detail.id === state.selected;
  const active = ready && detail.assessment.metadata?.status === 'ACTIVE';
  const options = detail.controls.map(row => ({value: row.key, label: row.controlSetId + ' / ' + row.name}));
  const chosen = detail.controls.find(row => row.key === control?.value);
  const select = id => { setControl(null); setEvidence(''); audit.select(id); };
  const words = {'evidence-added': t('Evidence added.', 'エビデンスを追加しました。'), 'folder-added': t('Folder added to the assessment report.', 'フォルダーを評価レポートに追加しました。'),
    'folder-removed': t('Folder removed from the assessment report.', 'フォルダーを評価レポートから外しました。'), report: t('Report ', 'レポート '),
    'report-name': t('A report name has 1 to 300 letters, digits, hyphens, underscores or periods.', 'レポート名は英数字、ハイフン、アンダースコア、ピリオドの 1〜300 文字です。'),
    'evidence-text': t('Enter 1 to 1,000 characters of evidence text.', 'エビデンスのテキストを 1〜1,000 文字で入力してください。')};
  const failed = message => message && <Alert type="error">{message}</Alert>;
  return <Container header={<Header variant="h2" description={t('Evidence is what you add and the CloudTrail events of this Region that a control maps. Nothing is collected from other services. A report is a JSON document in the assessment\'s S3 destination.', 'エビデンスは、手動で追加したものと、コントロールが指定するこのリージョンの CloudTrail イベントです。ほかのサービスからは収集しません。レポートは評価の S3 送信先に書き込む JSON 文書です。')}
    actions={<Button iconName="refresh" disabled={busy} onClick={() => { audit.loadAssessments(); audit.loadReports(); if (state.selected) audit.select(state.selected); }}>{t('Refresh', '更新')}</Button>}>{t('Assessments and reports', '評価とレポート')}</Header>}>
    <SpaceBetween size="m">
      {failed(assessments.error)}
      <SelectableTable label={t('Assessments', '評価')} rowName={row => row.name + ' ' + row.id}
        variant="embedded" items={assessments.rows} trackBy="id" loading={assessments.loading} loadingText={t('Loading', '読み込み中')}
        selectedItems={assessments.rows.filter(row => row.id === state.selected)} onSelectionChange={({detail: change}) => select(change.selectedItems[0]?.id || '')}
        header={<Header variant="h3" counter={'(' + assessments.rows.length + ')'}>{t('Assessments', '評価')}</Header>} empty={t('No assessments in this Region.', 'このリージョンに評価はありません。')}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 200, cell: row => row.name},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: row => row.status},
          {id: 'created', header: t('Created', '作成日時'), minWidth: 220, cell: row => row.created},
          {id: 'id', header: 'ID', minWidth: 320, cell: row => <code>{row.id}</code>}]}/>
      {state.selected && failed(detail.error)}
      {state.selected && <Table variant="embedded" items={detail.controls} trackBy="key" loading={detail.loading} loadingText={t('Loading', '読み込み中')}
        header={<Header variant="h3" counter={'(' + detail.controls.length + ')'}>{t('Controls', 'コントロール')}</Header>} empty={t('No controls.', 'コントロールはありません。')}
        columnDefinitions={[
          {id: 'set', header: t('Control set', 'コントロールセット'), minWidth: 160, cell: row => row.controlSetId},
          {id: 'name', header: t('Control', 'コントロール'), minWidth: 200, cell: row => row.name},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 140, cell: row => row.status},
          {id: 'evidence', header: t('Evidence', 'エビデンス'), minWidth: 110, cell: row => row.evidence},
          {id: 'selected', header: t('In report', 'レポート対象'), minWidth: 120, cell: row => row.selected}]}/>}
      {state.selected && <SelectableTable label={t('Evidence folders', 'エビデンスフォルダー')} rowName={row => row.name + ' ' + row.controlName}
        variant="embedded" items={detail.folders} trackBy="id" loading={detail.loading} loadingText={t('Loading', '読み込み中')}
        selectedItems={detail.folders.filter(row => row.id === folder.id)} onSelectionChange={({detail: change}) => audit.openFolder(change.selectedItems[0]?.id || '')}
        header={<Header variant="h3" counter={'(' + detail.folders.length + ')'}>{t('Evidence folders', 'エビデンスフォルダー')}</Header>} empty={t('No evidence yet.', 'エビデンスはまだありません。')}
        columnDefinitions={[
          {id: 'name', header: t('Date (UTC)', '日付 (UTC)'), minWidth: 130, cell: row => row.name},
          {id: 'set', header: t('Control set', 'コントロールセット'), minWidth: 160, cell: row => row.controlSetId},
          {id: 'control', header: t('Control', 'コントロール'), minWidth: 200, cell: row => row.controlName},
          {id: 'total', header: t('Evidence', 'エビデンス'), minWidth: 110, cell: row => row.total},
          {id: 'selected', header: t('In report', 'レポート対象'), minWidth: 120, cell: row => row.selected},
          {id: 'actions', header: t('Report selection', 'レポート選択'), minWidth: 240, cell: row => <SpaceBetween direction="horizontal" size="xs">
            <Button disabled={busy || !ready} onClick={() => audit.setFolderSelection(row.id, true)}>{t('Add', '追加')}</Button>
            <Button disabled={busy || !ready} onClick={() => audit.setFolderSelection(row.id, false)}>{t('Remove', '外す')}</Button></SpaceBetween>}]}/>}
      {folder.id && failed(folder.error)}
      {folder.id && <Table variant="embedded" items={folder.rows} trackBy="id" loading={folder.loading} loadingText={t('Loading', '読み込み中')} wrapLines
        header={<Header variant="h3" counter={'(' + folder.rows.length + ')'}>{t('Evidence in the folder', 'フォルダー内のエビデンス')}</Header>} empty={t('No evidence.', 'エビデンスはありません。')}
        columnDefinitions={[
          {id: 'time', header: t('Time', '日時'), minWidth: 220, cell: row => row.time},
          {id: 'source', header: t('Data source', 'データソース'), minWidth: 130, cell: row => row.source},
          {id: 'content', header: t('Text, S3 URI or event', 'テキスト、S3 URI、イベント'), minWidth: 320, cell: row => <span style={{overflowWrap: 'anywhere', whiteSpace: 'pre-wrap'}}>{row.content}</span>},
          {id: 'selected', header: t('In report', 'レポート対象'), minWidth: 120, cell: row => row.selected ? t('Yes', 'はい') : t('No', 'いいえ')}]}/>}
      {ready && <SpaceBetween size="s">
        {active && <FormField label={t('Control for new evidence', 'エビデンスを追加するコントロール')}><Select selectedOption={control} options={options} disabled={busy} placeholder={t('Choose a control', 'コントロールを選択')} onChange={({detail: change}) => setControl(change.selectedOption)}/></FormField>}
        {active && <FormField label={t('Evidence text', 'エビデンスのテキスト')} constraintText={t('1 to 1,000 characters, stored as manual evidence.', '1〜1,000 文字。手動エビデンスとして保存します。')}><Textarea value={evidence} disabled={busy} onChange={({detail: change}) => setEvidence(change.value)}/></FormField>}
        {active && <Button disabled={busy || !chosen} onClick={async () => { if (await audit.importText(chosen.controlSetId, chosen.controlId, evidence)) setEvidence(''); }}>{t('Add text evidence', 'テキストエビデンスを追加')}</Button>}
        <FormField label={t('Report name', 'レポート名')}><Input value={report.name} disabled={busy} onChange={({detail: change}) => setReport(current => ({...current, name: change.value}))}/></FormField>
        <FormField label={t('Report description', 'レポートの説明')}><Input value={report.description} disabled={busy} onChange={({detail: change}) => setReport(current => ({...current, description: change.value}))}/></FormField>
        <Button variant="primary" disabled={busy} onClick={() => audit.generate(report.name, report.description)}>{t('Generate assessment report', '評価レポートを生成')}</Button>
      </SpaceBetween>}
      {notice && <Alert type={notice.type}>{notice.message || words[notice.code] + (notice.detail || '')}</Alert>}
      {failed(reports.error)}
      <Table variant="embedded" items={reports.rows} trackBy="id" loading={reports.loading} loadingText={t('Loading', '読み込み中')}
        header={<Header variant="h3" counter={'(' + reports.rows.length + ')'}>{t('Assessment reports', '評価レポート')}</Header>} empty={t('No assessment reports in this Region.', 'このリージョンに評価レポートはありません。')}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 180, cell: row => row.name},
          {id: 'assessment', header: t('Assessment', '評価'), minWidth: 180, cell: row => row.assessmentName},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: row => row.status},
          {id: 'author', header: t('Author', '作成者'), minWidth: 160, cell: row => row.author},
          {id: 'created', header: t('Created', '作成日時'), minWidth: 220, cell: row => row.created},
          {id: 'id', header: 'ID', minWidth: 320, cell: row => <code>{row.id}</code>}]}/>
    </SpaceBetween>
  </Container>;
}
