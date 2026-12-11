import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {collectPages, controlRequest, errorText, itemRows, latestRequest, numResultsValue, parseBody, recommendRequest, statusType} from './personalize.mjs';

// One section of the panel: its own busy flag, message and latest request.
function useSection() {
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState(null);
  const guard = useRef(latestRequest());
  useEffect(() => () => guard.current.cancel(), []);
  async function run(key, work) {
    const ticket = guard.current.begin(key);
    setBusy(true); setMessage(null);
    try {
      const result = await work(ticket.controller.signal);
      if (guard.current.current(ticket, key)) setMessage(result || null);
    } catch (error) {
      if (guard.current.current(ticket, key)) setMessage({type: 'error', text: error.message});
    } finally {
      if (guard.current.current(ticket, key)) setBusy(false);
    }
    return ticket;
  }
  // reset drops the running request and the shown result of this section.
  const reset = () => {guard.current.cancel(); setBusy(false); setMessage(null);};
  return {busy, message, run, reset};
}

function Status({status, reason}) {
  return <SpaceBetween size="xxs"><StatusIndicator type={statusType(status)}>{status}</StatusIndicator>{reason && <Box variant="small">{reason}</Box>}</SpaceBetween>;
}

export default function PersonalizeWorkflow({region, request, onPending}) {
  const {t} = useLocale();
  const call = async (operation, input, signal) => {
    const {path, options} = controlRequest(operation, region, input);
    const response = await request(path, {...options, signal});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body));
    return body;
  };
  const write = async (work, signal) => {
    onPending(true);
    try {return await work(signal);} finally {onPending(false);}
  };

  // Import interactions.
  const importer = useSection();
  const [job, setJob] = useState({jobName: '', datasetArn: '', dataLocation: '', roleArn: '', importMode: 'FULL'});
  const [jobResult, setJobResult] = useState(null);
  const startImport = () => importer.run('import', signal => write(async () => {
    setJobResult(null);
    const {datasetImportJobArn} = await call('CreateDatasetImportJob', {jobName: job.jobName, datasetArn: job.datasetArn, roleArn: job.roleArn || undefined,
      importMode: job.importMode, dataSource: {dataLocation: job.dataLocation}}, signal);
    const {datasetImportJob} = await call('DescribeDatasetImportJob', {datasetImportJobArn}, signal);
    setJobResult(datasetImportJob);
    return null;
  }, signal));

  // Solutions and training.
  const trainer = useSection();
  const [solution, setSolution] = useState({name: '', datasetGroupArn: '', eventType: ''});
  const [solutionArn, setSolutionArn] = useState('');
  const [version, setVersion] = useState(null);
  const createSolution = () => trainer.run('solution', signal => write(async () => {
    const created = await call('CreateSolution', {name: solution.name, datasetGroupArn: solution.datasetGroupArn,
      recipeArn: 'arn:aws:personalize:::recipe/aws-popularity-count', performAutoTraining: false, eventType: solution.eventType || undefined}, signal);
    setSolutionArn(created.solutionArn);
    return {type: 'success', text: t('Created solution ', 'ソリューションを作成しました: ') + created.solutionArn};
  }, signal));
  const train = () => trainer.run('train', signal => write(async () => {
    setVersion(null);
    const {solutionVersionArn} = await call('CreateSolutionVersion', {solutionArn}, signal);
    const {solutionVersion} = await call('DescribeSolutionVersion', {solutionVersionArn}, signal);
    setVersion(solutionVersion);
    return null;
  }, signal));

  // Campaigns.
  const deployer = useSection();
  const [campaign, setCampaign] = useState({name: '', solutionVersionArn: ''});
  const deploy = () => deployer.run('deploy', signal => write(async () => {
    const {campaignArn} = await call('CreateCampaign', {name: campaign.name, solutionVersionArn: campaign.solutionVersionArn}, signal);
    await loadCampaigns();
    return {type: 'success', text: t('Created campaign ', 'キャンペーンを作成しました: ') + campaignArn};
  }, signal));

  // Recommendations: the campaign list and the items of the chosen campaign.
  const lister = useSection();
  const recommender = useSection();
  const [campaigns, setCampaigns] = useState([]);
  const [chosen, setChosen] = useState('');
  const [userId, setUserId] = useState('');
  const [count, setCount] = useState('');
  const loadCampaigns = () => lister.run('list', async signal => {
    const list = await collectPages(token => call('ListCampaigns', token ? {nextToken: token} : {}, signal), 'campaigns');
    setCampaigns(list.map(c => ({value: c.campaignArn, label: c.name, description: c.status})));
    return null;
  });
  useEffect(() => {loadCampaigns();}, [region]);
  const choose = arn => {
    // A new selection drops the previous campaign's answer and any request still running for it.
    recommender.reset();
    setChosen(arn);
  };
  const results = numResultsValue(count);
  const recommend = () => recommender.run(chosen, async signal => {
    const requested = chosen;
    const {path, options} = recommendRequest(region, requested, userId, results.value);
    const response = await request(path, {...options, signal});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body));
    return {type: 'items', rows: itemRows(body), campaign: requested};
  });
  const shown = recommender.message?.type === 'items' && recommender.message.campaign === chosen ? recommender.message.rows : null;

  const field = (state, set, key, label, hint) => <FormField label={label} constraintText={hint}>
    <Input value={state[key]} onChange={({detail}) => set({...state, [key]: detail.value})}/></FormField>;
  const note = section => section.message && section.message.type !== 'items' && <Alert type={section.message.type}>{section.message.text}</Alert>;

  return <Container header={<Header variant="h2" description={t(
    'Imports interactions from a CSV object in the simulator\'s S3, trains the Popularity-Count recipe (items ranked by distinct users), deploys a campaign and asks it for recommendations. Every step runs at once in the local database; nothing leaves this machine.',
    'シミュレーターの S3 にある CSV オブジェクトからインタラクションを取り込み、Popularity-Count レシピ（ユニークユーザー数でアイテムを順位付け）を学習し、キャンペーンをデプロイしてレコメンデーションを取得します。各手順はローカルのデータベースで即時に実行され、外部には送信されません。')}>{t('Popularity-Count workflow', 'Popularity-Count ワークフロー')}</Header>}>
    <SpaceBetween size="l">
      <SpaceBetween size="s">
        <Header variant="h3">{t('1. Import interactions', '1. インタラクションの取り込み')}</Header>
        <ColumnLayout columns={2}>
          {field(job, setJob, 'jobName', t('Job name', 'ジョブ名'))}
          {field(job, setJob, 'datasetArn', t('Interactions dataset ARN', 'Interactions データセット ARN'))}
          {field(job, setJob, 'dataLocation', t('CSV location', 'CSV の場所'), 's3://bucket/key.csv')}
          {field(job, setJob, 'roleArn', t('Service role ARN', 'サービスロール ARN'), t('Trusts personalize.amazonaws.com and may read the object', 'personalize.amazonaws.com を信頼し、オブジェクトを読み取れるロール'))}
          <FormField label={t('Import mode', 'インポートモード')}>
            <Select selectedOption={{value: job.importMode, label: job.importMode}} options={[{value: 'FULL', label: 'FULL'}, {value: 'INCREMENTAL', label: 'INCREMENTAL'}]}
              onChange={({detail}) => setJob({...job, importMode: detail.selectedOption.value})}/></FormField>
        </ColumnLayout>
        <Button variant="primary" loading={importer.busy} disabled={!job.jobName || !job.datasetArn || !job.dataLocation} onClick={startImport}>{t('Import', '取り込む')}</Button>
        {jobResult && <Status status={jobResult.status} reason={jobResult.failureReason}/>}
        {note(importer)}
      </SpaceBetween>
      <SpaceBetween size="s">
        <Header variant="h3">{t('2. Train a solution version', '2. ソリューションバージョンの学習')}</Header>
        <ColumnLayout columns={3}>
          {field(solution, setSolution, 'name', t('Solution name', 'ソリューション名'))}
          {field(solution, setSolution, 'datasetGroupArn', t('Dataset group ARN', 'データセットグループ ARN'))}
          {field(solution, setSolution, 'eventType', t('Event type (optional)', 'イベントタイプ（任意）'))}
        </ColumnLayout>
        <Button loading={trainer.busy} disabled={!solution.name || !solution.datasetGroupArn} onClick={createSolution}>{t('Create solution', 'ソリューションを作成')}</Button>
        <FormField label={t('Solution ARN', 'ソリューション ARN')}><Input value={solutionArn} onChange={({detail}) => setSolutionArn(detail.value)}/></FormField>
        <Button variant="primary" loading={trainer.busy} disabled={!solutionArn} onClick={train}>{t('Train', '学習')}</Button>
        {version && <SpaceBetween size="xxs"><Box variant="code">{version.solutionVersionArn}</Box><Status status={version.status} reason={version.failureReason}/></SpaceBetween>}
        {note(trainer)}
      </SpaceBetween>
      <SpaceBetween size="s">
        <Header variant="h3">{t('3. Deploy a campaign', '3. キャンペーンのデプロイ')}</Header>
        <ColumnLayout columns={2}>
          {field(campaign, setCampaign, 'name', t('Campaign name', 'キャンペーン名'))}
          {field(campaign, setCampaign, 'solutionVersionArn', t('Solution version ARN', 'ソリューションバージョン ARN'))}
        </ColumnLayout>
        <Button variant="primary" loading={deployer.busy} disabled={!campaign.name || !campaign.solutionVersionArn} onClick={deploy}>{t('Create campaign', 'キャンペーンを作成')}</Button>
        {note(deployer)}
      </SpaceBetween>
      <SpaceBetween size="s">
        <Header variant="h3" actions={<Button iconName="refresh" loading={lister.busy} onClick={loadCampaigns}>{t('Refresh', '更新')}</Button>}>{t('4. Get recommendations', '4. レコメンデーションの取得')}</Header>
        {note(lister)}
        <ColumnLayout columns={3}>
          <FormField label={t('Campaign', 'キャンペーン')}>
            <Select selectedOption={campaigns.find(c => c.value === chosen) || null} options={campaigns} placeholder={t('Choose a campaign', 'キャンペーンを選択')}
              empty={t('No campaigns', 'キャンペーンはありません')} onChange={({detail}) => choose(detail.selectedOption.value)}/></FormField>
          <FormField label={t('User ID', 'ユーザー ID')}><Input value={userId} onChange={({detail}) => setUserId(detail.value)}/></FormField>
          <FormField label={t('Number of results', '件数')} constraintText={t('1 to 500; empty for 25', '1〜500。空欄なら 25')}
            errorText={results.error ? t('Enter a whole number from 1 to 500.', '1〜500 の整数を入力してください。') : undefined}>
            <Input value={count} inputMode="numeric" onChange={({detail}) => setCount(detail.value)}/></FormField>
        </ColumnLayout>
        <Button variant="primary" loading={recommender.busy} disabled={!chosen || !userId || results.error} onClick={recommend}>{t('Get recommendations', 'レコメンデーションを取得')}</Button>
        {note(recommender)}
        {shown && <Table variant="embedded" items={shown} trackBy="rank"
          empty={<Box textAlign="center">{t('No items: the solution version ranked no item.', 'アイテムはありません。')}</Box>}
          columnDefinitions={[
            {id: 'rank', header: t('Rank', '順位'), cell: r => r.rank, minWidth: 80},
            {id: 'item', header: t('Item ID', 'アイテム ID'), cell: r => r.itemId, minWidth: 200}]}/>}
      </SpaceBetween>
    </SpaceBetween>
  </Container>;
}
